//go:build cgo

package worker

import (
	"context"
	"io"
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
	id3v2 "github.com/bogem/id3v2/v2"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type badCoverCDN struct{ requests int }

func (c *badCoverCDN) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests++
	return &http.Response{Request: req, StatusCode: http.StatusOK,
		Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("<!doctype html><title>expired cover</title>"))}, nil
}

func TestMP3StillPublishedWhenCoverCDNReturnsHTML(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("types") {
		case "search":
			io.WriteString(w, `[{"id":"song","name":"Title","artist":"Artist"}]`)
		case "pic":
			io.WriteString(w, `{"url":"https://cdn.example/art.jpg"}`)
		case "lyric":
			io.WriteString(w, `{"lyric":"new lyrics"}`)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
		}
	}))
	defer api.Close()
	cfg := &config.Config{
		GDStudio: config.GDStudioConfig{BaseURL: api.URL, Timeout: time.Second},
		Worker:   config.WorkerConfig{TagWriteTimeout: 10 * time.Second},
		Storage:  config.StorageConfig{MusicDir: t.TempDir()},
	}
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
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(path, append([]byte{0xff, 0xfb, 0x90, 0x64}, make([]byte, 413)...), 0600); err != nil {
		t.Fatal(err)
	}
	job := &model.Job{ID: "bad-cover", IdempotencyKey: "key", FilePath: path, TrackID: "song", Title: "Title", Artist: "Artist", Status: model.JobStatusTagging, LeaseOwner: "worker"}
	repo := repository.NewJobRepository(db)
	if err := repo.Create(job); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	gd := gdstudio.NewClient(&cfg.GDStudio, log, "test")
	cdn := &badCoverCDN{}
	gd.DownloadClient().Transport = cdn
	task := NewDownloadTask(cfg, repo, gd, nil, tagger.NewTagger(log), log)
	if err := task.processPostProcess(context.Background(), PayloadFromJob(job), true); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.FindByID(job.ID)
	if err != nil || saved.Status != model.JobStatusScanning || cdn.requests == 0 {
		t.Fatalf("expected published audio awaiting scan after fetching artwork: %+v, %v (%d cover requests)", saved, err, cdn.requests)
	}
	tag, err := id3v2.Open(saved.FilePath, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tag.Close()
	if tag.Title() != "Title" || len(tag.GetFrames("APIC")) != 0 {
		t.Fatal("track was not tagged without the unusable cover")
	}
	if data, err := os.ReadFile(strings.TrimSuffix(saved.FilePath, ".mp3") + ".lrc"); err != nil || string(data) != "new lyrics" {
		t.Fatalf("optional artwork prevented lyric enrichment: %q, %v", data, err)
	}
}
