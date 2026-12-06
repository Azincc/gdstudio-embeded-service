//go:build cgo

package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openLeaseTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "lease.db")) + "?_journal_mode=WAL&_busy_timeout=5000"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Job{}, &model.MetadataJob{}, &model.MetadataCandidatesJob{}); err != nil {
		t.Fatalf("migrate sqlite failed: %v", err)
	}
	return db
}

func TestPlaylistImportClaimLogsOnlyDatabaseFailures(t *testing.T) {
	db := openLeaseTestDB(t)
	var output bytes.Buffer
	repo := NewPlaylistImportRepository(db.Session(&gorm.Session{
		Logger: logger.New(log.New(&output, "", 0), logger.Config{LogLevel: logger.Error}),
	}))
	_, err := repo.Claim(context.Background(), "worker", time.Minute)
	if err == nil || errors.Is(err, gorm.ErrRecordNotFound) || output.Len() == 0 {
		t.Fatalf("expected missing table error and log, got error %v and log %q", err, output.String())
	}
	if err := db.AutoMigrate(&model.PlaylistImport{}); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	batch, err := repo.Claim(context.Background(), "worker", time.Minute)
	if batch != nil || !errors.Is(err, gorm.ErrRecordNotFound) || output.Len() != 0 {
		t.Fatalf("idle poll: batch=%v error=%v log=%q", batch, err, output.String())
	}
}

