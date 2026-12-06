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

func TestAlbumSearchPagesAndFailover(t *testing.T) {
	const enhanced = config.DownloadProviderNeteaseEnhanced
	const gd = config.DownloadProviderGDStudio
	const hits = `{"code":200,"result":{"albums":[{"id":17,"name":"原神-皎月云间之梦"},{"id":18,"name":"Genshin"}]}}`
	const detail = `{"code":200,"album":{"id":17,"name":"原神-皎月云间之梦","picUrl":"http://p1.music.126.net/art.jpg"},"songs":[{"id":31,"name":"Intro"},{"id":12,"name":"Theme"},{"id":53,"name":"Finale"}]}`
	const gdRows = `[{"id":"31","name":"Intro","album":"原神-皎月云间之梦"},{"id":"12","name":"Theme","album":"原神-皎月云间之梦"},{"id":"53","name":"Finale","album":"原神-皎月云间之梦"}]`
	for _, tc := range []struct {
		name, first, gdBody, hits, detail string
		page                              int
		order                             []string
		provider                          string
		ids                               []string
		more                              bool
	}{
		{"cross-language hit", enhanced, gdRows, hits, detail, 1, []string{"search", "album"}, enhanced, []string{"31", "12"}, true},
		{"partial final page", enhanced, gdRows, hits, detail, 2, []string{"search", "album"}, enhanced, []string{"53"}, false},
		{"past last page", enhanced, gdRows, hits, detail, 3, []string{"search", "album"}, enhanced, nil, false},
		{"GD down", gd, "bad gateway", hits, detail, 1, []string{"gd", "search", "album"}, enhanced, []string{"31", "12"}, true},
		{"GD empty", gd, "[]", hits, detail, 1, []string{"gd", "search", "album"}, enhanced, []string{"31", "12"}, true},
		{"GD still empty on next page", gd, "[]", hits, detail, 2, []string{"gd", "search", "album"}, enhanced, []string{"53"}, false},
		{"detail fails", enhanced, gdRows, hits, `{"code":404}`, 2, []string{"search", "album", "gd"}, gd, []string{"53"}, false},
		{"GD first", gd, gdRows, hits, detail, 1, []string{"gd"}, gd, []string{"31", "12"}, true},
		{"past last GD page", gd, gdRows, hits, detail, 3, []string{"gd"}, gd, nil, false},
		{"no albums", enhanced, gdRows, `{"code":200,"result":{"albumCount":0}}`, "", 1, []string{"search"}, enhanced, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var order []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch r.URL.Path {
				case "/cloudsearch":
					order = append(order, "search")
					if q.Get("type") != "10" || q.Get("offset") != "0" || q.Get("keywords") != "Genshin" {
						t.Errorf("album search params %v", q)
					}
					fmt.Fprint(w, tc.hits)
				case "/album":
					order = append(order, "album")
					if q.Get("id") != "17" {
						t.Errorf("album detail params %v", q)
					}
					fmt.Fprint(w, tc.detail)
				case "/api.php":
					order = append(order, "gd")
					if q.Get("source") != "netease_album" || q.Get("pages") != "1" {
						t.Errorf("GD album params %v", q)
					}
					fmt.Fprint(w, tc.gdBody)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer server.Close()
			c := NewClient(&config.GDStudioConfig{BaseURL: server.URL}, zap.NewNop(), "test")
			c.ConfigureDownloadProviders(server.URL, func(context.Context) (string, error) { return tc.first, nil })
			res, err := c.SearchExternalTracks(context.Background(), "netease", "Genshin", "album", tc.page, 2)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(tc.order, order) || res.Provider != tc.provider || res.HasMore != tc.more || res.Type != "album" || res.Tracks == nil {
				t.Fatalf("order %v, result %+v", order, res)
			}
			var ids []string
			for _, track := range res.Tracks {
				ids = append(ids, track.ID)
				if track.Source != "netease" || track.Album != "原神-皎月云间之梦" {
					t.Errorf("bad track metadata %+v", track)
				}
			}
			if !slices.Equal(ids, tc.ids) {
				t.Errorf("IDs %v, want %v", ids, tc.ids)
			}
		})
	}
}
