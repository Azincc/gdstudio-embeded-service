package gdstudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestDefaultPublicAPIAddress(t *testing.T) {
	t.Setenv("GD_API_BASE", "")
	cfg, err := config.Load("../../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.GDStudio.BaseURL; got != "https://music-api.gdstudio.xyz" {
		t.Fatalf("unexpected default GDStudio API: %s", got)
	}
}

func TestPublicAPIRequestsWithLegacyMirrorConfig(t *testing.T) {
	t.Setenv("GD_API_BASE", "")
	tracks := []struct{ source, id string }{
		{"netease", "3440858645"}, // Patient Zero
		{"joox", "track-1"},
		{"migu", "track-1"},
		{"kugou", "track-1"},
		{"ximalaya", "track-1"},
		{"qobuz", "track-1"},
		{"ytmusic", "track-1"},
	}
	const audio = `{"url":"https://audio.test/track.mp3","br":320,"size":9037485}`
	responses := map[string]string{
		"id=pic-1&size=500&source=joox&types=pic":            `{"url":"https://img.test/cover.jpg"}`,
		"id=lyric-1&source=joox&types=lyric":                 `{"lyric":"[00:01]Verse"}`,
		"count=1&name=Song&pages=1&source=joox&types=search": `[{"id":"track-1","name":"Song"}]`,
	}
	for _, track := range tracks {
		responses[fmt.Sprintf("br=320&id=%s&source=%s&types=url", track.id, track.source)] = audio
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		response, found := responses[req.URL.Query().Encode()]
		if req.Method != http.MethodGet || req.URL.Path != "/api.php" || !found {
			t.Errorf("unexpected public API request: %s %s", req.Method, req.URL)
			http.Error(w, "unknown request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()
	legacyConfig := fmt.Sprintf(`gdstudio:
  base_url: %[1]s
  mirrors:
    cn: %[1]s/obsolete-cn
    hk: %[1]s/obsolete-hk
    us: %[1]s/obsolete-us
`, server.URL)
	configPath := filepath.Join(t.TempDir(), "legacy.yaml")
	if err := os.WriteFile(configPath, []byte(legacyConfig), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(&cfg.GDStudio, zap.NewNop(), "main")

	for _, track := range tracks {
		result, err := client.ResolveURL(track.source, track.id, 320)
		if err != nil || result == nil || result.Bitrate != 320 || result.Size != 9037485 {
			t.Errorf("ResolveURL(%s, %s) = %+v, %v", track.source, track.id, result, err)
		}
	}
	if cover, err := client.ResolveCoverPreviewContext(context.Background(), "joox", "pic-1"); err != nil || cover != "https://img.test/cover.jpg" {
		t.Errorf("ResolveCoverPreviewContext = %q, %v", cover, err)
	}
	if lyrics, err := client.ResolveLyrics("joox", "lyric-1"); err != nil || lyrics == nil || lyrics.Lyric != "[00:01]Verse" {
		t.Errorf("ResolveLyrics = %+v, %v", lyrics, err)
	}
	if songs, err := client.SearchMetadataContext(context.Background(), "joox", "Song", 1); err != nil || len(songs) != 1 || songs[0].TrackID != "track-1" {
		t.Errorf("SearchMetadataContext = %+v, %v", songs, err)
	}
}

func TestPickMetadataPrefersExactTrackID(t *testing.T) {
	items := []map[string]interface{}{
		{
			"id":   "wrong-id",
			"name": "Song",
			"artist": []interface{}{
				map[string]interface{}{"name": "Other Artist"},
			},
			"album":    map[string]interface{}{"name": "Other Album"},
			"pic_id":   "wrong-pic",
			"lyric_id": "wrong-lyric",
		},
		{
			"id":   "123",
			"name": "Song",
			"artist": []interface{}{
				map[string]interface{}{"name": "Artist A"},
				map[string]interface{}{"name": "Artist B"},
			},
			"album":       map[string]interface{}{"name": "Album A"},
			"trackNumber": float64(7),
			"publishTime": "2021-09-01",
			"pic_id":      "pic-123",
			"lyric_id":    "lyric-123",
		},
	}

	metadata, ok := pickMetadata(items, "123", "Song", "Artist A")
	if !ok {
		t.Fatal("expected metadata to be selected")
	}
	if metadata.Title != "Song" {
		t.Fatalf("unexpected title: %q", metadata.Title)
	}
	if metadata.Artist != "Artist A / Artist B" {
		t.Fatalf("unexpected artist: %q", metadata.Artist)
	}
	if metadata.Album != "Album A" {
		t.Fatalf("unexpected album: %q", metadata.Album)
	}
	if metadata.TrackNumber != 7 {
		t.Fatalf("unexpected track number: %d", metadata.TrackNumber)
	}
	if metadata.Year != 2021 {
		t.Fatalf("unexpected year: %d", metadata.Year)
	}
	if metadata.PicID != "pic-123" || metadata.LyricID != "lyric-123" {
		t.Fatalf("unexpected aux ids: pic=%q lyric=%q", metadata.PicID, metadata.LyricID)
	}
}

func TestPickMetadataMatchesNullSeparatedArtistAgainstNestedArtists(t *testing.T) {
	items := []map[string]interface{}{
		{
			"id":   "song-1",
			"name": "Slow Down",
			"artist": []interface{}{
				map[string]interface{}{"name": "Keb’ Mo’"},
			},
			"album": map[string]interface{}{"name": "Slow Down"},
		},
	}

	metadata, ok := pickMetadata(items, "", "Slow Down", "雷米克斯\x00Keb’ Mo’")
	if !ok {
		t.Fatal("expected a nested artist to match one value from a NUL-separated tag")
	}
	if metadata.Artist != "Keb’ Mo’" {
		t.Fatalf("unexpected matched artist: %q", metadata.Artist)
	}
}

func TestSearchMetadataContextReturnsRawResultsWithoutArtistFiltering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.UserAgent(); got != "echo-embed/0.2.14" {
			t.Errorf("unexpected User-Agent: %q", got)
		}
		if got := req.URL.Query().Get("name"); got != "Slow Down - 雷米克斯, Settle一虾子" {
			t.Errorf("unexpected search query: %q", got)
		}
		if got := req.URL.Query().Get("count"); got != "2" {
			t.Errorf("unexpected result count: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"15228380","name":"Slow Down","artist":"Keb' Mo'","album":"Slow Down"},{"id":"1741454","name":"Slow Down (Live)","artist":[{"name":"Different Artist"}],"album":{"name":"Live"}}]`))
	}))
	defer server.Close()

	client := NewClient(&config.GDStudioConfig{
		BaseURL: server.URL,
		Timeout: time.Second,
	}, zap.NewNop(), "v0.2.14")
	results, err := client.SearchMetadataContext(
		context.Background(),
		"kuwo",
		"Slow Down - 雷米克斯, Settle一虾子",
		2,
	)
	if err != nil {
		t.Fatalf("SearchMetadataContext returned error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected both raw results, got %#v", results)
	}
	if results[0].TrackID != "15228380" || results[0].Artist != "Keb' Mo'" {
		t.Fatalf("unexpected first result: %#v", results[0])
	}
	if results[1].TrackID != "1741454" || results[1].Artist != "Different Artist" {
		t.Fatalf("unexpected second result: %#v", results[1])
	}
}

func TestResolveCoverPreviewContextFallsBackFrom500To300(t *testing.T) {
	var sizes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.URL.Query().Get("types"); got != "pic" {
			t.Errorf("unexpected request type: %q", got)
		}
		if got := req.URL.Query().Get("id"); got != "pic-1" {
			t.Errorf("unexpected pic id: %q", got)
		}
		size := req.URL.Query().Get("size")
		sizes = append(sizes, size)
		w.Header().Set("Content-Type", "application/json")
		if size == "500" {
			_, _ = w.Write([]byte(`{"url":""}`))
			return
		}
		_, _ = w.Write([]byte(`{"url":"https://img.test/pic-1-300.jpg"}`))
	}))
	defer server.Close()

	client := NewClient(&config.GDStudioConfig{
		BaseURL: server.URL,
		Timeout: time.Second,
	}, zap.NewNop(), "v0.2.14")
	coverURL, err := client.ResolveCoverPreviewContext(
		context.Background(), "netease", "pic-1",
	)
	if err != nil {
		t.Fatalf("ResolveCoverPreviewContext returned error: %v", err)
	}
	if coverURL != "https://img.test/pic-1-300.jpg" {
		t.Fatalf("unexpected cover URL: %q", coverURL)
	}
	if got := strings.Join(sizes, ","); got != "500,300" {
		t.Fatalf("unexpected size fallback order: %q", got)
	}
}

