package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/downloadhttp"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/navidrome"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	// 封面/歌词获取的重试参数
	auxMaxRetries    = 3
	auxRetryBaseWait = 1 * time.Second
	auxMaxWait       = 8 * time.Second
)

// DownloadPayload 下载任务载荷
type DownloadPayload struct {
	JobID         string `json:"job_id"`
	Source        string `json:"source"`
	TrackID       string `json:"track_id"`
	PicID         string `json:"pic_id,omitempty"`
	LyricID       string `json:"lyric_id,omitempty"`
	LibraryID     string `json:"library_id"`
	Quality       string `json:"quality"`
	LeaseOwner    string `json:"-"`
	resolvedAudio *gdstudio.URLResult
	downloadLinks *gdstudio.DownloadLinks
}

// DownloadTask 下载任务处理器
type DownloadTask struct {
	cfg        *config.Config
	repo       *repository.JobRepository
	gdClient   *gdstudio.Client
	naviClient *navidrome.Client
	tagger     *tagger.Tagger
	logger     *zap.Logger
}

// NewDownloadTask 创建下载任务处理器
func NewDownloadTask(
	cfg *config.Config,
	repo *repository.JobRepository,
	gdClient *gdstudio.Client,
	naviClient *navidrome.Client,
	tagger *tagger.Tagger,
	logger *zap.Logger,
) *DownloadTask {
	return &DownloadTask{
		cfg:        cfg,
		repo:       repo,
		gdClient:   gdClient,
		naviClient: naviClient,
		tagger:     tagger,
		logger:     logger,
	}
}

// ProcessPayload 处理任务。
func (t *DownloadTask) ProcessPayload(ctx context.Context, payload *DownloadPayload) error {
	if err := t.ProcessDownloadPayload(ctx, payload); err != nil {
		return err
	}
	return t.ProcessPostProcessPayload(ctx, payload)
}

// DownloadTimeout 返回下载阶段的超时时间。
func (t *DownloadTask) DownloadTimeout() time.Duration {
	if t == nil || t.cfg == nil {
		return 0
	}
	return t.cfg.Worker.DownloadTimeout
}

// ProcessDownloadPayload 处理解析和下载阶段，完成后把任务推进到 tagging。
func (t *DownloadTask) ProcessDownloadPayload(ctx context.Context, payload *DownloadPayload) error {
	t.logger.Info("processing download task",
		zap.String("job_id", payload.JobID),
		zap.String("source", payload.Source),
		zap.String("track_id", payload.TrackID))

	stages := []struct {
		name string
		fn   func(context.Context, *DownloadPayload) error
	}{
		{model.JobStatusResolving, t.stageResolve},
		{model.JobStatusDownloading, t.stageDownload},
	}

	for _, stage := range stages {
		if err := ctx.Err(); err != nil {
			return t.handleContextStop(payload, err)
		}
		if err := t.repo.UpdateStatus(payload.JobID, payload.LeaseOwner, stage.name, ""); err != nil {
			return fmt.Errorf("failed to update status to %s: %w", stage.name, err)
		}

		// 执行阶段
		if err := stage.fn(ctx, payload); err != nil {
			if t.shouldLeaveForRecovery(ctx, err) {
				return fmt.Errorf("%s interrupted: %w", stage.name, err)
			}
			t.logger.Error("stage failed",
				zap.String("stage", stage.name),
				zap.String("job_id", payload.JobID),
				zap.Error(err))

			if markErr := t.repo.MarkFailed(payload.JobID, payload.LeaseOwner, err); markErr != nil &&
				!t.shouldLeaveForRecovery(ctx, markErr) {
				t.logger.Error("failed to mark job as failed", zap.Error(markErr))
			}

			return fmt.Errorf("%s failed: %w", stage.name, err)
		}
		if err := ctx.Err(); err != nil {
			return t.handleContextStop(payload, err)
		}
	}

	if err := ctx.Err(); err != nil {
		return t.handleContextStop(payload, err)
	}
	if err := t.repo.QueuePostProcess(payload.JobID, payload.LeaseOwner); err != nil {
		if t.shouldLeaveForRecovery(ctx, err) {
			return err
		}
		if markErr := t.repo.MarkFailed(payload.JobID, payload.LeaseOwner, err); markErr != nil &&
			!t.shouldLeaveForRecovery(ctx, markErr) {
			t.logger.Error("failed to mark job as failed", zap.Error(markErr))
		}
		return fmt.Errorf("failed to queue post-processing: %w", err)
	}

	t.logger.Info("download stages completed",
		zap.String("job_id", payload.JobID),
		zap.String("next_status", model.JobStatusTagging))

	return nil
}

