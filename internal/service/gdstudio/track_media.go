package gdstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

const mediaAttemptTimeout = 8 * time.Second

func withCatalogProviders[T any](ctx context.Context, c *Client, source string, attemptTimeout time.Duration, try func(context.Context, string) (T, error)) (T, error) {
	var zero T
	order, err := c.providerOrder(ctx, source)
	if err != nil {
		return zero, err
	}
	var failures []error
	for _, provider := range order {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		attempt, cancel := context.WithTimeout(ctx, attemptTimeout)
		value, err := try(attempt, provider)
		cancel()
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if err == nil {
			return value, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", provider, err))
		c.logger.Debug("catalog provider request failed", zap.String("provider", provider), zap.Error(err))
	}
	return zero, errors.Join(failures...)
}

// ResolveMetadataContext uses the known track ID to identify the exact recording.
func (c *Client) ResolveMetadataContext(ctx context.Context, source, trackID, title, artist string) (*MetadataResult, error) {
	return withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) (*MetadataResult, error) {
		if provider == config.DownloadProviderNeteaseEnhanced {
			return c.enhancedMetadata(ctx, trackID, true)
		}
		result, err := c.resolveGDMetadata(ctx, source, trackID, title, artist)
		if err == nil {
			result.provider = provider
		}
		return result, err
	})
}

// SearchMetadataContext preserves the source's own candidate order for the editor.
func (c *Client) SearchMetadataContext(ctx context.Context, source, query string, count int) ([]*MetadataResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("search query is empty")
	}
	if count <= 0 {
		count = 10
	}
	return withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) ([]*MetadataResult, error) {
		if provider != config.DownloadProviderNeteaseEnhanced {
			rows, err := c.searchGDMetadata(ctx, source, query, count)
			for _, row := range rows {
				row.provider = provider
			}
			return rows, err
		}
		rows, err := c.searchEnhanced(ctx, query, 1, min(count, 50))
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, ErrMetadataNotFound
		}
		results := make([]*MetadataResult, 0, len(rows))
		for _, row := range rows {
			results = append(results, &MetadataResult{TrackID: row.ID, Title: row.Name, Artist: strings.Join(row.Artist, " / "),
				Album: row.Album, PicID: row.PicID, CoverURL: row.CoverURL, LyricID: row.ID, provider: provider})
		}
		return results, nil
	})
}

func (c *Client) enhancedMetadata(ctx context.Context, id string, includeTags bool) (*MetadataResult, error) {
	var reply struct {
		Code  int `json:"code"`
		Songs []struct {
			neteaseTrack
			PublishTime int64 `json:"publishTime"`
		} `json:"songs"`
	}
	err := c.readSearchJSON(ctx, c.enhancedHTTP, c.enhancedBaseURL+"/song/detail", url.Values{"ids": {id}}, &reply)
	if err != nil {
		return nil, err
	}
	if reply.Code != 200 {
		return nil, fmt.Errorf("track detail returned code %d", reply.Code)
	}
	if len(reply.Songs) != 1 || reply.Songs[0].ID.String() != id {
		return nil, ErrMetadataNotFound
	}
	song := reply.Songs[0]
	meta := song.item()
	m := &MetadataResult{TrackID: id, Title: meta.Title, Artist: meta.Artist, Album: meta.Album, TrackNumber: meta.Track,
		PicID: firstNonEmpty(song.Album.PicIDString, song.Album.PicID.String()), LyricID: id,
		CoverURL: strings.Replace(song.Album.CoverURL, "http://", "https://", 1), provider: config.DownloadProviderNeteaseEnhanced}
	if song.PublishTime > 0 {
		m.Year = time.UnixMilli(song.PublishTime).UTC().Year()
	}
	if albumID := song.Album.ID.String(); albumID != "" && albumID != "0" &&
		(m.CoverURL == "" || (includeTags && (m.Year == 0 || m.TrackNumber == 0))) {
		c.fillAlbumMetadata(ctx, albumID, m)
	}
	return m, nil
}

// Some song/detail records omit the release date, track number or artwork.
// An unavailable album must not discard the recording information already found.
func (c *Client) fillAlbumMetadata(ctx context.Context, albumID string, m *MetadataResult) {
	var reply struct {
		Code  int `json:"code"`
		Album struct {
			ID          json.Number `json:"id"`
			Name        string      `json:"name"`
			CoverURL    string      `json:"picUrl"`
			PublishTime int64       `json:"publishTime"`
		} `json:"album"`
		Songs []struct {
			ID    json.Number `json:"id"`
			Track int         `json:"no"`
		} `json:"songs"`
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.readSearchJSON(lookup, c.enhancedHTTP, c.enhancedBaseURL+"/album", url.Values{"id": {albumID}}, &reply); err != nil ||
		reply.Code != 200 || reply.Album.ID.String() != albumID {
		return
	}
	m.Album = firstNonEmpty(m.Album, reply.Album.Name)
	m.CoverURL = firstNonEmpty(m.CoverURL, strings.Replace(reply.Album.CoverURL, "http://", "https://", 1))
	if m.Year == 0 && reply.Album.PublishTime > 0 {
		m.Year = time.UnixMilli(reply.Album.PublishTime).UTC().Year()
	}
	if m.TrackNumber == 0 {
		for i, row := range reply.Songs {
			if row.ID.String() == m.TrackID {
				m.TrackNumber = firstPositiveInt(row.Track, i+1)
				break
			}
		}
	}
}

// TrackCover fetches the chosen image inside the provider attempt: a bad CDN
// response can fall through to the next provider without embedding a placeholder.
func (c *Client) TrackCover(ctx context.Context, source, trackID, picID string, known *MetadataResult) (string, []byte, error) {
	type image struct {
		url  string
		data []byte
	}
	got, err := withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) (image, error) {
		// An HTTP cover request has no preloaded tags. Keep the exact enhanced
		// record so a later GD attempt can distinguish the two artwork IDs.
		if provider == config.DownloadProviderNeteaseEnhanced && known == nil {
			var err error
			known, err = c.enhancedMetadata(ctx, trackID, false)
			if err != nil {
				return image{}, err
			}
		}
		u, err := c.coverForProvider(ctx, provider, source, trackID, picID, known, false)
		if err != nil {
			return image{}, err
		}
		u, data, err := c.downloadCoverCandidate(ctx, source, u)
		return image{u, data}, err
	})
	return got.url, got.data, err
}

