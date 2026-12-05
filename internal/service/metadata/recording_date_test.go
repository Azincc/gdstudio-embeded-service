package metadata

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	id3v2 "github.com/bogem/id3v2/v2"
	"go.uber.org/zap"
)

func TestCurrentFLACYearFromRecordingDate(t *testing.T) {
	for _, tc := range []struct {
		date, year string
		want       int
	}{
		{"2020-05-17", "1999", 2020}, {"2020-05", "", 2020}, {"2001-02-03T04:05:06", "", 2001},
		{"1998", "", 1998}, {"", "1999", 1999}, {"not dated", "1999", 1999},
		{"202A-05-17", "", 0}, {"20012-05-17", "", 0}, {"May 2020", "", 0}, {"1/2", "", 0},
	} {
		got := metadataFromFLACTags(map[string]string{"DATE": tc.date, "YEAR": tc.year, "TRACKNUMBER": "2/12"})
		if got.Year != tc.want || got.TrackNumber != 2 {
			t.Errorf("DATE=%q, YEAR=%q: got year %d, track %d; want year %d, track 2", tc.date, tc.year, got.Year, got.TrackNumber, tc.want)
		}
	}
}

func TestMP3CandidateRecordingDateRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		date string
		year int
	}{
		{"2019-11-30T06:14:00", 2019}, {"unknown", 0},
	} {
		t.Run(tc.date, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "song.mp3")
			if err := os.WriteFile(path, []byte("audio payload for ID3"), 0600); err != nil {
				t.Fatal(err)
			}
			tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
			if err != nil {
				t.Fatal(err)
			}
			tag.SetTitle("Source title")
			tag.AddTextFrame("TDRC", id3v2.EncodingUTF8, tc.date)
			if err := tag.Save(); err != nil {
				t.Fatal(err)
			}
			tag.Close()
			log := zap.NewNop()
			r := NewResolver(&config.Config{Storage: config.StorageConfig{MusicDir: dir}}, nil, log)
			res, _, err := r.ResolveCandidates(context.Background(), model.SongMetadataReference{Path: filepath.Base(path), Year: 1992}, nil)
			if err != nil || res.Current.Year != tc.year {
				t.Fatalf("candidate year for %q: %+v, %v", tc.date, res, err)
			}
			for _, edit := range []struct {
				year int
				want string
			}{{tc.year, tc.date}, {2024, "2024"}} {
				if err := tagger.NewTagger(log).WriteTags(path, &model.TrackMetadata{Title: "Edited title", Year: edit.year}); err != nil {
					t.Fatal(err)
				}
				tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
				if err != nil {
					t.Fatal(err)
				}
				if got := tag.GetTextFrame("TDRC").Text; got != edit.want {
					t.Errorf("year=%d, TDRC=%q; want %q", edit.year, got, edit.want)
				}
				tag.Close()
			}
		})
	}
}
