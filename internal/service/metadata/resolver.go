package metadata

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/service/downloadhttp"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	id3v2 "github.com/bogem/id3v2/v2"
	"go.uber.org/zap"
)

// Resolver loads current file tags and external candidates for a song.
type Resolver struct {
	cfg        *config.Config
	gdClient   *gdstudio.Client
	httpClient *http.Client
	logger     *zap.Logger
}

type sourceLookupResult struct {
	source   string
	metadata []*gdstudio.MetadataResult
	err      error
}

const (
	metadataSearchResultLimit      = 10
	metadataCoverLookupConcurrency = 4
)

func NewResolver(
	cfg *config.Config,
	gdClient *gdstudio.Client,
	logger *zap.Logger,
) *Resolver {
	return &Resolver{
		cfg:        cfg,
		gdClient:   gdClient,
		httpClient: downloadhttp.NewClient(cfg.Security.AllowedDownloadHosts),
		logger:     logger,
	}
}

func ResolveSongPath(cfg *config.Config, libraryID, rawPath string) (string, error) {
	resolved, err := cfg.Storage.LibraryPath(libraryID, rawPath)
	if err != nil {
		return "", err
	}

	if _, err := os.Stat(resolved); err != nil {
		return "", fmt.Errorf("song file not found: %w", err)
	}
	lyricsPath := strings.TrimSuffix(resolved, filepath.Ext(resolved)) + ".lrc"
	if _, err := cfg.Storage.LibraryPath(libraryID, lyricsPath); err != nil {
		return "", fmt.Errorf("invalid lyric file path: %w", err)
	}

	return resolved, nil
}

func (r *Resolver) ResolveCandidates(
	ctx context.Context,
	song model.SongMetadataReference,
	progress func(status, message string),
) (*model.MetadataCandidatesResponse, string, error) {
	return r.ResolveCandidatesWithSearch(ctx, song, model.MetadataSearchOptions{}, progress)
}