// ProcessPostProcessPayload 处理打标签、移动和扫描阶段。
func (t *DownloadTask) ProcessPostProcessPayload(ctx context.Context, payload *DownloadPayload) error {
	return t.processPostProcess(ctx, payload, false)
}

func (t *DownloadTask) processPostProcess(ctx context.Context, payload *DownloadPayload, handoffScan bool) error {
	t.logger.Info("processing post-download stages", zap.String("job_id", payload.JobID))

	job, err := t.repo.FindByID(payload.JobID)
	if err != nil {
		return fmt.Errorf("failed to find job: %w", err)
	}

	stages := t.postProcessStages(job.Status)
	if len(stages) == 0 {
		return nil
	}

	for _, stage := range stages {
		if err := ctx.Err(); err != nil {
			return t.handleContextStop(payload, err)
		}
		if err := t.repo.UpdateStatus(payload.JobID, payload.LeaseOwner, stage.name, ""); err != nil {
			return fmt.Errorf("failed to update status to %s: %w", stage.name, err)
		}

		// Release the file worker after publishing. A scan worker can claim this
		// durable status after runLeased releases the lease, or after it expires.
		if handoffScan && stage.name == model.JobStatusScanning && job.Status != model.JobStatusScanning {
			return nil
		}
		if err := stage.fn(ctx, payload); err != nil {
			t.logger.Error("stage failed",
				zap.String("stage", stage.name),
				zap.String("job_id", payload.JobID),
				zap.Error(err))

			if t.shouldLeaveForRecovery(ctx, err) {
				return fmt.Errorf("%s interrupted: %w", stage.name, err)
			}

			if markErr := t.repo.MarkFailed(payload.JobID, payload.LeaseOwner, err); markErr != nil &&
				!errors.Is(markErr, repository.ErrJobCancelled) &&
				!errors.Is(markErr, repository.ErrLeaseLost) {
				t.logger.Error("failed to mark job as failed", zap.Error(markErr))
			}

			return fmt.Errorf("%s failed: %w", stage.name, err)
		}
		if err := ctx.Err(); err != nil {
			return t.handleContextStop(payload, err)
		}
	}

	// 标记完成
	job, err = t.repo.FindByID(payload.JobID)
	if err != nil {
		return fmt.Errorf("failed to find job: %w", err)
	}

	if err := t.repo.MarkDone(payload.JobID, payload.LeaseOwner, job.FilePath, job.FileSize); err != nil {
		return fmt.Errorf("failed to mark job as done: %w", err)
	}

	t.logger.Info("download task completed", zap.String("job_id", payload.JobID))
	return nil
}

func (t *DownloadTask) postProcessStages(status string) []struct {
	name string
	fn   func(context.Context, *DownloadPayload) error
} {
	all := []struct {
		name string
		fn   func(context.Context, *DownloadPayload) error
	}{
		{model.JobStatusTagging, t.stageTagging},
		{model.JobStatusMoving, t.stageMoving},
		{model.JobStatusScanning, t.stageScanning},
	}

	start := 0
	switch status {
	case model.JobStatusTagging:
		start = 0
	case model.JobStatusMoving:
		start = 1
	case model.JobStatusScanning:
		start = 2
	default:
		return nil
	}

	return all[start:]
}

