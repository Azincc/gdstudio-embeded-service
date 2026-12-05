package navidrome

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestAuthParamsUseConfiguredTokenPairOrPassword(t *testing.T) {
	cfg := config.NavidromeConfig{Password: "password", Token: "existing-token", Salt: "existing-salt"}
	params := NewClient(&cfg, zap.NewNop()).authParams()
	if params["t"] != cfg.Token || params["s"] != cfg.Salt {
		t.Fatal("configured token/salt must take precedence over a deployment password")
	}
	cfg.Token, cfg.Salt = "", ""
	params = NewClient(&cfg, zap.NewNop()).authParams()
	if params["s"] == "" || params["t"] != generateToken(cfg.Password, params["s"]) {
		t.Fatal("password authentication must generate a matching token/salt")
	}
}

func testScanClient(t *testing.T, status func(*http.Request) ScanStatus) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := status(r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": "ok", "scanStatus": s}})
	}))
	t.Cleanup(server.Close)
	client := NewClient(&config.NavidromeConfig{BaseURL: server.URL}, zap.NewNop())
	client.scanPollInterval = time.Millisecond
	return client
}

func TestScanAfterChangeStartsFreshRoundForFilesPublishedDuringScan(t *testing.T) {
	dir := t.TempDir()
	publish := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("song"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish("A.mp3")
	// A scan (e.g. a scheduled scan or a previous worker) already read the
	// directory. Navidrome accepts a trigger while busy but doesn't enqueue it.
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	rounds := [][]string{{files[0].Name()}}
	publish("B.mp3")
	running, ignored := true, 0
	var mu sync.Mutex
	client := testScanClient(t, func(r *http.Request) ScanStatus {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/rest/startScan":
			if running {
				ignored++
				return ScanStatus{Scanning: true}
			}
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Error(err)
			}
			var names []string
			for _, f := range files {
				names = append(names, f.Name())
			}
			rounds = append(rounds, names)
			running = true
			return ScanStatus{Scanning: true}
		case "/rest/getScanStatus":
			// The first poll of a running scan sees it still busy. Finish it
			// before the next poll without depending on wall-clock timing.
			busy := running
			running = false
			return ScanStatus{Scanning: busy}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			return ScanStatus{}
		}
	})
	if err := client.ScanAfterChange(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if ignored != 0 || running || len(rounds) != 2 || !slices.Equal(rounds[1], []string{"A.mp3", "B.mp3"}) {
		t.Fatalf("stale scan acknowledged: rounds=%v, ignored=%d, running=%v", rounds, ignored, running)
	}
}

func TestScanAfterChangeDoesNotMistakePreStartupIdleForCompletion(t *testing.T) {
	var starts, polls atomic.Int32
	last := time.Unix(100, 0).UTC()
	client := testScanClient(t, func(r *http.Request) ScanStatus {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		} else if starts.Load() > 0 {
			polls.Add(1)
		}
		if polls.Load() < 2 {
			return ScanStatus{LastScan: last} // still the pre-trigger snapshot
		}
		// The scan was too fast for any poll to see it running.
		return ScanStatus{LastScan: last.Add(time.Second)}
	})
	if err := client.ScanAfterChange(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 || polls.Load() != 2 {
		t.Fatalf("expected evidence of a fresh completion: starts=%d polls=%d", starts.Load(), polls.Load())
	}
}

func TestScanAfterChangeTimeoutWhileQueuedAndCancelInFlight(t *testing.T) {
	var requests atomic.Int32
	entered := make(chan struct{})
	client := testScanClient(t, func(r *http.Request) ScanStatus {
		n := requests.Add(1)
		if r.URL.Path == "/rest/startScan" {
			return ScanStatus{LastScan: time.Unix(100, 0).UTC()}
		}
		if n == 1 {
			close(entered)
			<-r.Context().Done()
		}
		return ScanStatus{}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.ScanAfterChange(ctx, 2*time.Second) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first caller did not reach the scanner")
	}
	// The second caller (e.g. metadata_apply) cannot reach Navidrome while
	// waiting its turn. Its deadline covers this wait as well as the scan.
	if err := client.ScanAfterChange(context.Background(), 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller: got %v, want deadline exceeded", err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("waiting caller sent requests, got %d total", n)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight caller: got %v, want canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not stop")
	}
	if err := client.ScanAfterChange(context.Background(), 2*time.Second); err != nil {
		t.Fatalf("cancellation stranded the next caller: %v", err)
	}
}
