package tagger

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
)

//go:embed container_tags.py
var containerTagScript string

func runContainerTags(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	command := "python3"
	if runtime.GOOS == "windows" {
		command = "python"
	}
	python, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("Python 3 and mutagen are required to tag M4A/OGG: %w", err)
	}
	cmd := exec.CommandContext(ctx, python, append([]string{"-I", "-c", containerTagScript}, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("M4A/OGG metadata: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func ReadContainerTags(ctx context.Context, path string) (model.EditableMetadata, error) {
	var metadata model.EditableMetadata
	out, err := runContainerTags(ctx, nil, "read", path)
	if err == nil {
		err = json.Unmarshal(out, &metadata)
	}
	return metadata, err
}

func writeContainerTags(ctx context.Context, path string, metadata *model.TrackMetadata) error {
	payload, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	// Mutagen can resize MP4 atoms and Ogg pages. Only publish a complete
	// updated copy so cancellation cannot leave a partially rewritten track.
	f, err := os.CreateTemp(filepath.Dir(path), ".embed-tags-*")
	if err != nil {
		return err
	}
	staged := f.Name()
	defer os.Remove(staged)
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := runContainerTags(ctx, payload, "write", path, staged); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(staged, path)
}
