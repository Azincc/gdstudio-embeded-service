package gdstudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/service/downloadhttp"
	"github.com/go-resty/resty/v2"
	"go.uber.org/zap"
)

// ErrMetadataNotFound 表示查询正常完成，但没有找到可信的曲目匹配。
var ErrMetadataNotFound = errors.New("metadata not found from search")

// ErrMetadataEmptyResponse 表示 GMusic 搜索接口异常返回了空列表，应继续重试。
var ErrMetadataEmptyResponse = errors.New("gdmusic metadata search returned empty list")

// Client GDStudio API 客户端
type Client struct {
	apiURL          string
	client          *resty.Client
	downloadClient  *http.Client
	logger          *zap.Logger
	enhancedBaseURL string
	enhancedHTTP    *http.Client
	preference      func(context.Context) (string, error)
}

// NewClient 创建客户端
func NewClient(cfg *config.GDStudioConfig, logger *zap.Logger, version string, allowedDownloadHosts ...string) *Client {
	client := resty.New().
		SetTimeout(cfg.Timeout).
		SetRetryCount(cfg.RetryCount).
		SetHeader("User-Agent", "echo-embed/"+strings.TrimPrefix(version, "v"))

	return &Client{
		apiURL:         strings.TrimRight(cfg.BaseURL, "/") + "/api.php",
		client:         client,
		downloadClient: downloadhttp.NewClient(allowedDownloadHosts),
		logger:         logger,
		enhancedHTTP: &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// DownloadClient fetches media from the configured download hosts.
func (c *Client) DownloadClient() *http.Client { return c.downloadClient }

// URLResult 音频 URL 结果
type URLResult struct {
	URL       string `json:"url"`
	Bitrate   int    `json:"br"`
	Size      int64  `json:"size"`
	Extension string `json:"-"`
	Provider  string `json:"-"`
}

// PicResult 封面结果
type PicResult struct {
	URL string `json:"url"`
}

// LyricResult 歌词结果
type LyricResult struct {
	Lyric       string `json:"lyric"`
	Translation string `json:"tlyric"`
}

// MetadataResult GDStudio 搜索返回的可写元数据。
type MetadataResult struct {
	TrackID     string
	Title       string
	Artist      string
	Album       string
	TrackNumber int
	Year        int
	PicID       string
	CoverURL    string
	LyricID     string
	provider    string
}

// ProviderName identifies the catalog that produced the metadata and its auxiliary IDs.
func (m *MetadataResult) ProviderName() string { return m.provider }

// ResolveMetadata 通过搜索结果反查曲目元数据、pic_id、lyric_id。
func (c *Client) ResolveMetadata(source, trackID, title, artist string) (*MetadataResult, error) {
	return c.ResolveMetadataContext(context.Background(), source, trackID, title, artist)
}

// resolveGDMetadata 通过 GD Studio 搜索结果反查曲目元数据。
func (c *Client) resolveGDMetadata(ctx context.Context, source, trackID, title, artist string) (*MetadataResult, error) {
	keywords := buildSearchKeywords(trackID, title, artist)
	if len(keywords) == 0 {
		return nil, fmt.Errorf("search keyword is empty")
	}

	var lastErr error
	sawNonEmptyResponse := false
	for _, keyword := range keywords {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, err := c.searchTracks(ctx, source, keyword, 20)
		if err != nil {
			lastErr = err
			continue
		}
		if len(items) == 0 {
			continue
		}
		sawNonEmptyResponse = true

		if metadata, ok := pickMetadata(items, trackID, title, artist); ok {
			if strings.EqualFold(source, "netease") && trackID != "" && metadata.TrackID != trackID {
				continue
			}
			c.logger.Debug("resolved metadata from gdstudio search",
				zap.String("source", source),
				zap.String("track_id", trackID),
				zap.String("title", metadata.Title),
				zap.String("artist", metadata.Artist),
				zap.String("album", metadata.Album),
				zap.String("pic_id", metadata.PicID),
				zap.String("lyric_id", metadata.LyricID),
				zap.String("keyword", keyword))
			return metadata, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if sawNonEmptyResponse {
		return nil, ErrMetadataNotFound
	}
	return nil, ErrMetadataEmptyResponse
}

// searchGDMetadata returns the GD Studio metadata search results in source
// order. Explicit user searches intentionally do not apply fuzzy matching or
// discard results whose artist differs from the current file tags.
func (c *Client) searchGDMetadata(
	ctx context.Context,
	source string,
	query string,
	count int,
) ([]*MetadataResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("search query is empty")
	}
	if count <= 0 {
		count = 10
	}
	if count > 50 {
		count = 50
	}

	items, err := c.searchTracks(ctx, source, query, count)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrMetadataEmptyResponse
	}

	results := make([]*MetadataResult, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		metadata := metadataFromSearchItem(item)
		if metadata == nil || (metadata.Title == "" && metadata.Artist == "" && metadata.Album == "") {
			continue
		}
		key := metadata.TrackID
		if key == "" {
			key = strings.Join([]string{metadata.Title, metadata.Artist, metadata.Album}, "\x00")
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		results = append(results, metadata)
		if len(results) >= count {
			break
		}
	}
	if len(results) == 0 {
		return nil, ErrMetadataEmptyResponse
	}
	return results, nil
}

// ResolveAuxIDs 通过搜索结果反查 pic_id / lyric_id。
func (c *Client) ResolveAuxIDs(source, trackID, title, artist string) (string, string, error) {
	metadata, err := c.ResolveMetadata(source, trackID, title, artist)
	if err != nil {
		return "", "", err
	}

	return metadata.PicID, metadata.LyricID, nil
}

// ResolveURL 解析播放链接
func (c *Client) ResolveURL(source, trackID string, br int) (*URLResult, error) {
	return c.ResolveURLContext(context.Background(), source, trackID, br)
}

// ResolveURLContext 解析播放链接，并支持取消请求。
func (c *Client) ResolveURLContext(ctx context.Context, source, trackID string, br int) (*URLResult, error) {
	links, err := c.DownloadLinks(ctx, source, trackID, br)
	if err != nil {
		return nil, err
	}
	return links.Next(ctx)
}

func (c *Client) resolveGDURL(ctx context.Context, source, trackID string, br int) (*URLResult, error) {
	c.logger.Info("resolving url",
		zap.String("source", source),
		zap.String("track_id", trackID),
		zap.Int("bitrate", br))

	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParams(map[string]string{
			"types":  "url",
			"source": source,
			"id":     trackID,
			"br":     fmt.Sprintf("%d", br),
		}).
		AddRetryCondition(func(resp *resty.Response, err error) bool {
			if err != nil {
				return true
			}
			status := resp.StatusCode()
			if status == http.StatusOK {
				_, err := parseAudioURL(resp.Body())
				return err != nil
			}
			return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests ||
				status >= http.StatusInternalServerError
		}).
		Get(c.apiURL)

	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode())
	}

	urlResult, err := parseAudioURL(resp.Body())
	if err != nil {
		return nil, err
	}
	c.logger.Info("url resolved",
		zap.Int("requested_quality", br),
		zap.Int("bitrate", urlResult.Bitrate),
		zap.String("extension", urlResult.Extension))
	return urlResult, nil
}

func parseAudioURL(body []byte) (*URLResult, error) {
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("invalid GDStudio audio response: %w", err)
	}
	rawURL, _ := result["url"].(string)
	rawURL = sanitizeURL(rawURL)
	br, hasBitrate := result["br"].(float64)
	if rawURL == "" || rawURL == "err" {
		if msg, ok := result["msg"].(string); ok && strings.TrimSpace(msg) != "" {
			return nil, fmt.Errorf("url resolution failed: %s", msg)
		}
		if errMsg, ok := result["error"].(string); ok && strings.TrimSpace(errMsg) != "" {
			return nil, fmt.Errorf("url resolution failed: %s", errMsg)
		}
		if code, ok := result["code"]; ok {
			return nil, fmt.Errorf("url resolution failed: code=%v", code)
		}
		if _, hasURL := result["url"].(string); hasURL && hasBitrate && br == 0 {
			return nil, errors.New("gdstudio returned no link for this quality")
		}
		return nil, errors.New("invalid GDStudio audio response: missing link")
	}

	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("invalid GDStudio audio URL")
	}
	urlResult := &URLResult{
		URL:       rawURL,
		Bitrate:   int(br),
		Extension: extractExtension(rawURL),
	}
	if sizeVal, ok := result["size"].(float64); ok {
		urlResult.Size = int64(sizeVal)
	}

	return urlResult, nil
}

