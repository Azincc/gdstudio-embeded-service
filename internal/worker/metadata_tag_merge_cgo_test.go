//go:build cgo

package worker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	id3v2 "github.com/bogem/id3v2/v2"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func tagMergeDB(t *testing.T, table any) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "jobs.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.AutoMigrate(table); err != nil {
		t.Fatal(err)
	}
	return db
}

// Return the live raw translation; it isn't a field of the legacy Song model.
func tagMergeSource(t *testing.T, path string) func() string {
	t.Helper()
	if filepath.Ext(path) == ".flac" {
		for _, tool := range []string{"flac", "metaflac"} {
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("%s is unavailable", tool)
			}
		}
		cmd := exec.Command("flac", "--silent", "--force-raw-format", "--channels=1", "--bps=8", "--endian=little", "--sign=signed", "--sample-rate=8000", "-o", path, "-")
		cmd.Stdin = bytes.NewReader(make([]byte, 512))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("encode FLAC: %v: %s", err, out)
		}
	} else if err := os.WriteFile(path, append([]byte{0xff, 0xfb, 0x90, 0x64}, make([]byte, 413)...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tagger.NewTagger(zap.NewNop()).WriteTags(path, &model.TrackMetadata{
		Title: "Source title", Artist: "Performer", Album: "Compilation", AlbumArtist: "Various Artists",
		TrackNumber: 5, DiscNumber: 2, Date: "2020-05-17", Genre: "Rock", Lyrics: "embedded original",
		Translation: "source translation", Comment: "source note", Composer: "source composer", Label: "source label",
	}); err != nil {
		t.Fatal(err)
	}
	return func() string {
		t.Helper()
		if filepath.Ext(path) == ".flac" {
			out, err := exec.Command("metaflac", "--show-tag=LYRICS_TRANSLATED", path).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimPrefix(strings.TrimSpace(string(out)), "LYRICS_TRANSLATED=")
		}
		tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tag.Close()
		for _, frame := range tag.GetFrames("TXXX") {
			if f := frame.(id3v2.UserDefinedTextFrame); f.Description == "Lyrics Translation" {
				return f.Value
			}
		}
		return ""
	}
}

func TestMetadataApplySongOnlyRoundTrip(t *testing.T) {
	for _, ext := range []string{".mp3", ".flac"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			audio := filepath.Join(dir, "song"+ext)
			translation := tagMergeSource(t, audio)
			sidecar := filepath.Join(dir, "song.lrc")
			const originalSidecar = "\xef\xbb\xbf[00:01]original\r\n[00:02]translation\r\n"
			if err := os.WriteFile(sidecar, []byte(originalSidecar), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Storage: config.StorageConfig{MusicDir: dir}}
			log := zap.NewNop()
			resolver := metadata.NewResolver(cfg, nil, log)
			repo := repository.NewMetadataJobRepository(tagMergeDB(t, &model.MetadataJob{}))
			task := NewMetadataApplyTask(cfg, repo, resolver, tagger.NewTagger(log), nil, log)
			apply := func(id, payload string) {
				t.Helper()
				job := &model.MetadataJob{ID: id, SongPath: filepath.Base(audio), MetadataJSON: payload, Status: model.MetadataJobStatusReading, LeaseOwner: "test"}
				if err := repo.Create(job); err != nil {
					t.Fatal(err)
				}
				if err := task.ProcessJob(context.Background(), job); err != nil {
					t.Fatal(err)
				}
			}
			current := func() model.EditableMetadata {
				t.Helper()
				res, _, err := resolver.ResolveCandidates(context.Background(), model.SongMetadataReference{Path: filepath.Base(audio)}, nil)
				if err != nil {
					t.Fatal(err)
				}
				return res.Current
			}

			// Echo's Song form copies artist into albumArtist, submits all optional
			// keys, and doesn't initialize composer/comment/label/lyrics. The job
			// must not require a prior candidates request to protect those values.
			apply("title-only", `{"title":"Edited title","artist":"Performer","album":"Compilation","albumArtist":"Performer","trackNumber":5,"discNumber":2,"year":2020,"genre":"Rock","coverUrl":"","comment":"","composer":"","label":"","lyrics":""}`)
			if data, err := os.ReadFile(sidecar); err != nil || string(data) != originalSidecar {
				t.Fatalf("sidecar changed: %q, %v", data, err)
			}
			// Uncover the embedded lyrics: candidate lookup otherwise prefers the
			// longer .lrc and would hide accidental loss of the embedded tag.
			if err := os.Rename(sidecar, sidecar+".saved"); err != nil {
				t.Fatal(err)
			}
			got := current()
			if got != (model.EditableMetadata{Title: "Edited title", Artist: "Performer", Album: "Compilation", AlbumArtist: "Various Artists", TrackNumber: 5, DiscNumber: 2, Year: 2020, Genre: "Rock", Comment: "source note", Composer: "source composer", Label: "source label", Lyrics: "embedded original"}) || translation() != "source translation" {
				t.Fatalf("title-only edit lost source metadata: %+v; translation=%q", got, translation())
			}
			if err := os.Rename(sidecar+".saved", sidecar); err != nil {
				t.Fatal(err)
			}

			apply("clear", `{"title":"Edited title","artist":"Performer","albumArtist":"Performer","setAlbumArtist":true,"lyrics":"stale form value","clearFields":["lyrics","comment","year"]}`)
			if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
				t.Fatalf("expected .lrc removal, got %v", err)
			}
			if got := current(); got.Lyrics != "" || got.Comment != "" || got.Year != 0 || got.AlbumArtist != "Performer" || got.Composer != "source composer" || translation() != "source translation" {
				t.Fatalf("explicit clear affected wrong tags: %+v, translation=%q", got, translation())
			}
			apply("new-lyrics", `{"title":"Edited title","artist":"Performer","albumArtist":"Performer","lyrics":"replacement","clearFields":["translation","albumArtist"]}`)
			if data, err := os.ReadFile(sidecar); err != nil || string(data) != "replacement" {
				t.Fatalf("replacement sidecar: %q, %v", data, err)
			}
			if got := current(); got.AlbumArtist != "" || got.Lyrics != "replacement" || translation() != "" {
				t.Fatalf("translation and album artist should clear independently: %+v, translation=%q", got, translation())
			}
		})
	}
}

