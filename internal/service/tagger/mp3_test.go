package tagger

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/model"
	id3v2 "github.com/bogem/id3v2/v2"
	"go.uber.org/zap"
)

func TestMP3TagReplacementAndClearing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.MP3")
	if err := os.WriteFile(path, []byte("audio payload for tag roundtrip"), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *id3v2.Tag {
		tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
		if err != nil {
			t.Fatal(err)
		}
		return tag
	}

	tag := open()
	tag.SetVersion(3)
	tag.SetYear("1998")
	tag.AddUserDefinedTextFrame(id3v2.UserDefinedTextFrame{
		Encoding: id3v2.EncodingUTF16, Description: "MusicBrainz Album Id", Value: "album-id",
	})
	if err := tag.Save(); err != nil {
		t.Fatal(err)
	}
	tag.Close()

	writer := NewTagger(zap.NewNop())
	metadata := &model.TrackMetadata{
		Title: "Title", Artist: "Artist", AlbumArtist: "Album Artist", Album: "Album",
		TrackNumber: 3, DiscNumber: 2, Year: 2024, Genre: "Rock", Composer: "Composer",
		Label: "Label", Comment: "Comment", Lyrics: "Lyrics", Translation: "Translation",
		CoverData: []byte("\x89PNG\r\n\x1a\n"),
	}
	if err := writer.WriteTags(path, metadata); err != nil {
		t.Fatal(err)
	}
	metadata.TrackNumber = 7
	metadata.CoverData = nil
	if err := writer.WriteTags(path, metadata); err != nil {
		t.Fatal(err)
	}
	tag = open()
	if frames := tag.GetFrames("TRCK"); len(frames) != 1 || tag.GetTextFrame("TRCK").Text != "7" {
		t.Errorf("unexpected track frames: %#v", frames)
	}
	if frames := tag.GetFrames("TXXX"); len(frames) != 2 {
		t.Errorf("unexpected user text frames: %#v", frames)
	}
	tag.Close()

	// A sparse download only knows the title and the first track artist;
	// neither the fallback album artist nor absent enrichment may replace
	// the source's richer ID3 frames.
	if err := writer.WriteTags(path, &model.TrackMetadata{
		Title: "Downloaded title", AlbumArtist: "Artist", AlbumArtistFallback: true,
	}); err != nil {
		t.Fatal(err)
	}
	tag = open()
	for id, want := range map[string]string{"TIT2": "Downloaded title", "TPE2": "Album Artist", "TRCK": "7", "TPOS": "2", "TCON": "Rock", "TCOM": "Composer", "TPUB": "Label", "TYER": "2024"} {
		if got := tag.GetTextFrame(id).Text; got != want {
			t.Errorf("merged %s = %q; want %q", id, got, want)
		}
	}
	if len(tag.GetFrames("COMM")) != 1 || len(tag.GetFrames("USLT")) != 1 || len(tag.GetFrames("TXXX")) != 2 {
		t.Errorf("partial write lost source comment, lyrics or translation")
	}
	tag.Close()

	if err := writer.WriteTags(path, &model.TrackMetadata{
		Title: "Title", Artist: "Artist",
		ClearFields: model.MetadataClearFields{"album", "albumArtist", "trackNumber", "discNumber", "year", "genre", "composer", "label", "comment", "lyrics", "translation"},
	}); err != nil {
		t.Fatal(err)
	}
	tag = open()
	defer tag.Close()
	for _, id := range []string{"TALB", "TPE2", "TRCK", "TPOS", "TYER", "TDRC", "TCON", "TCOM", "TPUB", "COMM", "USLT"} {
		if frames := tag.GetFrames(id); len(frames) != 0 {
			t.Errorf("cleared frame %s is still present: %#v", id, frames)
		}
	}
	frames := tag.GetFrames("TXXX")
	if len(frames) != 1 || frames[0].(id3v2.UserDefinedTextFrame).Value != "album-id" {
		t.Errorf("unexpected remaining user text frames: %#v", frames)
	}
	pictures := tag.GetFrames("APIC")
	if len(pictures) != 1 || pictures[0].(id3v2.PictureFrame).MimeType != "image/png" {
		t.Errorf("unexpected cover frames: %#v", pictures)
	}
}

func TestWriteLyricFileClearsSidecar(t *testing.T) {
	writer := NewTagger(zap.NewNop())
	dir := t.TempDir()
	path := filepath.Join(dir, "track.FLAC")
	if err := writer.WriteLyricFile(path, "lyrics"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteLyricFile(path, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "track.lrc")); !os.IsNotExist(err) {
		t.Fatalf("sidecar should have been removed, stat error: %v", err)
	}
	if err := writer.WriteLyricFile(path, ""); err != nil {
		t.Fatalf("repeated clear: %v", err)
	}
}