// ResolveCover 解析封面
func (c *Client) ResolveCover(source, picID string) (string, error) {
	return c.ResolveCoverContext(context.Background(), source, picID)
}

// ResolveCoverContext 解析封面，并支持取消请求。
func (c *Client) ResolveCoverContext(ctx context.Context, source, picID string) (string, error) {
	// 某些源对不同尺寸支持不一致，按尺寸回退尝试。
	return c.resolveCoverWithSizesContext(ctx, source, picID, []int{1000, 640, 500, 300})
}

// ResolveCoverPreviewContext resolves the cover size supported by GDMusic's
// search result flow. Prefer 500px and fall back to 300px.
func (c *Client) ResolveCoverPreviewContext(ctx context.Context, source, picID string) (string, error) {
	return c.resolveCoverWithSizesContext(ctx, source, picID, []int{500, 300})
}

func (c *Client) resolveCoverWithSizesContext(
	ctx context.Context,
	source string,
	picID string,
	sizes []int,
) (string, error) {
	if strings.TrimSpace(picID) == "" {
		return "", nil
	}

	var lastErr error
	for _, size := range sizes {
		coverURL, err := c.resolveCoverWithSizeContext(ctx, source, picID, size)
		if err == nil {
			return coverURL, nil
		}
		lastErr = err
	}

	if lastErr != nil {
		return "", lastErr
	}

	return "", fmt.Errorf("cover url not found")
}

