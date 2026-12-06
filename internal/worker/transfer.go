package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type transferProgress func(completed, total, bytesPerSecond int64) error

// The checkpoint lives beside the private partial file. Never store a signed CDN URL.
type resumeCheckpoint struct {
	Resource  string
	Request   string
	Effective string
	Validator string
	Total     int64
	SplitFrom int64 `json:",omitempty"`
	ChunkSize int64 `json:",omitempty"`
}

func resourceID(u *url.URL) string {
	// Signed query parameters commonly change when stageResolve renews a link.
	// An If-Range validator also has to match before bytes can be appended.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(u.Scheme+"://"+u.Host+u.EscapedPath())))
}

func representationValidator(h http.Header) string {
	if tag := h.Get("ETag"); len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' {
		return tag
	}
	// A Last-Modified date is a strong validator only when the origin's Date
	// indicates it could not have been modified twice within the same second.
	modified, err := http.ParseTime(h.Get("Last-Modified"))
	date, dateErr := http.ParseTime(h.Get("Date"))
	if err == nil && dateErr == nil && date.Sub(modified) >= time.Minute {
		return h.Get("Last-Modified")
	}
	return ""
}

func (s resumeCheckpoint) matches(h http.Header, requireValidator bool) bool {
	name := "Last-Modified"
	if strings.HasPrefix(s.Validator, "\"") {
		name = "ETag"
	}
	actual := h.Get(name)
	// A valid 206 response to If-Range may omit representation headers. A 416
	// is not proof of identity, so it must explicitly supply the saved validator.
	return s.Validator != "" && (actual == s.Validator || (!requireValidator && actual == ""))
}

func loadCheckpoint(part string) (resumeCheckpoint, int64, error) {
	info, err := os.Stat(part)
	if errors.Is(err, os.ErrNotExist) {
		return resumeCheckpoint{}, 0, nil
	}
	if err != nil {
		return resumeCheckpoint{}, 0, err
	}
	data, err := os.ReadFile(part + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return resumeCheckpoint{}, 0, nil
	}
	if err != nil {
		return resumeCheckpoint{}, 0, err
	}
	var saved resumeCheckpoint
	if json.Unmarshal(data, &saved) != nil || saved.Validator == "" ||
		(saved.Total > 0 && info.Size() > saved.Total) {
		return resumeCheckpoint{}, 0, nil
	}
	return saved, info.Size(), nil
}