func TestPauseResumeFencesPartialDownload(t *testing.T) {
	repo := NewJobRepository(openLeaseTestDB(t))
	job := &model.Job{ID: "song", IdempotencyKey: "song", Status: model.JobStatusQueued}
	if err := repo.Create(job); err != nil {
		t.Fatal(err)
	}
	claim := func(owner string, wantJob bool) {
		t.Helper()
		got, err := repo.ClaimNextQueued(owner, time.Minute)
		if err != nil || (got != nil) != wantJob {
			t.Fatalf("claim by %s: job=%v err=%v", owner, got, err)
		}
	}
	claim("old", true)
	if err := repo.UpdateStatus(job.ID, "old", model.JobStatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateProgress(job.ID, "old", 25, 256, 1024, 128); err != nil {
		t.Fatal(err)
	}
	if err := repo.Pause(job.ID); err != nil {
		t.Fatal(err)
	}
	claim("new", false)
	if active, err := repo.LeaseActive(job.ID, "old"); active || err != nil {
		t.Fatalf("paused writer still active: %v, %v", active, err)
	}
	// The API may receive Resume before the old worker has closed its file.
	if err := repo.Resume(job.ID); err != nil {
		t.Fatal(err)
	}
	claim("new", false)
	if err := repo.UpdateProgress(job.ID, "old", 50, 512, 1024, 1024); !errors.Is(err, ErrJobPaused) {
		t.Fatalf("expected a final stopping-writer checkpoint, got %v", err)
	}
	if err := repo.MarkFailed(job.ID, "old", errors.New("interrupted")); !errors.Is(err, ErrJobPaused) {
		t.Fatalf("old writer changed the queued resume: %v", err)
	}
	if err := repo.ReleaseLease(job.ID, "old"); err != nil {
		t.Fatal(err)
	}
	claim("new", true)
	if err := repo.UpdateStatus(job.ID, "new", model.JobStatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateProgress(job.ID, "old", 10, 100, 1024, 500); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale progress was accepted: %v", err)
	}
	if err := repo.MarkFailed(job.ID, "new", errors.New("network timeout")); err != nil {
		t.Fatal(err)
	}
	if tier, err := repo.ResetForRetry(job.ID, false, nil); err != nil || tier != 999 {
		t.Fatalf("retry = %d, %v", tier, err)
	}
	if _, err := repo.ResetForRetry(job.ID, false, nil); !errors.Is(err, ErrJobStateConflict) {
		t.Fatalf("duplicate retry: %v", err)
	}
	stored, err := repo.FindByID(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != model.JobStatusQueued || stored.CompletedBytes != 512 || stored.TotalBytes != 1024 ||
		stored.Progress != 50 || stored.SpeedBytesPerSecond != 0 || stored.RetryCount != 1 {
		t.Fatalf("unexpected queued retry: %+v", stored)
	}
	if err := repo.Delete(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(job.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("repeat delete: %v", err)
	}
}

func TestOrdinaryResubmission(t *testing.T) {
	repo := NewJobRepository(openLeaseTestDB(t))
	for _, tc := range []struct {
		status  string
		replace bool
	}{
		{model.JobStatusFailed, true},
		{model.JobStatusCancelled, true},
		{model.JobStatusDone, false},
		{model.JobStatusPaused, false},
	} {
		old := model.Job{ID: tc.status, IdempotencyKey: tc.status, Status: tc.status}
		if err := repo.Create(&old); err != nil {
			t.Fatal(err)
		}
		candidate := model.Job{ID: "new-" + tc.status, IdempotencyKey: old.IdempotencyKey, Status: model.JobStatusQueued}
		job, replaced, err := repo.CreateOrReuse(candidate, false)
		if err != nil {
			t.Fatal(err)
		}
		if tc.replace {
			if replaced != old.ID || job.ID != candidate.ID || job.Status != model.JobStatusQueued {
				t.Fatalf("%s: replaced=%q job=%+v", tc.status, replaced, job)
			}
		} else if replaced != "" || job.ID != old.ID || job.Status != tc.status {
			t.Fatalf("%s: replaced=%q job=%+v", tc.status, replaced, job)
		}
	}
}

func TestConcurrentForceCreatesAndClaimsOneDownload(t *testing.T) {
	repo := NewJobRepository(openLeaseTestDB(t))
	old := model.Job{ID: "old", IdempotencyKey: "song", Status: model.JobStatusDone}
	if err := repo.Create(&old); err != nil {
		t.Fatal(err)
	}
	const callers = 8
	type reply struct {
		job      *model.Job
		replaced string
		err      error
	}
	results := make(chan reply, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		go func(i int) {
			<-start
			candidate := model.Job{ID: fmt.Sprintf("new-%d", i), IdempotencyKey: old.IdempotencyKey, Status: model.JobStatusQueued}
			job, replaced, err := repo.CreateOrReuse(candidate, true)
			results <- reply{job: job, replaced: replaced, err: err}
		}(i)
	}
	close(start)
	var id string
	var replacements int
	for i := 0; i < callers; i++ {
		res := <-results
		if res.err != nil || res.job == nil || res.job.Status != model.JobStatusQueued {
			t.Fatalf("create: job=%+v err=%v", res.job, res.err)
		}
		if i == 0 {
			id = res.job.ID
		}
		if res.job.ID != id {
			t.Fatalf("same key returned both %q and %q", id, res.job.ID)
		}
		if res.replaced == old.ID {
			replacements++
		}
	}
	if replacements != 1 {
		t.Fatalf("old job was replaced %d times", replacements)
	}

	start = make(chan struct{})
	for i := 0; i < callers; i++ {
		go func(i int) {
			<-start
			job, err := repo.ClaimNextQueued(fmt.Sprintf("worker-%d", i), time.Minute)
			results <- reply{job: job, err: err}
		}(i)
	}
	close(start)
	var claims int
	for i := 0; i < callers; i++ {
		res := <-results
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.job != nil {
			if res.job.ID != id || res.job.Status != model.JobStatusResolving {
				t.Fatalf("unexpected claim: %+v", res.job)
			}
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("new job was claimed %d times", claims)
	}
}

func TestExpiredDownloadLeaseIsRecoveredAndCancellationIsFenced(t *testing.T) {
	db := openLeaseTestDB(t)
	repo := NewJobRepository(db)
	expiredAt := time.Now().Add(-time.Minute)
	job := &model.Job{
		ID:             "expired-download",
		IdempotencyKey: "expired-download",
		Source:         "netease",
		TrackID:        "track-1",
		LibraryID:      "library-1",
		Status:         model.JobStatusDownloading,
		LeaseOwner:     "dead-worker",
		LeaseExpiresAt: &expiredAt,
	}
	if err := repo.Create(job); err != nil {
		t.Fatalf("create job failed: %v", err)
	}

	claimed, err := repo.ClaimNextQueued("new-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim expired job failed: %v", err)
	}
	if claimed == nil || claimed.ID != job.ID || claimed.LeaseOwner != "new-worker" {
		t.Fatalf("unexpected claimed job: %#v", claimed)
	}
	if claimed.Status != model.JobStatusResolving {
		t.Fatalf("expected recovered job to restart at resolving, got %q", claimed.Status)
	}

	if err := repo.Cancel(job.ID); err != nil {
		t.Fatalf("cancel job failed: %v", err)
	}
	if err := repo.UpdateStatus(job.ID, "new-worker", model.JobStatusDownloading, ""); !errors.Is(err, ErrJobCancelled) {
		t.Fatalf("expected cancelled status fencing, got %v", err)
	}
	stored, err := repo.FindByID(job.ID)
	if err != nil {
		t.Fatalf("find cancelled job failed: %v", err)
	}
	if stored.Status != model.JobStatusCancelled {
		t.Fatalf("cancelled status was overwritten: %q", stored.Status)
	}

	postJob := &model.Job{
		ID:             "expired-postprocess",
		IdempotencyKey: "expired-postprocess",
		Source:         "netease",
		TrackID:        "track-2",
		LibraryID:      "library-1",
		Status:         model.JobStatusMoving,
		LeaseOwner:     "dead-post-worker",
		LeaseExpiresAt: &expiredAt,
	}
	if err := repo.Create(postJob); err != nil {
		t.Fatalf("create post-process job failed: %v", err)
	}
	claimedPost, err := repo.ClaimNextPostProcess(
		"new-post-worker",
		time.Minute,
		[]string{model.JobStatusTagging, model.JobStatusMoving, model.JobStatusScanning},
	)
	if err != nil {
		t.Fatalf("claim expired post-process job failed: %v", err)
	}
	if claimedPost == nil || claimedPost.Status != model.JobStatusMoving || claimedPost.LeaseOwner != "new-post-worker" {
		t.Fatalf("post-process job was not recovered in place: %#v", claimedPost)
	}
}

func TestExpiredMetadataLeasesAreRecovered(t *testing.T) {
	db := openLeaseTestDB(t)
	expiredAt := time.Now().Add(-time.Minute)

	metadataRepo := NewMetadataJobRepository(db)
	metadataJob := &model.MetadataJob{
		ID:             "expired-metadata",
		SongID:         "song-1",
		SongPath:       "song.mp3",
		MetadataJSON:   `{}`,
		Status:         model.MetadataJobStatusTagging,
		LeaseOwner:     "dead-worker",
		LeaseExpiresAt: &expiredAt,
	}
	if err := metadataRepo.Create(metadataJob); err != nil {
		t.Fatalf("create metadata job failed: %v", err)
	}
	claimedMetadata, err := metadataRepo.ClaimNextQueued("metadata-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim metadata job failed: %v", err)
	}
	if claimedMetadata == nil || claimedMetadata.Status != model.MetadataJobStatusReading {
		t.Fatalf("metadata job was not recovered: %#v", claimedMetadata)
	}

	candidatesRepo := NewMetadataCandidatesJobRepository(db)
	candidatesJob := &model.MetadataCandidatesJob{
		ID:             "expired-candidates",
		SongID:         "song-2",
		SongPath:       "song.mp3",
		RequestJSON:    `{"id":"song-2","path":"song.mp3"}`,
		Status:         model.MetadataCandidatesJobStatusSearchingSong,
		LeaseOwner:     "dead-api",
		LeaseExpiresAt: &expiredAt,
	}
	if err := candidatesRepo.Create(candidatesJob); err != nil {
		t.Fatalf("create candidates job failed: %v", err)
	}
	claimedCandidates, err := candidatesRepo.ClaimNext("candidate-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim candidates job failed: %v", err)
	}
	if claimedCandidates == nil || claimedCandidates.LeaseOwner != "candidate-worker" {
		t.Fatalf("candidates job was not recovered: %#v", claimedCandidates)
	}
}