func (c *Client) resolveCoverWithSize(source, picID string, size int) (string, error) {
	return c.resolveCoverWithSizeContext(context.Background(), source, picID, size)
}

func (c *Client) resolveCoverWithSizeContext(ctx context.Context, source, picID string, size int) (string, error) {
	c.logger.Debug("resolving cover",
		zap.String("source", source),
		zap.String("pic_id", picID),
		zap.Int("size", size))

	var result map[string]interface{}
	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParams(map[string]string{
			"types":  "pic",
			"source": source,
			"id":     picID,
			"size":   strconv.Itoa(size),
		}).
		SetResult(&result).
		Get(c.apiURL)

	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode() != 200 {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode())
	}

	rawURL, _ := result["url"].(string)
	if rawURL == "" {
		return "", fmt.Errorf("cover url not found")
	}

	coverURL := sanitizeURL(rawURL)
	c.logger.Debug("cover resolved", zap.String("url", coverURL))

	return coverURL, nil
}

// ResolveLyrics 解析歌词
func (c *Client) ResolveLyrics(source, lyricID string) (*LyricResult, error) {
	return c.ResolveLyricsContext(context.Background(), source, lyricID)
}

// ResolveLyricsContext 解析歌词，并支持取消请求。
func (c *Client) ResolveLyricsContext(ctx context.Context, source, lyricID string) (*LyricResult, error) {
	if lyricID == "" {
		return nil, nil
	}

	c.logger.Debug("resolving lyrics",
		zap.String("source", source),
		zap.String("lyric_id", lyricID))

	var result map[string]interface{}
	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParams(map[string]string{
			"types":  "lyric",
			"source": source,
			"id":     lyricID,
		}).
		SetResult(&result).
		Get(c.apiURL)

	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode())
	}

	lyric, _ := result["lyric"].(string)
	if lyric == "" {
		return nil, fmt.Errorf("lyrics not found")
	}

	lyricResult := &LyricResult{
		Lyric: lyric,
	}

	if tlyric, ok := result["tlyric"].(string); ok {
		lyricResult.Translation = tlyric
	}

	c.logger.Debug("lyrics resolved",
		zap.Int("lyric_length", len(lyricResult.Lyric)),
		zap.Bool("has_translation", lyricResult.Translation != ""))

	return lyricResult, nil
}

// DownloadCover 下载封面数据
func (c *Client) DownloadCover(source, coverURL string) ([]byte, error) {
	return c.DownloadCoverContext(context.Background(), source, coverURL)
}

// DownloadCoverContext 下载封面数据，并支持取消请求。
func (c *Client) DownloadCoverContext(ctx context.Context, source, coverURL string) ([]byte, error) {
	_, data, err := c.downloadCoverCandidate(ctx, source, coverURL)
	return data, err
}

// Return the successful variant as well as its bytes so previews use the same image.
func (c *Client) downloadCoverCandidate(ctx context.Context, source, coverURL string) (string, []byte, error) {
	if coverURL == "" {
		return "", nil, nil
	}

	referer := coverReferer(source)
	candidates := buildCoverCandidates(coverURL)
	var lastErr error

	for _, candidate := range candidates {
		data, err := downloadhttp.DownloadCover(ctx, c.downloadClient, candidate, referer)
		if err == nil {
			return candidate, data, nil
		}
		lastErr = err
	}

	if lastErr != nil {
		return "", nil, lastErr
	}
	return "", nil, fmt.Errorf("cover download failed")
}