// ResolveCandidatesWithSearch reads the current file tags and, when the user
// selected search dimensions, returns independent raw result lists from each
// configured music source.
func (r *Resolver) ResolveCandidatesWithSearch(
	ctx context.Context,
	song model.SongMetadataReference,
	search model.MetadataSearchOptions,
	progress func(status, message string),
) (*model.MetadataCandidatesResponse, string, error) {
	reportProgress := func(status, message string) {
		if progress != nil {
			progress(status, message)
		}
	}

	absolutePath, err := ResolveSongPath(r.cfg, song.LibraryID, song.Path)
	if err != nil {
		return nil, "", err
	}

	currentFallback := sanitizeEditableMetadata(song.ToEditableMetadata())
	current := currentFallback
	if readCurrent, readErr := readCurrentMetadata(ctx, absolutePath); readErr != nil {
		r.logger.Warn("failed to read current file tags, fallback to request",
			zap.String("path", absolutePath),
			zap.Error(readErr))
	} else if readCurrent != (model.EditableMetadata{}) {
		current = readCurrent
		// Prefill required fields. An empty optional tag may have been explicitly
		// cleared since Navidrome last indexed the song.
		current.Title = firstNonEmpty(current.Title, currentFallback.Title)
		current.Artist = firstNonEmpty(current.Artist, currentFallback.Artist)
	}
	current = sanitizeEditableMetadata(current)
	if sidecarLyrics, sidecarErr := readSidecarLyrics(absolutePath); sidecarErr == nil {
		current.Lyrics = preferCurrentLyrics(current.Lyrics, sidecarLyrics)
	} else if !os.IsNotExist(sidecarErr) {
		r.logger.Debug("failed to read sidecar lyrics",
			zap.String("path", absolutePath),
			zap.Error(sidecarErr))
	}

	candidates := make([]model.MetadataCandidate, 0, 4)
	seen := map[string]struct{}{}
	addCandidate := func(source, trackID string, metadata model.EditableMetadata) {
		metadata = sanitizeEditableMetadata(metadata)
		if metadata.Title == "" && metadata.Artist == "" && metadata.Album == "" {
			return
		}
		key := source + "\x00" + strings.TrimSpace(trackID) + "\x00" + candidateKey(metadata)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, model.MetadataCandidate{
			Source:   source,
			TrackID:  strings.TrimSpace(trackID),
			Metadata: metadata,
		})
	}

	query, err := buildMetadataSearchQuery(search)
	if err != nil {
		return nil, absolutePath, err
	}
	if query == "" {
		reportProgress(model.MetadataCandidatesJobStatusMergingData, "")
		return &model.MetadataCandidatesResponse{
			Current:    sanitizeEditableMetadata(current),
			Candidates: candidates,
		}, absolutePath, nil
	}

	lookupStartedAt := time.Now()

	reportProgress(model.MetadataCandidatesJobStatusSearchingSong, "")
	if r.gdClient == nil {
		return nil, absolutePath, fmt.Errorf("music provider client is unavailable")
	}

	candidateSources := []string{"netease", "kuwo"}
	resultCh := make(chan sourceLookupResult, len(candidateSources))
	for _, source := range candidateSources {
		source := source
		go func() {
			sourceStartedAt := time.Now()
			attempts := 0
			var resolved []*gdstudio.MetadataResult
			r.logger.Info("metadata candidate source lookup started",
				zap.String("song_id", song.ID),
				zap.String("source", source),
				zap.String("query", query),
				zap.Strings("dimensions", search.Dimensions),
				zap.Duration("retry_window", gdstudio.MetadataRetryMaxElapsed))
			err := gdstudio.RetryMetadata(ctx, func(retryCtx context.Context) error {
				attempts++
				attemptStartedAt := time.Now()
				gdMeta, lookupErr := r.gdClient.SearchMetadataContext(
					retryCtx, source, query, metadataSearchResultLimit,
				)
				if lookupErr != nil {
					r.logger.Warn("metadata candidate source attempt failed",
						zap.String("song_id", song.ID),
						zap.String("source", source),
						zap.Int("attempt", attempts),
						zap.Duration("attempt_duration", time.Since(attemptStartedAt)),
						zap.Error(lookupErr))
					return lookupErr
				}
				resolved = gdMeta
				return nil
			})
			if err != nil {
				r.logger.Warn("metadata candidate source lookup exhausted",
					zap.String("song_id", song.ID),
					zap.String("source", source),
					zap.Int("attempts", attempts),
					zap.Duration("elapsed", time.Since(sourceStartedAt)),
					zap.Error(err))
			} else {
				r.enrichCandidateCovers(ctx, song.ID, source, resolved)
				r.logger.Info("metadata candidate source lookup succeeded",
					zap.String("song_id", song.ID),
					zap.String("source", source),
					zap.Int("attempts", attempts),
					zap.Duration("elapsed", time.Since(sourceStartedAt)),
					zap.Int("result_count", len(resolved)))
			}
			resultCh <- sourceLookupResult{
				source:   source,
				metadata: resolved,
				err:      err,
			}
		}()
	}

	resolvedBySource, lookupErrors, successfulLookups := collectSourceLookupResults(resultCh, len(candidateSources))
	if err := ctx.Err(); err != nil {
		return nil, absolutePath, err
	}
	if successfulLookups == 0 && len(lookupErrors) > 0 {
		return nil, absolutePath, fmt.Errorf(
			"music candidate lookup failed after independent retries of up to %s: %w",
			gdstudio.MetadataRetryMaxElapsed,
			errors.Join(lookupErrors...),
		)
	}
	if len(lookupErrors) > 0 {
		r.logger.Warn("metadata candidate lookup completed with partial source failures",
			zap.String("song_id", song.ID),
			zap.Int("successful_sources", successfulLookups),
			zap.Int("failed_sources", len(lookupErrors)),
			zap.Errors("errors", lookupErrors))
	}

	for _, source := range candidateSources {
		for _, gdMeta := range resolvedBySource[source] {
			if gdMeta == nil {
				continue
			}
			provider := "gdstudio_" + source
			if gdMeta.ProviderName() == config.DownloadProviderNeteaseEnhanced {
				provider = config.DownloadProviderNeteaseEnhanced
			}
			addCandidate(provider, gdMeta.TrackID, model.EditableMetadata{
				Title:       gdMeta.Title,
				Artist:      gdMeta.Artist,
				Album:       gdMeta.Album,
				AlbumArtist: gdMeta.Artist,
				TrackNumber: gdMeta.TrackNumber,
				Year:        gdMeta.Year,
				CoverURL:    gdMeta.CoverURL,
			})
		}
	}
	r.logger.Info("metadata candidate sources resolved",
		zap.String("song_id", song.ID),
		zap.Int("candidate_count", len(candidates)),
		zap.Duration("elapsed", time.Since(lookupStartedAt)))

	reportProgress(model.MetadataCandidatesJobStatusMergingData, "")
	return &model.MetadataCandidatesResponse{
		Current:    sanitizeEditableMetadata(current),
		Candidates: candidates,
	}, absolutePath, nil
}

