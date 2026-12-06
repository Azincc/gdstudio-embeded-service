package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type moveFile struct {
	source, target, stagedName string
}

type libraryMove struct {
	readyDir   string
	jobID      string
	owner      string
	files      []moveFile
	recovering bool
	prepared   bool
}

func regularMoveFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular file: %s", path)
	}
	return info, nil
}

func moveDirectory(target string) string {
	// Sidecars share one stem across audio formats. Only one job may publish
	// that stem at a time, including on a case-insensitive library mount.
	name := filepath.Base(target)
	key := sha256.Sum256([]byte(strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))))
	return filepath.Join(filepath.Dir(target), fmt.Sprintf(".embed-move-%x", key))
}

func ownsPreparedMove(target, jobID string) (bool, error) {
	data, err := readMoveManifest(moveDirectory(target))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return strings.HasPrefix(string(data), jobID+"\n"+filepath.Base(target)+"\n"), err
}

func readMoveManifest(dir string) ([]byte, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid move directory %s", dir)
	}
	path := filepath.Join(dir, "ready")
	info, err = regularMoveFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("missing move manifest in %s", dir)
	}
	if err != nil {
		return nil, err
	}
	if info.Size() > 1024 {
		return nil, fmt.Errorf("invalid move manifest %s", path)
	}
	return os.ReadFile(path)
}

func newLibraryMove(source, target, jobID string) (*libraryMove, error) {
	if _, err := regularMoveFile(source); err != nil {
		return nil, err
	}
	move := &libraryMove{
		readyDir: moveDirectory(target),
		jobID:    jobID,
		owner:    jobID + "\n" + filepath.Base(target),
		files:    []moveFile{{source, target, "audio.part"}},
	}
	for _, ext := range []string{".lrc", ".nfo"} {
		src := strings.TrimSuffix(source, filepath.Ext(source)) + ext
		dst := strings.TrimSuffix(target, filepath.Ext(target)) + ext
		if _, err := regularMoveFile(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		} else {
			move.files = append(move.files, moveFile{src, dst, ext[1:] + ".part"})
		}
	}
	return move, nil
}

func requireAbsent(path string) error {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("%s: %w", path, os.ErrExist)
	}
	return err
}

// Publish a complete staging directory on the destination filesystem before
// exposing any filenames to a scanner. A crash while copying only leaves a
// hidden temporary directory; a crash while publishing leaves a resumable set.
func (m *libraryMove) prepare(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	names := []string{m.owner}
	for _, file := range m.files {
		names = append(names, file.stagedName)
	}
	manifest := strings.Join(names, "\n")
	if data, err := readMoveManifest(m.readyDir); err == nil {
		if string(data) != manifest {
			if strings.HasPrefix(string(data), m.owner+"\n") {
				return fmt.Errorf("prepared move has different sidecars")
			}
			return fmt.Errorf("another move already reserved %s: %w", m.files[0].target, os.ErrExist)
		}
		m.recovering = true
		m.prepared = true
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, file := range m.files {
		if err := requireAbsent(file.target); err != nil {
			return err
		}
	}
	dir := filepath.Dir(m.readyDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := m.checkSiblings(); err != nil {
		return err
	}
	// Keep each invocation isolated from an expired writer, and discard only
	// this exact job/destination's inactive copies after the move commits.
	prefix := m.copyPrefix()
	tmp, err := os.MkdirTemp(dir, prefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, file := range m.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		staged := filepath.Join(tmp, file.stagedName)
		info, err := regularMoveFile(file.source)
		if err != nil {
			return err
		}
		// Private download files are 0600. Create a library-readable copy
		// without changing the permissions of the job's original.
		if info.Mode().Perm()&0044 == 0044 && os.Link(file.source, staged) == nil {
			continue
		}
		if err := copyMoveFile(ctx, file.source, staged, 0666); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "ready"), []byte(manifest), 0600); err != nil {
		return err
	}
	// Every ready directory contains its manifest, so rename cannot replace it.
	if err := os.Rename(tmp, m.readyDir); err != nil {
		// ENOTEMPTY on Linux and ACCESS_DENIED on Windows both occur when
		// another worker won the directory while we were copying.
		if info, statErr := os.Lstat(m.readyDir); statErr == nil && info.IsDir() {
			data, readErr := readMoveManifest(m.readyDir)
			if readErr == nil && string(data) == manifest {
				m.prepared = true
				m.recovering = true
				return nil
			}
			return fmt.Errorf("destination is already reserved: %w", os.ErrExist)
		}
		return err
	}
	m.prepared = true
	return nil
}

// Check the whole set before publishing. An existing destination is ours only
// when the job's prepared name was consumed and its contents still match the
// retained source, or a link-based publication stopped before unlinking it.
func (m *libraryMove) pendingFiles(ctx context.Context) ([]moveFile, error) {
	if err := m.checkSiblings(); err != nil {
		return nil, err
	}
	var pending []moveFile
	for _, file := range m.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		staged := filepath.Join(m.readyDir, file.stagedName)
		stageInfo, stageErr := regularMoveFile(staged)
		if stageErr != nil && !errors.Is(stageErr, os.ErrNotExist) {
			return nil, stageErr
		}
		if m.recovering && stageErr == nil {
			if err := verifyMoveContents(ctx, file.source, staged, stageInfo); err != nil {
				return nil, err
			}
		}
		destInfo, destErr := regularMoveFile(file.target)
		switch {
		case errors.Is(destErr, os.ErrNotExist) && stageErr == nil:
			pending = append(pending, file)
		case destErr != nil:
			return nil, destErr
		case stageErr == nil:
			if !os.SameFile(stageInfo, destInfo) {
				return nil, fmt.Errorf("%s: %w", file.target, os.ErrExist)
			}
		default:
			if err := verifyMoveContents(ctx, file.source, file.target, destInfo); err != nil {
				return nil, err
			}
		}
	}
	return pending, nil
}

