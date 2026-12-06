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

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

// ConfigureDownloadProviders sets the trusted API endpoint before workers start.
// Each NetEase download reads the live preference once, including resumed jobs.
func (c *Client) ConfigureDownloadProviders(baseURL string, preference func(context.Context) (string, error)) {
	c.enhancedBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	c.preference = preference
}

// DownloadLinks keeps a single ordered pass over the providers for a transfer.
// The worker asks for the next link if a resolved CDN fails during download.
type DownloadLinks struct {
	client    *Client
	remaining []string
	source    string
	trackID   string
	quality   int
}

func (c *Client) DownloadLinks(ctx context.Context, source, trackID string, quality int) (*DownloadLinks, error) {
	providers, err := c.providerOrder(ctx, source)
	if err != nil {
		return nil, err
	}
	return &DownloadLinks{client: c, remaining: providers, source: source, trackID: trackID, quality: quality}, nil
}

func (c *Client) providerOrder(ctx context.Context, source string) ([]string, error) {
	providers := []string{config.DownloadProviderGDStudio}
	if strings.EqualFold(strings.TrimSpace(source), "netease") && c.enhancedBaseURL != "" {
		preferred := config.DownloadProviderGDStudio
		if c.preference != nil {
			var err error
			preferred, err = c.preference(ctx)
			if err != nil {
				return nil, fmt.Errorf("read provider preference: %w", err)
			}
		}
		providers = append(providers, config.DownloadProviderNeteaseEnhanced)
		if preferred == config.DownloadProviderNeteaseEnhanced {
			providers[0], providers[1] = providers[1], providers[0]
		}
	}
	return providers, nil
}

func (l *DownloadLinks) HasNext() bool { return len(l.remaining) > 0 }

func (l *DownloadLinks) Next(ctx context.Context) (*URLResult, error) {
	var failures []error
	for l.HasNext() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		provider := l.remaining[0]
		l.remaining = l.remaining[1:]
		var result *URLResult
		var err error
		if provider == config.DownloadProviderNeteaseEnhanced {
			result, err = l.client.resolveEnhancedURL(ctx, l.trackID, l.quality)
		} else {
			result, err = l.client.resolveGDURL(ctx, l.source, l.trackID, l.quality)
		}
		if err == nil {
			result.Provider = provider
			l.client.logger.Info("resolved audio download link", zap.String("provider", provider),
				zap.String("track_id", l.trackID), zap.Int("quality", l.quality))
			return result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		failures = append(failures, fmt.Errorf("%s: %w", provider, err))
		l.client.logger.Warn("download link request failed", zap.String("provider", provider),
			zap.String("track_id", l.trackID), zap.Bool("has_fallback", l.HasNext()), zap.Error(err))
	}
	if len(failures) == 0 {
		return nil, errors.New("no remaining download providers")
	}
	return nil, errors.Join(failures...)
}

func enhancedLevel(quality int) string {
	switch quality {
	case 999:
		return "hires"
	case 740:
		return "lossless"
	case 320:
		return "exhigh"
	case 192:
		return "higher"
	default:
		return "standard"
	}
}

func (c *Client) resolveEnhancedURL(ctx context.Context, trackID string, quality int) (*URLResult, error) {
	return c.enhancedAudio(ctx, "/song/download/url/v1", trackID, quality, false)
}

func (c *Client) enhancedAudio(ctx context.Context, path, trackID string, quality int, allowTrial bool) (*URLResult, error) {
	query := url.Values{"id": {trackID}, "level": {enhancedLevel(quality)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.enhancedBaseURL+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.enhancedHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download API returned HTTP %d", resp.StatusCode)
	}
	var response struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return nil, fmt.Errorf("invalid download API response: %w", err)
	}
	if response.Code != 200 {
		return nil, fmt.Errorf("download API returned code %d", response.Code)
	}
	// Versions of the download endpoint return either a record or a singleton list.
	data := bytes.TrimSpace(response.Data)
	if len(data) > 0 && data[0] == '[' {
		var rows []json.RawMessage
		if err := json.Unmarshal(data, &rows); err != nil || len(rows) != 1 {
			return nil, errors.New("download API returned no unique track")
		}
		data = rows[0]
	}
	var track struct {
		ID            json.Number     `json:"id"`
		Code          *int            `json:"code"`
		URL           string          `json:"url"`
		Bitrate       int             `json:"br"`
		Size          int64           `json:"size"`
		Type          string          `json:"type"`
		FreeTrialInfo json.RawMessage `json:"freeTrialInfo"`
	}
	if err := json.Unmarshal(data, &track); err != nil {
		return nil, fmt.Errorf("invalid download API track: %w", err)
	}
	if track.Code != nil && *track.Code != 200 {
		return nil, fmt.Errorf("download unavailable, track code %d", *track.Code)
	}
	if track.ID != "" && track.ID.String() != trackID {
		return nil, errors.New("download API returned a different track")
	}
	if trial := bytes.TrimSpace(track.FreeTrialInfo); !allowTrial && len(trial) != 0 && string(trial) != "null" {
		return nil, errors.New("download API returned a trial clip")
	}
	media, err := url.Parse(track.URL)
	if err != nil || media.Hostname() == "" || media.User != nil || (media.Scheme != "http" && media.Scheme != "https") {
		return nil, errors.New("download API returned no usable audio URL")
	}
	ext := strings.ToLower(track.Type)
	switch ext {
	case "flac", "mp3", "m4a", "ogg":
	default:
		ext = extractExtension(track.URL)
	}
	return &URLResult{URL: track.URL, Bitrate: track.Bitrate / 1000, Size: track.Size, Extension: ext}, nil
}
