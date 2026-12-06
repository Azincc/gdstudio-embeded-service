package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type LibraryConfig struct {
	ID       string `mapstructure:"id"`
	MusicDir string `mapstructure:"music_dir"`
}

func (s StorageConfig) validateLibraries() error {
	seen := map[string]bool{"default": true}
	for _, library := range s.Libraries {
		if library.ID == "" || strings.TrimSpace(library.ID) != library.ID || seen[library.ID] {
			return fmt.Errorf("storage.libraries: invalid or duplicate library id %q (default is reserved)", library.ID)
		}
		if !filepath.IsAbs(library.MusicDir) {
			return fmt.Errorf("storage.libraries: music_dir for %q must be an absolute path", library.ID)
		}
		seen[library.ID] = true
	}
	return nil
}

// LibraryDir selects the deployment-defined root. Older metadata jobs omitted the ID.
func (s StorageConfig) LibraryDir(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "default" {
		if strings.TrimSpace(s.MusicDir) == "" {
			return "", fmt.Errorf("storage.music_dir is empty")
		}
		return filepath.Clean(s.MusicDir), nil
	}
	for _, library := range s.Libraries {
		if library.ID == id {
			return filepath.Clean(library.MusicDir), nil
		}
	}
	return "", fmt.Errorf("unknown library_id %q", id)
}

// LibraryPath accepts Navidrome's relative or absolute paths and allows new
// download destinations. Existing links must resolve within the selected root.
func (s StorageConfig) LibraryPath(id, path string) (string, error) {
	dir, err := s.LibraryDir(id)
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("song path is empty")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, filepath.FromSlash(path))
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		// Navidrome may report a canonical absolute path for a symlinked mount.
		realRoot, resolveErr := filepath.EvalSymlinks(root)
		if resolveErr != nil {
			return "", fmt.Errorf("song path escapes music dir")
		}
		rel, err = filepath.Rel(realRoot, path)
	}
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", fmt.Errorf("song path escapes music dir")
	}
	current := root
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			actual, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			realRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				return "", err
			}
			relTarget, err := filepath.Rel(realRoot, actual)
			if err != nil || !filepath.IsLocal(relTarget) {
				return "", fmt.Errorf("song path escapes music dir")
			}
		}
	}
	return filepath.Join(root, rel), nil
}
