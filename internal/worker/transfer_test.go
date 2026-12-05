package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadAudioResumesAndValidatesRange(t *testing.T) {
	const song = "abcdefghijkl"
	for _, mode := range []string{"resume", "ignored", "changed", "bad-offset", "416-new-object", "416-complete"} {
		t.Run(mode, func(t *testing.T) {
			offset := 4
			if mode == "416-complete" || mode == "416-new-object" {
				offset = len(song)
			}
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				if n == 1 {
					w.Header().Set("ETag", "\"old\"")
					w.Header().Set("Content-Length", strconv.Itoa(len(song)+1))
					io.WriteString(w, song[:offset])
					return // truncated response, like an interrupted connection
				}
				if n == 2 {
					if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-", offset) || r.Header.Get("If-Range") != "\"old\"" {
						t.Errorf("unexpected resume headers: %s, %s", got, r.Header.Get("If-Range"))
					}
				} else if r.Header.Get("Range") != "" || n > 3 {
					t.Errorf("expected one unconditional fresh request, got request %d with Range=%q", n, r.Header.Get("Range"))
				}
				if n == 2 && mode != "ignored" {
					w.Header().Set("ETag", "\"old\"")
					switch mode {
					case "resume", "bad-offset", "changed":
						start := offset
						if mode == "bad-offset" {
							start++
						}
						if mode == "changed" {
							w.Header().Set("ETag", "\"new\"")
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(song), len(song)+1))
						w.WriteHeader(http.StatusPartialContent)
						io.WriteString(w, song[start:]+"!")
					case "416-complete", "416-new-object":
						if mode == "416-new-object" {
							w.Header().Set("ETag", "\"different\"")
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", offset))
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					}
					return
				}
				io.WriteString(w, "replacement")
			}))
			defer s.Close()
			dest := filepath.Join(t.TempDir(), "audio.mp3")
			var last [3]int64
			report := func(n, total, speed int64) error {
				last = [3]int64{n, total, speed}
				return nil
			}
			url := s.URL + "/song?signature=original"
			if _, err := downloadAudio(context.Background(), s.Client(), url, dest, report); err == nil {
				t.Fatal("first transfer should be interrupted")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("partial file published as completed")
			}
			if mode == "416-complete" || mode == "416-new-object" {
				// A process can stop after writing the last byte but before publication.
				f, err := os.OpenFile(dest+".part", os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString("!"); err != nil {
					t.Fatal(err)
				}
				f.Close()
				offset++
			}
			gotSize, err := downloadAudio(context.Background(), s.Client(), s.URL+"/song?signature=renewed", dest, report)
			if err != nil {
				t.Fatal(err)
			}
			want := "replacement"
			if mode == "resume" || mode == "416-complete" {
				want = song + "!"
			}
			actual, err := os.ReadFile(dest)
			if err != nil || string(actual) != want || gotSize != int64(len(want)) {
				t.Fatalf("completed file = %q, size = %d, err = %v, want %q", actual, gotSize, err, want)
			}
			if last != [3]int64{gotSize, gotSize, 0} {
				t.Fatalf("unexpected final counters %v", last)
			}
		})
	}
}

func TestRemoveRetiredJobWorkDir(t *testing.T) {
	root, library := t.TempDir(), t.TempDir()
	const id = "retired-job"
	jobDir := filepath.Join(root, id)
	if err := os.Mkdir(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"audio.mp3", "audio.lrc", "audio.ogg.part", "audio.ogg.part.json"} {
		if err := os.WriteFile(filepath.Join(jobDir, name), []byte("temporary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(library, "song.mp3")
	if err := os.WriteFile(keep, []byte("in library"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, badID := range []string{"", ".", "..", filepath.Join("..", "other"), library} {
		if err := RemoveJobWorkDir(root, badID); err == nil {
			t.Fatalf("accepted non-job path %q", badID)
		}
	}
	if err := RemoveJobWorkDir("", id); err == nil {
		t.Fatal("accepted missing work root")
	}
	// Links may require special privileges on Windows. Where available,
	// exercise both an impostor root and a link inside a legitimate job.
	if err := os.Symlink(library, filepath.Join(root, "link")); err == nil {
		if err := RemoveJobWorkDir(root, "link"); err == nil {
			t.Fatal("accepted a symlink as the job directory")
		}
		if err := os.Symlink(library, filepath.Join(jobDir, "linked-library")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := RemoveJobWorkDir(root, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(jobDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired job still on disk: %v", err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "in library" {
		t.Fatalf("library file changed: %q, %v", b, err)
	}
}

func TestDownloadAudioReportsSpeedWithUnknownLength(t *testing.T) {
	continued := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("audio"))
		w.(http.Flusher).Flush() // force chunked framing, without Content-Length
		select {
		case <-continued:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	var observed bool
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := downloadAudio(ctx, s.Client(), s.URL, filepath.Join(t.TempDir(), "audio.flac"), func(done, total, speed int64) error {
		if done == 5 && total == 0 && speed > 0 && !observed {
			observed = true
			close(continued)
		}
		return nil
	})
	if err != nil || n != 5 || !observed {
		t.Fatalf("expected live speed before completion, n=%d, observed=%t, err=%v", n, observed, err)
	}
}