// downloadAudio returns only after a complete representation is published to dest.
// A failed or interrupted response leaves the last verified prefix in dest.part.
func downloadAudio(ctx context.Context, client *http.Client, source, dest string, progress transferProgress) (int64, error) {
	part := dest + ".part"
	saved, offset, err := loadCheckpoint(part)
	if err != nil {
		return 0, err
	}
	allowParallel := true
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return 0, err
		}
		key := resourceID(req.URL)
		requestID := fmt.Sprintf("%x", sha256.Sum256([]byte(req.URL.String())))
		newURL := saved.Request != requestID
		if saved.Resource != key || (newURL && !strings.HasPrefix(saved.Validator, "\"")) {
			offset = 0
		}
		req.Header.Set("Accept-Encoding", "identity")
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			req.Header.Set("If-Range", saved.Validator)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		effective := resourceID(resp.Request.URL)

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
			resp.Body.Close()
			size, found := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes */")
			complete := found && saved.Effective == effective && size == strconv.FormatInt(offset, 10) &&
				(saved.Total <= 0 || offset == saved.Total) && saved.matches(resp.Header, true)
			if complete {
				return finishTransfer(part, dest, offset, progress)
			}
			// The old representation or offset no longer exists.
			offset = 0
			continue
		}

		total := max(int64(0), resp.ContentLength)
		expected := resp.ContentLength
		switch resp.StatusCode {
		case http.StatusOK:
			// Either this is a fresh transfer, or the server ignored Range / rejected If-Range.
			offset = 0
		case http.StatusPartialContent:
			start, end, length, valid := byteRange(resp.Header.Get("Content-Range"))
			valid = valid && start == offset && (resp.ContentLength < 0 || resp.ContentLength == end-start+1)
			if offset > 0 {
				valid = valid && saved.Effective == effective &&
					(saved.Total <= 0 || saved.Total == length) && saved.matches(resp.Header, newURL)
			}
			if !valid {
				resp.Body.Close()
				if offset > 0 {
					offset = 0
					continue
				}
				return 0, errors.New("invalid audio Content-Range")
			}
			total, expected = length, end-start+1
		default:
			resp.Body.Close()
			return 0, fmt.Errorf("audio download returned HTTP %d", resp.StatusCode)
		}

		if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
			resp.Body.Close()
			return 0, fmt.Errorf("unsupported audio content encoding %q", encoding)
		}
		previous := saved
		// Keep already downloaded ranges only when this response confirms their
		// exact representation, including when a resumed first segment is empty.
		sameSplit := saved.ChunkSize > 0 && saved.Total == total && saved.Resource == key &&
			saved.Effective == effective && saved.matches(resp.Header, true)
		if offset == 0 && !sameSplit {
			saved = resumeCheckpoint{Resource: key, Request: requestID, Effective: effective, Validator: representationValidator(resp.Header), Total: total}
		}
		if allowParallel && (previous.ChunkSize == 0 || sameSplit || offset == 0) &&
			canUseParallel(resp, saved, offset, total, expected) {
			release, enabled := startParallel(ctx, sameSplit)
			if enabled {
				if !sameSplit {
					if err := progress(offset, total, 0); err != nil {
						resp.Body.Close()
						release()
						return 0, err
					}
					if err := removeRangeParts(part); err != nil {
						resp.Body.Close()
						release()
						return 0, err
					}
					saved.SplitFrom = offset
					saved.ChunkSize = 1 + (total-offset-1)/parallelSegments
				}
				size, err := downloadParallel(ctx, client, req.URL.String(), part, dest, resp.Body, saved, offset, progress)
				resp.Body.Close()
				release()
				if !errors.Is(err, errParallelRejected) || ctx.Err() != nil {
					return size, err
				}
				// Reuse the contiguous prefix and let the regular GET handle this
				// source. Do not retry parallel requests for the same transfer.
				saved, offset, err = loadCheckpoint(part)
				if err != nil {
					return 0, err
				}
				allowParallel = false
				continue
			}
			if err := ctx.Err(); err != nil {
				resp.Body.Close()
				return 0, err
			}
		}
		// Check ownership before changing any files left by a previous transfer.
		if err := progress(offset, total, 0); err != nil {
			resp.Body.Close()
			return 0, err
		}
		if previous.ChunkSize > 0 {
			if err := removeRangeParts(part); err != nil {
				resp.Body.Close()
				return 0, err
			}
			saved.ChunkSize, saved.SplitFrom = 0, 0
			if offset > 0 {
				if err := saveCheckpoint(part, saved); err != nil {
					resp.Body.Close()
					return 0, err
				}
			}
		}
		n, err := writeResponse(part, resp.Body, offset, total, saved, progress)
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
		if expected >= 0 && n != expected {
			if n > expected {
				// Never resume from a response that exceeded its promised range.
				if err := os.Remove(part + ".json"); err != nil {
					return 0, err
				}
			}
			return 0, fmt.Errorf("expected %d audio bytes, received %d", expected, n)
		}
		offset += n
		if offset == 0 {
			return 0, errors.New("received an empty audio file")
		}
		if total == 0 || offset == total {
			return finishTransfer(part, dest, offset, progress)
		}
		// Some servers cap the size of a single range even for an open-ended request.
		if n == 0 || saved.Validator == "" {
			return 0, errors.New("incomplete audio without a resumable validator")
		}
	}
}

func byteRange(header string) (start, end, total int64, ok bool) {
	value, found := strings.CutPrefix(header, "bytes ")
	span, size, slash := strings.Cut(value, "/")
	from, to, dash := strings.Cut(span, "-")
	start, e1 := strconv.ParseInt(from, 10, 64)
	end, e2 := strconv.ParseInt(to, 10, 64)
	total, e3 := strconv.ParseInt(size, 10, 64)
	return start, end, total, found && slash && dash && e1 == nil && e2 == nil && e3 == nil &&
		start >= 0 && start <= end && end < total
}

