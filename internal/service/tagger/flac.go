package tagger

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"go.uber.org/zap"
)

// writeFLACTags 使用 metaflac 写入 FLAC VorbisComment/PICTURE。
func (t *Tagger) writeFLACTags(ctx context.Context, filePath string, metadata *model.TrackMetadata) error {
	if _, err := exec.LookPath("metaflac"); err != nil {
		return fmt.Errorf("metaflac not found, cannot write FLAC tags: %w", err)
	}

	// Read only the fields needed to compare a year or fill a download
	// fallback. All other Vorbis comments can be merged in place.
	var show []string
	if metadata.Year > 0 && strings.TrimSpace(metadata.Date) == "" && !metadata.ClearFields.Has("year") {
		show = append(show, "--show-tag=DATE", "--show-tag=YEAR")
	}
	if metadata.TitleFallback && metadata.Title != "" {
		show = append(show, "--show-tag=TITLE")
	}
	if metadata.AlbumArtistFallback && metadata.AlbumArtist != "" && !metadata.ClearFields.Has("albumArtist") {
		show = append(show, "--show-tag=ALBUMARTIST", "--show-tag=ALBUMARTISTS")
	}
	current := map[string]string{}
	if len(show) != 0 {
		out, err := exec.CommandContext(ctx, "metaflac", append(show, filePath)...).Output()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read existing FLAC tags: %w", err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				key = strings.ToUpper(key)
				if current[key] == "" {
					current[key] = strings.TrimSpace(value)
				}
			}
		}
	}
	if args := flacTagUpdates(metadata, current); len(args) != 0 {
		if err := t.runMetaflac(ctx, append(args, filePath)...); err != nil {
			return err
		}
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

func flacTagUpdates(metadata *model.TrackMetadata, current map[string]string) []string {
	var args []string
	replace := func(key, value string) {
		args = append(args, "--remove-tag="+key)
		if value != "" {
			args = append(args, "--set-tag="+key+"="+value)
		}
	}
	setText := func(key, field, value string) {
		if value, update := textUpdate(metadata, field, strings.TrimSpace(value)); update {
			replace(key, value)
		}
	}
	setArtist := func(key, field, raw string) {
		if value, update := textUpdate(metadata, field, strings.TrimSpace(raw)); update {
			replace(key, value)
			replace(key+"S", "")
			args = appendVorbisMultiValueTags(args, key+"S", value)
		}
	}
	if !metadata.TitleFallback || current["TITLE"] == "" {
		setText("TITLE", "title", metadata.Title)
	}
	setArtist("ARTIST", "artist", metadata.Artist)
	if !metadata.AlbumArtistFallback || metadata.ClearFields.Has("albumArtist") || (current["ALBUMARTIST"] == "" && current["ALBUMARTISTS"] == "") {
		setArtist("ALBUMARTIST", "albumArtist", metadata.AlbumArtist)
	}
	setText("ALBUM", "album", metadata.Album)
	setText("TRACKNUMBER", "trackNumber", tagNumber(metadata.TrackNumber))
	setText("DISCNUMBER", "discNumber", tagNumber(metadata.DiscNumber))
	if date, update := dateUpdate(metadata, current["DATE"], current["YEAR"]); update {
		replace("DATE", date)
		replace("YEAR", "")
	}
	setText("GENRE", "genre", metadata.Genre)
	setText("COMPOSER", "composer", metadata.Composer)
	setText("LABEL", "label", metadata.Label)
	setText("COMMENT", "comment", metadata.Comment)
	setText("LYRICS", "lyrics", metadata.Lyrics)
	setText("LYRICS_TRANSLATED", "translation", metadata.Translation)
	return args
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
