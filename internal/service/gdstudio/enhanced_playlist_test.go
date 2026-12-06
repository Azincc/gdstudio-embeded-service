package gdstudio

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestEnhancedPlaylistSearchAndMissingTracks(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/cloudsearch":
			if q := r.URL.Query(); q.Get("keywords") != "game" || q.Get("type") != "1000" || q.Get("offset") != "2" {
				t.Errorf("unexpected search: %v", q)
			}
			fmt.Fprint(w, `{"code":200,"result":{"playlistCount":4,"playlists":[{"id":9,"name":"game music"}]}}`)
		case "/playlist/detail":
			fmt.Fprint(w, `{"code":200,"playlist":{"id":9,"trackCount":2,"trackIds":[{"id":11},{"id":10}],"tracks":[{"id":10,"name":"finale"}]}}`)
		case "/song/detail":
			if r.URL.Query().Get("ids") != "11" {
				t.Errorf("unexpected detail ids: %v", r.URL.Query())
			}
			fmt.Fprint(w, `{"code":200,"songs":[{"id":11,"name":"intro","al":{"name":"game","pic_str":"21","picUrl":"http://img.music.126.net/cover.jpg"}}]}`)
		default:
			t.Errorf("unexpected endpoint %q", r.URL.Path)
		}
	}))
	defer server.Close()
	client := NewClient(&config.GDStudioConfig{BaseURL: server.URL}, zap.NewNop(), "test")
	client.ConfigureDownloadProviders(server.URL, func(context.Context) (string, error) {
		return config.DownloadProviderNeteaseEnhanced, nil
	})
	items, total, err := client.SearchPlaylists(context.Background(), "game", 2, 2)
	if err != nil || total != 4 || len(items) != 1 || items[0].ID != "9" {
		t.Fatalf("search: %v %d %v", items, total, err)
	}
	result, err := client.GetPlaylist(context.Background(), "9")
	if err != nil || result.Missing != 0 || len(result.Tracks) != 2 {
		t.Fatalf("detail: %+v %v", result, err)
	}
	first := result.Tracks[0]
	if first.ID != "11" || first.CoverURL != "https://img.music.126.net/cover.jpg" || first.PicID != "21" || result.Tracks[1].ID != "10" {
		t.Fatalf("tracks: %+v", result.Tracks)
	}
	if !slices.Equal(calls, []string{"/cloudsearch", "/playlist/detail", "/song/detail"}) {
		t.Fatalf("unexpected provider calls: %v", calls)
	}
}
