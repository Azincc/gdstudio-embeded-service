package gdstudio

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestDownloadProviderPreferenceAndFallback(t *testing.T) {
	const gd = config.DownloadProviderGDStudio
	const enhanced = config.DownloadProviderNeteaseEnhanced
	const gdBody = `{"url":"https://cdn.test/music.mp3","br":320}`
	const entry = `{"id":7,"url":"https://cdn.test/music","br":962033,"size":100,"type":"flac"}`
	for _, tc := range []struct {
		name, source, first, gdBody, enhancedData string
		order                                     []string
		winner                                    string
	}{
		{"enhanced first", "netease", enhanced, gdBody, entry, []string{enhanced}, enhanced},
		{"GD first", "netease", gd, gdBody, entry, []string{gd}, gd},
		{"GD error", "netease", gd, `{"url":""}`, "[" + entry + "]", []string{gd, enhanced}, enhanced},
		{"enhanced trial", "netease", enhanced, gdBody, strings.Replace(entry, "{", `{"freeTrialInfo":{"end":30},`, 1), []string{enhanced, gd}, gd},
		{"both unavailable", "netease", enhanced, `{"url":""}`, "null", []string{enhanced, gd}, ""},
		{"other source", "kuwo", enhanced, gdBody, "null", []string{gd}, gd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/api.php":
					calls = append(calls, gd)
					if r.URL.Query().Get("br") != "740" || r.URL.Query().Get("source") != tc.source {
						t.Errorf("wrong GD query %s", r.URL.RawQuery)
					}
					fmt.Fprint(w, tc.gdBody)
				case "/song/download/url/v1":
					calls = append(calls, enhanced)
					if r.URL.Query().Get("level") != "lossless" || r.URL.Query().Get("id") != "7" {
						t.Errorf("wrong enhanced query %s", r.URL.RawQuery)
					}
					fmt.Fprintf(w, `{"code":200,"data":%s}`, tc.enhancedData)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			c := NewClient(&config.GDStudioConfig{BaseURL: server.URL}, zap.NewNop(), "test")
			reads := 0
			c.ConfigureDownloadProviders(server.URL, func(context.Context) (string, error) {
				reads++
				return tc.first, nil
			})
			result, err := c.ResolveURL(tc.source, "7", 740)
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(calls, tc.order) || reads > 1 || (reads == 1) != (tc.source == "netease") {
				t.Fatalf("calls %v, preference reads %d", calls, reads)
			}
			if tc.winner == "" {
				if err == nil || !strings.Contains(err.Error(), gd) || !strings.Contains(err.Error(), enhanced) {
					t.Fatalf("expected both failures, got %v", err)
				}
				return
			}
			if err != nil || result.Provider != tc.winner {
				t.Fatalf("unexpected result %+v, %v", result, err)
			}
			if tc.winner == enhanced && (result.Bitrate != 962 || result.Size != 100 || result.Extension != "flac") {
				t.Fatalf("wrong download metadata %+v", result)
			}
		})
	}
}
