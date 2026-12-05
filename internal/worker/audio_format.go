package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Read past any ID3 header. An ID3 prefix alone does not identify an MP3 stream.
func audioExtension(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var header [12]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return "", fmt.Errorf("read audio header: %w", err)
	}
	if string(header[:3]) == "ID3" {
		var tagSize int64
		for _, b := range header[6:10] {
			if b >= 128 {
				return "", fmt.Errorf("invalid ID3 tag size")
			}
			tagSize = tagSize<<7 | int64(b)
		}
		offset := 10 + tagSize
		if header[3] == 4 && header[5]&0x10 != 0 {
			offset += 10 // ID3v2.4 footer
		}
		if _, err := file.ReadAt(header[:], offset); err != nil {
			return "", fmt.Errorf("read audio header after ID3: %w", err)
		}
	}
	switch {
	case string(header[:4]) == "fLaC":
		return ".flac", nil
	case string(header[:4]) == "OggS":
		return ".ogg", nil
	case string(header[4:8]) == "ftyp":
		return ".m4a", nil
	case header[0] == 0xff && header[1]&0xe0 == 0xe0 && header[1]&0x18 != 0x08 &&
		header[1]&0x06 != 0 && header[2]&0xf0 != 0xf0 && header[2]&0x0c != 0x0c:
		return ".mp3", nil
	default:
		return "", fmt.Errorf("unrecognized audio container")
	}
}

func identifyStagedAudio(ctx context.Context, path string) (string, error) {
	ext, err := audioExtension(path)
	if err != nil {
		return "", err
	}
	current := filepath.Ext(path)
	if strings.EqualFold(ext, current) {
		return path, nil
	}
	actual := strings.TrimSuffix(path, current) + ext
	// Keep the database's current path readable until the worker commits the new
	// path. Only this job can see the corrected copy until it reaches the library.
	if err := os.Remove(actual); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Link(path, actual); err == nil {
		return actual, nil
	}
	if err := copyForMove(ctx, path, actual); err != nil {
		return "", err
	}
	return actual, nil
}
