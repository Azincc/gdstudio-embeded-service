package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallelAudioKeepsRangesAcrossPause(t *testing.T) {
	const partialBytes = 64 << 10
	audio := make([]byte, parallelMinBytes+17)
	_, _ = rand.New(rand.NewSource(4)).Read(audio)
	chunkSize := 1 + (len(audio)-1)/parallelSegments
	var paused atomic.Bool
	var interrupted atomic.Bool
	var mu sync.Mutex
	var resumed []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end := writeAudioHeaders(w, r, len(audio), "\"song\"")
		if paused.Load() {
			mu.Lock()
			resumed = append(resumed, start)
			mu.Unlock()
			if start == chunkSize+partialBytes && interrupted.CompareAndSwap(false, true) {
				_, _ = w.Write(audio[start : start+1024])
				return
			}
			_, _ = w.Write(audio[start : end+1])
			return
		}
		_, _ = w.Write(audio[start : start+partialBytes])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "audio.flac")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_, err := downloadAudio(ctx, server.Client(), server.URL+"?signature=before", dest, func(done, total, speed int64) error {
		if done == parallelSegments*partialBytes {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pause: %v", err)
	}
	paused.Store(true)
	ctx, cancel = context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if _, err := downloadAudio(ctx, server.Client(), server.URL+"?signature=after", dest, func(int64, int64, int64) error { return nil }); err != nil {
		t.Fatalf("resume: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(resumed) != parallelSegments+1 || !interrupted.Load() {
		t.Fatalf("resumed ranges = %v", resumed)
	}
	for _, start := range resumed {
		if start == chunkSize+partialBytes+1024 {
			continue
		}
		if start < partialBytes || (start-partialBytes)%chunkSize != 0 {
			t.Fatalf("range started at %d, expected to resume after %d bytes", start, partialBytes)
		}
	}
	checkParallelResult(t, dest, audio)
}

func TestParallelAudioFallsBackOnChangedRange(t *testing.T) {
	audio := make([]byte, parallelMinBytes+17)
	_, _ = rand.New(rand.NewSource(7)).Read(audio)
	var rejected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if header := r.Header.Get("Range"); header != "" && !strings.HasSuffix(header, "-") {
			rejected.Store(true)
			start, end := writeAudioHeaders(w, r, len(audio), "\"changed\"")
			_, _ = w.Write(bytes.Repeat([]byte{1}, end-start+1))
			return
		}
		start, end := writeAudioHeaders(w, r, len(audio), "\"song\"")
		_, _ = w.Write(audio[start : end+1])
	}))
	defer server.Close()
	dest := filepath.Join(t.TempDir(), "audio.flac")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if _, err := downloadAudio(ctx, server.Client(), server.URL, dest, func(int64, int64, int64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !rejected.Load() {
		t.Fatal("parallel path was not attempted")
	}
	checkParallelResult(t, dest, audio)
}

func writeAudioHeaders(w http.ResponseWriter, r *http.Request, total int, etag string) (int, int) {
	w.Header().Set("ETag", etag)
	start, end := 0, total-1
	if header := r.Header.Get("Range"); header != "" {
		bounds := strings.TrimPrefix(header, "bytes=")
		left, right, _ := strings.Cut(bounds, "-")
		start, _ = strconv.Atoi(left)
		if right != "" {
			end, _ = strconv.Atoi(right)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusOK)
	}
	return start, end
}

func checkParallelResult(t *testing.T, dest string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("unexpected audio bytes, got %d, want %d", len(got), len(want))
	}
	partials, err := filepath.Glob(dest + ".part*")
	if err != nil || len(partials) != 0 {
		t.Fatalf("leftover partials: %v (%v)", partials, err)
	}
}
