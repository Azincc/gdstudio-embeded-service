package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	metadatasvc "github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/azin/gdstudio-embed-service/internal/service/navidrome"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"go.uber.org/zap"
)

type MetadataApplyTask struct {
	cfg        *config.Config
	repo       *repository.MetadataJobRepository
	resolver   *metadatasvc.Resolver
	tagger     *tagger.Tagger
	naviClient *navidrome.Client
	logger     *zap.Logger
}

func NewMetadataApplyTask(
	cfg *config.Config,
	repo *repository.MetadataJobRepository,
	resolver *metadatasvc.Resolver,
	tagger *tagger.Tagger,
	naviClient *navidrome.Client,
	logger *zap.Logger,
) *MetadataApplyTask {
	return &MetadataApplyTask{
		cfg:        cfg,
		repo:       repo,
		resolver:   resolver,
		tagger:     tagger,
		naviClient: naviClient,
		logger:     logger,
	}
}

func (t *MetadataApplyTask) ProcessJob(ctx context.Context, job *model.MetadataJob) error {
	if job == nil {
		return fmt.Errorf("metadata job is nil")
	}
	startedAt := time.Now()
	t.logger.Info("metadata apply job started",
		zap.String("job_id", job.ID),
		zap.String("song_id", job.SongID),
		zap.String("path", job.SongPath))

	filePath, err := metadatasvc.ResolveSongPath(t.cfg, job.LibraryID, job.SongPath)
	if err != nil {
		t.markFailed(job, err)
		return err
	}

	var editable model.MetadataEdit
	if err := json.Unmarshal([]byte(job.MetadataJSON), &editable); err != nil {
		t.markFailed(job, err)
		return fmt.Errorf("decode metadata json failed: %w", err)
	}

	if err := t.repo.UpdateStatus(job.ID, job.LeaseOwner, model.MetadataJobStatusResolvingCover, "resolving cover"); err != nil {
		return fmt.Errorf("update metadata job status failed: %w", err)
	}

	var coverData []byte
	if strings.TrimSpace(editable.CoverURL) != "" {
		data, coverErr := t.resolver.DownloadCover(ctx, editable.CoverURL)
		if coverErr != nil {
			t.logger.Warn("download cover failed",
				zap.String("job_id", job.ID),
				zap.String("cover_url", editable.CoverURL),
				zap.Error(coverErr))
		} else {
			coverData = data
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := t.repo.UpdateStatus(job.ID, job.LeaseOwner, model.MetadataJobStatusResolvingLyrics, "resolving lyrics"); err != nil {
		return fmt.Errorf("update metadata job status failed: %w", err)
	}

	if err := t.repo.UpdateStatus(job.ID, job.LeaseOwner, model.MetadataJobStatusTagging, "writing tags"); err != nil {
		return fmt.Errorf("update metadata job status failed: %w", err)
	}

	trackMetadata := &model.TrackMetadata{
		Title:               editable.Title,
		Artist:              editable.Artist,
		AlbumArtist:         editable.AlbumArtist,
		Album:               editable.Album,
		TrackNumber:         editable.TrackNumber,
		DiscNumber:          editable.DiscNumber,
		Year:                editable.Year,
		Genre:               editable.Genre,
		Comment:             editable.Comment,
		Composer:            editable.Composer,
		Label:               editable.Label,
		Lyrics:              editable.Lyrics,
		Translation:         editable.Translation,
		ClearFields:         editable.ClearFields,
		CoverURL:            editable.CoverURL,
		CoverData:           coverData,
		AlbumArtistFallback: !editable.SetAlbumArtist && strings.TrimSpace(editable.AlbumArtist) == strings.TrimSpace(editable.Artist),
	}
	t.logger.Info("writing edited metadata tags",
		zap.String("job_id", job.ID),
		zap.String("song_id", job.SongID),
		zap.String("title", editable.Title),
		zap.String("artist", editable.Artist),
		zap.String("album", editable.Album),
		zap.Bool("has_cover", len(coverData) > 0),
		zap.Bool("has_lyrics", editable.Lyrics != ""))

	tagCtx := ctx
	if timeout := t.cfg.Worker.TagWriteTimeout; timeout > 0 {
		var cancel context.CancelFunc
		tagCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := t.tagger.WriteTagsContext(tagCtx, filePath, trackMetadata); err != nil {
		t.markFailed(job, err)
		return fmt.Errorf("write tags failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Empty Echo form fields are not a request to remove a sidecar. Keep its
	// exact contents (it may be more complete than the embedded lyrics).
	lyrics := editable.Lyrics
	clearLyrics := editable.ClearFields.Has("lyrics")
	if clearLyrics || strings.TrimSpace(lyrics) != "" {
		if clearLyrics {
			lyrics = ""
		}
		if err := t.tagger.WriteLyricFile(filePath, lyrics); err != nil {
			t.markFailed(job, err)
			return fmt.Errorf("sync lyric file failed: %w", err)
		}
	}

	scanMessage := "metadata updated"
	if t.naviClient != nil {
		if err := t.repo.UpdateStatus(job.ID, job.LeaseOwner, model.MetadataJobStatusScanning, "triggering scan"); err != nil {
			return fmt.Errorf("update metadata job status failed: %w", err)
		}

		if err := t.naviClient.ScanAfterChange(ctx, t.cfg.Worker.ScanTimeout); err != nil {
			t.logger.Warn("navidrome scan failed",
				zap.String("job_id", job.ID),
				zap.Error(err))
			scanMessage = "metadata updated, scan failed"
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := t.repo.MarkDone(job.ID, job.LeaseOwner, filePath, scanMessage); err != nil {
		return fmt.Errorf("mark metadata job done failed: %w", err)
	}
	t.logger.Info("metadata apply job completed",
		zap.String("job_id", job.ID),
		zap.String("song_id", job.SongID),
		zap.String("path", filePath),
		zap.String("message", scanMessage),
		zap.Duration("elapsed", time.Since(startedAt)))
	return nil
}

func (t *MetadataApplyTask) markFailed(job *model.MetadataJob, err error) {
	if job == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, repository.ErrLeaseLost) {
		return
	}
	if markErr := t.repo.MarkFailed(job.ID, job.LeaseOwner, err); markErr != nil && !errors.Is(markErr, repository.ErrLeaseLost) {
		t.logger.Warn("mark metadata job failed failed",
			zap.String("job_id", job.ID),
			zap.Error(markErr))
	}
}
