package worker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/navidrome"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const playlistPoll = 15 * time.Second

type PlaylistImportRunner struct {
	repo    *repository.PlaylistImportRepository
	jobs    *repository.JobRepository
	nav     *navidrome.Client
	storage config.StorageConfig
	logger  *zap.Logger
}

func NewPlaylistImportRunner(repo *repository.PlaylistImportRepository, jobs *repository.JobRepository, nav *navidrome.Client, storage config.StorageConfig, logger *zap.Logger) *PlaylistImportRunner {
	return &PlaylistImportRunner{repo: repo, jobs: jobs, nav: nav, storage: storage, logger: logger}
}

func (r *PlaylistImportRunner) Run(ctx context.Context) {
	for ctx.Err() == nil {
		batch, err := r.repo.Claim(ctx, uuid.NewString(), 2*time.Minute)
		if err == nil {
			step, cancel := context.WithTimeout(ctx, time.Minute)
			err = r.advance(step, batch)
			cancel()
			batch.NextCheck = time.Now().Add(playlistPoll)
			if err != nil {
				batch.Attempts++
				batch.Error = err.Error()
				if batch.Attempts >= 5 || errors.Is(err, errPlaylistEdited) {
					batch.Status = model.PlaylistImportFailed
				}
			} else {
				batch.Attempts, batch.Error = 0, ""
			}
			save, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			if err := r.repo.Update(save, batch, true); err != nil {
				r.logger.Warn("save playlist import", zap.String("id", batch.ID), zap.Error(err))
			}
			stop()
			continue
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) && ctx.Err() == nil {
			r.logger.Warn("claim playlist import", zap.Error(err))
		}
		if !sleepWithContext(ctx, 3*time.Second) {
			return
		}
	}
}

func (r *PlaylistImportRunner) advance(ctx context.Context, batch *model.PlaylistImport) error {
	var catalog *playlistCatalog
	if !batch.Prepared {
		var err error
		if catalog, err = r.readCatalog(ctx, batch.LibraryID); err != nil {
			return err
		}
		for i := range batch.Tracks {
			track := &batch.Tracks[i]
			if track.SongID != "" {
				continue
			}
			track.SongID = catalog.match(track.ExternalTrack, "")
			if track.SongID != "" {
				continue
			}
			job, err := r.jobs.EnsurePlaylistJob(ctx, &model.Job{
				ID: uuid.NewString(), IdempotencyKey: "netease:" + track.ID + ":" + batch.LibraryID,
				Source: "netease", TrackID: track.ID, LibraryID: batch.LibraryID, Title: track.Title,
				PicID: track.PicID, LyricID: track.ID,
				Artist: track.Artist, Album: track.Album, TrackNumber: track.Track, Quality: strconv.Itoa(model.DownloadQuality),
				Status: model.JobStatusQueued,
			})
			if err != nil {
				return err
			}
			track.JobID = job.ID
		}
		batch.Prepared = true
		if err := r.repo.Update(ctx, batch, false); err != nil {
			return err
		}
	}

	ids := make([]string, 0, len(batch.Tracks))
	for _, track := range batch.Tracks {
		if track.JobID != "" && track.SongID == "" {
			ids = append(ids, track.JobID)
		}
	}
	jobs, err := r.jobs.PlaylistJobs(ctx, ids)
	if err != nil {
		return err
	}
	pending, missing, failed := 0, 0, batch.Unavailable
	desired := make([]string, 0, len(batch.Tracks))
	for i := range batch.Tracks {
		track := &batch.Tracks[i]
		if track.SongID == "" {
			job, exists := jobs[track.JobID]
			switch {
			case !exists || job.Status == model.JobStatusFailed || job.Status == model.JobStatusCancelled:
				failed++
			case job.Status == model.JobStatusDone:
				if catalog == nil {
					if catalog, err = r.readCatalog(ctx, batch.LibraryID); err != nil {
						return err
					}
				}
				metadata := track.ExternalTrack
				metadata.Title, metadata.Artist, metadata.Album = job.Title, job.Artist, job.Album
				track.SongID = catalog.match(metadata, job.FilePath)
				if track.SongID == "" {
					missing++
				}
			default:
				pending++
			}
		}
		if track.SongID != "" {
			desired = append(desired, track.SongID)
		}
	}
	batch.Failed = failed
	if pending == 0 && missing > 0 {
		batch.IndexChecks++
		if batch.IndexChecks == 1 {
			_ = r.nav.StartScanContext(ctx)
		}
		if batch.IndexChecks >= 4 {
			batch.Failed += missing
			missing = 0
		}
	}

	if len(desired) > 0 {
		if err := r.publish(ctx, batch, desired); err != nil {
			return err
		}
	}
	if pending == 0 && missing == 0 {
		batch.Status = model.PlaylistImportDone
		if batch.Failed != 0 {
			batch.Status = model.PlaylistImportPartial
		}
	}
	return nil
}

var errPlaylistEdited = errors.New("歌单已被手动编辑，自动添加已停止")

