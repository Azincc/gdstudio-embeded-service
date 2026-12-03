package worker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	parallelSegments     = 4
	parallelMinBytes     = 8 << 20
	maxParallelTransfers = 4
	rangeStallTimeout    = 15 * time.Second
	rangeAttempts        = 3
)

var (
	errParallelRejected = errors.New("audio server rejected parallel ranges")
	parallelTransfers   = make(chan struct{}, maxParallelTransfers)
	parallelRangeClient = newParallelRangeClient()
)

func newParallelRangeClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return &http.Client{Transport: transport}
}

func canUseParallel(resp *http.Response, saved resumeCheckpoint, offset, total, expected int64) bool {
	if !strings.HasPrefix(saved.Validator, "\"") || !saved.matches(resp.Header, true) {
		return false
	}
	if saved.ChunkSize == 0 {
		// Some origins support ranges even when the initial GET omits
		// Accept-Ranges. Each extra stream must prove support with a valid 206.
		return !strings.EqualFold(resp.Header.Get("Accept-Ranges"), "none") &&
			total-offset >= parallelMinBytes && expected >= 1+(total-offset-1)/parallelSegments
	}
	if saved.SplitFrom < 0 || saved.SplitFrom >= total || saved.SplitFrom > offset ||
		saved.ChunkSize != 1+(total-saved.SplitFrom-1)/parallelSegments {
		return false
	}
	firstEnd := saved.SplitFrom + saved.ChunkSize
	return offset <= firstEnd && expected >= firstEnd-offset
}

// Use at most twelve extra connections per worker. A resumed split waits for a
// slot so completed ranges remain usable. A new transfer can start with one.
func startParallel(ctx context.Context, resume bool) (func(), bool) {
	release := func() { <-parallelTransfers }
	if resume {
		select {
		case parallelTransfers <- struct{}{}:
			return release, true
		case <-ctx.Done():
			return nil, false
		}
	}
	select {
	case parallelTransfers <- struct{}{}:
		return release, true
	default:
		return nil, false
	}
}

type audioRange struct {
	path       string
	start, end int64 // End is exclusive.
	downloaded int64
}

func rangePartPath(part string, index int) string {
	return fmt.Sprintf("%s.range-%d", part, index)
}

func loadRanges(part string, saved resumeCheckpoint, offset int64) ([]audioRange, int64, error) {
	firstEnd := saved.SplitFrom + saved.ChunkSize
	ranges := []audioRange{{path: part, end: firstEnd, downloaded: offset}}
	completed := offset
	start := firstEnd
	for index := 1; start < saved.Total; index++ {
		end := start + min(saved.ChunkSize, saved.Total-start)
		piece := audioRange{path: rangePartPath(part, index), start: start, end: end}
		info, err := os.Stat(piece.path)
		if err == nil {
			piece.downloaded = info.Size()
			if piece.downloaded > end-start {
				return nil, 0, errParallelRejected
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, 0, err
		}
		completed += piece.downloaded
		ranges = append(ranges, piece)
		start = end
	}
	return ranges, completed, nil
}

func downloadParallel(ctx context.Context, client *http.Client, source, part, dest string, firstBody io.ReadCloser, saved resumeCheckpoint, offset int64, progress transferProgress) (int64, error) {
	ranges, completed, err := loadRanges(part, saved, offset)
	if err != nil {
		return 0, err
	}
	if err := progress(completed, saved.Total, 0); err != nil {
		return 0, err
	}
	if offset == 0 {
		file, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return 0, err
		}
		if err := file.Close(); err != nil {
			return 0, err
		}
	}
	if err := saveCheckpoint(part, saved); err != nil {
		return 0, err
	}

	rangeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := sync.OnceFunc(func() {
		cancel()
		if firstBody != nil {
			firstBody.Close()
		}
	})
	var written, accepted atomic.Int64
	stopReporting := startTransferReporting(&written, completed, saved.Total, progress, stop)
	results := make(chan error, len(ranges))
	for index, piece := range ranges {
		var body io.ReadCloser
		if index == 0 {
			body = firstBody
		}
		go func() { results <- piece.download(rangeCtx, client, source, saved, &written, &accepted, body) }()
	}
	var transferErr error
	for range ranges {
		if err := <-results; err != nil && (transferErr == nil || errors.Is(err, errParallelRejected)) {
			transferErr = err
			stop()
		}
	}
	reportErr := stopReporting()
	finalErr := progress(completed+written.Load(), saved.Total, 0)
	if reportErr != nil || finalErr != nil {
		return 0, errors.Join(reportErr, finalErr)
	}
	var fileErr *os.PathError
	if transferErr != nil && ctx.Err() == nil && accepted.Load() == 0 && !errors.As(transferErr, &fileErr) {
		transferErr = errors.Join(errParallelRejected, transferErr)
	}
	if err := errors.Join(ctx.Err(), transferErr); err != nil {
		return 0, err
	}
	if err := appendRanges(ctx, part, ranges[1:]); err != nil {
		return 0, err
	}
	return finishTransfer(part, dest, saved.Total, progress)
}

