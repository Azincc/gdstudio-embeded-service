//go:build cgo

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMovingCollisionStoresAlternateAndReclaimsIt(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&model.Job{}); err != nil {
		t.Fatal(err)
	}
	task := &DownloadTask{repo: repository.NewJobRepository(db), logger: zap.NewNop(), cfg: &config.Config{}}
	task.cfg.Storage.MusicDir = t.TempDir()
	task.cfg.Storage.WorkDir = t.TempDir()
	dir := filepath.Join(task.cfg.Storage.WorkDir, "job-id")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "audio.mp3")
	job := &model.Job{ID: "job-id", IdempotencyKey: "key", FilePath: source, Title: "Song", Status: model.JobStatusMoving, LeaseOwner: "worker"}
	if err := task.repo.Create(job); err != nil {
		t.Fatal(err)
	}
	primary, err := task.buildTargetPath(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(primary), 0755); err != nil {
		t.Fatal(err)
	}
	for path, value := range map[string]string{primary: "old", source: "new", filepath.Join(filepath.Dir(source), "audio.lrc"): "lyrics"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, payload := context.Background(), PayloadFromJob(job)
	if err := task.stageMoving(ctx, payload); err != nil {
		t.Fatal(err)
	}
	stored, err := task.repo.FindByID(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(primary), "00 - Song [job-id].mp3")
	if stored.FilePath != want {
		t.Fatalf("stored path = %s, want %s", stored.FilePath, want)
	}
	if err := task.stageMoving(ctx, payload); err != nil {
		t.Fatalf("reclaim after committing alternate: %v", err)
	}
	for path, want := range map[string]string{primary: "old", stored.FilePath: "new", filepath.Join(filepath.Dir(primary), "00 - Song [job-id].lrc"): "lyrics"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: got %q, err=%v", path, got, err)
		}
	}
}

func TestCancelledAndOrphanedMovesReleaseThePreferredName(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&model.Job{}); err != nil {
		t.Fatal(err)
	}
	task := &DownloadTask{repo: repository.NewJobRepository(db)}
	target := filepath.Join(t.TempDir(), "Song.mp3")
	source := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(source, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}

	cancelled := &model.Job{ID: "old", IdempotencyKey: "old", Status: model.JobStatusCancelled}
	if err := task.repo.Create(cancelled); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := task.publishLibraryMove(ctx, PayloadFromJob(cancelled), source, target); !errors.Is(err, repository.ErrLeaseLost) {
		t.Fatalf("cancelled move: %v", err)
	}
	if _, err := os.Stat(moveDirectory(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled staging directory: %v", err)
	}

	orphan, err := newLibraryMove(source, target, "deleted-job")
	if err != nil {
		t.Fatal(err)
	}
	if err := orphan.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	active := &model.Job{ID: "current", IdempotencyKey: "current", FilePath: source, Status: model.JobStatusMoving, LeaseOwner: "worker"}
	if err := task.repo.Create(active); err != nil {
		t.Fatal(err)
	}
	if _, err := task.publishLibraryMove(ctx, PayloadFromJob(active), source, target); err != nil {
		t.Fatal(err)
	}
	stored, err := task.repo.FindByID(active.ID)
	if err != nil || stored.FilePath != target {
		t.Fatalf("publication returned before persisting target: %+v (%v)", stored, err)
	}
	if err := task.cleanupCommittedMove(PayloadFromJob(&model.Job{ID: orphan.jobID}), target, orphan); err != nil {
		t.Fatal(err)
	}
	if owned, err := ownsPreparedMove(target, active.ID); err != nil || !owned {
		t.Fatalf("stale cleanup affected current reservation: %v", err)
	}
	next := &model.Job{ID: "next", IdempotencyKey: "next", FilePath: source, Status: model.JobStatusMoving, LeaseOwner: "second"}
	if err := task.repo.Create(next); err != nil {
		t.Fatal(err)
	}
	if _, err := task.publishLibraryMove(ctx, PayloadFromJob(next), source, target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("active reservation: %v", err)
	}
	if owned, err := ownsPreparedMove(target, active.ID); err != nil || !owned {
		t.Fatalf("active job lost its reservation: %v", err)
	}
	if err := task.repo.Delete(active.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := task.publishLibraryMove(ctx, PayloadFromJob(next), source, target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("already published track: %v", err)
	}
	if _, err := os.Stat(moveDirectory(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted owner's reservation remains: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "audio" {
		t.Fatalf("preferred target: %q (%v)", got, err)
	}
}
