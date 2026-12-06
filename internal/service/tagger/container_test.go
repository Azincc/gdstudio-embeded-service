package tagger

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

func TestCoverAndLyricsInM4AAndOgg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is required to generate the audio samples")
	}
	var art bytes.Buffer
	if err := png.Encode(&art, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".m4a", ".ogg"} {
		t.Run(ext, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "audio"+ext)
			cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono",
				"-t", "0.25", "-metadata", "comment=source note", "-metadata", "date=2020-05-17", file)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate audio sample: %v: %s", err, out)
			}
			tags := &model.TrackMetadata{Title: "商港的闲暇", Lyrics: "[00:01]测试", TrackNumber: 3, Year: 2020, CoverData: art.Bytes()}
			if err := NewTagger(zap.NewNop()).WriteTags(file, tags); err != nil {
				t.Fatal(err)
			}
			read, err := ReadContainerTags(context.Background(), file)
			if err != nil || read.Title != tags.Title || read.Lyrics != tags.Lyrics || read.TrackNumber != 3 || read.Comment != "source note" || read.Year != 2020 {
				t.Fatalf("saved metadata: %+v, %v", read, err)
			}
			cmd = exec.Command("ffmpeg", "-v", "error", "-i", file, "-map", "0:v:0", "-c:v", "copy", "-f", "image2pipe", "-")
			cover, err := cmd.Output()
			if err != nil || !bytes.Equal(art.Bytes(), cover) {
				t.Fatalf("stored cover: %d bytes, %v", len(cover), err)
			}
		})
	}
}
