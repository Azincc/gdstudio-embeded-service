package tagger

import (
	"bytes"
	"os/exec"
	"path/filepath"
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
	if err := writer.WriteTags(path, &model.TrackMetadata{Title: "Old", Year: 2024, Lyrics: "old lyrics"}); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteTags(path, &model.TrackMetadata{Title: "New"}); err != nil {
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