func (c *Client) TrackCoverURL(ctx context.Context, source, trackID, picID string, known *MetadataResult) (string, error) {
	return withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) (string, error) {
		return c.coverForProvider(ctx, provider, source, trackID, picID, known, true)
	})
}

func (c *Client) coverForProvider(ctx context.Context, provider, source, trackID, picID string, known *MetadataResult, preview bool) (string, error) {
	if provider == config.DownloadProviderNeteaseEnhanced {
		if known == nil || known.provider != provider || known.TrackID != trackID {
			var err error
			known, err = c.enhancedMetadata(ctx, trackID, false)
			if err != nil {
				return "", err
			}
		}
		if known.CoverURL == "" {
			return "", errors.New("track detail has no album artwork")
		}
		return known.CoverURL, nil
	}
	resolve := c.ResolveCoverContext
	if preview {
		resolve = c.ResolveCoverPreviewContext
	}
	if known != nil && known.provider == provider && known.TrackID == trackID {
		if known.CoverURL != "" {
			return known.CoverURL, nil
		}
		if known.PicID != "" {
			return resolve(ctx, source, known.PicID)
		}
	}
	if strings.EqualFold(source, "netease") && (picID == "" || picID == trackID || (known != nil && known.provider == config.DownloadProviderNeteaseEnhanced && picID == known.PicID)) {
		// Legacy jobs may carry their song ID in pic_id. GD expects the
		// artwork ID, which must be looked up for that specific song.
		title, artist := "", ""
		if known != nil && known.TrackID == trackID {
			title, artist = known.Title, known.Artist
		}
		m, err := c.resolveGDMetadata(ctx, source, trackID, title, artist)
		if err != nil {
			return "", err
		}
		picID = m.PicID
	}
	if picID == "" {
		return "", errors.New("no album artwork ID")
	}
	return resolve(ctx, source, picID)
}

func (c *Client) TrackLyrics(ctx context.Context, source, trackID, lyricID string) (*LyricResult, error) {
	return withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) (*LyricResult, error) {
		if provider != config.DownloadProviderNeteaseEnhanced {
			return c.ResolveLyricsContext(ctx, source, firstNonEmpty(lyricID, trackID))
		}
		var reply struct {
			Code        int  `json:"code"`
			NoLyric     bool `json:"nolyric"`
			Uncollected bool `json:"uncollected"`
			LRC         *struct {
				Lyric string `json:"lyric"`
			} `json:"lrc"`
			Translation struct {
				Lyric string `json:"lyric"`
			} `json:"tlyric"`
		}
		if err := c.readSearchJSON(ctx, c.enhancedHTTP, c.enhancedBaseURL+"/lyric", url.Values{"id": {trackID}}, &reply); err != nil {
			return nil, err
		}
		if reply.Code != 200 {
			return nil, fmt.Errorf("lyric API returned code %d", reply.Code)
		}
		if reply.NoLyric {
			return &LyricResult{}, nil
		}
		if reply.Uncollected || reply.LRC == nil || strings.TrimSpace(reply.LRC.Lyric) == "" {
			return nil, errors.New("lyrics not found")
		}
		return &LyricResult{Lyric: reply.LRC.Lyric, Translation: reply.Translation.Lyric}, nil
	})
}

func (c *Client) TrackPreview(ctx context.Context, source, trackID string, br int) (*URLResult, error) {
	return withCatalogProviders(ctx, c, source, mediaAttemptTimeout, func(ctx context.Context, provider string) (*URLResult, error) {
		var result *URLResult
		var err error
		if provider == config.DownloadProviderNeteaseEnhanced {
			result, err = c.enhancedAudio(ctx, "/song/url/v1", trackID, br, true)
		} else {
			result, err = c.resolveGDURL(ctx, source, trackID, br)
		}
		if err != nil {
			return nil, err
		}
		if err := c.probePreview(ctx, source, result.URL); err != nil {
			return nil, err
		}
		result.Provider = provider
		return result, nil
	})
}

// Only a bounded prefix is read, even when the CDN ignores Range.
func (c *Client) probePreview(ctx context.Context, source, mediaURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes=0-511")
	if referer := coverReferer(source); referer != "" {
		req.Header.Set("Referer", referer)
	}
	r, err := c.downloadClient.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			return u.Err
		}
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK && r.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("preview CDN returned HTTP %d", r.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, 512))
	if err != nil {
		return err
	}
	if len(buf) < 4 || strings.HasPrefix(http.DetectContentType(buf), "text/") || json.Valid(bytes.TrimSpace(buf)) {
		return errors.New("preview CDN returned no audio")
	}
	return nil
}