func (r *PlaylistImportRunner) publish(ctx context.Context, batch *model.PlaylistImport, desired []string) error {
	if batch.PlaylistID == "" {
		if err := r.createPlaylist(ctx, batch); err != nil {
			return err
		}
	}
	playlist, err := r.nav.GetPlaylist(ctx, batch.PlaylistID)
	if err != nil {
		return err
	}
	if playlist.Name != batch.PlaylistName {
		if playlist.Name != "Embed "+batch.ID {
			return errPlaylistEdited
		}
		if err := r.nav.RenamePlaylist(ctx, batch.PlaylistID, batch.PlaylistName); err != nil {
			return err
		}
	}
	if !slices.Equal(batch.Published, desired) || len(batch.Publishing) != 0 {
		current := make([]string, 0, len(playlist.Songs))
		for _, track := range playlist.Songs {
			current = append(current, track.ID)
		}
		if !slices.Equal(current, desired) {
			if !slices.Equal(current, batch.Published) && !slices.Equal(current, batch.Publishing) {
				return errPlaylistEdited
			}
			// Keep enough state to recognize either result after an interrupted write.
			batch.Published, batch.Publishing = current, desired
			if err := r.repo.Update(ctx, batch, false); err != nil {
				return err
			}
			if err := r.nav.ReplacePlaylistSongs(ctx, batch.PlaylistID, desired); err != nil {
				return err
			}
		}
		batch.Published, batch.Publishing, batch.Added = desired, nil, len(desired)
	}
	return nil
}

func (r *PlaylistImportRunner) createPlaylist(ctx context.Context, batch *model.PlaylistImport) error {
	temporary := "Embed " + batch.ID
	playlists, err := r.nav.ListPlaylists(ctx)
	if err != nil {
		return err
	}
	taken := make(map[string]bool, len(playlists))
	for _, entry := range playlists {
		taken[entry.Name] = true
		if entry.Name == temporary {
			batch.PlaylistID = entry.ID
		}
	}
	name := batch.Name
	for suffix := 1; taken[name]; suffix++ {
		name = fmt.Sprintf("%s（网易云 %s · %d）", batch.Name, batch.ExternalID, suffix)
	}
	batch.PlaylistName = name
	if batch.PlaylistID == "" {
		playlist, err := r.nav.CreatePlaylist(ctx, temporary)
		if err != nil {
			return err
		}
		if playlist.ID == "" {
			return errors.New("Navidrome did not return the new playlist ID")
		}
		batch.PlaylistID = playlist.ID
	}
	return r.repo.Update(ctx, batch, false)
}

type playlistCatalog struct {
	base   string
	byPath map[string]string
	byName map[string][]navidrome.Song
}

func (r *PlaylistImportRunner) readCatalog(ctx context.Context, library string) (*playlistCatalog, error) {
	root, err := r.storage.LibraryDir(library)
	if err != nil {
		return nil, err
	}
	catalog := &playlistCatalog{base: strings.TrimRight(filepath.ToSlash(root), "/"),
		byPath: make(map[string]string), byName: make(map[string][]navidrome.Song)}
	seen := make(map[string]bool)
	for offset := 0; ; {
		items, err := r.nav.ListSongs(ctx, offset)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return catalog, nil
		}
		fresh := false
		for _, song := range items {
			if song.ID == "" || seen[song.ID] {
				continue
			}
			seen[song.ID], fresh = true, true
			if song.Path != "" {
				catalog.byPath[catalog.relative(song.Path)] = song.ID
			}
			key := trackName(song.Title, song.Artist)
			catalog.byName[key] = append(catalog.byName[key], song)
		}
		if !fresh {
			return nil, errors.New("Navidrome catalog pagination repeated a page")
		}
		offset += len(items)
	}
}

func (c *playlistCatalog) relative(path string) string {
	return strings.TrimLeft(strings.TrimPrefix(filepath.ToSlash(path), c.base+"/"), "/")
}

func (c *playlistCatalog) match(track model.ExternalTrack, path string) string {
	if song := c.byPath[c.relative(path)]; song != "" {
		return song
	}
	var best navidrome.Song
	for _, song := range c.byName[trackName(track.Title, track.Artist)] {
		if normalizePlaylistName(song.Album) != normalizePlaylistName(track.Album) ||
			(track.Duration > 0 && (int(song.Seconds*1000)-track.Duration > 2000 || track.Duration-int(song.Seconds*1000) > 2000)) {
			continue
		}
		if best.ID == "" || song.Bitrate > best.Bitrate {
			best = song
		}
	}
	return best.ID
}

func trackName(title, artist string) string {
	return normalizePlaylistName(title) + "\x00" + normalizePlaylistName(artist)
}

func normalizePlaylistName(value string) string {
	return strings.Map(func(ch rune) rune {
		if unicode.IsLetter(ch) || unicode.IsDigit(ch) {
			return unicode.ToLower(ch)
		}
		return -1
	}, value)
}
