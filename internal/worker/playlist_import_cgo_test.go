//go:build cgo

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/navidrome"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPlaylistImportResumesAndPreservesTrackOrder(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "playlist.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := repository.InitDB(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var mu sync.Mutex
	indexed := false
	name := ""
	var songs []navidrome.Song
	creations := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if err := req.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		response := map[string]any{"status": "ok"}
		playlist := func() navidrome.Playlist {
			return navidrome.Playlist{ID: "local-playlist", Name: name, Songs: songs}
		}
		switch req.URL.Path {
		case "/rest/search3":
			var catalog []navidrome.Song
			if req.Form.Get("songOffset") == "0" {
				catalog = append(catalog, navidrome.Song{ID: "existing", Title: "Already here", Artist: "Artist", Album: "Album", Seconds: 120})
				if indexed {
					catalog = append(catalog, navidrome.Song{ID: "downloaded", Path: "Artist/Album/new.flac"})
				}
			}
			response["searchResult3"] = map[string]any{"song": catalog}
		case "/rest/getPlaylists":
			var all []navidrome.Playlist
			if name != "" {
				all = append(all, playlist())
			}
			response["playlists"] = map[string]any{"playlist": all}
		case "/rest/getPlaylist":
			response["playlist"] = playlist()
		case "/rest/createPlaylist":
			if req.Form.Get("playlistId") == "" {
				creations++
				name = req.Form.Get("name")
			} else {
				songs = nil
				for _, id := range req.Form["songId"] {
					songs = append(songs, navidrome.Song{ID: id})
				}
			}
			response["playlist"] = playlist()
		case "/rest/updatePlaylist":
			if req.Form.Get("public") != "false" {
				t.Error("import must create a private playlist")
			}
			name = req.Form.Get("name")
		default:
			t.Errorf("unexpected Navidrome request %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": response})
	}))
	defer server.Close()
	logger := zap.NewNop()
	client := navidrome.NewClient(&config.NavidromeConfig{BaseURL: server.URL}, logger)
	storage := config.StorageConfig{MusicDir: "/default", Libraries: []config.LibraryConfig{{ID: "second", MusicDir: "/music"}}}
	jobs := repository.NewJobRepository(db)
	repo := repository.NewPlaylistImportRepository(db)
	input := &model.PlaylistImport{
		ID: "batch", ExternalID: "123", LibraryID: "second", Name: "Original order",
		Status: model.PlaylistImportPending, Total: 2, NextCheck: time.Now(),
		Tracks: []model.PlaylistImportTrack{
			{ExternalTrack: model.ExternalTrack{ID: "1", Title: "New", Artist: "Artist", Album: "Album"}},
			{ExternalTrack: model.ExternalTrack{ID: "2", Title: "Already here", Artist: "Artist", Album: "Album", Duration: 120000}},
		},
	}
	if _, err := repo.Create(ctx, input); err != nil {
		t.Fatal(err)
	}
	claimed, err := repo.Claim(ctx, "first", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Claim(ctx, "concurrent", time.Minute); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected exclusive lease, got %v", err)
	}
	if err := NewPlaylistImportRunner(repo, jobs, client, storage, logger).advance(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.FindByID(claimed.Tracks[0].JobID)
	if err != nil || job == nil || job.LibraryID != "second" || job.Quality != "999" || claimed.Added != 1 || claimed.Tracks[1].JobID != "" {
		t.Fatalf("expected one new download and one reused song: job=%+v import=%+v err=%v", job, claimed, err)
	}
	// Simulate a stop after writing the first update to Navidrome, before the
	// worker can acknowledge it in SQLite.
	if err := db.Model(&model.PlaylistImport{}).Where("id = ?", claimed.ID).Update("lease_until", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	indexed = true
	mu.Unlock()
	if err := db.Model(job).Updates(map[string]any{"status": model.JobStatusDone, "file_path": "/music/Artist/Album/new.flac"}).Error; err != nil {
		t.Fatal(err)
	}
	restartedRepo := repository.NewPlaylistImportRepository(db)
	resumed, err := restartedRepo.Claim(ctx, "second", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewPlaylistImportRunner(restartedRepo, jobs, client, storage, logger).advance(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	if err := restartedRepo.Update(ctx, resumed, true); err != nil {
		t.Fatal(err)
	}
	state, err := restartedRepo.Get(ctx, "123", "second")
	if err != nil || state.Status != model.PlaylistImportDone || state.Added != 2 || !slices.Equal(state.Published, []string{"downloaded", "existing"}) {
		t.Fatalf("expected completed playlist in source order, got %+v, %v", state, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if creations != 1 || name != "Original order" || len(songs) != 2 || songs[0].ID != "downloaded" || songs[1].ID != "existing" {
		t.Fatalf("unexpected Navidrome playlist: created %d, name %s, songs %+v", creations, name, songs)
	}
}
