package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type PlaylistHandler struct {
	storage config.StorageConfig
	catalog *gdstudio.Client
	imports *repository.PlaylistImportRepository
	logger  *zap.Logger
}

func NewPlaylistHandler(storage config.StorageConfig, catalog *gdstudio.Client, imports *repository.PlaylistImportRepository, logger *zap.Logger) *PlaylistHandler {
	return &PlaylistHandler{storage: storage, catalog: catalog, imports: imports, logger: logger}
}

func (h *PlaylistHandler) Search(c *gin.Context) {
	query := strings.TrimSpace(c.Query("query"))
	limit, e1 := strconv.Atoi(c.DefaultQuery("limit", "30"))
	offset, e2 := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if query == "" || len(query) > 512 || e1 != nil || e2 != nil || limit < 1 || limit > 50 || offset < 0 || offset > 100000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的歌单搜索参数"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	items, total, err := h.catalog.SearchPlaylists(ctx, query, limit, offset)
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"playlists": items, "has_more": len(items) > 0 && offset+len(items) < total})
}

func (h *PlaylistHandler) Detail(c *gin.Context) {
	id := playlistID(c)
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()
	item, err := h.catalog.GetPlaylist(ctx, id)
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *PlaylistHandler) ImportStatus(c *gin.Context) {
	id := playlistID(c)
	if id == "" {
		return
	}
	library := strings.TrimSpace(c.Query("library_id"))
	if !h.validPlaylistLibrary(c, library) {
		return
	}
	state, err := h.imports.Get(c.Request.Context(), id, library)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusOK, gin.H{"import": nil})
		return
	}
	if err != nil {
		h.storeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"import": state})
}

func (h *PlaylistHandler) Import(c *gin.Context) {
	id := playlistID(c)
	if id == "" {
		return
	}
	var req struct {
		LibraryID   string `json:"library_id"`
		RetryFailed bool   `json:"retry_failed"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的导入参数"})
		return
	}
	library := strings.TrimSpace(req.LibraryID)
	if !h.validPlaylistLibrary(c, library) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()
	batch, err := h.imports.Get(ctx, id, library)
	if err == nil {
		if req.RetryFailed && (batch.Status == model.PlaylistImportPartial || batch.Status == model.PlaylistImportFailed) {
			if err := h.imports.Retry(ctx, batch); err != nil {
				h.storeError(c, err)
				return
			}
			batch, err = h.imports.Get(ctx, id, library)
			if err != nil {
				h.storeError(c, err)
				return
			}
		}
		c.JSON(http.StatusAccepted, gin.H{"import": batch})
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		h.storeError(c, err)
		return
	}
	detail, err := h.catalog.GetPlaylist(ctx, id)
	if err != nil {
		h.upstreamError(c, err)
		return
	}
	if len(detail.Tracks) == 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "歌单没有可离线的曲目"})
		return
	}
	tracks := make([]model.PlaylistImportTrack, 0, len(detail.Tracks))
	for _, track := range detail.Tracks {
		tracks = append(tracks, model.PlaylistImportTrack{ExternalTrack: track})
	}
	batch, err = h.imports.Create(ctx, &model.PlaylistImport{
		ID: uuid.NewString(), ExternalID: id, LibraryID: library, Name: detail.Name,
		Status: model.PlaylistImportPending, Total: detail.TrackCount, Unavailable: detail.Missing,
		Tracks: tracks, NextCheck: time.Now(),
	})
	if err != nil {
		h.storeError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"import": batch})
}

func playlistID(c *gin.Context) string {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的网易云歌单 ID"})
		return ""
	}
	return strconv.FormatUint(id, 10)
}

func (h *PlaylistHandler) validPlaylistLibrary(c *gin.Context, library string) bool {
	if library == "" || len(library) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的音乐库"})
		return false
	}
	if _, err := h.storage.LibraryDir(library); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	return true
}

func (h *PlaylistHandler) upstreamError(c *gin.Context, err error) {
	h.logger.Warn("external playlist request failed", zap.Error(err))
	c.JSON(http.StatusBadGateway, gin.H{"error": "网易云歌单暂时无法读取，请稍后重试"})
}

func (h *PlaylistHandler) storeError(c *gin.Context, err error) {
	h.logger.Error("playlist import store", zap.Error(err))
	c.JSON(http.StatusInternalServerError, gin.H{"error": "歌单导入状态暂时无法保存或读取"})
}
