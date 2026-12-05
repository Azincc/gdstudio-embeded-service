package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

type fakeRunnerRepo struct {
	mu        sync.Mutex
	queue     []*model.Job
	post      []*model.Job
	cancelled bool
}

func (r *fakeRunnerRepo) ClaimNextQueued(owner string, _ time.Duration) (*model.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.queue) == 0 {
		return nil, nil
	}
	job := r.queue[0]
	r.queue = r.queue[1:]
	job.LeaseOwner = owner
	return job, nil
}

func (r *fakeRunnerRepo) ClaimNextPostProcess(owner string, _ time.Duration, statuses []string) (*model.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.post) == 0 {
		return nil, nil
	}
	for i, job := range r.post {
		for _, status := range statuses {
			if job.Status == status {
				r.post = append(r.post[:i], r.post[i+1:]...)
				job.LeaseOwner = owner
				return job, nil
			}
		}
	}
	return nil, nil
}

func (r *fakeRunnerRepo) RenewLease(string, string, time.Duration) error { return nil }

func (r *fakeRunnerRepo) ReleaseLease(string, string) error { return nil }

func (r *fakeRunnerRepo) LeaseActive(string, string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.cancelled, nil
}

func (r *fakeRunnerRepo) cancelActiveJob() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelled = true
}

func (r *fakeRunnerRepo) enqueuePost(job *model.Job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.post = append(r.post, job)
}

type fakeRunnerTask struct {
	repo              *fakeRunnerRepo
	firstPostStarted  chan struct{}
	releasePost       chan struct{}
	secondDownloadHit chan struct{}
	postOnce          sync.Once
	downloaded        map[string]int
	mu                sync.Mutex
}

func (t *fakeRunnerTask) DownloadTimeout() time.Duration {
	return 0
}

func (t *fakeRunnerTask) ProcessDownloadPayload(ctx context.Context, payload *DownloadPayload) error {
	t.mu.Lock()
	t.downloaded[payload.JobID]++
	t.mu.Unlock()

	t.repo.enqueuePost(&model.Job{
		ID:     payload.JobID,
		Status: model.JobStatusTagging,
	})

	if payload.JobID == "job-2" {
		select {
		case t.secondDownloadHit <- struct{}{}:
		default:
		}
	}

	return nil
}

func (t *fakeRunnerTask) processPostProcess(ctx context.Context, payload *DownloadPayload, _ bool) error {
	t.postOnce.Do(func() {
		close(t.firstPostStarted)
		<-t.releasePost
	})
	return nil
}

func TestRunnerPostProcessingDoesNotBlockDownloads(t *testing.T) {
	repo := &fakeRunnerRepo{
		queue: []*model.Job{
			{ID: "job-1", Status: model.JobStatusQueued},
			{ID: "job-2", Status: model.JobStatusQueued},
		},
	}
	task := &fakeRunnerTask{
		repo:              repo,
		firstPostStarted:  make(chan struct{}),
		releasePost:       make(chan struct{}),
		secondDownloadHit: make(chan struct{}, 1),
		downloaded:        make(map[string]int),
	}

	runner := &Runner{
		repo:         repo,
		task:         task,
		logger:       zap.NewNop(),
		concurrency:  1,
		pollInterval: 5 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(done)
	}()

	select {
	case <-task.firstPostStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-process to start")
	}

	select {
	case <-task.secondDownloadHit:
	case <-time.After(2 * time.Second):
		t.Fatal("expected second download to proceed while post-process is blocked")
	}

	close(task.releasePost)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop in time")
	}
}

func TestRunLeasedCancelsActiveTaskWhenRepositoryIsCancelled(t *testing.T) {
	repo := &fakeRunnerRepo{}
	runner := &Runner{
		repo:   repo,
		logger: zap.NewNop(),
	}
	started := make(chan struct{})
	finished := make(chan error, 1)

	go func() {
		finished <- runner.runLeased(context.Background(), "job-cancel", "owner", func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("task did not start")
	}
	repo.cancelActiveJob()

	select {
	case err := <-finished:
		if err != context.Canceled {
			t.Fatalf("expected context cancellation, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active task was not cancelled in time")
	}
}

type blockedPostTask struct {
	fakeRunnerTask
	started chan string
}

func (t *blockedPostTask) processPostProcess(ctx context.Context, payload *DownloadPayload, _ bool) error {
	select {
	case t.started <- payload.LeaseOwner:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestRunnerCanTagWhileScanIsBlockedWithOneSlot(t *testing.T) {
	repo := &fakeRunnerRepo{post: []*model.Job{
		{ID: "scanning", Status: model.JobStatusScanning},
		{ID: "tagging", Status: model.JobStatusTagging},
	}}
	task := &blockedPostTask{started: make(chan string, 2)}
	runner := &Runner{repo: repo, task: task, logger: zap.NewNop(), concurrency: 1, pollInterval: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	owners := map[string]bool{}
	for range 2 {
		select {
		case owner := <-task.started:
			owners[owner] = true
		case <-time.After(time.Second):
			t.Fatal("post-processing was blocked by another job")
		}
	}
	if len(owners) != 2 {
		t.Fatalf("post-processors shared a lease owner: %v", owners)
	}
}

func TestRunnerUsesOneScanConsumerAcrossDownloadSlots(t *testing.T) {
	const slots = 4
	repo := &fakeRunnerRepo{}
	for i := 0; i < slots; i++ {
		repo.enqueuePost(&model.Job{Status: model.JobStatusScanning})
		repo.enqueuePost(&model.Job{Status: model.JobStatusTagging})
	}
	task := &blockedPostTask{started: make(chan string, slots*2)}
	r := &Runner{repo: repo, task: task, logger: zap.NewNop(), concurrency: slots, pollInterval: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()

	// All five consumers must progress even though every claimed job blocks.
	// Multiple scan consumers can neither take the place of the file workers
	// nor claim the remainder of the scan queue while one scan is in flight.
	drained := map[string]bool{}
	for range slots + 1 {
		select {
		case owner := <-task.started:
			drained[owner] = true
		case <-time.After(2 * time.Second):
			t.Fatal("file workers did not progress alongside the scanner")
		}
	}
	cancel()
	<-done
	for len(task.started) > 0 {
		drained[<-task.started] = true
	}
	if !drained["-scanning-1"] || len(drained) != slots+1 {
		t.Fatalf("expected four file consumers and one scan consumer, got %v", drained)
	}
	if len(repo.post) != slots-1 {
		t.Fatalf("expected three unclaimed scans, got %v", repo.post)
	}
	for _, job := range repo.post {
		if job.Status != model.JobStatusScanning {
			t.Fatalf("a file worker was displaced by a scan worker, remaining job: %+v", job)
		}
	}
}