func (m *libraryMove) publish(ctx context.Context, pending []moveFile) error {
	for _, file := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := renameNoReplace(filepath.Join(m.readyDir, file.stagedName), file.target); err != nil {
			return fmt.Errorf("%s: %w", file.target, err)
		}
	}
	return nil
}

// Another audio container with the same stem would inherit our .lrc/.nfo.
// Check after reserving the stem, also accounting for mixed-case extensions.
func (m *libraryMove) checkSiblings() error {
	entries, err := os.ReadDir(filepath.Dir(m.readyDir))
	if err != nil {
		return err
	}
	audio := filepath.Base(m.files[0].target)
	stem := strings.TrimSuffix(audio, filepath.Ext(audio))
	expected := make(map[string]bool, len(m.files))
	for _, file := range m.files {
		expected[filepath.Base(file.target)] = true
	}
	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)
		if expected[name] || !strings.EqualFold(strings.TrimSuffix(name, ext), stem) {
			continue
		}
		switch strings.ToLower(ext) {
		case ".mp3", ".flac", ".m4a", ".ogg", ".lrc", ".nfo":
			return fmt.Errorf("library name conflicts with %s: %w", name, os.ErrExist)
		}
	}
	return nil
}

func (m *libraryMove) cleanup() error {
	var errs []error
	for _, file := range m.files {
		errs = append(errs, os.Remove(file.source))
	}
	return errors.Join(append(errs, m.releaseStaging())...)
}

func (m *libraryMove) copyPrefix() string {
	// The album directory scopes this prefix to the move destination, even
	// when a reclaimed job has to switch from its preferred to alternate name.
	return fmt.Sprintf(".embed-copy-%x-", sha256.Sum256([]byte(m.jobID)))
}

func (m *libraryMove) releaseStaging() error {
	dir := filepath.Dir(m.readyDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	prefix := m.copyPrefix()
	errs := []error{m.removeReadyDir()}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, entry.Name())))
		}
	}
	return errors.Join(errs...)
}

// Detach the old reservation atomically before removing its contents. A new
// writer can reserve the original name as soon as the rename completes.
func (m *libraryMove) removeReadyDir() error {
	private, err := os.MkdirTemp(filepath.Dir(m.readyDir), m.copyPrefix())
	if err != nil {
		return err
	}
	err = os.Rename(m.readyDir, filepath.Join(private, "reservation"))
	return errors.Join(err, os.RemoveAll(private))
}

// Read the owner of a reservation and verify that the manifest's filename
// belongs to this stem before reclaiming its private staging directory.
func preparedMoveAt(target string) (*libraryMove, error) {
	dir := moveDirectory(target)
	data, err := readMoveManifest(dir)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 3 || len(lines) > 5 || lines[0] == "" || !filepath.IsLocal(lines[1]) ||
		filepath.Base(lines[1]) != lines[1] || lines[2] != "audio.part" {
		return nil, fmt.Errorf("invalid move manifest in %s", dir)
	}
	for i, part := range lines[3:] {
		if (part != "lrc.part" && part != "nfo.part") || (i == 1 && (lines[3] != "lrc.part" || part != "nfo.part")) {
			return nil, fmt.Errorf("invalid sidecars in %s", dir)
		}
	}
	audio := filepath.Join(filepath.Dir(dir), lines[1])
	if moveDirectory(audio) != dir {
		return nil, fmt.Errorf("unexpected move destination in %s", dir)
	}
	return &libraryMove{jobID: lines[0], readyDir: dir, prepared: true}, nil
}

// After a collision, the alternate name is safe only if no name in this set
// was published. An interrupted partial set stays reserved for recovery.
func (m *libraryMove) discardUnpublished() bool {
	if !m.prepared {
		return true
	}
	for _, file := range m.files {
		info, err := regularMoveFile(filepath.Join(m.readyDir, file.stagedName))
		if err != nil {
			return false
		}
		target, err := os.Lstat(file.target)
		if (err == nil && os.SameFile(info, target)) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			return false
		}
	}
	return m.removeReadyDir() == nil
}

// Bypass io.Copy's whole-file kernel fast path so a large cross-volume copy
// observes the move timeout and cancellation between buffered reads.
type moveReader struct {
	ctx  context.Context
	file *os.File
}

func (r moveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(p)
}

func copyForMove(ctx context.Context, src, staged string) error {
	return copyMoveFile(ctx, src, staged, 0600)
}

func copyMoveFile(ctx context.Context, src, staged string, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, moveReader{ctx, in})
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return errors.Join(err, os.Remove(staged))
	}
	return nil
}

func verifyMoveContents(ctx context.Context, src, dst string, destInfo os.FileInfo) error {
	srcInfo, err := regularMoveFile(src)
	if err != nil {
		return err
	}
	if os.SameFile(srcInfo, destInfo) {
		return nil
	}
	digest := func(path string) ([]byte, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		hash := sha256.New()
		_, err = io.Copy(hash, moveReader{ctx, f})
		return hash.Sum(nil), err
	}
	if srcInfo.Size() == destInfo.Size() {
		source, err := digest(src)
		if err != nil {
			return err
		}
		target, err := digest(dst)
		if err != nil {
			return err
		}
		if bytes.Equal(source, target) {
			return nil
		}
	}
	return fmt.Errorf("file no longer matches this job: %s", dst)
}

func publishByLink(source, target string) error {
	if err := os.Link(source, target); err != nil {
		return err
	}
	return os.Remove(source)
}
