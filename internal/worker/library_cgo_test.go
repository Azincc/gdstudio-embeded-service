//go:build cgo

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDownloadAndMetadataApplyUseSelectedLibrary(t *testing.T) {
	defaultRoot, secondRoot := t.TempDir(), t.TempDir()
	t.Setenv("NAVIDROME_MUSIC_DIR", defaultRoot)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	settings := fmt.Sprintf("storage:\n  libraries:\n    - id: Archive.2\n      music_dir: %q\n", secondRoot)
	if err := os.WriteFile(configPath, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&model.Job{}, &model.MetadataJob{}); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "audio.mp3")
	relative := filepath.Join("Artist", "Album", "01 - Song.mp3")
	defaultFile := filepath.Join(defaultRoot, relative)
	if err := os.MkdirAll(filepath.Dir(defaultFile), 0755); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{defaultFile: "default audio", source: "new audio payload for tag roundtrip"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	job := &model.Job{
		ID: "download", LibraryID: "Archive.2", FilePath: source, Status: model.JobStatusMoving,
		Artist: "Artist", Album: "Album", Title: "Song", TrackNumber: 1, LeaseOwner: "worker",
	}
	log := zap.NewNop()
	downloads := repository.NewJobRepository(db)
	if err := downloads.Create(job); err != nil {
		t.Fatal(err)
	}
	download := &DownloadTask{cfg: cfg, repo: downloads, logger: log}
	if err := download.stageMoving(context.Background(), PayloadFromJob(job)); err != nil {
		t.Fatal(err)
	}
	edit := &model.MetadataJob{
		ID: "edit", LibraryID: job.LibraryID, SongPath: relative, LeaseOwner: "worker",
		MetadataJSON: `{"title":"Song","artist":"Artist","lyrics":"new lyrics"}`,
	}
	edits := repository.NewMetadataJobRepository(db)
	if err := edits.Create(edit); err != nil {
		t.Fatal(err)
	}
	apply := NewMetadataApplyTask(cfg, edits, nil, tagger.NewTagger(log), nil, log)
	if err := apply.ProcessJob(context.Background(), edit); err != nil {
		t.Fatal(err)
	}
	lyrics := filepath.Join(secondRoot, "Artist", "Album", "01 - Song.lrc")
	if data, err := os.ReadFile(lyrics); err != nil || string(data) != "new lyrics" {
		t.Fatalf("selected library lyrics = %q, %v", data, err)
	}
	if data, err := os.ReadFile(defaultFile); err != nil || string(data) != "default audio" {
		t.Fatalf("default library audio = %q, %v", data, err)
	}
	if path, err := metadata.ResolveSongPath(cfg, "", relative); err != nil || path != defaultFile {
		t.Fatalf("legacy metadata path = %q, %v", path, err)
	}
	if _, err := metadata.ResolveSongPath(cfg, job.LibraryID, defaultFile); err == nil {
		t.Fatal("accepted absolute song path from another library")
	}
	job.LibraryID = "unknown"
	if _, err := download.buildTargetPath(job); err == nil {
		t.Fatal("accepted unknown library for download")
	}
}
