package navidrome

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
)

type Song struct {
	ID      string  `json:"id"`
	Path    string  `json:"path"`
	Title   string  `json:"title"`
	Artist  string  `json:"artist"`
	Album   string  `json:"album"`
	Bitrate int     `json:"bitRate"`
	Size    int64   `json:"size"`
	Seconds float64 `json:"duration"`
}

type Playlist struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Songs []Song `json:"entry"`
}

type playlistResponse struct {
	Status string `json:"status"`
	Error  struct {
		Code int `json:"code"`
	} `json:"error"`
	Playlists struct {
		Items []Playlist `json:"playlist"`
	} `json:"playlists"`
	Playlist Playlist `json:"playlist"`
	Search   struct {
		Songs []Song `json:"song"`
	} `json:"searchResult3"`
}

func (c *Client) ListSongs(ctx context.Context, offset int) ([]Song, error) {
	response, err := c.playlistRequest(ctx, "search3", url.Values{
		"query": {""}, "artistCount": {"0"}, "albumCount": {"0"},
		"songCount": {"500"}, "songOffset": {strconv.Itoa(offset)},
	}, false)
	return response.Search.Songs, err
}

func (c *Client) ListPlaylists(ctx context.Context) ([]Playlist, error) {
	response, err := c.playlistRequest(ctx, "getPlaylists", url.Values{}, false)
	return response.Playlists.Items, err
}

func (c *Client) GetPlaylist(ctx context.Context, id string) (Playlist, error) {
	response, err := c.playlistRequest(ctx, "getPlaylist", url.Values{"id": {id}}, false)
	return response.Playlist, err
}

func (c *Client) CreatePlaylist(ctx context.Context, name string) (Playlist, error) {
	response, err := c.playlistRequest(ctx, "createPlaylist", url.Values{"name": {name}}, true)
	return response.Playlist, err
}

func (c *Client) RenamePlaylist(ctx context.Context, id, name string) error {
	_, err := c.playlistRequest(ctx, "updatePlaylist", url.Values{
		"playlistId": {id}, "name": {name}, "public": {"false"},
	}, true)
	return err
}

func (c *Client) ReplacePlaylistSongs(ctx context.Context, id string, songs []string) error {
	_, err := c.playlistRequest(ctx, "createPlaylist", url.Values{"playlistId": {id}, "songId": songs}, true)
	return err
}

func (c *Client) playlistRequest(ctx context.Context, method string, args url.Values, write bool) (playlistResponse, error) {
	for key, val := range c.authParams() {
		args.Set(key, val)
	}
	var result struct {
		Response playlistResponse `json:"subsonic-response"`
	}
	req := c.client.R().SetContext(ctx)
	endpoint := c.cfg.BaseURL + "/rest/" + method
	if write {
		req.SetFormDataFromValues(args)
	} else {
		req.SetQueryParamsFromValues(args)
	}
	verb := "GET"
	if write {
		verb = "POST"
	}
	resp, err := req.Execute(verb, endpoint)
	if err != nil {
		return playlistResponse{}, fmt.Errorf("could not reach Navidrome for %s", method)
	}
	if resp.IsError() {
		return playlistResponse{}, fmt.Errorf("Navidrome %s HTTP %d", method, resp.StatusCode())
	}
	if err := json.Unmarshal(resp.Body(), &result); err != nil || result.Response.Status != "ok" {
		return playlistResponse{}, fmt.Errorf("Navidrome %s failed (code %d)", method, result.Response.Error.Code)
	}
	return result.Response, nil
}
