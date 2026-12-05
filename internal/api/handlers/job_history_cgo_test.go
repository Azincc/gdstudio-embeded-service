//go:build cgo

package handlers

import (
	"encoding/json"
	"fmt"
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
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestFailedResubmissionDiscardsOnlyOldPrivateDirectory(t *testing.T) {
	work, music := t.TempDir(), t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := repository.InitDB(db); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewJobRepository(db)
	published := filepath.Join(music, "published.flac")
	const oldID = "retired-job"
	if err := repo.Create(&model.Job{ID: oldID, IdempotencyKey: "song", Status: model.JobStatusFailed, FilePath: published}); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(work, oldID)
	if err := os.Mkdir(oldDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{published, filepath.Join(oldDir, "audio.flac"), filepath.Join(oldDir, "audio.lrc")} {
		if err := os.WriteFile(name, []byte("keep the published copy"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Storage: config.StorageConfig{WorkDir: work, MusicDir: music}}
	router := gin.New()
	router.POST("/v1/jobs", NewJobHandler(cfg, repo, zap.NewNop(), "test", time.Now()).Create)
	submit := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/jobs", strings.NewReader(`{"source":"netease","track_id":"1","library_id":"default","idempotency_key":"song"}`))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	res := submit()
	var reply CreateJobResponse
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &reply) != nil ||
		reply.Existing || reply.Status != model.JobStatusQueued || reply.JobID == "" || reply.JobID == oldID {
		t.Fatalf("unexpected resubmission: HTTP %d %s", res.Code, res.Body.String())
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("retired private files remain: %v", err)
	}
	if b, err := os.ReadFile(published); err != nil || string(b) != "keep the published copy" {
		t.Fatalf("published track changed: %q, %v", b, err)
	}

	// A second submit while the replacement is active must not discard its checkpoint.
	activeDir := filepath.Join(work, reply.JobID)
	if err := os.Mkdir(activeDir, 0700); err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(activeDir, "audio.flac.part")
	if err := os.WriteFile(checkpoint, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	again := submit()
	var reused CreateJobResponse
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &reused) != nil || !reused.Existing || reused.JobID != reply.JobID {
		t.Fatalf("unexpected active resubmission: HTTP %d %s", again.Code, again.Body.String())
	}
	if b, err := os.ReadFile(checkpoint); err != nil || string(b) != "partial" {
		t.Fatalf("checkpoint of reused job lost: %q, %v", b, err)
	}
}

func TestPersistedJobHistoryPagination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	open := func() (*gorm.DB, func() error) {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := repository.InitDB(db); err != nil {
			t.Fatal(err)
		}
		return db, conn.Close
	}
	db, closeDB := open()
	created := time.Now()
	var jobs []model.Job
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("job-%02d", i)
		status := model.JobStatusDone
		if i < 4 {
			status = model.JobStatusFailed
		}
		jobs = append(jobs, model.Job{ID: id, IdempotencyKey: id, Status: status, CreatedAt: created})
	}
	if err := db.CreateInBatches(jobs, 10).Error; err != nil {
		t.Fatal(err)
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}

	db, _ = open()
	router := gin.New()
	router.GET("/v1/jobs", NewJobHandler(nil, repository.NewJobRepository(db), zap.NewNop(), "", time.Now()).List)
	for _, tc := range []struct {
		query               string
		total, count, first int
		more                bool
	}{
		{"", 64, 50, 63, true},
		{"?offset=50&include_counts=true", 64, 14, 13, false},
		{"?status=done&offset=50&limit=5&include_counts=true", 60, 5, 13, true},
		{"?status=done&offset=55&limit=5", 60, 5, 8, false},
		{"?offset=5000", 64, 0, 0, false},
	} {
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/jobs"+tc.query, nil)
		router.ServeHTTP(res, req)
		var page struct {
			Jobs         []model.Job
			Total, Count int
			More         bool             `json:"has_more"`
			StatusCounts map[string]int64 `json:"status_counts"`
		}
		if res.Code != http.StatusOK {
			t.Fatalf("%q: HTTP %d: %s", tc.query, res.Code, res.Body.String())
		}
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Total != tc.total || page.Count != tc.count || len(page.Jobs) != tc.count || page.More != tc.more {
			t.Fatalf("%q: total=%d count=%d rows=%d has_more=%v", tc.query, page.Total, page.Count, len(page.Jobs), page.More)
		}
		if req.URL.Query().Get("include_counts") == "true" {
			if len(page.StatusCounts) != 2 || page.StatusCounts[model.JobStatusDone] != 60 || page.StatusCounts[model.JobStatusFailed] != 4 {
				t.Fatalf("%q: wrong global counts: %v", tc.query, page.StatusCounts)
			}
		} else if page.StatusCounts != nil {
			t.Fatalf("%q: unexpected global counts: %v", tc.query, page.StatusCounts)
		}
		for i, job := range page.Jobs {
			if want := fmt.Sprintf("job-%02d", tc.first-i); job.ID != want {
				t.Fatalf("%q: row %d got %q, want %q", tc.query, i, job.ID, want)
			}
		}
	}
}