func (r *Resolver) enrichCandidateCovers(
	ctx context.Context,
	songID string,
	source string,
	results []*gdstudio.MetadataResult,
) {
	semaphore := make(chan struct{}, metadataCoverLookupConcurrency)
	var wg sync.WaitGroup
	for _, result := range results {
		if result == nil || result.CoverURL != "" || (result.TrackID == "" && result.PicID == "") {
			continue
		}
		result := result
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				return
			}

			coverURL, err := r.gdClient.TrackCoverURL(ctx, source, result.TrackID, result.PicID, result)
			if err != nil {
				r.logger.Warn("metadata candidate cover lookup failed",
					zap.String("song_id", songID),
					zap.String("source", source),
					zap.String("track_id", result.TrackID),
					zap.String("pic_id", result.PicID),
					zap.Error(err))
				return
			}
			result.CoverURL = strings.TrimSpace(coverURL)
		}()
	}
	wg.Wait()
}

func buildMetadataSearchQuery(search model.MetadataSearchOptions) (string, error) {
	selected := make(map[string]struct{}, len(search.Dimensions))
	for _, rawDimension := range search.Dimensions {
		dimension := strings.ToLower(strings.TrimSpace(rawDimension))
		switch dimension {
		case "title", "album", "artist":
			selected[dimension] = struct{}{}
		case "":
			continue
		default:
			return "", fmt.Errorf("unsupported metadata search dimension: %s", rawDimension)
		}
	}

	parts := make([]string, 0, 3)
	appendSelected := func(dimension, rawValue string) error {
		if _, ok := selected[dimension]; !ok {
			return nil
		}
		value := strings.TrimSpace(rawValue)
		if dimension == "artist" {
			value = normalizeArtistValue(value)
		}
		if value == "" {
			return fmt.Errorf("metadata search %s is empty", dimension)
		}
		parts = append(parts, value)
		return nil
	}
	if err := appendSelected("title", search.Title); err != nil {
		return "", err
	}
	if err := appendSelected("album", search.Album); err != nil {
		return "", err
	}
	if err := appendSelected("artist", search.Artist); err != nil {
		return "", err
	}
	return strings.Join(parts, " - "), nil
}

func normalizeArtistValue(value string) string {
	value = strings.ReplaceAll(value, "\x00", " / ")
	return strings.TrimSpace(value)
}

func collectSourceLookupResults(
	resultCh <-chan sourceLookupResult,
	count int,
) (map[string][]*gdstudio.MetadataResult, []error, int) {
	resolvedBySource := make(map[string][]*gdstudio.MetadataResult, count)
	lookupErrors := make([]error, 0, count)
	successfulLookups := 0
	for i := 0; i < count; i++ {
		result := <-resultCh
		if result.err != nil {
			lookupErrors = append(lookupErrors, fmt.Errorf("%s: %w", result.source, result.err))
			continue
		}
		successfulLookups++
		resolvedBySource[result.source] = result.metadata
	}
	return resolvedBySource, lookupErrors, successfulLookups
}

