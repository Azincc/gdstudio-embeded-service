package tagger

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

func TestFLACTagReplacementAndClearing(t *testing.T) {
	for _, tool := range []string{"flac", "metaflac"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is unavailable", tool)
		}
	}
	path := filepath.Join(t.TempDir(), "track.FLAC")
	encode := exec.Command("flac", "--silent", "--force-raw-format", "--channels=1", "--bps=8",
		"--endian=little", "--sign=signed", "--sample-rate=8000", "-o", path, "-")
	encode.Stdin = bytes.NewReader(make([]byte, 512))
	if output, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("encode fixture: %s: %v", output, err)
	}

	writer := NewTagger(zap.NewNop())
	// Seed tags with the source's format, not just fields written by our
	// tagger. Album artist may be present only as the repeated plural tag.
	if out, err := exec.Command("metaflac", "--set-tag=TITLE=Old", "--set-tag=DATE=2024-03-16", "--set-tag=LYRICS=old lyrics",
		"--set-tag=LYRICS_TRANSLATED=translation", "--set-tag=ALBUMARTISTS=Various Artists", "--set-tag=COMPOSER=First",
		"--set-tag=COMPOSER=Second", path).CombinedOutput(); err != nil {
		t.Fatalf("seed tags: %s: %v", out, err)
	}
	if err := writer.WriteTags(path, &model.TrackMetadata{Title: "track-id", TitleFallback: true, Year: 2024, AlbumArtist: "Performer", AlbumArtistFallback: true}); err != nil {
		t.Fatal(err)
	}
	preserved, err := exec.Command("metaflac", "--export-tags-to=-", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TITLE=Old", "DATE=2024-03-16", "LYRICS=old lyrics", "LYRICS_TRANSLATED=translation", "ALBUMARTISTS=Various Artists", "COMPOSER=First", "COMPOSER=Second"} {
		if !strings.Contains(string(preserved), want) {
			t.Fatalf("sparse download did not keep %q: %q", want, preserved)
		}
	}
	if err := writer.WriteTags(path, &model.TrackMetadata{Year: 2025}); err != nil {
		t.Fatal(err)
	}
	changedDate, err := exec.Command("metaflac", "--show-tag=DATE", path).Output()
	if err != nil || strings.TrimSpace(string(changedDate)) != "DATE=2025" {
		t.Fatalf("changed year: %q, %v", changedDate, err)
	}
	if err := writer.WriteTags(path, &model.TrackMetadata{Title: "New", AlbumArtist: "Performer", AlbumArtistFallback: true, ClearFields: model.MetadataClearFields{"albumArtist", "year", "lyrics", "translation", "composer"}}); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("metaflac", "--export-tags-to=-", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.TrimSpace(output)); got != "TITLE=New" {
		t.Errorf("unexpected remaining tags: %q", got)
	}
}