// PayloadFromJob 从数据库任务构造处理载荷。
func PayloadFromJob(job *model.Job) *DownloadPayload {
	if job == nil {
		return nil
	}

	picID := job.PicID
	if picID == "" {
		picID = job.TrackID
	}
	lyricID := job.LyricID
	if lyricID == "" {
		lyricID = job.TrackID
	}

	return &DownloadPayload{
		JobID:      job.ID,
		Source:     job.Source,
		TrackID:    job.TrackID,
		PicID:      picID,
		LyricID:    lyricID,
		LibraryID:  job.LibraryID,
		Quality:    job.Quality,
		LeaseOwner: job.LeaseOwner,
	}
}

// stageResolve 阶段1：解析元数据
func (t *DownloadTask) stageResolve(ctx context.Context, payload *DownloadPayload) error {
	t.logger.Info("resolving metadata", zap.String("job_id", payload.JobID))

	urlResult, err := t.resolveAudio(ctx, payload)
	if err != nil {
		return err
	}

	// 更新任务信息
	job, err := t.repo.FindByID(payload.JobID)
	if err != nil {
		return fmt.Errorf("failed to find job: %w", err)
	}

	// GD reports an estimate in KB. The transfer records byte counts from HTTP.
	job.Bitrate = urlResult.Bitrate

	// Downloads always resolve a fresh link when reclaimed, including after a restart.
	payload.resolvedAudio = urlResult
	job.Message = ""

	if err := t.repo.UpdateLeased(job, payload.LeaseOwner); err != nil {
		return fmt.Errorf("failed to update job: %w", err)
	}

	return nil
}

func (t *DownloadTask) resolveAudio(ctx context.Context, payload *DownloadPayload) (*gdstudio.URLResult, error) {
	quality := model.RequestedDownloadQuality(payload.Quality)
	links, err := t.gdClient.DownloadLinks(ctx, payload.Source, payload.TrackID, quality)
	if err != nil {
		return nil, err
	}
	payload.downloadLinks = links
	result, err := links.Next(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve audio at br=%d: %w", quality, err)
	}
	return result, nil
}

// stageDownload 阶段2：下载文件
func (t *DownloadTask) stageDownload(ctx context.Context, payload *DownloadPayload) error {
	t.logger.Info("downloading audio", zap.String("job_id", payload.JobID))

	job, err := t.repo.FindByID(payload.JobID)
	if err != nil {
		return fmt.Errorf("failed to find job: %w", err)
	}

	if payload.resolvedAudio == nil || payload.resolvedAudio.URL == "" {
		return fmt.Errorf("download url not found")
	}
	// 创建临时目录
	workDir := filepath.Join(t.cfg.Storage.WorkDir, job.ID)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return fmt.Errorf("failed to create work dir: %w", err)
	}

	tempFilePath, size, err := t.downloadFromProviders(ctx, payload, workDir, func(done, total, speed int64) error {
		percent := 0
		if total > 0 {
			percent = min(100, int(float64(done)/float64(total)*100))
		}
		return t.repo.UpdateProgress(job.ID, payload.LeaseOwner, percent, done, total, speed)
	})
	if err != nil {
		current, lookupErr := t.repo.FindByID(job.ID)
		if errors.Is(lookupErr, gorm.ErrRecordNotFound) ||
			(lookupErr == nil && current.Status == model.JobStatusCancelled) {
			if cleanErr := RemoveDownloadParts(t.cfg.Storage.WorkDir, job.ID); cleanErr != nil {
				t.logger.Warn("failed to clean download partial", zap.String("job_id", job.ID), zap.Error(cleanErr))
			}
		}
		return fmt.Errorf("failed to download file: %w", err)
	}

	job.FilePath = tempFilePath
	job.FileSize = size
	job.Bitrate = payload.resolvedAudio.Bitrate

	if err := t.repo.UpdateLeased(job, payload.LeaseOwner); err != nil {
		return fmt.Errorf("failed to update job: %w", err)
	}

	// A renewed link may have selected another format; discard its obsolete partial.
	if err := RemoveDownloadParts(t.cfg.Storage.WorkDir, job.ID); err != nil {
		t.logger.Warn("failed to clean download partial", zap.String("job_id", job.ID), zap.Error(err))
	}
	t.logger.Info("download completed",
		zap.String("job_id", payload.JobID),
		zap.Int64("size", job.FileSize))

	return nil
}

