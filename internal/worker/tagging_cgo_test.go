//go:build cgo

package worker

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestTaggingKeepsSubmittedMetadataAndPreservesContainers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("types") {
		case "search":
			if r.URL.Query().Get("name") == "123" {
				_, _ = w.Write([]byte("[]"))
			} else {
				_, _ = w.Write([]byte(`[{"id":"other","name":"Other Song"}]`))
			}
		case "lyric":
			if r.URL.Query().Get("id") != "lyric-1" {
				t.Errorf("unexpected lyric ID %s", r.URL.Query().Get("id"))
			}
			_, _ = w.Write([]byte(`{"lyric":"[00:01]Lyrics"}`))
		default:
			t.Errorf("unexpected lookup %s", r.URL.Query().Get("types"))
		}
	}))
	defer upstream.Close()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.AutoMigrate(&model.Job{}); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	cfg := &config.Config{
		Worker:   config.WorkerConfig{TagWriteTimeout: 2 * time.Second},
		GDStudio: config.GDStudioConfig{BaseURL: upstream.URL, Timeout: time.Second},
	}
	repo := repository.NewJobRepository(db)
	task := NewDownloadTask(cfg, repo, gdstudio.NewClient(&cfg.GDStudio, log, "test"), nil, tagger.NewTagger(log), log)
	for ext, header := range map[string]string{".ogg": "OggS", ".m4a": "\x00\x00\x00\x18ftypM4A "} {
		cfg.Storage.MusicDir = t.TempDir()
		audio := []byte(header + strings.Repeat("\x00", 32))
		legacy := filepath.Join(t.TempDir(), "audio.mp3")
		if err := os.WriteFile(legacy, audio, 0600); err != nil {
			t.Fatal(err)
		}
		job := &model.Job{ID: ext, IdempotencyKey: ext, FilePath: legacy, Status: model.JobStatusTagging, LeaseOwner: "worker",
			TrackID: "123", Title: "Song", Artist: "Artist", Album: "Album", PicID: "pic-1", LyricID: "lyric-1"}
		if err := repo.Create(job); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := task.processPostProcess(ctx, PayloadFromJob(job), true)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := repo.FindByID(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Status != model.JobStatusScanning || saved.Title != job.Title || saved.Artist != job.Artist || saved.Album != job.Album || saved.PicID != job.PicID || saved.LyricID != job.LyricID || filepath.Ext(saved.FilePath) != ext {
			t.Fatalf("unexpected tagged job %+v", saved)
		}
		if data, err := os.ReadFile(saved.FilePath); err != nil || !bytes.Equal(data, audio) {
			t.Fatalf("%s audio changed: %v", ext, err)
		}
		if data, err := os.ReadFile(strings.TrimSuffix(saved.FilePath, ext) + ".lrc"); err != nil || string(data) != "[00:01]Lyrics" {
			t.Fatalf("unexpected sidecar %q, %v", data, err)
		}
	}
}
