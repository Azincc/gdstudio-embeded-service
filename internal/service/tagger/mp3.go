package tagger

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

	// 设置 ID3v2 版本为 v2.4
	tag.SetVersion(4)

	setText := func(id, value string) {
		tag.DeleteFrames(id)
		if value = strings.TrimSpace(value); value != "" {
			tag.AddTextFrame(id, tag.DefaultEncoding(), value)
		}
	}
	number := func(n int) string {
		if n > 0 {
			return strconv.Itoa(n)
		}
		return ""
	}
	setText("TIT2", metadata.Title)
	setText("TALB", metadata.Album)
	setText("TPE1", encodeID3v24MultiValueText(metadata.Artist))
	setText("TPE2", encodeID3v24MultiValueText(metadata.AlbumArtist))
	setText("TRCK", number(metadata.TrackNumber))
	setText("TPOS", number(metadata.DiscNumber))
	// ID3v2.4 stores recording dates in TDRC, replacing these ID3v2.3 frames.
	for _, id := range []string{"TYER", "TDAT", "TIME", "TRDA"} {
		tag.DeleteFrames(id)
	}
	date := strings.TrimSpace(metadata.Date)
	if date == "" {
		date = number(metadata.Year)
	}
	setText("TDRC", date)
	setText("TCON", metadata.Genre)
	setText("TCOM", metadata.Composer)
	setText("TPUB", metadata.Label)

	tag.DeleteFrames("COMM")
	if metadata.Comment != "" {
		tag.AddCommentFrame(id3v2.CommentFrame{
			Encoding:    id3v2.EncodingUTF8,
			Language:    "eng",
			Description: "Comment",
			Text:        metadata.Comment,
		})
	}

	// Only the translation belongs to this writer. Other TXXX frames may carry
	// ReplayGain values, MusicBrainz identifiers or other library metadata.
	userText := slices.Clone(tag.GetFrames("TXXX"))
	tag.DeleteFrames("TXXX")
	for _, frame := range userText {
		if f, ok := frame.(id3v2.UserDefinedTextFrame); !ok || !strings.EqualFold(f.Description, "Lyrics Translation") {
			tag.AddFrame("TXXX", frame)
		}
	}
	if metadata.Translation != "" {
		tag.AddUserDefinedTextFrame(id3v2.UserDefinedTextFrame{
			Encoding:    id3v2.EncodingUTF8,
			Description: "Lyrics Translation",
			Value:       metadata.Translation,
		})
	}

	// 写入封面
	if len(metadata.CoverData) > 0 {
		mimeType := mimetype.Detect(metadata.CoverData).String()
		if !strings.HasPrefix(mimeType, "image/") {
			return fmt.Errorf("invalid cover image: detected %s", mimeType)
		}
		tag.DeleteFrames(tag.CommonID("Attached picture"))
		pic := id3v2.PictureFrame{
			Encoding:    id3v2.EncodingUTF8,
			MimeType:    mimeType,
			PictureType: id3v2.PTFrontCover,
			Description: "Cover",
			Picture:     metadata.CoverData,
		}
		tag.AddAttachedPicture(pic)
		t.logger.Debug("attached cover", zap.Int("size", len(metadata.CoverData)))
	}

	// 写入歌词
	tag.DeleteFrames("USLT")
	if strings.TrimSpace(metadata.Lyrics) != "" {
		lyricFrame := id3v2.UnsynchronisedLyricsFrame{
			Encoding:          id3v2.EncodingUTF8,
			Language:          "eng",
			ContentDescriptor: "Lyrics",
			Lyrics:            metadata.Lyrics,
		}
		tag.AddUnsynchronisedLyricsFrame(lyricFrame)
		t.logger.Debug("attached lyrics", zap.Int("length", len(metadata.Lyrics)))
	}

	// 保存标签
	if err := tag.Save(); err != nil {
		return fmt.Errorf("failed to save tags: %w", err)
	}

	t.logger.Info("MP3 tags written successfully", zap.String("file", filePath))
	return nil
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
