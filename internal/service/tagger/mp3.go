package tagger

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
	id3v2 "github.com/bogem/id3v2/v2"
	"github.com/gabriel-vasile/mimetype"
	"go.uber.org/zap"
)

// WriteMP3TagsWithID3v2 使用 id3v2 库写入 MP3 标签
func (t *Tagger) WriteMP3TagsWithID3v2(filePath string, metadata *model.TrackMetadata) error {
	t.logger.Info("writing MP3 tags with id3v2",
		zap.String("file", filePath),
		zap.String("title", metadata.Title))

	// 打开 MP3 文件
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: true})
	if err != nil {
		return fmt.Errorf("failed to open mp3 file: %w", err)
	}
	defer tag.Close()

	// New tags default to v2.4. Do not relabel existing v2.3 frames as v2.4:
	// e.g. leaving TYER/TDAT in a v2.4 tag makes its date invisible to players.
	encoding := id3v2.EncodingUTF8
	artistValue := encodeID3v24MultiValueText
	if tag.Version() == 3 {
		encoding = id3v2.EncodingUTF16
		artistValue = func(raw string) string { return raw } // v2.3 has no NUL-separated text values
	}
	setText := func(id, field, value string) {
		if value, update := textUpdate(metadata, field, strings.TrimSpace(value)); update {
			tag.DeleteFrames(id)
			if value != "" {
				tag.AddTextFrame(id, encoding, value)
			}
		}
	}
	if !metadata.TitleFallback || strings.TrimSpace(tag.Title()) == "" {
		setText("TIT2", "title", metadata.Title)
	}
	setText("TALB", "album", metadata.Album)
	setText("TPE1", "artist", artistValue(metadata.Artist))
	if !metadata.AlbumArtistFallback || metadata.ClearFields.Has("albumArtist") || strings.TrimSpace(tag.GetTextFrame("TPE2").Text) == "" {
		setText("TPE2", "albumArtist", artistValue(metadata.AlbumArtist))
	}
	setText("TRCK", "trackNumber", tagNumber(metadata.TrackNumber))
	setText("TPOS", "discNumber", tagNumber(metadata.DiscNumber))
	if date, update := dateUpdate(metadata, tag.GetTextFrame("TDRC").Text, tag.GetTextFrame("TYER").Text); update {
		writeID3Date(tag, encoding, date)
	}
	setText("TCON", "genre", metadata.Genre)
	setText("TCOM", "composer", metadata.Composer)
	setText("TPUB", "label", metadata.Label)

	if comment, update := textUpdate(metadata, "comment", metadata.Comment); update {
		tag.DeleteFrames("COMM")
		if comment != "" {
			tag.AddCommentFrame(id3v2.CommentFrame{
				Encoding: encoding, Language: "eng", Description: "Comment", Text: comment,
			})
		}
	}

	if translation, update := textUpdate(metadata, "translation", metadata.Translation); update {
		// Other TXXX descriptors may carry ReplayGain or MusicBrainz IDs.
		userText := slices.Clone(tag.GetFrames("TXXX"))
		tag.DeleteFrames("TXXX")
		for _, frame := range userText {
			if f, ok := frame.(id3v2.UserDefinedTextFrame); !ok || !strings.EqualFold(f.Description, "Lyrics Translation") {
				tag.AddFrame("TXXX", frame)
			}
		}
		if translation != "" {
			tag.AddUserDefinedTextFrame(id3v2.UserDefinedTextFrame{
				Encoding: encoding, Description: "Lyrics Translation", Value: translation,
			})
		}
	}

	// 写入封面
	if len(metadata.CoverData) > 0 {
		mimeType := mimetype.Detect(metadata.CoverData).String()
		if !strings.HasPrefix(mimeType, "image/") {
			return fmt.Errorf("invalid cover image: detected %s", mimeType)
		}
		frameID := tag.CommonID("Attached picture")
		existing := slices.Clone(tag.GetFrames(frameID))
		tag.DeleteFrames(frameID)
		pic := id3v2.PictureFrame{
			Encoding:    encoding,
			MimeType:    mimeType,
			PictureType: id3v2.PTFrontCover,
			Description: "Cover",
			Picture:     metadata.CoverData,
		}
		tag.AddAttachedPicture(pic)
		for _, frame := range existing {
			if old, ok := frame.(id3v2.PictureFrame); !ok || (old.PictureType != id3v2.PTFrontCover && old.PictureType != id3v2.PTOther) {
				tag.AddFrame(frameID, frame)
			}
		}
		t.logger.Debug("attached cover", zap.Int("size", len(metadata.CoverData)))
	}

	// 写入歌词
	if lyrics, update := textUpdate(metadata, "lyrics", metadata.Lyrics); update {
		tag.DeleteFrames("USLT")
		if lyrics != "" {
			tag.AddUnsynchronisedLyricsFrame(id3v2.UnsynchronisedLyricsFrame{
				Encoding: encoding, Language: "eng", ContentDescriptor: "Lyrics", Lyrics: lyrics,
			})
			t.logger.Debug("attached lyrics", zap.Int("length", len(lyrics)))
		}
	}

	// 保存标签
	if err := tag.Save(); err != nil {
		return fmt.Errorf("failed to save tags: %w", err)
	}

	t.logger.Info("MP3 tags written successfully", zap.String("file", filePath))
	return nil
}

// The editor can change only the year. When it changes, the old day/month and
// time frames must not survive under the new year. With an unchanged year,
// dateUpdate skips this function, preserving the complete original date.
func writeID3Date(tag *id3v2.Tag, encoding id3v2.Encoding, date string) {
	for _, id := range []string{"TDRC", "TYER", "TDAT", "TIME", "TRDA"} {
		tag.DeleteFrames(id)
	}
	if date == "" {
		return
	}
	if tag.Version() == 4 {
		tag.AddTextFrame("TDRC", encoding, date)
		return
	}
	// TYER holds only the year in v2.3. Retain an explicitly supplied free-
	// form or high-precision recording date in its native TRDA text frame.
	year := tagNumber(model.RecordingYear(date))
	if year != "" {
		tag.AddTextFrame("TYER", encoding, year)
	}
	if date != year {
		tag.AddTextFrame("TRDA", encoding, date)
	}
}

// WriteCoverToFile 将封面保存为独立文件
func (t *Tagger) WriteCoverToFile(audioPath string, coverData []byte) error {
	if len(coverData) == 0 {
		return nil
	}

	coverPath := audioPath[:len(audioPath)-len(filepath.Ext(audioPath))] + ".jpg"
	if err := os.WriteFile(coverPath, coverData, 0644); err != nil {
		return fmt.Errorf("failed to write cover file: %w", err)
	}

	t.logger.Debug("wrote cover file", zap.String("path", coverPath))
	return nil
}
