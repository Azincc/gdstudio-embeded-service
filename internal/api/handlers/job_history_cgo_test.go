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

func TestRetryJobAtCurrentOrLowerQuality(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "retry.db")), &gorm.Config{})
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
	repo := repository.NewJobRepository(db)
	job := model.Job{ID: "song", IdempotencyKey: "song", Status: model.JobStatusFailed, Quality: "best",
		Progress: 50, CompletedBytes: 512, TotalBytes: 1024, Bitrate: 1546}
	if err := repo.Create(&job); err != nil {
		t.Fatal(err)
	}
	h := NewJobHandler(nil, repo, zap.NewNop(), "", time.Now())
	router := gin.New()
	router.GET("/v1/jobs/:id", h.Get)
	router.POST("/v1/jobs/:id/retry", h.Retry)
	request := func(method, suffix, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(method, "/v1/jobs/song"+suffix, strings.NewReader(body)))
		if res.Code != status {
			t.Fatalf("%s %q: HTTP %d: %s", method, body, res.Code, res.Body.String())
		}
		return res
	}
	checkTier := func(res *httptest.ResponseRecorder, tier, next int) {
		t.Helper()
		var result struct {
			Tier int `json:"requested_quality"`
			Next int `json:"next_lower_quality"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || result.Tier != tier || result.Next != next {
			t.Fatalf("quality response = %+v (%v), want %d and %d", result, err, tier, next)
		}
	}
	failAgain := func(updates map[string]any) {
		t.Helper()
		updates["status"] = model.JobStatusFailed
		if err := db.Model(&job).Updates(updates).Error; err != nil {
			t.Fatal(err)
		}
	}

	checkTier(request(http.MethodGet, "", "", 200), 999, 740)
	checkTier(request(http.MethodPost, "/retry", "", 200), 999, 0)
	failAgain(map[string]any{})
	request(http.MethodPost, "/retry", `{"lower_quality":true,"retry_count":0}`, 409)
	checkTier(request(http.MethodPost, "/retry", `{"lower_quality":true,"retry_count":1}`, 200), 740, 0)
	stored, err := repo.FindByID(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Quality != "740" || stored.Progress != 0 || stored.CompletedBytes != 0 || stored.TotalBytes != 0 || stored.Bitrate != 0 {
		t.Fatalf("unexpected lower-quality retry: %+v", stored)
	}
	failAgain(map[string]any{})
	checkTier(request(http.MethodGet, "", "", 200), 740, 320)
	checkTier(request(http.MethodPost, "/retry", `{}`, 200), 740, 0)
	failAgain(map[string]any{"quality": "128"})
	checkTier(request(http.MethodGet, "", "", 200), 128, 0)
	request(http.MethodPost, "/retry", `{"lower_quality":true}`, 409)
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
		library := "default"
		if i < 10 {
			library = "other"
		}
		jobs = append(jobs, model.Job{ID: id, IdempotencyKey: id, LibraryID: library, Status: status, CreatedAt: created})
	}
	if err := db.CreateInBatches(jobs, 10).Error; err != nil {
		t.Fatal(err)
	}
	// Version 1 already stored library_id on jobs, including labels no
	// longer in the deployment's configuration.
	if err := db.Exec("DROP TABLE playlist_imports").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE embed_schema_migrations SET version = 1 WHERE version = 2").Error; err != nil {
		t.Fatal(err)
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}

	db, _ = open()
	router := gin.New()
	cfg := &config.Config{Storage: config.StorageConfig{MusicDir: t.TempDir()}}
	router.GET("/v1/jobs", NewJobHandler(cfg, repository.NewJobRepository(db), zap.NewNop(), "", time.Now()).List)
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
		{"?library_id=other&status=done&limit=4&offset=1&include_counts=true", 6, 4, 8, true},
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
			done := int64(60)
			if req.URL.Query().Get("library_id") == "other" {
				done = 6
			}
			if len(page.StatusCounts) != 2 || page.StatusCounts[model.JobStatusDone] != done || page.StatusCounts[model.JobStatusFailed] != 4 {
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