// sanitizeURL 清理 URL
func sanitizeURL(raw string) string {
	return strings.NewReplacer(
		"&amp;", "&",
		"&quot;", "\"",
		"&#x27;", "'",
	).Replace(strings.TrimSpace(raw))
}

func coverReferer(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "netease":
		return "https://music.163.com/"
	case "qq":
		return "https://y.qq.com/"
	case "kuwo":
		return "https://www.kuwo.cn/"
	default:
		return ""
	}
}

func buildCoverCandidates(rawURL string) []string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return []string{rawURL}
	}

	var out []string
	seen := map[string]struct{}{}
	add := func(next *url.URL) {
		if next == nil {
			return
		}
		s := next.String()
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	add(u)

	// 一些 CDN 的 query 参数会失效，尝试去掉 query。
	if u.RawQuery != "" {
		noQuery := *u
		noQuery.RawQuery = ""
		add(&noQuery)
	}

	values := u.Query()
	origParam := strings.TrimSpace(values.Get("param"))
	sizeParams := []string{"1000y1000", "640y640", "500y500", "300y300"}

	if origParam != "" {
		// 先尝试原始 param，再尝试常见尺寸回退。
		if sizeParams[0] != origParam {
			sizeParams = append([]string{origParam}, sizeParams...)
		}
		for _, param := range sizeParams {
			withParam := *u
			q := withParam.Query()
			q.Set("param", param)
			withParam.RawQuery = q.Encode()
			add(&withParam)
		}
	} else {
		// 无尺寸参数时补一个常见尺寸，提高兼容性。
		withParam := *u
		q := withParam.Query()
		q.Set("param", sizeParams[0])
		withParam.RawQuery = q.Encode()
		add(&withParam)
	}

	return out
}

func buildSearchKeywords(trackID, title, artist string) []string {
	add := func(m map[string]struct{}, out *[]string, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := m[value]; ok {
			return
		}
		m[value] = struct{}{}
		*out = append(*out, value)
	}

	var out []string
	seen := map[string]struct{}{}

	title = strings.TrimSpace(title)
	artist = normalizeSearchArtist(artist)
	trackID = strings.TrimSpace(trackID)

	firstArtist := artist
	if artists := splitSearchArtists(artist); len(artists) > 0 {
		firstArtist = artists[0]
	}

	if title != "" && firstArtist != "" {
		add(seen, &out, title+" "+firstArtist)
	}
	add(seen, &out, title)
	add(seen, &out, trackID)

	return out
}

func (c *Client) searchTracks(ctx context.Context, source, keyword string, count int) ([]map[string]interface{}, error) {
	if count <= 0 {
		count = 20
	}

	var result []map[string]interface{}
	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParamsFromValues(gdSearchParams(source, keyword, count, 1)).
		SetResult(&result).
		Get(c.apiURL)

	if err != nil {
		return nil, fmt.Errorf("search request failed: %w", err)
	}
	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("search unexpected status code: %d", resp.StatusCode())
	}

	return result, nil
}

func pickAuxIDs(items []map[string]interface{}, trackID, title, artist string) (string, string, bool) {
	metadata, ok := pickMetadata(items, trackID, title, artist)
	if !ok {
		return "", "", false
	}
	return metadata.PicID, metadata.LyricID, true
}

func pickMetadata(items []map[string]interface{}, trackID, title, artist string) (*MetadataResult, bool) {
	normalizedTitle := strings.TrimSpace(title)
	normalizedArtist := normalizeSearchArtist(artist)

	// 1) 优先按 track_id 精确匹配。
	for _, item := range items {
		id := toString(item["id"])
		if trackID == "" || id != trackID {
			continue
		}
		metadata := metadataFromSearchItem(item)
		if metadata != nil {
			return metadata, true
		}
	}

	// 2) track_id 失配时，按标题+艺术家匹配。
	if normalizedTitle != "" {
		for _, item := range items {
			name := toString(item["name"])
			if !strings.EqualFold(strings.TrimSpace(name), normalizedTitle) {
				continue
			}
			// 同时校验艺术家（至少有部分匹配），避免同名歌曲返回错误封面
			if normalizedArtist != "" {
				itemArtist := searchArtistName(item["artist"])
				if itemArtist != "" && !searchArtistsMatch(normalizedArtist, itemArtist) {
					continue
				}
			}
			metadata := metadataFromSearchItem(item)
			if metadata != nil {
				return metadata, true
			}
		}
	}

	// 不再盲目返回第一条有 pic_id 的结果，避免返回无关歌曲的封面。
	return nil, false
}

func normalizeSearchArtist(value string) string {
	value = strings.ReplaceAll(value, "\x00", " / ")
	return strings.TrimSpace(value)
}

