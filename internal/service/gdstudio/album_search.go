package gdstudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/config"
)

// Both album endpoints return the track list of one album. Page that list,
// rather than applying the requested track offset to the album search results.
func (c *Client) searchAlbumPage(ctx context.Context, provider, source, query string, page, limit int) ([]SearchTrack, bool, error) {
	var tracks []SearchTrack
	var err error
	if provider == config.DownloadProviderNeteaseEnhanced {
		tracks, err = c.searchEnhancedAlbum(ctx, query)
	} else {
		tracks, err = c.searchGD(ctx, source+"_album", query, 1, 30)
		for i := range tracks {
			tracks[i].Source = strings.TrimSuffix(tracks[i].Source, "_album")
		}
	}
	if err != nil {
		return nil, false, err
	}
	start := min((page-1)*limit, len(tracks))
	end := min(start+limit, len(tracks))
	return tracks[start:end], end < len(tracks), nil
}

type albumSearchHit struct {
	ID   json.Number `json:"id"`
	Name string      `json:"name"`
}

func (c *Client) searchEnhancedAlbum(ctx context.Context, query string) ([]SearchTrack, error) {
	var search struct {
		Code   int `json:"code"`
		Result *struct {
			Albums []albumSearchHit `json:"albums"`
			Count  *int             `json:"albumCount"`
		} `json:"result"`
	}
	params := url.Values{"keywords": {query}, "type": {"10"}, "limit": {"10"}, "offset": {"0"}}
	if err := c.readSearchJSON(ctx, c.enhancedHTTP, c.enhancedBaseURL+"/cloudsearch", params, &search); err != nil {
		return nil, err
	}
	if search.Code != 200 || search.Result == nil {
		return nil, fmt.Errorf("enhanced album search unavailable (code %d)", search.Code)
	}
	hits := search.Result.Albums
	if hits == nil && (search.Result.Count == nil || *search.Result.Count > 0) {
		return nil, errors.New("enhanced album search response is missing albums")
	}
	if len(hits) == 0 {
		return []SearchTrack{}, nil
	}
	// Preserve the catalog's ranking, including matches across languages.
	index := slices.IndexFunc(hits, func(a albumSearchHit) bool { return a.ID != "" && a.ID != "0" })
	if index < 0 {
		return nil, errors.New("enhanced album search returned no valid album IDs")
	}
	hit := hits[index]

	var detail struct {
		Code  int `json:"code"`
		Album struct {
			ID       json.Number `json:"id"`
			Name     string      `json:"name"`
			CoverURL string      `json:"picUrl"`
		} `json:"album"`
		Songs []neteaseTrack `json:"songs"`
	}
	if err := c.readSearchJSON(ctx, c.enhancedHTTP, c.enhancedBaseURL+"/album", url.Values{"id": {hit.ID.String()}}, &detail); err != nil {
		return nil, err
	}
	if detail.Code != 200 || detail.Album.ID != hit.ID || detail.Songs == nil {
		return nil, fmt.Errorf("enhanced album detail unavailable (code %d)", detail.Code)
	}
	tracks, err := enhancedSearchTracks(detail.Songs)
	if err != nil {
		return nil, err
	}
	for i := range tracks {
		tracks[i].Album = firstNonEmpty(tracks[i].Album, detail.Album.Name, hit.Name)
		if tracks[i].CoverURL == "" {
			tracks[i].CoverURL = strings.Replace(detail.Album.CoverURL, "http://", "https://", 1)
		}
	}
	return tracks, nil
}
