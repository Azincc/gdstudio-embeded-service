package tagger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

// WriteTags 写入标签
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
