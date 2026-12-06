package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLibraryMoveRecoversOnlyItsOwnPublication(t *testing.T) {
	work, library := t.TempDir(), t.TempDir()
	if runtime.GOOS == "linux" {
		// Exercise cross-mount publication on Linux hosts with tmpfs available.
		if tmpfs, err := os.MkdirTemp("/dev/shm", "embed-library-"); err == nil {
			library = tmpfs
			t.Cleanup(func() { _ = os.RemoveAll(tmpfs) })
		}
	}
	source, target := filepath.Join(work, "audio.mp3"), filepath.Join(library, "00 - Song.mp3")
	for name, value := range map[string]string{"audio.mp3": "audio", "audio.lrc": "lyrics"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	move, err := newLibraryMove(source, target, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := move.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	// Interrupt the worker between the audio and sidecar renames.
	if err := renameNoReplace(filepath.Join(move.readyDir, "audio.part"), target); err != nil {
		t.Fatal(err)
	}
	other, err := newLibraryMove(source, target, "another-job")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.prepare(ctx); !errors.Is(err, os.ErrExist) {
		t.Fatalf("another job with identical bytes could claim the target: %v", err)
	}
	recovered, err := newLibraryMove(source, target, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := recovered.pendingFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.publish(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if err := recovered.cleanup(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(library, "00 - Song.lrc")); err != nil || string(data) != "lyrics" {
		t.Fatalf("published lyrics = %q, err = %v", data, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source was not cleaned after commit: %v", err)
	}
}

func TestLibraryMoveKeepsRacingTargetAndCancelledCopyPrivate(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source.flac"), filepath.Join(dir, "library", "song.flac")
	if err := os.WriteFile(src, []byte("complete audio"), 0644); err != nil {
		t.Fatal(err)
	}
	move, err := newLibraryMove(src, dst, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := move.prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing track"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := move.pendingFiles(context.Background()); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected collision, got %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "existing track" {
		t.Fatalf("existing target = %q, err = %v", data, err)
	}
	if err := os.RemoveAll(move.readyDir); err != nil {
		t.Fatal(err)
	}
	other, err := newLibraryMove(src, filepath.Join(filepath.Dir(dst), "song.ogg"), "other")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.prepare(context.Background()); !errors.Is(err, os.ErrExist) {
		t.Fatalf("different audio containers could share a lyric path: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := copyForMove(ctx, src, filepath.Join(dir, ".copy")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled copy: %v", err)
	}
	for original, want := range map[string]string{"..": "_", ".": "_", "artist\x00name": "artist_name", "album\r\nname": "album__name"} {
		if got := sanitizeFilename(original); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", original, got, want)
		}
	}
}
