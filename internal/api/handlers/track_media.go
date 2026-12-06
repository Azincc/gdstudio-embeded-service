package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func trackQuery(c *gin.Context) (id, source string, valid bool) {
	id = strings.TrimSpace(c.Param("id"))
	source = strings.ToLower(strings.TrimSpace(c.DefaultQuery("source", "netease")))
	if id == "" || len(id) > 128 || source == "" || len(source) > 32 || len(c.Query("pic_id")) > 128 || len(c.Query("lyric_id")) > 128 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的歌曲参数"})
		return "", "", false
	}
	return id, source, true
}

func (h *TrackHandler) upstreamError(c *gin.Context, err error) {
	h.log.Warn("external track lookup failed", zap.String("route", c.FullPath()), zap.Error(err))
	c.JSON(http.StatusBadGateway, gin.H{"error": "音源暂时无法提供此歌曲资源"})
}

func (h *TrackHandler) Detail(c *gin.Context) {
	id, source, ok := trackQuery(c)
	if !ok {
		return
	}
	meta, err := h.catalog.ResolveMetadataContext(c.Request.Context(), source, id, "", "")
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	artists := []string{}
	if meta.Artist != "" {
		artists = strings.Split(meta.Artist, " / ")
	}
	c.JSON(http.StatusOK, gin.H{"id": meta.TrackID, "name": meta.Title, "artist": artists, "album": meta.Album, "track_number": meta.TrackNumber, "year": meta.Year, "pic_id": meta.PicID, "cover_url": meta.CoverURL, "lyric_id": meta.LyricID, "source": source})
}

func (h *TrackHandler) Cover(c *gin.Context) {
	id, source, ok := trackQuery(c)
	if !ok {
		return
	}
	cover, _, err := h.catalog.TrackCover(c.Request.Context(), source, id, c.Query("pic_id"), nil)
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": cover})
}

func (h *TrackHandler) Lyrics(c *gin.Context) {
	id, source, ok := trackQuery(c)
	if !ok {
		return
	}
	lyrics, err := h.catalog.TrackLyrics(c.Request.Context(), source, id, c.Query("lyric_id"))
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	c.JSON(http.StatusOK, lyrics)
}

func (h *TrackHandler) Preview(c *gin.Context) {
	id, source, ok := trackQuery(c)
	if !ok {
		return
	}
	br, err := strconv.Atoi(c.DefaultQuery("br", "320"))
	if err != nil || (br != 128 && br != 192 && br != 320 && br != 740 && br != 999) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的试听音质"})
		return
	}
	audio, err := h.catalog.TrackPreview(c.Request.Context(), source, id, br)
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"url": audio.URL, "br": audio.Bitrate, "size": audio.Size, "suffix": audio.Extension, "provider": audio.Provider})
}
