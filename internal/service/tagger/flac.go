package tagger

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

// writeFLACTags 使用 metaflac 写入 FLAC VorbisComment/PICTURE。
func (t *Tagger) writeFLACTags(ctx context.Context, filePath string, metadata *model.TrackMetadata) error {
	if _, err := exec.LookPath("metaflac"); err != nil {
		return fmt.Errorf("metaflac not found, cannot write FLAC tags: %w", err)
	}

	// 先删除当前任务可能覆盖的标签，避免重复值堆积。
	args := []string{
		"--remove-tag=TITLE",
		"--remove-tag=ARTIST",
		"--remove-tag=ARTISTS",
		"--remove-tag=ALBUMARTIST",
		"--remove-tag=ALBUMARTISTS",
		"--remove-tag=ALBUM",
		"--remove-tag=TRACKNUMBER",
		"--remove-tag=DISCNUMBER",
		"--remove-tag=DATE",
		"--remove-tag=YEAR",
		"--remove-tag=GENRE",
		"--remove-tag=COMPOSER",
		"--remove-tag=LABEL",
		"--remove-tag=COMMENT",
		"--remove-tag=LYRICS",
		"--remove-tag=LYRICS_TRANSLATED",
	}

	addTag := func(key, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		args = append(args, "--set-tag="+key+"="+value)
	}

	addTag("TITLE", metadata.Title)
	addTag("ARTIST", metadata.Artist)
	args = appendVorbisMultiValueTags(args, "ARTISTS", metadata.Artist)
	addTag("ALBUMARTIST", metadata.AlbumArtist)
	args = appendVorbisMultiValueTags(args, "ALBUMARTISTS", metadata.AlbumArtist)
	addTag("ALBUM", metadata.Album)
	if metadata.TrackNumber > 0 {
		addTag("TRACKNUMBER", strconv.Itoa(metadata.TrackNumber))
	}
	if metadata.DiscNumber > 0 {
		addTag("DISCNUMBER", strconv.Itoa(metadata.DiscNumber))
	}
	if metadata.Date != "" {
		addTag("DATE", metadata.Date)
	} else if metadata.Year > 0 {
		addTag("DATE", strconv.Itoa(metadata.Year))
	}
	addTag("GENRE", metadata.Genre)
	addTag("COMPOSER", metadata.Composer)
	addTag("LABEL", metadata.Label)
	addTag("COMMENT", metadata.Comment)
	addTag("LYRICS", metadata.Lyrics)
	addTag("LYRICS_TRANSLATED", metadata.Translation)

	if err := t.runMetaflac(ctx, append(args, filePath)...); err != nil {
		return err
	}

	if len(metadata.CoverData) > 0 {
		coverFile, err := os.CreateTemp("", "embed-cover-*.img")
		if err != nil {
			return fmt.Errorf("create temp cover file failed: %w", err)
		}
		coverPath := coverFile.Name()
		defer os.Remove(coverPath)

		if _, err := coverFile.Write(metadata.CoverData); err != nil {
			coverFile.Close()
			return fmt.Errorf("write temp cover file failed: %w", err)
		}
		if err := coverFile.Close(); err != nil {
			return fmt.Errorf("close temp cover file failed: %w", err)
		}

		// 清理旧封面并写入新封面。
		if err := t.runMetaflac(ctx, "--remove", "--block-type=PICTURE", filePath); err != nil {
			return err
		}
		if err := t.runMetaflac(ctx, "--import-picture-from="+coverPath, filePath); err != nil {
			return err
		}
	}

	t.logger.Info("FLAC tags written successfully",
		zap.String("file", filePath),
		zap.Bool("has_cover", len(metadata.CoverData) > 0),
		zap.Bool("has_lyrics", metadata.Lyrics != ""))

	return nil
}

func (t *Tagger) runMetaflac(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "metaflac", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return fmt.Errorf("metaflac %s failed: %w", strings.Join(args, " "), err)
		}
		return fmt.Errorf("metaflac %s failed: %w: %s", strings.Join(args, " "), err, msg)
	}
	return nil
}