func TestEmptySearchListIsRetriedAsTransientFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	client := NewClient(&config.GDStudioConfig{
		BaseURL: server.URL,
		Timeout: time.Second,
	}, zap.NewNop(), "v0.2.14")

	_, err := client.ResolveMetadataContext(
		context.Background(),
		"netease",
		"",
		"Missing Song",
		"Missing Artist",
	)
	if !errors.Is(err, ErrMetadataEmptyResponse) {
		t.Fatalf("expected empty response error, got %v", err)
	}

	requests.Store(0)
	err = retryMetadataWithPolicy(
		context.Background(),
		50*time.Millisecond,
		time.Millisecond,
		2*time.Millisecond,
		func(ctx context.Context) error {
			_, lookupErr := client.ResolveMetadataContext(
				ctx,
				"netease",
				"",
				"Missing Song",
				"Missing Artist",
			)
			return lookupErr
		},
	)
	if err == nil {
		t.Fatal("expected empty list retries to fail after the retry window")
	}
	if requests.Load() <= 2 {
		t.Fatalf("expected repeated searches for empty lists, got %d requests", requests.Load())
	}
}

func TestUnmatchedResultsFollowedByEmptyIDSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("name") == "123" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"456","name":"Unrelated"}]`))
	}))
	defer server.Close()
	client := NewClient(&config.GDStudioConfig{BaseURL: server.URL, Timeout: time.Second}, zap.NewNop(), "test")
	_, err := client.ResolveMetadataContext(context.Background(), "netease", "123", "Title", "Artist")
	if !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("expected unmatched track, got %v", err)
	}
}
