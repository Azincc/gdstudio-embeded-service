package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type TrackHandler struct {
	catalog *gdstudio.Client
	log     *zap.Logger
}

func NewTrackHandler(catalog *gdstudio.Client, log *zap.Logger) *TrackHandler {
	return &TrackHandler{catalog: catalog, log: log}
}

func (h *TrackHandler) Search(c *gin.Context) {
	query := strings.TrimSpace(c.Query("query"))
	source := strings.ToLower(strings.TrimSpace(c.DefaultQuery("source", "netease")))
	kind := c.DefaultQuery("type", "song")
	page, pageErr := strconv.Atoi(c.DefaultQuery("page", "1"))
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if query == "" || len(query) > 512 || source == "" || len(source) > 32 || (kind != "song" && kind != "album") ||
		pageErr != nil || page < 1 || page > 10000 || limitErr != nil || limit < 1 || limit > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的歌曲搜索参数"})
		return
	}
	result, err := h.catalog.SearchExternalTracks(c.Request.Context(), source, query, kind, page, limit)
	if err != nil {
		h.log.Warn("external track search failed", zap.String("source", source), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": "歌曲搜索接口暂时不可用，请稍后重试"})
		return
	}
	c.JSON(http.StatusOK, result)
}
