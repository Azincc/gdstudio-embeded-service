package tagger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

// Tagger 音频标签写入器
type Tagger struct {
	logger *zap.Logger
}

// NewTagger 创建标签写入器
func NewTagger(logger *zap.Logger) *Tagger {
	return &Tagger{
		logger: logger,
	}
}

// A field update distinguishes replacing, explicitly clearing ("", true), and
// leaving intact ("", false). Never reconstruct untouched fields from the
// display model: tags may contain multiple languages, descriptors or values.
func textUpdate(metadata *model.TrackMetadata, field, value string) (string, bool) {
	if metadata.ClearFields.Has(field) {
		return "", true
	}
	return value, strings.TrimSpace(value) != ""
}

func tagNumber(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// A year-only form value must not replace an existing date in that year.
func dateUpdate(metadata *model.TrackMetadata, current ...string) (string, bool) {
	if metadata.ClearFields.Has("year") {
		return "", true
	}
	if date := strings.TrimSpace(metadata.Date); date != "" {
		return date, true
	}
	if metadata.Year <= 0 || metadata.Year == model.RecordingYear(current...) {
		return "", false
	}
	return tagNumber(metadata.Year), true
}

// WriteTags merges supplied metadata into the file. Empty or zero fields without
// an explicit clear are not writes; this is also the default for download jobs.
func (t *Tagger) WriteTags(filePath string, metadata *model.TrackMetadata) error {
	return t.WriteTagsContext(context.Background(), filePath, metadata)
}

func (t *Tagger) WriteTagsContext(ctx context.Context, filePath string, metadata *model.TrackMetadata) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ext := strings.ToLower(filepath.Ext(filePath))

	t.logger.Info("writing tags",
		zap.String("file", filePath),
		zap.String("extension", ext),
		zap.String("title", metadata.Title),
		zap.String("artist", metadata.Artist))

	switch ext {
	case ".mp3":
		return t.WriteMP3TagsWithID3v2(filePath, metadata)
	case ".flac":
		return t.writeFLACTags(ctx, filePath, metadata)
	case ".m4a", ".ogg":
		return writeContainerTags(ctx, filePath, metadata)
	default:
		return fmt.Errorf("unsupported file format: %s", ext)
	}
}

// WriteLyricFile 同步 .lrc 歌词文件，清空歌词时删除已有文件。
func (t *Tagger) WriteLyricFile(audioPath string, lyrics string) error {
	lrcPath := strings.TrimSuffix(audioPath, filepath.Ext(audioPath)) + ".lrc"
	if strings.TrimSpace(lyrics) == "" {
		if err := os.Remove(lrcPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove lyric file: %w", err)
		}
		return nil
	}

	if err := os.WriteFile(lrcPath, []byte(lyrics), 0644); err != nil {
		return fmt.Errorf("failed to write lyric file: %w", err)
	}

	t.logger.Info("wrote lyric file", zap.String("path", lrcPath))
	return nil
}