func splitSearchArtists(value string) []string {
	value = normalizeSearchArtist(value)
	if value == "" {
		return nil
	}

	parts := []string{value}
	for _, separator := range []string{" / ", "、", ";", ","} {
		var next []string
		for _, part := range parts {
			next = append(next, strings.Split(part, separator)...)
		}
		parts = next
	}

	seen := map[string]struct{}{}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key := strings.ToLower(part)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, part)
	}
	return out
}

func searchArtistsMatch(expected, actual string) bool {
	expectedArtists := splitSearchArtists(expected)
	actualArtists := splitSearchArtists(actual)
	for _, left := range expectedArtists {
		left = normalizeArtistMatchKey(left)
		for _, right := range actualArtists {
			right = normalizeArtistMatchKey(right)
			if left == right || strings.Contains(left, right) || strings.Contains(right, left) {
				return true
			}
		}
	}
	return false
}

func normalizeArtistMatchKey(value string) string {
	value = strings.NewReplacer(
		"’", "'",
		"‘", "'",
		"`", "'",
		"＇", "'",
	).Replace(value)
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

func metadataFromSearchItem(item map[string]interface{}) *MetadataResult {
	if len(item) == 0 {
		return nil
	}

	return &MetadataResult{
		TrackID:     toString(item["id"]),
		Title:       firstNonEmpty(toString(item["name"]), toString(item["title"])),
		Artist:      searchArtistName(item["artist"]),
		Album:       searchAlbumName(item["album"]),
		TrackNumber: firstPositiveInt(item["track_number"], item["trackNumber"], item["no"]),
		Year:        searchYear(item),
		PicID:       toString(item["pic_id"]),
		LyricID:     toString(item["lyric_id"]),
	}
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

func firstPositiveInt(values ...interface{}) int {
	for _, value := range values {
		if n := toInt(value); n > 0 {
			return n
		}
	}
	return 0
}

func searchArtistName(raw interface{}) string {
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	case []interface{}:
		names := make([]string, 0, len(val))
		for _, item := range val {
			if artistMap, ok := item.(map[string]interface{}); ok {
				if name := firstNonEmpty(toString(artistMap["name"]), toString(artistMap["artistName"])); name != "" {
					names = append(names, name)
				}
			} else if name := toString(item); name != "" {
				names = append(names, name)
			}
		}
		return strings.Join(names, " / ")
	case map[string]interface{}:
		return firstNonEmpty(toString(val["name"]), toString(val["artistName"]))
	default:
		return toString(raw)
	}
}

func searchAlbumName(raw interface{}) string {
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	case map[string]interface{}:
		return firstNonEmpty(toString(val["name"]), toString(val["title"]))
	default:
		return toString(raw)
	}
}

func searchYear(item map[string]interface{}) int {
	if year := firstPositiveInt(item["year"]); year > 0 {
		return year
	}
	for _, key := range []string{"publishTime", "publish_time", "date", "publishDate"} {
		raw := toString(item[key])
		if len(raw) >= 4 {
			if year := toInt(raw[:4]); year > 0 {
				return year
			}
		}
	}
	return 0
}

func toString(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(val)
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case float32:
		return strconv.FormatInt(int64(val), 10)
	case int:
		return strconv.Itoa(val)
	case int8, int16, int32, int64:
		return fmt.Sprintf("%d", reflect.ValueOf(val).Int())
	case uint, uint8, uint16, uint32, uint64:
		return fmt.Sprintf("%d", reflect.ValueOf(val).Uint())
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", val))
	}
}

func toInt(v interface{}) int {
	switch val := v.(type) {
	case nil:
		return 0
	case int:
		return val
	case int8, int16, int32, int64:
		return int(reflect.ValueOf(val).Int())
	case uint, uint8, uint16, uint32, uint64:
		return int(reflect.ValueOf(val).Uint())
	case float32:
		return int(val)
	case float64:
		return int(val)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err == nil {
			return n
		}
	}
	return 0
}

// extractExtension 提取文件扩展名
func extractExtension(urlStr string) string {
	u, err := url.Parse(urlStr)
	if err != nil {
		return "mp3"
	}

	path := u.Path
	if idx := strings.LastIndex(path, "."); idx > 0 && idx < len(path)-1 {
		ext := strings.ToLower(path[idx+1:])
		// 只返回常见音频格式
		if ext == "mp3" || ext == "flac" || ext == "m4a" || ext == "ogg" {
			return ext
		}
	}

	return "mp3"
}
