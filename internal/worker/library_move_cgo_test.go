//go:build cgo

package worker

import (
	"context"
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
	source := filepath.Join(t.TempDir(), "audio.mp3")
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