func (r *Resolver) ValidateCoverURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid cover URL")
	}
	return downloadhttp.ValidateURL(u, r.cfg.Security.AllowedDownloadHosts)
}

func (r *Resolver) DownloadCover(ctx context.Context, rawURL string) ([]byte, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	var referer string
	host := "." + strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	switch {
	case strings.HasSuffix(host, ".music.126.net"):
		referer = "https://music.163.com/"
	case strings.HasSuffix(host, ".qq.com"):
		referer = "https://y.qq.com/"
	case strings.HasSuffix(host, ".kuwo.cn"):
		referer = "https://www.kuwo.cn/"
	}
	return downloadhttp.DownloadCover(ctx, r.httpClient, rawURL, referer)
}

func sanitizeEditableMetadata(metadata model.EditableMetadata) model.EditableMetadata {
	metadata.Title = strings.TrimSpace(metadata.Title)
	metadata.Artist = normalizeArtistValue(metadata.Artist)
	metadata.Album = strings.TrimSpace(metadata.Album)
	metadata.AlbumArtist = normalizeArtistValue(metadata.AlbumArtist)
	metadata.Genre = strings.TrimSpace(metadata.Genre)
	metadata.Lyrics = strings.TrimSpace(metadata.Lyrics)
	metadata.CoverURL = strings.TrimSpace(metadata.CoverURL)
	metadata.Comment = strings.TrimSpace(metadata.Comment)
	metadata.Composer = strings.TrimSpace(metadata.Composer)
	metadata.Label = strings.TrimSpace(metadata.Label)
	return metadata
}

func candidateKey(metadata model.EditableMetadata) string {
	return strings.ToLower(strings.Join([]string{
		strings.TrimSpace(metadata.Title),
		strings.TrimSpace(metadata.Artist),
		strings.TrimSpace(metadata.Album),
		strings.TrimSpace(metadata.AlbumArtist),
		strconv.Itoa(metadata.TrackNumber),
		strconv.Itoa(metadata.DiscNumber),
		strconv.Itoa(metadata.Year),
		strings.TrimSpace(metadata.Genre),
		strings.TrimSpace(metadata.CoverURL),
	}, "|"))
}

func readCurrentMetadata(ctx context.Context, path string) (model.EditableMetadata, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return readMP3Metadata(path)
	case ".flac":
		return readFLACMetadata(path)
	case ".m4a", ".ogg":
		return tagger.ReadContainerTags(ctx, path)
	default:
		return model.EditableMetadata{}, fmt.Errorf("unsupported audio format: %s", filepath.Ext(path))
	}
}

func readMP3Metadata(path string) (model.EditableMetadata, error) {
	tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
	if err != nil {
		return model.EditableMetadata{}, err
	}
	defer tag.Close()

	comment := ""
	for _, frame := range tag.GetFrames(tag.CommonID("Comments")) {
		if typed, ok := frame.(id3v2.CommentFrame); ok {
			comment = typed.Text
			break
		}
	}

	lyrics := ""
	for _, frame := range tag.GetFrames(tag.CommonID("Unsynchronised lyrics/text transcription")) {
		if typed, ok := frame.(id3v2.UnsynchronisedLyricsFrame); ok {
			lyrics = typed.Lyrics
			break
		}
	}

	return model.EditableMetadata{
		Title:       tag.Title(),
		Artist:      tag.Artist(),
		Album:       tag.Album(),
		AlbumArtist: tag.GetTextFrame(tag.CommonID("Band/Orchestra/Accompaniment")).Text,
		TrackNumber: parseTagNumber(tag.GetTextFrame(tag.CommonID("Track number/Position in set")).Text),
		DiscNumber:  parseTagNumber(tag.GetTextFrame(tag.CommonID("Part of a set")).Text),
		Year:        model.RecordingYear(tag.GetTextFrame("TDRC").Text, tag.GetTextFrame("TYER").Text),
		Genre:       tag.Genre(),
		Lyrics:      lyrics,
		Comment:     comment,
		Composer:    tag.GetTextFrame(tag.CommonID("Composer")).Text,
		Label:       tag.GetTextFrame(tag.CommonID("Publisher")).Text,
	}, nil
}