type countedFile struct {
	file    *os.File
	written *atomic.Int64
	onWrite func()
}

func (f *countedFile) Write(p []byte) (int, error) {
	n, err := f.file.Write(p)
	f.written.Add(int64(n))
	if n > 0 && f.onWrite != nil {
		f.onWrite()
	}
	return n, err
}

func writeResponse(part string, body io.ReadCloser, offset, total int64, saved resumeCheckpoint, progress transferProgress) (int64, error) {
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(part, flags, 0600)
	if err != nil {
		return 0, err
	}
	if offset == 0 {
		if err := saveCheckpoint(part, saved); err != nil {
			file.Close()
			return 0, err
		}
	} else if end, err := file.Seek(0, io.SeekEnd); err != nil || end != offset {
		file.Close()
		return 0, errors.New("partial audio file changed before resume")
	}

	var written atomic.Int64
	stopReporting := startTransferReporting(&written, offset, total, progress, func() {
		body.Close() // Interrupt a stalled read when the lease is revoked.
	})
	n, copyErr := io.Copy(&countedFile{file: file, written: &written}, body)
	reportErr := stopReporting()
	closeErr := file.Close()
	// Preserve the on-disk position even for a short read or a pause between ticks.
	finalErr := progress(offset+n, total, 0)
	return n, errors.Join(reportErr, finalErr, copyErr, closeErr)
}

func startTransferReporting(written *atomic.Int64, offset, total int64, progress transferProgress, cancel func()) func() error {
	done := make(chan struct{})
	reported := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		last := time.Now()
		var previous int64
		for {
			select {
			case <-done:
				reported <- nil
				return
			case now := <-ticker.C:
				transferred := written.Load()
				speed := int64(float64(transferred-previous) / now.Sub(last).Seconds())
				if err := progress(offset+transferred, total, speed); err != nil {
					cancel()
					reported <- err
					return
				}
				last, previous = now, transferred
			}
		}
	}()
	return func() error {
		close(done)
		return <-reported
	}
}

func finishTransfer(part, dest string, size int64, progress transferProgress) (int64, error) {
	if err := progress(size, size, 0); err != nil {
		return 0, err
	}
	if err := os.Rename(part, dest); err != nil {
		return 0, err
	}
	if err := removeRangeParts(part); err != nil {
		return 0, err
	}
	if err := os.Remove(part + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return size, nil
}

// An empty result means the private work directory has already been removed.
func existingJobWorkDir(workDir, jobID string) (string, error) {
	if strings.TrimSpace(workDir) == "" || !filepath.IsLocal(jobID) || filepath.Base(jobID) != jobID || jobID == "." {
		return "", errors.New("invalid download job directory")
	}
	dir := filepath.Join(workDir, jobID)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("invalid download job directory")
	}
	return dir, nil
}

// RemoveJobWorkDir is for retired job IDs only. Never use Job.FilePath here:
// after publication it points to the user's music, not to disposable work.
func RemoveJobWorkDir(workDir, jobID string) error {
	dir, err := existingJobWorkDir(workDir, jobID)
	if err != nil || dir == "" {
		return err
	}
	return os.RemoveAll(dir)
}

// RemoveDownloadParts clears only this job's unfinished HTTP transfers.
func RemoveDownloadParts(workDir, jobID string) error {
	dir, err := existingJobWorkDir(workDir, jobID)
	if err != nil || dir == "" {
		return err
	}
	for _, name := range []string{"audio.mp3.part", "audio.flac.part", "audio.m4a.part", "audio.ogg.part"} {
		if err := removeRangeParts(filepath.Join(dir, name)); err != nil {
			return err
		}
		for _, suffix := range []string{"", ".json", ".json.new"} {
			if err := os.Remove(filepath.Join(dir, name+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