func TestDownloadTaggingRetryMergesSourceTags(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("types") {
		case "search":
			io.WriteString(w, `[{"id":"other","name":"Unrelated"}]`)
		case "lyric":
			io.WriteString(w, `{"lyric":"  \n"}`) // provider returned no usable lyrics
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer api.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.mp3")
	translation := tagMergeSource(t, path)
	sidecar := filepath.Join(dir, "source.lrc")
	if err := os.WriteFile(sidecar, []byte("[00:01]original"), 0600); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	cfg := &config.Config{Storage: config.StorageConfig{MusicDir: dir}, GDStudio: config.GDStudioConfig{BaseURL: api.URL, Timeout: time.Second}, Worker: config.WorkerConfig{TagWriteTimeout: 3 * time.Second}}
	repo := repository.NewJobRepository(tagMergeDB(t, &model.Job{}))
	job := &model.Job{ID: "download", IdempotencyKey: "download", TrackID: "123", Artist: "Downloaded artist", Status: model.JobStatusTagging, FilePath: path, LeaseOwner: "test"}
	if err := repo.Create(job); err != nil {
		t.Fatal(err)
	}
	task := NewDownloadTask(cfg, repo, gdstudio.NewClient(&cfg.GDStudio, log, "test"), nil, tagger.NewTagger(log), log)
	// Replay stageTagging from the persisted job, just as after a lost lease.
	for i := 0; i < 2; i++ {
		leased, err := repo.FindByID(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := task.stageTagging(context.Background(), PayloadFromJob(leased)); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(sidecar); err != nil || string(data) != "[00:01]original" {
		t.Fatalf("download erased the previous sidecar on a blank lyric response: %q, %v", data, err)
	}
	if err := os.Rename(sidecar, sidecar+".saved"); err != nil {
		t.Fatal(err)
	}
	res, _, err := metadata.NewResolver(cfg, nil, log).ResolveCandidates(context.Background(), model.SongMetadataReference{Path: filepath.Base(path)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Current; got != (model.EditableMetadata{Title: "Source title", Artist: "Downloaded artist", Album: "Compilation", AlbumArtist: "Various Artists", TrackNumber: 5, DiscNumber: 2, Year: 2020, Genre: "Rock", Comment: "source note", Composer: "source composer", Label: "source label", Lyrics: "embedded original"}) || translation() != "source translation" {
		t.Fatalf("download did not merge sparse metadata: %+v, translation=%q", got, translation())
	}
}
