//go:build cgo

package worker

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestEnhancedSongCoverIsEmbeddedWithGDOffline(t *testing.T) {
	var cover bytes.Buffer
	if err := png.Encode(&cover, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(cover.Bytes())
	}))
	defer cdn.Close()
	const id = "1492276412"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/song/detail":
			if r.URL.Query().Get("ids") != id {
				t.Errorf("unexpected detail ID: %v", r.URL.Query())
			}
			fmt.Fprintf(w, `{"code":200,"songs":[{"id":1492276412,"name":"Relaxation in Liyue","ar":[{"name":"HOYO-MiX"}],"al":{"name":"Jade Moon","pic_str":"109951165434255510","picUrl":"%s/cover.png"}}]}`, cdn.URL)
		case "/lyric":
			if r.URL.Query().Get("id") != id {
				t.Errorf("unexpected lyric ID: %v", r.URL.Query())
			}
			io.WriteString(w, `{"code":200,"lrc":{"lyric":"[00:01]example"}}`)
		default:
			t.Errorf("unexpected provider request: %s", r.URL.Path)
			http.Error(w, "GD offline", http.StatusServiceUnavailable)
		}
	}))
	defer api.Close()
	for _, ext := range []string{".mp3", ".flac"} {
		t.Run(ext, func(t *testing.T) {
			cfg := &config.Config{
				GDStudio: config.GDStudioConfig{BaseURL: api.URL, Timeout: time.Second},
				Worker:   config.WorkerConfig{TagWriteTimeout: 10 * time.Second},
				Storage:  config.StorageConfig{MusicDir: t.TempDir()},
			}
			path := filepath.Join(t.TempDir(), "audio"+ext)
			tagMergeSource(t, path)
			job := &model.Job{ID: "enhanced-cover", IdempotencyKey: "key", FilePath: path, Source: "netease", TrackID: id, PicID: id, Status: model.JobStatusTagging, LeaseOwner: "worker"}
			repo := repository.NewJobRepository(tagMergeDB(t, &model.Job{}))
			if err := repo.Create(job); err != nil {
				t.Fatal(err)
			}
			log := zap.NewNop()
			gd := gdstudio.NewClient(&cfg.GDStudio, log, "test")
			gd.ConfigureDownloadProviders(api.URL, func(context.Context) (string, error) { return config.DownloadProviderNeteaseEnhanced, nil })
			gd.DownloadClient().Transport = cdn.Client().Transport
			task := NewDownloadTask(cfg, repo, gd, nil, tagger.NewTagger(log), log)
			if err := task.processPostProcess(context.Background(), PayloadFromJob(job), true); err != nil {
				t.Fatal(err)
			}
			saved, err := repo.FindByID(job.ID)
			if err != nil || saved.Status != model.JobStatusScanning || saved.PicID != "109951165434255510" {
				t.Fatalf("download did not publish with exact album art: %+v, %v", saved, err)
			}
			if data, err := os.ReadFile(strings.TrimSuffix(saved.FilePath, ext) + ".lrc"); err != nil || string(data) != "[00:01]example" {
				t.Fatalf("missing published lyrics: %q, %v", data, err)
			}
			if ext == ".flac" {
				if data, err := exec.Command("metaflac", "--export-picture-to=-", saved.FilePath).Output(); err != nil || !bytes.Equal(data, cover.Bytes()) {
					t.Fatalf("unexpected FLAC front cover: %d bytes, %v", len(data), err)
				}
				return
			}
			tag, err := id3v2.Open(saved.FilePath, id3v2.Options{Parse: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tag.Close()
			pics := tag.GetFrames("APIC")
			if len(pics) != 1 || tag.Title() != "Relaxation in Liyue" || tag.GetTextFrame("TCOM").Text != "source composer" {
				t.Fatalf("unexpected MP3 tags: title %q, %d pictures", tag.Title(), len(pics))
			}
			pic := pics[0].(id3v2.PictureFrame)
			if pic.PictureType != id3v2.PTFrontCover || !bytes.Equal(pic.Picture, cover.Bytes()) {
				t.Fatal("MP3 front cover differs from the album artwork")
			}
		})
	}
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
