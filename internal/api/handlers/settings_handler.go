package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/gin-gonic/gin"
)

type settingsStore interface {
	Get(context.Context) (config.SettingsView, error)
	Update(context.Context, config.SettingsPatch) (config.SettingsView, error)
}

type SettingsHandler struct {
	store settingsStore
}

func NewSettingsHandler(store settingsStore) *SettingsHandler {
	return &SettingsHandler{store: store}
}

func (h *SettingsHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	view, err := h.store.Get(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取设置失败"})
		return
	}
	c.JSON(http.StatusOK, view)
}

func (h *SettingsHandler) Update(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	var patch *config.SettingsPatch
	if err := decoder.Decode(&patch); err != nil || patch == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提交只含可编辑字段的 JSON 对象"})
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求正文只能包含一个设置对象"})
		return
	}
	view, err := h.store.Update(c.Request.Context(), *patch)
	if errors.Is(err, config.ErrInvalidSettings) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存设置失败"})
		return
	}
	c.JSON(http.StatusOK, view)
}
