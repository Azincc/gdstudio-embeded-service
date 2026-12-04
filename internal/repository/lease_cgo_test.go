//go:build cgo

package repository

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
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
