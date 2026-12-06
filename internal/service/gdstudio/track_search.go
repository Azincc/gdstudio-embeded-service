package gdstudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

type SearchTrack struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Artist   []string `json:"artist"`
	Album    string   `json:"album"`
	PicID    string   `json:"pic_id"`
	LyricID  string   `json:"lyric_id"`
	Source   string   `json:"source"`
	CoverURL string   `json:"cover_url,omitempty"`
}

type TrackSearchResult struct {
	Tracks   []SearchTrack `json:"tracks"`
	Provider string        `json:"provider"`
	Type     string        `json:"type"`
	HasMore  bool          `json:"has_more"`
}

// SearchExternalTracks returns one provider's page in its original order.
func (c *Client) SearchExternalTracks(ctx context.Context, source, query, kind string, page, limit int) (*TrackSearchResult, error) {
	providers, err := c.providerOrder(ctx, source)
	if err != nil {
		return nil, err
	}
	var failures []error
	var emptyGDPage *TrackSearchResult
	for i, provider := range providers {
		// A stalled primary must leave enough time for the other provider.
		attempt, cancel := context.WithTimeout(ctx, 8*time.Second)
		var tracks []SearchTrack
		switch {
		case kind == "album":
			tracks, err = c.searchAlbum(attempt, provider, source, query)
		case provider == config.DownloadProviderNeteaseEnhanced:
			tracks, err = c.searchEnhanced(attempt, query, page, limit)
		default:
			tracks, err = c.searchGD(attempt, source, query, page, limit)
		}
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			result := &TrackSearchResult{Tracks: tracks, Provider: provider, Type: kind, HasMore: len(tracks) >= limit}
			if kind == "album" {
				start := min((page-1)*limit, len(tracks))
				end := min(start+limit, len(tracks))
				result.Tracks, result.HasMore = tracks[start:end], end < len(tracks)
			}
			// GD can signal an outage with an empty first song page or an
			// empty full album (even when requesting its second track page).
			if provider == config.DownloadProviderGDStudio && len(tracks) == 0 && (kind == "album" || page == 1) && i+1 < len(providers) {
				emptyGDPage = result
				continue
			}
			return result, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", provider, err))
		c.logger.Warn("track search provider failed", zap.String("provider", provider), zap.Error(err))
	}
	if emptyGDPage != nil {
		return emptyGDPage, nil
	}
	return nil, errors.Join(failures...)
}

func gdSearchParams(source, query string, limit, page int) url.Values {
	return url.Values{"types": {"search"}, "source": {source}, "name": {query}, "count": {strconv.Itoa(limit)}, "pages": {strconv.Itoa(page)}}
}

func (c *Client) searchGD(ctx context.Context, source, query string, page, limit int) ([]SearchTrack, error) {
	var rows []map[string]any
	if err := c.readSearchJSON(ctx, c.client.GetClient(), c.apiURL, gdSearchParams(source, query, limit, page), &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("GD search response is missing the track list")
	}
	tracks := make([]SearchTrack, 0, len(rows))
	for _, row := range rows {
		id := toString(row["id"])
		if id == "" {
			continue
		}
		artists := make([]string, 0)
		if list, ok := row["artist"].([]any); ok {
			for _, artist := range list {
				if name := searchArtistName(artist); name != "" {
					artists = append(artists, name)
				}
			}
		} else if name := searchArtistName(row["artist"]); name != "" {
			artists = append(artists, name)
		}
		tracks = append(tracks, SearchTrack{ID: id, Name: firstNonEmpty(toString(row["name"]), toString(row["title"])), Artist: artists,
			Album: searchAlbumName(row["album"]), PicID: toString(row["pic_id"]), LyricID: firstNonEmpty(toString(row["lyric_id"]), id),
			Source: firstNonEmpty(toString(row["source"]), source)})
	}
	if len(rows) > 0 && len(tracks) == 0 {
		return nil, errors.New("GD search returned no valid track IDs")
	}
	return tracks, nil
}

func (c *Client) searchEnhanced(ctx context.Context, query string, page, limit int) ([]SearchTrack, error) {
	offset := (page - 1) * limit
	params := url.Values{"keywords": {query}, "type": {"1"}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	var body struct {
		Code   int `json:"code"`
		Result *struct {
			Songs     []neteaseTrack `json:"songs"`
			SongCount *int           `json:"songCount"`
		} `json:"result"`
	}
	if err := c.readSearchJSON(ctx, c.enhancedHTTP, c.enhancedBaseURL+"/cloudsearch", params, &body); err != nil {
		return nil, err
	}
	if body.Code != 200 || body.Result == nil {
		return nil, fmt.Errorf("enhanced search unavailable (code %d)", body.Code)
	}
	rows := body.Result.Songs
	if rows == nil && (body.Result.SongCount == nil || *body.Result.SongCount > offset) {
		return nil, errors.New("enhanced search response is missing tracks")
	}
	return enhancedSearchTracks(rows)
}

func enhancedSearchTracks(rows []neteaseTrack) ([]SearchTrack, error) {
	tracks := make([]SearchTrack, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			continue
		}
		artists := make([]string, 0, len(row.Artists))
		for _, artist := range row.Artists {
			if name := strings.TrimSpace(artist.Name); name != "" {
				artists = append(artists, name)
			}
		}
		tracks = append(tracks, SearchTrack{ID: row.ID.String(), Name: row.Title, Artist: artists, Album: row.Album.Name,
			PicID: firstNonEmpty(row.Album.PicIDString, row.Album.PicID.String()), LyricID: row.ID.String(), Source: "netease",
			CoverURL: strings.Replace(row.Album.CoverURL, "http://", "https://", 1)})
	}
	if len(rows) > 0 && len(tracks) == 0 {
		return nil, errors.New("enhanced search returned no valid track IDs")
	}
	return tracks, nil
}

func (c *Client) readSearchJSON(ctx context.Context, client *http.Client, endpoint string, params url.Values, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.client.Header.Get("User-Agent"))
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		var transportErr *url.Error
		if errors.As(err, &transportErr) {
			return transportErr.Err // Omit search terms in error logs.
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("search returned HTTP %d", resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	decoder.UseNumber()
	return decoder.Decode(dest)
}