func (t *DownloadTask) downloadFromProviders(ctx context.Context, payload *DownloadPayload, workDir string, progress transferProgress) (string, int64, error) {
	// A failed database write (including pause or loss of a lease) must stop
	// immediately. Only a failed provider request or unusable media can fall back.
	var progressFailure = errors.New("update download progress")
	report := func(done, total, speed int64) error {
		if err := progress(done, total, speed); err != nil {
			return fmt.Errorf("%w: %w", progressFailure, err)
		}
		return nil
	}
	var failures []error
	for {
		audio := payload.resolvedAudio
		path := filepath.Join(workDir, "audio."+audio.Extension)
		size, err := downloadAudio(ctx, t.gdClient.DownloadClient(), audio.URL, path, report)
		if err == nil {
			// GD sizes are estimates. The enhanced API supplies an exact byte count.
			if audio.Provider == config.DownloadProviderNeteaseEnhanced && audio.Size > 0 && size != audio.Size {
				err = fmt.Errorf("download API reported %d bytes, received %d", audio.Size, size)
			} else {
				_, err = audioExtension(path)
			}
			if err == nil {
				return path, size, nil
			}
			if removeErr := os.Remove(path); removeErr != nil {
				return "", 0, errors.Join(err, removeErr)
			}
		}
		var pathErr *os.PathError
		var linkErr *os.LinkError
		if ctx.Err() != nil || errors.Is(err, progressFailure) || errors.As(err, &pathErr) || errors.As(err, &linkErr) {
			return "", 0, err
		}
		failures = append(failures, fmt.Errorf("%s media: %w", audio.Provider, err))
		if !payload.downloadLinks.HasNext() {
			return "", 0, errors.Join(failures...)
		}
		t.logger.Warn("audio transfer failed, trying next provider", zap.String("provider", audio.Provider),
			zap.String("job_id", payload.JobID), zap.String("track_id", payload.TrackID))
		payload.resolvedAudio, err = payload.downloadLinks.Next(ctx)
		if err != nil {
			return "", 0, errors.Join(append(failures, err)...)
		}
	}
}

