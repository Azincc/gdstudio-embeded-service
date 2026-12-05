//go:build cgo

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestApplyQueuesOnlyExplicitClears(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "edits.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&model.MetadataJob{}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Storage: config.StorageConfig{MusicDir: t.TempDir()}}
	log := zap.NewNop()
	repo := repository.NewMetadataJobRepository(db)
	h := NewMetadataHandler(cfg.Storage, metadata.NewResolver(cfg, nil, log), repo, nil, log)
	router := gin.New()
	router.POST("/v1/metadata/apply", h.Apply)
	for _, tc := range []struct {
		name, extra string
		status      int
		clear       []string
	}{
		{"legacy placeholders", `,"lyrics":"","year":0`, http.StatusOK, nil},
		{"explicit sidecar clear", `,"clearFields":["lyrics"]`, http.StatusOK, []string{"lyrics"}},
		{"typo", `,"clearFields":["lyric"]`, http.StatusBadRequest, nil},
		{"required title", `,"clearFields":["title"]`, http.StatusBadRequest, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"song":{"path":"song.mp3"},"metadata":{"title":"New title","artist":"Artist"` + tc.extra + `}}`
			req := httptest.NewRequest(http.MethodPost, "/v1/metadata/apply", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.status {
				t.Fatalf("HTTP %d, want %d: %s", res.Code, tc.status, res.Body.String())
			}
			if tc.status != http.StatusOK {
				return
			}
			var reply struct {
				ID string `json:"job_id"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			job, err := repo.FindByID(reply.ID)
			if err != nil {
				t.Fatal(err)
			}
			var edit model.MetadataEdit
			if err := json.Unmarshal([]byte(job.MetadataJSON), &edit); err != nil || edit.Title != "New title" || !slices.Equal(edit.ClearFields, tc.clear) {
				t.Fatalf("lost edit intent in the queue: %s, %v", job.MetadataJSON, err)
			}
		})
	}
}
