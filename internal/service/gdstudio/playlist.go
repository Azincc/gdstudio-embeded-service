package gdstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/model"
)

const neteaseBase = "https://music.163.com"

type neteasePlaylist struct {
	ID          json.Number `json:"id"`
	Name        string      `json:"name"`
	CoverURL    string      `json:"coverImgUrl"`
	TrackCount  int         `json:"trackCount"`
	Description string      `json:"description"`
	Creator     struct {
		Name string `json:"nickname"`
	} `json:"creator"`
	TrackIDs []struct {
		ID json.Number `json:"id"`
	} `json:"trackIds"`
	Tracks []neteaseTrack `json:"tracks"`
}

type neteaseTrack struct {
	ID      json.Number `json:"id"`
	Title   string      `json:"name"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"ar"`
	Album struct {
		Name        string      `json:"name"`
		CoverURL    string      `json:"picUrl"`
		PicID       json.Number `json:"pic"`
		PicIDString string      `json:"pic_str"`
	} `json:"al"`
	Track    int `json:"no"`
	Duration int `json:"dt"`
}

func (p neteasePlaylist) summary() model.ExternalPlaylist {
	return model.ExternalPlaylist{ID: p.ID.String(), Name: p.Name, Creator: p.Creator.Name,
		CoverURL: strings.Replace(p.CoverURL, "http://", "https://", 1), TrackCount: p.TrackCount,
		Description: p.Description}
}

func (s neteaseTrack) item() model.ExternalTrack {
	artists := make([]string, 0, len(s.Artists))
	for _, artist := range s.Artists {
		artists = append(artists, artist.Name)
	}
	return model.ExternalTrack{ID: s.ID.String(), Title: s.Title, Artist: strings.Join(artists, " / "),
		Album: s.Album.Name, Track: s.Track, Duration: s.Duration}
}

func (c *Client) SearchPlaylists(ctx context.Context, query string, limit, offset int) ([]model.ExternalPlaylist, int, error) {
	var result struct {
		Code   int `json:"code"`
		Result struct {
			Playlists []neteasePlaylist `json:"playlists"`
			Count     int               `json:"playlistCount"`
		} `json:"result"`
	}
	err := c.neteaseJSON(ctx, "/api/search/get/web", map[string]string{
		"s": query, "type": "1000", "total": "true", "limit": strconv.Itoa(limit), "offset": strconv.Itoa(offset),
	}, &result)
	if err != nil {
		return nil, 0, err
	}
	if result.Code != 200 {
		return nil, 0, fmt.Errorf("NetEase playlist search code %d", result.Code)
	}
	items := make([]model.ExternalPlaylist, 0, len(result.Result.Playlists))
	for _, row := range result.Result.Playlists {
		if row.ID != "" {
			items = append(items, row.summary())
		}
	}
	return items, result.Result.Count, nil
}

type PlaylistDetail struct {
	model.ExternalPlaylist
	Tracks  []model.ExternalTrack `json:"tracks"`
	Missing int                   `json:"missing"`
}

func (c *Client) GetPlaylist(ctx context.Context, id string) (PlaylistDetail, error) {
	var result struct {
		Code     int             `json:"code"`
		Playlist neteasePlaylist `json:"playlist"`
	}
	err := c.playlistJSON(ctx, c.apiURL, map[string]string{"types": "playlist", "id": id}, &result)
	if err != nil || result.Code != 200 || result.Playlist.ID.String() != id {
		result.Playlist = neteasePlaylist{}
		err = c.neteaseJSON(ctx, "/api/v6/playlist/detail", map[string]string{"id": id, "n": "1000"}, &result)
		if err != nil {
			return PlaylistDetail{}, err
		}
	}
	p := result.Playlist
	if result.Code != 200 || p.ID.String() != id {
		return PlaylistDetail{}, fmt.Errorf("playlist unavailable (code %d)", result.Code)
	}
	order := make([]json.Number, 0, len(p.TrackIDs))
	byID := make(map[json.Number]neteaseTrack, len(p.Tracks))
	for _, t := range p.Tracks {
		byID[t.ID] = t
		if len(p.TrackIDs) == 0 {
			order = append(order, t.ID)
		}
	}
	for _, track := range p.TrackIDs {
		order = append(order, track.ID)
	}
	missing := make([]map[string]json.Number, 0)
	for _, tid := range order {
		if _, ok := byID[tid]; !ok {
			missing = append(missing, map[string]json.Number{"id": tid})
		}
	}
	for start := 0; start < len(missing); start += 50 {
		ids, err := json.Marshal(missing[start:min(start+50, len(missing))])
		if err != nil {
			return PlaylistDetail{}, err
		}
		var enriched struct {
			Code  int            `json:"code"`
			Songs []neteaseTrack `json:"songs"`
		}
		if err := c.neteaseJSON(ctx, "/api/v3/song/detail", map[string]string{"c": string(ids)}, &enriched); err != nil {
			return PlaylistDetail{}, err
		}
		if enriched.Code != 200 {
			return PlaylistDetail{}, fmt.Errorf("NetEase song detail code %d", enriched.Code)
		}
		for _, track := range enriched.Songs {
			byID[track.ID] = track
		}
	}
	detail := PlaylistDetail{ExternalPlaylist: p.summary(), Tracks: make([]model.ExternalTrack, 0, len(order))}
	for _, tid := range order {
		if track, ok := byID[tid]; ok && tid != "" {
			detail.Tracks = append(detail.Tracks, track.item())
		}
	}
	detail.TrackCount = max(detail.TrackCount, len(order))
	detail.Missing = detail.TrackCount - len(detail.Tracks)
	return detail, nil
}

func (c *Client) neteaseJSON(ctx context.Context, path string, params map[string]string, result any) error {
	return c.playlistJSON(ctx, neteaseBase+path, params, result)
}

func (c *Client) playlistJSON(ctx context.Context, endpoint string, params map[string]string, result any) error {
	req := c.client.R().SetContext(ctx).SetQueryParams(params)
	if strings.HasPrefix(endpoint, neteaseBase+"/") {
		req.SetHeader("Referer", neteaseBase+"/").SetHeader("User-Agent", "Mozilla/5.0")
	}
	response, err := req.Get(endpoint)
	if err != nil {
		return fmt.Errorf("playlist request: %w", err)
	}
	if response.IsError() {
		return fmt.Errorf("playlist upstream HTTP %d", response.StatusCode())
	}
	return json.Unmarshal(response.Body(), result)
}
