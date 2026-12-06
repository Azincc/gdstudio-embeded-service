package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"go.uber.org/zap"
)

func TestResolveAudioStaysOnRequestedQuality(t *testing.T) {
	const (
		flac  = `{"url":"https://cdn.test/song.flac","br":652}`
		mp3   = `{"url":"https://cdn.test/song.mp3","br":192}`
		empty = `{"url":"","br":0,"size":0}`
	)
	for _, tc := range []struct {
		name string
		tier string
		hits []string
		body []string
		want string
		kbps int
	}{
		{"retry 503 at 999", "low", []string{"999", "999"}, []string{"503", flac}, "flac", 652},
		{"503 persists", "999", []string{"999", "999"}, []string{"503", "503"}, "", 0},
		{"use the link returned by 999", "best", []string{"999"}, []string{mp3}, "mp3", 192},
		{"999 unavailable", "999", []string{"999", "999"}, []string{empty, empty}, "", 0},
		{"manual lower tier unavailable", "740", []string{"740", "740"}, []string{empty, empty}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits []string
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				index := len(hits)
				hits = append(hits, r.URL.Query().Get("br"))
				if index >= len(tc.body) || tc.body[index] == "503" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.body[index])
			}))
			defer server.Close()
			logger := zap.NewNop()
			task := &DownloadTask{
				gdClient: gdstudio.NewClient(&config.GDStudioConfig{BaseURL: server.URL, RetryCount: 1}, logger, "test"),
				logger:   logger,
			}
			payload := PayloadFromJob(&model.Job{Quality: tc.tier, Source: "netease", TrackID: "test-job"})
			result, err := task.resolveAudio(context.Background(), payload)
			if tc.want == "" {
				if err == nil || result != nil {
					t.Fatalf("expected lookup failure, got %+v (%v)", result, err)
				}
			} else if err != nil || result == nil || result.Extension != tc.want || result.Bitrate != tc.kbps {
				t.Fatalf("expected %s at %d kbps, got %+v (%v)", tc.want, tc.kbps, result, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(hits, tc.hits) {
				t.Fatalf("quality requests = %v, want %v", hits, tc.hits)
			}
		})
	}
}

func TestIdentifyAudioBeforeWritingTags(t *testing.T) {
	id3 := "ID3\x04\x00\x00\x00\x00\x00\x04TAG!"
	for _, tc := range []struct{ header, ext string }{
		{"\xff\xfb\x90\x64", ".mp3"},
		{id3 + "\xff\xfb\x90\x64", ".mp3"},
		{id3 + "fLaC", ".flac"},
		{"fLaC", ".flac"},
		{"<html>unavailable", ""},
	} {
		path := filepath.Join(t.TempDir(), "audio.mp3")
		if err := os.WriteFile(path, []byte(tc.header+strings.Repeat("\x00", 12)), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := audioExtension(path)
		if got != tc.ext || (err != nil) != (tc.ext == "") {
			t.Errorf("audioExtension(%q) = %q, %v", tc.header, got, err)
		}
	}
}

func TestResolveAlbumArtistFallsBackToFirstTrackArtist(t *testing.T) {
	task := &DownloadTask{logger: zap.NewNop()}

	albumArtist, source := task.resolveAlbumArtist("Artist B / Artist C")
	if albumArtist != "Artist B" {
		t.Fatalf("expected first artist fallback, got %q", albumArtist)
	}
	if source != model.AlbumArtistSourceFallbackFirstArtist {
		t.Fatalf("expected fallback source, got %q", source)
	}
}

func TestWriteRequiredTagsReturnsTaggerFailure(t *testing.T) {
	task := &DownloadTask{
		tagger: tagger.NewTagger(zap.NewNop()),
	}
	err := task.writeRequiredTags(context.Background(), "missing-file.mp3", &model.TrackMetadata{
		Title:  "Song",
		Artist: "Artist",
	})
	if err == nil {
		t.Fatal("expected tag write failure to be returned")
	}
	if !strings.Contains(err.Error(), "failed to write tags") {
		t.Fatalf("unexpected tag write error: %v", err)
	}
}

func TestResolveAlbumArtistKeepsSingleTrackArtist(t *testing.T) {
	task := &DownloadTask{logger: zap.NewNop()}

	albumArtist, source := task.resolveAlbumArtist("Artist A")
	if albumArtist != "Artist A" {
		t.Fatalf("expected single artist to be preserved, got %q", albumArtist)
	}
	if source != model.AlbumArtistSourceFallbackArtist {
		t.Fatalf("expected single artist fallback source, got %q", source)
	}
}

func TestApplyGDMetadataOverridesExistingTrackMetadata(t *testing.T) {
	job := &model.Job{
		Title:       "Source Title",
		Artist:      "Source Artist",
		Album:       "Source Album",
		TrackNumber: 2,
		Year:        2024,
	}
	metadata := &gdstudio.MetadataResult{
		Title:       "Resolved Title",
		Artist:      "Resolved Artist",
		Album:       "Resolved Album",
		TrackNumber: 8,
		Year:        2025,
	}

	applyGDMetadata(job, metadata)
	if job.Title != metadata.Title || job.Artist != metadata.Artist || job.Album != metadata.Album {
		t.Fatalf("expected gdmusic text metadata to override existing values, got %+v", job)
	}
	if job.TrackNumber != metadata.TrackNumber || job.Year != metadata.Year {
		t.Fatalf("expected gdmusic numeric metadata to override existing values, got track=%d year=%d", job.TrackNumber, job.Year)
	}
}

func TestApplyGDMetadataFillsMissingTrackMetadata(t *testing.T) {
	job := &model.Job{}
	metadata := &gdstudio.MetadataResult{
		Title:       "Resolved Title",
		Artist:      "Resolved Artist",
		Album:       "Resolved Album",
		TrackNumber: 8,
		Year:        2025,
	}

	applyGDMetadata(job, metadata)
	if job.Title != metadata.Title || job.Artist != metadata.Artist || job.Album != metadata.Album {
		t.Fatalf("expected missing text metadata to be filled, got %+v", job)
	}
	if job.TrackNumber != metadata.TrackNumber || job.Year != metadata.Year {
		t.Fatalf("expected missing numeric metadata to be filled, got track=%d year=%d", job.TrackNumber, job.Year)
	}
}
