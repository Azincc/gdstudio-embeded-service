package gdstudio

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestExternalTrackSearchOrderAndPagination(t *testing.T) {
	const gd = config.DownloadProviderGDStudio
	const enhanced = config.DownloadProviderNeteaseEnhanced
	const gdSong = `[{"id":"320","name":"Example","artist":["A","B"],"album":"Album","pic_id":"cover","lyric_id":"lyric"}]`
	const ncmSong = `{"code":200,"result":{"songs":[{"id":320,"name":"Example","ar":[{"name":"A"},{"name":"B"}],"al":{"name":"Album","pic":9007199254740995,"picUrl":"http://p1.music.126.net/art.jpg"}}]}}`
	const empty = `{"code":200,"result":{"songCount":0}}`
	for _, tc := range []struct {
		name, source, first, gdBody, enhancedBody string
		page                                      int
		order                                     []string
		winner                                    string
		count                                     int
	}{
		{"enhanced first", "netease", enhanced, gdSong, ncmSong, 2, []string{enhanced}, enhanced, 1},
		{"GD unavailable", "netease", gd, `{"error":"unavailable"}`, ncmSong, 2, []string{gd, enhanced}, enhanced, 1},
		{"empty first GD page", "netease", gd, "[]", ncmSong, 1, []string{gd, enhanced}, enhanced, 1},
		{"empty subsequent GD page", "netease", gd, "[]", ncmSong, 2, []string{gd}, gd, 0},
		{"valid empty enhanced result", "netease", enhanced, gdSong, empty, 1, []string{enhanced}, enhanced, 0},
		{"enhanced business error", "netease", enhanced, gdSong, `{"code":460}`, 1, []string{enhanced, gd}, gd, 1},
		{"malformed enhanced result", "netease", enhanced, gdSong, `{"code":200,"result":{"songCount":12}}`, 1, []string{enhanced, gd}, gd, 1},
		{"other source", "kuwo", enhanced, gdSong, ncmSong, 1, []string{gd}, gd, 1},
		{"both fail", "netease", gd, "unavailable", `{"code":503}`, 1, []string{gd, enhanced}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const keyword = "海 & 原神"
			const limit = 3
			var order []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				params := r.URL.Query()
				switch r.URL.Path {
				case "/api.php":
					order = append(order, gd)
					if params.Get("source") != tc.source || params.Get("types") != "search" || params.Get("name") != keyword || params.Get("pages") != strconv.Itoa(tc.page) || params.Get("count") != "3" {
						t.Errorf("unexpected GD query: %s", r.URL.RawQuery)
					}
					fmt.Fprint(w, tc.gdBody)
				case "/cloudsearch":
					order = append(order, enhanced)
					if params.Get("keywords") != keyword || params.Get("offset") != strconv.Itoa((tc.page-1)*limit) || params.Get("limit") != "3" || params.Get("type") != "1" {
						t.Errorf("unexpected enhanced query: %s", r.URL.RawQuery)
					}
					fmt.Fprint(w, tc.enhancedBody)
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := NewClient(&config.GDStudioConfig{BaseURL: server.URL}, zap.NewNop(), "test")
			client.ConfigureDownloadProviders(server.URL, func(context.Context) (string, error) { return tc.first, nil })
			result, err := client.SearchExternalTracks(context.Background(), tc.source, keyword, "song", tc.page, limit)
			if !slices.Equal(tc.order, order) {
				t.Fatalf("expected order %v, got %v", tc.order, order)
			}
			if tc.winner == "" {
				if err == nil || !strings.Contains(err.Error(), gd) || !strings.Contains(err.Error(), enhanced) {
					t.Fatalf("expected both provider errors, got %v", err)
				}
				return
			}
			if err != nil || result.Provider != tc.winner || result.Tracks == nil || len(result.Tracks) != tc.count {
				t.Fatalf("result %#v, err %v", result, err)
			}
			if tc.count == 0 {
				return
			}
			track := result.Tracks[0]
			if track.ID != "320" || track.Name != "Example" || !slices.Equal(track.Artist, []string{"A", "B"}) || track.Album != "Album" || track.Source != tc.source {
				t.Errorf("wrong track: %+v", track)
			}
			if tc.winner == enhanced && (track.CoverURL != "https://p1.music.126.net/art.jpg" || track.LyricID != "320" || track.PicID != "9007199254740995") {
				t.Errorf("wrong enhanced media IDs: %+v", track)
			}
			if tc.winner == gd && (track.PicID != "cover" || track.LyricID != "lyric") {
				t.Errorf("wrong GD media IDs: %+v", track)
			}
		})
	}
}