// stageTagging 阶段3：写入标签
func (t *DownloadTask) stageTagging(ctx context.Context, payload *DownloadPayload) error {
	t.logger.Info("writing tags", zap.String("job_id", payload.JobID))

	job, err := t.repo.FindByID(payload.JobID)
	if err != nil {
		return fmt.Errorf("failed to find job: %w", err)
	}

	// Jobs downloaded by older workers may have an MP3 suffix on a different
	// container. Record its corrected path before any tag writer opens it.
	actualPath, err := identifyStagedAudio(ctx, job.FilePath)
	if err != nil {
		return err
	}
	if actualPath != job.FilePath {
		original := job.FilePath
		job.FilePath = actualPath
		if err := t.repo.UpdateLeased(job, payload.LeaseOwner); err != nil {
			return err
		}
		if err := os.Remove(original); err != nil {
			t.logger.Warn("failed to remove superseded download", zap.Error(err))
		}
	}

	coverID := firstNonEmptyString(payload.PicID, payload.TrackID)
	lyricID := firstNonEmptyString(payload.LyricID, payload.TrackID)

	var coverURL string
	var coverData []byte

	// Upstream tags and artwork are optional. Keep time for writing the file when
	// enrichment times out, and preserve the caller's cancellation separately.
	enrichCtx, stopEnrichment := context.WithTimeout(ctx, t.cfg.Worker.TagWriteTimeout)
	defer stopEnrichment()
	var gdMeta *gdstudio.MetadataResult
	lookup := func(lookupCtx context.Context) error {
		var err error
		gdMeta, err = t.gdClient.ResolveMetadataContext(lookupCtx, payload.Source, payload.TrackID, job.Title, job.Artist)
		return err
	}
	var lookupErr error
	if strings.TrimSpace(job.Title) == "" {
		lookupErr = gdstudio.RetryMetadata(enrichCtx, lookup)
	} else {
		lookupErr = lookup(enrichCtx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if lookupErr != nil {
		t.logger.Warn("using submitted track metadata", zap.String("job_id", job.ID), zap.Error(lookupErr))
	} else if gdMeta != nil {
		applyGDMetadata(job, gdMeta)
		coverID = firstNonEmptyString(gdMeta.PicID, coverID)
		lyricID = firstNonEmptyString(gdMeta.LyricID, lyricID)
	}
	ext := strings.ToLower(filepath.Ext(job.FilePath))
	writeEmbeddedTags := ext == ".mp3" || ext == ".flac"
	if writeEmbeddedTags && coverID != "" {
		var resolvedCoverURL string
		err := retryWithBackoffContext(enrichCtx, auxMaxRetries, auxRetryBaseWait, func() error {
			url, resolveErr := t.gdClient.ResolveCoverContext(enrichCtx, payload.Source, coverID)
			if resolveErr != nil {
				return resolveErr
			}
			resolvedCoverURL = url
			return nil
		}, isNotFoundError)
		if err != nil {
			t.logger.Warn("gdstudio cover resolve failed",
				zap.String("source", payload.Source),
				zap.String("pic_id", coverID),
				zap.Error(err))
		} else if resolvedCoverURL != "" {
			coverURL = resolvedCoverURL
			dlErr := retryWithBackoffContext(enrichCtx, auxMaxRetries, auxRetryBaseWait, func() error {
				data, downloadErr := t.gdClient.DownloadCoverContext(enrichCtx, payload.Source, resolvedCoverURL)
				if downloadErr != nil {
					return downloadErr
				}
				coverData = data
				return nil
			}, func(err error) bool { return errors.Is(err, downloadhttp.ErrInvalidCover) || isNotFoundError(err) })
			if dlErr != nil {
				t.logger.Warn("gdstudio cover download failed",
					zap.String("source", payload.Source),
					zap.String("pic_id", coverID),
					zap.String("cover_url", resolvedCoverURL),
					zap.Error(dlErr))
			}
		}
	}

	var lyrics string
	var translation string
	if lyricID != "" {
		var lyricResult *gdstudio.LyricResult
		err := retryWithBackoffContext(enrichCtx, auxMaxRetries, auxRetryBaseWait, func() error {
			result, e := t.gdClient.ResolveLyricsContext(enrichCtx, payload.Source, lyricID)
			if e != nil {
				return e
			}
			lyricResult = result
			return nil
		}, isNotFoundError)
		if err != nil {
			t.logger.Warn("failed to resolve lyrics after retries", zap.Int("max_retries", auxMaxRetries), zap.Error(err))
		} else if lyricResult != nil {
			lyrics = lyricResult.Lyric
			translation = lyricResult.Translation
		}
	}

	if coverID != "" {
		job.PicID = coverID
	}
	if lyricID != "" {
		job.LyricID = lyricID
	}

	albumArtist, albumArtistSource := t.resolveAlbumArtist(job.Artist)
	job.AlbumArtist = albumArtist
	job.AlbumArtistSource = albumArtistSource

	// 构建元数据
	metadata := &model.TrackMetadata{
		Title:       firstNonEmptyString(job.Title, payload.TrackID),
		Artist:      job.Artist,
		AlbumArtist: albumArtist,
		Album:       job.Album,
		TrackNumber: job.TrackNumber,
		Year:        job.Year,
		CoverURL:    coverURL,
		CoverData:   coverData,
		Lyrics:      lyrics,
		Translation: translation,
		// Path-building fallbacks must never overwrite real tags from the source.
		TitleFallback:       strings.TrimSpace(job.Title) == "",
		AlbumArtistFallback: true,
	}
	if err := t.repo.UpdateLeased(job, payload.LeaseOwner); err != nil {
		return fmt.Errorf("failed to persist enriched metadata: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 写入标签
	if writeEmbeddedTags {
		writeCtx, cancel := context.WithTimeout(ctx, t.cfg.Worker.TagWriteTimeout)
		defer cancel()
		if err := t.writeRequiredTags(writeCtx, job.FilePath, metadata); err != nil {
			return err
		}
	}

	// A blank provider response is not an instruction to remove a sidecar.
	if strings.TrimSpace(lyrics) != "" {
		if err := t.tagger.WriteLyricFile(job.FilePath, lyrics); err != nil {
			t.logger.Warn("failed to write lyric file", zap.Error(err))
		}
	}

	return nil
}

func (t *DownloadTask) writeRequiredTags(ctx context.Context, filePath string, metadata *model.TrackMetadata) error {
	if err := t.tagger.WriteTagsContext(ctx, filePath, metadata); err != nil {
		return fmt.Errorf("failed to write tags: %w", err)
	}
	return nil
}

func applyGDMetadata(job *model.Job, metadata *gdstudio.MetadataResult) {
	if metadata == nil {
		return
	}
	if metadata.Title != "" {
		job.Title = metadata.Title
	}
	if metadata.Artist != "" {
		job.Artist = metadata.Artist
	}
	if metadata.Album != "" {
		job.Album = metadata.Album
	}
	if metadata.TrackNumber > 0 {
		job.TrackNumber = metadata.TrackNumber
	}
	if metadata.Year > 0 {
		job.Year = metadata.Year
	}
}

// stageMoving 阶段4：移动到目标目录
func (t *DownloadTask) stageMoving(ctx context.Context, payload *DownloadPayload) error {
	if timeout := t.cfg.Worker.MoveTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	job, err := t.repo.FindByID(payload.JobID)
	if err != nil {
		return err
	}
	target, err := t.buildTargetPath(job)
	if err != nil {
		return err
	}
	source := filepath.Clean(job.FilePath)
	ext := filepath.Ext(target)
	alternate := strings.TrimSuffix(target, ext) + " [" + sanitizeFilename(job.ID) + "]" + ext
	if source == target || source == alternate {
		// The last worker already committed this final path.
		if _, err := regularMoveFile(source); err != nil {
			return err
		}
		return t.cleanupCommittedMove(payload, source, &libraryMove{readyDir: moveDirectory(source), jobID: job.ID})
	}
	resumeAlternate, err := ownsPreparedMove(alternate, job.ID)
	if err != nil {
		return err
	}
	if resumeAlternate {
		target = alternate
	}
	move, err := t.publishLibraryMove(ctx, payload, source, target)
	if target != alternate && errors.Is(err, os.ErrExist) && (move == nil || !move.prepared) {
		target = alternate
		move, err = t.publishLibraryMove(ctx, payload, source, target)
	}
	if err != nil {
		return fmt.Errorf("publish library files: %w", err)
	}
	if err := t.cleanupCommittedMove(payload, target, move); err != nil {
		t.logger.Warn("failed to clean committed move", zap.String("job_id", job.ID), zap.Error(err))
	}
	t.logger.Info("file moved", zap.String("path", target))
	return nil
}

// Cleanup can race a retry, a second worker or a new reservation for the same
// filename. Re-read the manifest and the persisted path under the writer lock.
func (t *DownloadTask) cleanupCommittedMove(payload *DownloadPayload, target string, move *libraryMove) error {
	return t.repo.WithMoveLock(func(repo *repository.JobRepository) error {
		owned, err := ownsPreparedMove(target, payload.JobID)
		if err != nil || !owned {
			return err
		}
		job, err := repo.FindByID(payload.JobID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if retiredMoveOwner(job) {
			return move.releaseStaging()
		}
		if job.FilePath != target || job.LeaseOwner != payload.LeaseOwner || job.Status != model.JobStatusMoving {
			return nil
		}
		if len(move.files) > 0 {
			// Older jobs can retain a library path after the operator moves the
			// mount. Only files inside the private download directory are disposable.
			work, err := existingJobWorkDir(t.cfg.Storage.WorkDir, job.ID)
			if err != nil {
				return err
			}
			if work != "" && filepath.Dir(move.files[0].source) == work {
				return move.cleanup()
			}
		}
		return move.releaseStaging()
	})
}

func (t *DownloadTask) publishLibraryMove(ctx context.Context, payload *DownloadPayload, source, target string) (*libraryMove, error) {
	move, err := newLibraryMove(source, target, payload.JobID)
	if err != nil {
		return nil, err
	}
	err = move.prepare(ctx)
	if errors.Is(err, os.ErrExist) {
		// A worker may have exited after preparing a now-deleted job.
		var reclaimed bool
		reclaimErr := t.repo.WithMoveLock(func(repo *repository.JobRepository) error {
			staged, err := preparedMoveAt(target)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			owner, err := repo.FindByID(staged.jobID)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if !retiredMoveOwner(owner) {
				return nil
			}
			// Final tracks and sidecars are outside the reservation. A retired
			// job cannot finish publishing a partial set under its old lease.
			if err := staged.releaseStaging(); err != nil {
				return err
			}
			reclaimed = true
			return nil
		})
		if reclaimErr != nil {
			return move, reclaimErr
		}
		if reclaimed {
			err = move.prepare(ctx)
		}
	}
	if err != nil {
		return move, err
	}
	pending, verifyErr := move.pendingFiles(ctx)
	err = t.repo.WithMoveLock(func(repo *repository.JobRepository) error {
		job, err := repo.FindByID(payload.JobID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		// A cancelled or deleted job cannot resume. A paused or reclaimed
		// job still needs its private files, even when this worker lost its lease.
		if retiredMoveOwner(job) {
			owned, err := ownsPreparedMove(target, payload.JobID)
			if err != nil {
				return err
			}
			if owned {
				if err := move.releaseStaging(); err != nil {
					return errors.Join(repository.ErrLeaseLost, err)
				}
			}
			return repository.ErrLeaseLost
		}
		if job.LeaseOwner != payload.LeaseOwner || job.Status != model.JobStatusMoving || filepath.Clean(job.FilePath) != source {
			return repository.ErrLeaseLost
		}
		owned, err := ownsPreparedMove(target, payload.JobID)
		if err != nil {
			return err
		}
		if !owned {
			return repository.ErrLeaseLost
		}
		err = verifyErr
		if err == nil {
			err = move.publish(ctx, pending)
		}
		if err == nil {
			job.FilePath = target
			return repo.UpdateLeased(job, payload.LeaseOwner)
		}
		if errors.Is(err, os.ErrExist) && move.discardUnpublished() {
			move.prepared = false
		}
		return err
	})
	return move, err
}

func retiredMoveOwner(job *model.Job) bool {
	return job == nil || job.Status == model.JobStatusCancelled ||
		job.Status == model.JobStatusFailed || job.Status == model.JobStatusDone
}

// stageScanning 阶段5：触发 Navidrome 扫描
func (t *DownloadTask) stageScanning(ctx context.Context, payload *DownloadPayload) error {
	t.logger.Info("triggering navidrome scan", zap.String("job_id", payload.JobID))

	if err := t.naviClient.ScanAfterChange(ctx, t.cfg.Worker.ScanTimeout); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The file is already published. Report an unconfirmed scan without
		// making the user retry the download or exposing the authenticated URL.
		t.logger.Warn("navidrome scan not confirmed", zap.String("job_id", payload.JobID), zap.Error(err))
		return t.repo.UpdateStatus(payload.JobID, payload.LeaseOwner, model.JobStatusScanning, "file published, navidrome scan not confirmed")
	}
	return nil
}

func (t *DownloadTask) shouldLeaveForRecovery(ctx context.Context, err error) bool {
	return errors.Is(err, repository.ErrJobCancelled) ||
		errors.Is(err, repository.ErrJobPaused) ||
		errors.Is(err, repository.ErrLeaseLost) ||
		errors.Is(ctx.Err(), context.Canceled)
}

func (t *DownloadTask) handleContextStop(payload *DownloadPayload, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		if markErr := t.repo.MarkFailed(payload.JobID, payload.LeaseOwner, err); markErr != nil &&
			!errors.Is(markErr, repository.ErrJobCancelled) &&
			!errors.Is(markErr, repository.ErrLeaseLost) {
			t.logger.Warn("failed to mark timed out job as failed",
				zap.String("job_id", payload.JobID),
				zap.Error(markErr))
		}
	}
	return err
}

// buildTargetPath 构建目标路径
func (t *DownloadTask) buildTargetPath(job *model.Job) (string, error) {
	// 优先使用 AlbumArtist 作为目录名，保证同一专辑的歌曲在同一目录
	artistDir := firstNonEmptyString(job.AlbumArtist, job.Artist, "Unknown Artist")
	cleanArtist := sanitizeFilename(artistDir)
	cleanAlbum := sanitizeFilename(firstNonEmptyString(job.Album, "Unknown Album"))
	cleanTitle := sanitizeFilename(firstNonEmptyString(job.Title, job.TrackID, job.ID))

	ext := filepath.Ext(job.FilePath)
	filename := fmt.Sprintf("%02d - %s%s", job.TrackNumber, cleanTitle, ext)

	return t.cfg.Storage.LibraryPath(job.LibraryID, filepath.Join(cleanArtist, cleanAlbum, filename))
}

// retryWithBackoffContext 通用重试函数，支持指数退避和取消。
// skipRetry 可选回调：如果返回 true 则不再重试（如 404 not found）。
func retryWithBackoffContext(
	ctx context.Context,
	maxRetries int,
	baseWait time.Duration,
	fn func() error,
	skipRetry func(error) bool,
) error {
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		// 判断是否应跳过重试（不可恢复的错误）
		if skipRetry != nil && skipRetry(lastErr) {
			return lastErr
		}
		// 最后一次失败不再等待
		if attempt < maxRetries-1 {
			wait := baseWait * time.Duration(1<<uint(attempt)) // 1s, 2s, 4s ...
			if wait > auxMaxWait {
				wait = auxMaxWait
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return lastErr
}

// isNotFoundError 判断错误是否为资源不存在（不可恢复），不需要重试。
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := strings.ToLower(err.Error())
	return strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "empty or error response")
}

// sanitizeFilename 清理文件名
func sanitizeFilename(name string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
	clean = strings.TrimRight(strings.TrimSpace(clean), ". ")
	if clean == "" {
		return "_"
	}
	return clean
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

// resolveAlbumArtist 从曲目 Artist 中提取 Album Artist，不再依赖外部元数据服务。
func (t *DownloadTask) resolveAlbumArtist(artist string) (string, string) {
	artist = strings.TrimSpace(artist)
	fallback := extractFirstArtist(artist)
	if fallback != artist && fallback != "" {
		t.logger.Info("album artist fallback to first artist",
			zap.String("original", artist),
			zap.String("album_artist", fallback))
		return fallback, model.AlbumArtistSourceFallbackFirstArtist
	}

	// 如果 Artist 本身就是单人的，直接用
	return artist, model.AlbumArtistSourceFallbackArtist
}

func extractFirstArtist(artist string) string {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return ""
	}

	for _, sep := range []string{" / ", "/", ",", ";", "、"} {
		if idx := strings.Index(artist, sep); idx >= 0 {
			first := strings.TrimSpace(artist[:idx])
			if first != "" {
				return first
			}
		}
	}

	return artist
}