func readFLACMetadata(path string) (model.EditableMetadata, error) {
	if _, err := exec.LookPath("metaflac"); err != nil {
		return model.EditableMetadata{}, err
	}

	cmd := exec.Command("metaflac", "--export-tags-to=-", path)
	output, err := cmd.Output()
	if err != nil {
		return model.EditableMetadata{}, fmt.Errorf("metaflac export failed: %w", err)
	}

	values, err := parseMetaflacTags(output)
	if err != nil {
		return model.EditableMetadata{}, err
	}

	return metadataFromFLACTags(values), nil
}

func metadataFromFLACTags(values map[string]string) model.EditableMetadata {
	return model.EditableMetadata{
		Title:       values["TITLE"],
		Artist:      firstNonEmpty(values["ARTIST"], values["ARTISTS"]),
		Album:       values["ALBUM"],
		AlbumArtist: firstNonEmpty(values["ALBUMARTIST"], values["ALBUMARTISTS"]),
		TrackNumber: parseTagNumber(values["TRACKNUMBER"]),
		DiscNumber:  parseTagNumber(values["DISCNUMBER"]),
		Year:        model.RecordingYear(values["DATE"], values["YEAR"]),
		Genre:       values["GENRE"],
		Lyrics:      values["LYRICS"],
		Comment:     values["COMMENT"],
		Composer:    values["COMPOSER"],
		Label:       values["LABEL"],
	}
}

func parseTagNumber(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if idx := strings.Index(raw, "/"); idx > 0 {
		raw = raw[:idx]
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func parseMetaflacTags(output []byte) (map[string]string, error) {
	values := map[string]string{}
	var currentKey string

	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	for scanner.Scan() {
		rawLine := strings.TrimRight(scanner.Text(), "\r")

		if idx := strings.Index(rawLine, "="); idx > 0 {
			key := strings.ToUpper(strings.TrimSpace(rawLine[:idx]))
			if isMetaflacTagKey(key) {
				if _, exists := values[key]; !exists {
					values[key] = strings.TrimSpace(rawLine[idx+1:])
				}
				currentKey = key
				continue
			}
		}

		if currentKey == "" {
			continue
		}

		// metaflac 导出的多行值会把后续行直接续写到下一行，这里把它们拼回原值。
		values[currentKey] += "\n" + rawLine
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return values, nil
}

func isMetaflacTagKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func readSidecarLyrics(audioPath string) (string, error) {
	lrcPath := strings.TrimSuffix(audioPath, filepath.Ext(audioPath)) + ".lrc"
	data, err := os.ReadFile(lrcPath)
	if err != nil {
		return "", err
	}
	return normalizeLyricsText(string(data)), nil
}

func preferCurrentLyrics(currentLyrics, sidecarLyrics string) string {
	currentLyrics = normalizeLyricsText(currentLyrics)
	sidecarLyrics = normalizeLyricsText(sidecarLyrics)

	switch {
	case sidecarLyrics == "":
		return currentLyrics
	case currentLyrics == "":
		return sidecarLyrics
	case currentLyrics == sidecarLyrics:
		return currentLyrics
	case countLyricsLines(sidecarLyrics) > countLyricsLines(currentLyrics):
		return sidecarLyrics
	case len(sidecarLyrics) > len(currentLyrics) && !strings.Contains(currentLyrics, "\n"):
		return sidecarLyrics
	default:
		return currentLyrics
	}
}

func normalizeLyricsText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	return strings.TrimSpace(value)
}

func countLyricsLines(value string) int {
	value = normalizeLyricsText(value)
	if value == "" {
		return 0
	}
	return strings.Count(value, "\n") + 1
}
