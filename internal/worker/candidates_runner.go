package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type CandidatesRunner struct {
	repo     *repository.MetadataCandidatesJobRepository
	resolver *metadata.Resolver
	logger   *zap.Logger
}

func NewCandidatesRunner(repo *repository.MetadataCandidatesJobRepository, resolver *metadata.Resolver, logger *zap.Logger) *CandidatesRunner {
	return &CandidatesRunner{repo: repo, resolver: resolver, logger: logger}
}

// Run polls once when idle and claims more jobs immediately while slots are available.
func (r *CandidatesRunner) Run(ctx context.Context, concurrency int, pollInterval time.Duration) {
	if concurrency <= 0 {
		concurrency = 1
	}
	if pollInterval <= 0 {
		pollInterval = time.Second
	}

	slots := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		job, err := r.repo.ClaimNext(uuid.NewString(), repository.DefaultLeaseDuration)
		if err != nil || job == nil {
			<-slots
			if err != nil {
				r.logger.Warn("claim metadata candidates job failed", zap.Error(err))
			}
			if !sleepWithContext(ctx, pollInterval) {
				return
			}
			continue
		}
		wg.Add(1)
		go func(job *model.MetadataCandidatesJob) {
			defer wg.Done()
			defer func() { <-slots }()
			r.processClaimedJob(ctx, job)
		}(job)
	}
}

func (r *CandidatesRunner) processClaimedJob(ctx context.Context, job *model.MetadataCandidatesJob) {
	req, err := candidatesRequest(job)
	if err != nil {
		if markErr := r.repo.MarkFailed(job.ID, job.LeaseOwner, fmt.Errorf("decode metadata candidates request: %w", err)); markErr != nil {
			r.logger.Warn("mark invalid metadata candidates job failed", zap.String("job_id", job.ID), zap.Error(markErr))
		}
		return
	}
	r.runCandidatesLeased(ctx, job, req)
}

func candidatesRequest(job *model.MetadataCandidatesJob) (model.MetadataCandidatesRequest, error) {
	var req model.MetadataCandidatesRequest
	if strings.TrimSpace(job.RequestJSON) == "" {
		req.Song = model.SongMetadataReference{
			ID:        job.SongID,
			Path:      job.SongPath,
			LibraryID: job.LibraryID,
		}
		return req, nil
	}
	raw := []byte(job.RequestJSON)
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, err
	}
	if strings.TrimSpace(req.Song.Path) == "" {
		// Versions before explicit search stored just the song object.
		req = model.MetadataCandidatesRequest{}
		if err := json.Unmarshal(raw, &req.Song); err != nil {
			return req, err
		}
		if strings.TrimSpace(req.Song.Path) == "" {
			return req, errors.New("song.path is empty")
		}
	}
	if job.LibraryID != "" {
		req.Song.LibraryID = job.LibraryID
	}
	return req, nil
}

func (r *CandidatesRunner) runCandidatesLeased(
	ctx context.Context,
	job *model.MetadataCandidatesJob,
	req model.MetadataCandidatesRequest,
) {
	taskCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(repository.DefaultLeaseHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-taskCtx.Done():
				return
			case <-ticker.C:
				if err := r.repo.RenewLease(job.ID, job.LeaseOwner, repository.DefaultLeaseDuration); err != nil {
					r.logger.Warn("metadata candidates job lease renewal failed; stopping task",
						zap.String("job_id", job.ID),
						zap.Error(err))
					cancel()
					return
				}
			}
		}
	}()

	r.processCandidatesJob(taskCtx, job, req)
	cancel()
	<-done
	if err := r.repo.ReleaseLease(job.ID, job.LeaseOwner); err != nil {
		r.logger.Warn("release metadata candidates job lease failed",
			zap.String("job_id", job.ID),
			zap.Error(err))
	}
}

func (r *CandidatesRunner) processCandidatesJob(
	ctx context.Context,
	job *model.MetadataCandidatesJob,
	req model.MetadataCandidatesRequest,
) {
	song := req.Song
	jobID := job.ID
	startedAt := time.Now()
	r.logger.Info("metadata candidates job started",
		zap.String("job_id", jobID),
		zap.String("song_id", song.ID),
		zap.String("title", song.Title),
		zap.String("artist", song.Artist),
		zap.Strings("search_dimensions", req.Search.Dimensions),
		zap.Strings("sources", []string{"netease", "kuwo"}))

	reportProgress := func(status, message string) {
		if err := r.repo.UpdateStatus(jobID, job.LeaseOwner, status, message); err != nil {
			r.logger.Warn("update metadata candidates job status failed",
				zap.String("job_id", jobID),
				zap.Error(err))
			return
		}
		r.logger.Info("metadata candidates job status changed",
			zap.String("job_id", jobID),
			zap.String("song_id", song.ID),
			zap.String("status", status))
	}

	response, _, err := r.resolver.ResolveCandidatesWithSearch(
		ctx, song, req.Search, reportProgress,
	)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, repository.ErrLeaseLost) {
			r.logger.Info("metadata candidates job interrupted",
				zap.String("job_id", jobID),
				zap.String("song_id", song.ID))
			return
		}
		r.logger.Warn("process metadata candidates job failed",
			zap.String("job_id", jobID),
			zap.String("song_id", song.ID),
			zap.Duration("elapsed", time.Since(startedAt)),
			zap.Error(err))
		if markErr := r.repo.MarkFailed(jobID, job.LeaseOwner, err); markErr != nil {
			r.logger.Warn("mark metadata candidates job failed failed",
				zap.String("job_id", jobID),
				zap.Error(markErr))
		}
		return
	}

	resultJSON, err := json.Marshal(response)
	if err != nil {
		marshalErr := fmt.Errorf("encode metadata candidates response failed: %w", err)
		r.logger.Error("encode metadata candidates job result failed",
			zap.String("job_id", jobID),
			zap.String("song_id", song.ID),
			zap.Error(marshalErr))
		if markErr := r.repo.MarkFailed(jobID, job.LeaseOwner, marshalErr); markErr != nil {
			r.logger.Warn("mark metadata candidates job failed after encode error",
				zap.String("job_id", jobID),
				zap.Error(markErr))
		}
		return
	}

	if err := r.repo.MarkDone(jobID, job.LeaseOwner, string(resultJSON), "candidates ready"); err != nil {
		r.logger.Warn("mark metadata candidates job done failed",
			zap.String("job_id", jobID),
			zap.Error(err))
		return
	}
	r.logger.Info("metadata candidates job completed",
		zap.String("job_id", jobID),
		zap.String("song_id", song.ID),
		zap.Int("candidate_count", len(response.Candidates)),
		zap.Duration("elapsed", time.Since(startedAt)))
}