func (piece audioRange) download(ctx context.Context, client *http.Client, source string, saved resumeCheckpoint, written, accepted *atomic.Int64, firstBody io.ReadCloser) error {
	var lastErr error
	for attempt := 0; attempt < rangeAttempts; attempt++ {
		if piece.start+piece.downloaded == piece.end {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int64
		if firstBody != nil {
			n, lastErr = piece.readFirst(firstBody, written)
			firstBody = nil
		} else {
			n, lastErr = piece.request(ctx, client, source, saved, written, accepted)
		}
		piece.downloaded += n
		var fileErr *os.PathError
		if lastErr == nil || errors.Is(lastErr, errParallelRejected) || errors.As(lastErr, &fileErr) {
			return lastErr
		}
	}
	return lastErr
}

func (piece audioRange) readFirst(body io.ReadCloser, written *atomic.Int64) (int64, error) {
	timer := time.AfterFunc(rangeStallTimeout, func() { body.Close() })
	defer timer.Stop()
	defer body.Close()
	return piece.write(body, written, func() { timer.Reset(rangeStallTimeout) })
}

func (piece audioRange) request(ctx context.Context, client *http.Client, source string, saved resumeCheckpoint, written, accepted *atomic.Int64) (int64, error) {
	start := piece.start + piece.downloaded
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(rangeStallTimeout, cancel)
	defer timer.Stop()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, source, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, piece.end-1))
	req.Header.Set("If-Range", saved.Validator)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError {
		return 0, fmt.Errorf("audio range returned HTTP %d", resp.StatusCode)
	}

	actualStart, actualEnd, total, ok := byteRange(resp.Header.Get("Content-Range"))
	encoding := resp.Header.Get("Content-Encoding")
	if resp.StatusCode != http.StatusPartialContent || !ok || actualStart != start || actualEnd != piece.end-1 ||
		total != saved.Total || (resp.ContentLength >= 0 && resp.ContentLength != piece.end-start) ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) ||
		resourceID(resp.Request.URL) != saved.Effective || !saved.matches(resp.Header, true) {
		return 0, errParallelRejected
	}
	accepted.Add(1)
	return piece.write(resp.Body, written, func() { timer.Reset(rangeStallTimeout) })
}

func (piece audioRange) write(body io.Reader, written *atomic.Int64, onWrite func()) (int64, error) {
	remaining := piece.end - piece.start - piece.downloaded
	file, err := os.OpenFile(piece.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.CopyN(&countedFile{file: file, written: written, onWrite: onWrite}, body, remaining)
	return n, errors.Join(copyErr, file.Close())
}

func appendRanges(ctx context.Context, part string, ranges []audioRange) error {
	file, err := os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	for _, piece := range ranges {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, file.Close())
		}
		src, err := os.Open(piece.path)
		if err != nil {
			return errors.Join(err, file.Close())
		}
		_, copyErr := io.CopyN(file, src, piece.end-piece.start)
		if err := errors.Join(copyErr, src.Close()); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	return file.Close()
}

func saveCheckpoint(part string, saved resumeCheckpoint) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	temp := part + ".json.new"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return os.Rename(temp, part+".json")
}

func removeRangeParts(part string) error {
	for index := 1; index < parallelSegments; index++ {
		if err := os.Remove(rangePartPath(part, index)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
