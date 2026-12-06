package gdstudio

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestTrackResourcesFailOverWithCorrectIdentifiers(t *testing.T) {
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var invalidCover atomic.Bool
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/cover.png":
			if invalidCover.Load() {
				fmt.Fprint(w, "<html>expired</html>")
				return
			}
			w.Write(pic.Bytes())
		case "/fallback.png":
			w.Write(pic.Bytes())
		case "/preview.mp3":
			if req.Header.Get("Range") == "" {
				t.Error("missing bounded preview probe")
			}
			w.WriteHeader(206)
			w.Write([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0, 0xff, 0xfb})
		default:
			http.NotFound(w, req)
		}
	}))
	defer cdn.Close()

	var details atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := req.URL.Query()
		switch req.URL.Path {
		case "/song/detail":
			details.Add(1)
			if q.Get("ids") != "7" {
				t.Errorf("unexpected lookup: %v", q)
			}
			fmt.Fprint(w, `{"code":200,"songs":[{"id":7,"name":"Song","ar":[{"name":"A"}],"al":{"id":17,"name":"Album","pic_str":"888"},"publishTime":0,"no":2}]}`)
		case "/album":
			if q.Get("id") != "17" {
				t.Error("wrong album lookup")
			}
			fmt.Fprintf(w, `{"code":200,"album":{"id":17,"name":"Album","picUrl":"%s/cover.png","publishTime":1600000000000}}`, cdn.URL)
		case "/song/url/v1":
			if q.Get("id") != "7" || q.Get("level") != "exhigh" {
				t.Errorf("bad preview request: %v", q)
			}
			fmt.Fprintf(w, `{"code":200,"data":[{"id":7,"url":"%s/preview.mp3","br":320000,"type":"mp3","freeTrialInfo":{"end":30}}]}`, cdn.URL)
		case "/lyric":
			if q.Get("id") != "7" {
				t.Error("enhanced lyric needs actual track ID")
			}
			fmt.Fprint(w, `{"code":200,"lrc":{"lyric":"[00:02]hello"},"tlyric":{"lyric":"[00:02]你好"}}`)
		case "/api.php":
			switch q.Get("types") {
			case "search":
				fmt.Fprint(w, `[{"id":7,"name":"Song","pic_id":"777"}]`)
			case "pic":
				if q.Get("id") != "777" {
					t.Error("sent track ID or enhanced image ID to GD cover lookup")
				}
				fmt.Fprintf(w, `{"url":"%s/fallback.png"}`, cdn.URL)
			default:
				http.Error(w, "unknown", 400)
			}
		default:
			http.Error(w, "unexpected endpoint", 404)
		}
	}))
	defer api.Close()
	client := NewClient(&config.GDStudioConfig{BaseURL: api.URL}, zap.NewNop(), "test")
	client.downloadClient = cdn.Client()
	client.ConfigureDownloadProviders(api.URL, func(context.Context) (string, error) { return config.DownloadProviderNeteaseEnhanced, nil })
	ctx := context.Background()
	meta, err := client.ResolveMetadataContext(ctx, "netease", "7", "", "")
	if err != nil || meta.TrackID != "7" || meta.Year != 2020 || meta.TrackNumber != 2 || meta.Artist != "A" {
		t.Fatalf("bad metadata: %+v %v", meta, err)
	}
	link, data, err := client.TrackCover(ctx, "netease", "7", "7", meta)
	if err != nil || !bytes.Equal(data, pic.Bytes()) || link != cdn.URL+"/cover.png" || details.Load() != 1 {
		t.Fatalf("cover did not reuse exact metadata: %s %v %d", link, err, details.Load())
	}
	invalidCover.Store(true)
	link, data, err = client.TrackCover(ctx, "netease", "7", meta.PicID, meta)
	if err != nil || !bytes.Equal(data, pic.Bytes()) || !strings.HasSuffix(link, "/fallback.png") {
		t.Fatalf("expected fallback: %s %v", link, err)
	}
	_, _, err = client.TrackCover(ctx, "netease", "7", meta.PicID, nil)
	if err != nil {
		t.Fatalf("cover endpoint could not recover when passed the enhanced artwork ID: %v", err)
	}
	lyrics, err := client.TrackLyrics(ctx, "netease", "7", "legacy-lyric")
	if err != nil || lyrics.Lyric != "[00:02]hello" || lyrics.Translation != "[00:02]你好" {
		t.Fatalf("bad lyrics: %+v %v", lyrics, err)
	}
	preview, err := client.TrackPreview(ctx, "netease", "7", 320)
	if err != nil || preview.Provider != config.DownloadProviderNeteaseEnhanced || preview.Bitrate != 320 {
		t.Fatalf("bad preview: %+v %v", preview, err)
	}
}
