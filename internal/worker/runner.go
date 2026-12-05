package worker

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type runnerRepository interface {
	ClaimNextQueued(owner string, leaseDuration time.Duration) (*model.Job, error)
	ClaimNextPostProcess(owner string, leaseDuration time.Duration, statuses []string) (*model.Job, error)
	RenewLease(id, owner string, leaseDuration time.Duration) error
	ReleaseLease(id, owner string) error
	LeaseActive(id, owner string) (bool, error)
}

type runnerTask interface {
	DownloadTimeout() time.Duration
	ProcessDownloadPayload(ctx context.Context, payload *DownloadPayload) error
	processPostProcess(ctx context.Context, payload *DownloadPayload, handoffScan bool) error
}

// Runner 基于 SQLite jobs 表轮询任务。
type Runner struct {
	repo         runnerRepository
	task         runnerTask
	logger       *zap.Logger
	concurrency  int
	pollInterval time.Duration
	ownerPrefix  string
}

// NewRunner 创建轮询执行器。
func NewRunner(
	repo *repository.JobRepository,
	task *DownloadTask,
	logger *zap.Logger,
	concurrency int,
	pollInterval time.Duration,
) *Runner {
	if concurrency <= 0 {
		concurrency = 1
	}
	if pollInterval <= 0 {
		pollInterval = time.Second
	}

	return &Runner{
		repo:         repo,
		task:         task,
		logger:       logger,
		concurrency:  concurrency,
		pollInterval: pollInterval,
		ownerPrefix:  uuid.NewString(),
	}
}

// Run 启动内置任务轮询。
func (r *Runner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < r.concurrency; i++ {
		wg.Add(2)
		go func(slot int) {
			defer wg.Done()
			r.loop(ctx, slot+1)
		}(i)
		go func(slot int) {
			defer wg.Done()
			r.postProcessLoop(ctx, slot+1, []string{model.JobStatusTagging, model.JobStatusMoving})
		}(i)
	}
	// Navidrome has one scanner for the entire library. Leave later publications
	// in the durable scanning queue instead of claiming one per download slot.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.postProcessLoop(ctx, 1, []string{model.JobStatusScanning})
	}()

	<-ctx.Done()
	wg.Wait()
}

func (r *Runner) loop(ctx context.Context, slot int) {
	log := r.logger.With(zap.Int("slot", slot))
	owner := r.ownerPrefix + "-download-" + strconv.Itoa(slot)

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		job, err := r.repo.ClaimNextQueued(owner, repository.DefaultLeaseDuration)
		if err != nil {
			log.Warn("failed to claim queued job", zap.Error(err))
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}
		if job == nil {
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}

		payload := PayloadFromJob(job)
		if payload == nil {
			log.Warn("claimed job produced empty payload", zap.String("job_id", job.ID))
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}

		log.Info("claimed job", zap.String("job_id", job.ID))

		err = r.runLeased(ctx, job.ID, owner, func(taskCtx context.Context) error {
			if timeout := r.task.DownloadTimeout(); timeout > 0 {
				var cancel context.CancelFunc
				taskCtx, cancel = context.WithTimeout(taskCtx, timeout)
				defer cancel()
			}
			return r.task.ProcessDownloadPayload(taskCtx, payload)
		})

		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, repository.ErrJobCancelled) || errors.Is(err, repository.ErrJobPaused) {
				log.Info("job processing cancelled", zap.String("job_id", job.ID))
			} else {
				log.Warn("job processing finished with error",
					zap.String("job_id", job.ID),
					zap.Error(err))
			}
		}
	}
}

func (r *Runner) postProcessLoop(ctx context.Context, slot int, statuses []string) {
	log := r.logger.With(zap.String("pipeline", statuses[0]), zap.Int("slot", slot))
	owner := r.ownerPrefix + "-" + statuses[0] + "-" + strconv.Itoa(slot)

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		job, err := r.repo.ClaimNextPostProcess(owner, repository.DefaultLeaseDuration, statuses)
		if err != nil {
			log.Warn("failed to find post-process job", zap.Error(err))
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}
		if job == nil {
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}

		payload := PayloadFromJob(job)
		if payload == nil {
			log.Warn("post-process job produced empty payload", zap.String("job_id", job.ID))
			if !sleepWithContext(ctx, r.pollInterval) {
				return
			}
			continue
		}

		log.Info("picked post-process job",
			zap.String("job_id", job.ID),
			zap.String("status", job.Status))

		if err := r.runLeased(ctx, job.ID, owner, func(taskCtx context.Context) error {
			return r.task.processPostProcess(taskCtx, payload, true)
		}); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, repository.ErrJobCancelled) {
				log.Info("post-process cancelled", zap.String("job_id", job.ID))
			} else {
				log.Warn("post-process finished with error",
					zap.String("job_id", job.ID),
					zap.Error(err))
			}
		}
	}
}

func (r *Runner) runLeased(
	ctx context.Context,
	jobID string,
	owner string,
	process func(context.Context) error,
) error {
	taskCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		r.watchLease(taskCtx, jobID, owner, cancel)
	}()
	err := process(taskCtx)
	cancel()
	<-done

	if releaseErr := r.repo.ReleaseLease(jobID, owner); releaseErr != nil {
		r.logger.Warn("failed to release job lease",
			zap.String("job_id", jobID),
			zap.String("lease_owner", owner),
			zap.Error(releaseErr))
	}
	return err
}

func (r *Runner) watchLease(
	ctx context.Context,
	jobID string,
	owner string,
	cancel context.CancelFunc,
) {
	pollTicker := time.NewTicker(500 * time.Millisecond)
	heartbeatTicker := time.NewTicker(repository.DefaultLeaseHeartbeat)
	defer pollTicker.Stop()
	defer heartbeatTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			active, err := r.repo.LeaseActive(jobID, owner)
			if err != nil {
				r.logger.Warn("failed to check active lease",
					zap.String("job_id", jobID),
					zap.Error(err))
				continue
			}
			if !active {
				cancel()
				return
			}
		case <-heartbeatTicker.C:
			if err := r.repo.RenewLease(jobID, owner, repository.DefaultLeaseDuration); err != nil {
				r.logger.Warn("job lease renewal failed; stopping task",
					zap.String("job_id", jobID),
					zap.String("lease_owner", owner),
					zap.Error(err))
				cancel()
				return
			}
		}
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
