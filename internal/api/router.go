package api

import (
	"github.com/azin/gdstudio-embed-service/internal/adminui"
	"github.com/azin/gdstudio-embed-service/internal/api/handlers"
	"github.com/azin/gdstudio-embed-service/internal/api/middleware"
	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/pkg/logger"
	"github.com/gin-gonic/gin"
)

// SetupRouter 设置路由
func SetupRouter(
	cfg *config.Config,
	jobHandler *handlers.JobHandler,
	metadataHandler *handlers.MetadataHandler,
	settingsHandler *handlers.SettingsHandler,
	playlists *handlers.PlaylistHandler,
	tracks *handlers.TrackHandler,
) *gin.Engine {
	// 设置 Gin 模式
	gin.SetMode(cfg.Server.Mode)

	r := gin.New()

	// 全局中间件
	log := logger.Get()
	r.Use(middleware.RequestLogger(log), middleware.Recovery(log), middleware.CORS())
	adminui.Register(r)

	// 健康检查（无需认证）
	r.GET("/healthz", jobHandler.Health)
	r.GET("/readyz", jobHandler.Health)

	// API v1 路由组
	v1 := r.Group("/v1")
	if cfg.Security.RateLimit.Enabled {
		v1.Use(middleware.RateLimit(cfg.Security.RateLimit.RequestsPerMinute))
	}
	v1.Use(middleware.Auth(&cfg.Security))
	{
		settings := v1.Group("/settings")
		settings.GET("", settingsHandler.Get)
		settings.PATCH("", settingsHandler.Update)

		// 任务管理
		v1.POST("/jobs", jobHandler.Create)
		v1.GET("/jobs", jobHandler.List)
		v1.GET("/jobs/:id", jobHandler.Get)
		v1.POST("/jobs/:id/pause", jobHandler.Pause)
		v1.POST("/jobs/:id/resume", jobHandler.Resume)
		v1.POST("/jobs/:id/retry", jobHandler.Retry)
		v1.POST("/jobs/:id/cancel", jobHandler.Cancel)
		v1.DELETE("/jobs/:id", jobHandler.Delete)
		v1.POST("/jobs/batch-delete", jobHandler.BatchDelete)
		v1.GET("/external-playlists", playlists.Search)
		v1.GET("/external-tracks", tracks.Search)
		v1.GET("/external-tracks/:id", tracks.Detail)
		v1.GET("/external-tracks/:id/preview", tracks.Preview)
		v1.GET("/external-tracks/:id/cover", tracks.Cover)
		v1.GET("/external-tracks/:id/lyrics", tracks.Lyrics)
		v1.GET("/external-playlists/:id", playlists.Detail)
		v1.GET("/playlist-imports/:id", playlists.ImportStatus)
		v1.POST("/playlist-imports/:id", playlists.Import)
		if metadataHandler != nil {
			v1.POST("/metadata/candidates", metadataHandler.Candidates)
			v1.POST("/metadata/candidates/jobs", metadataHandler.CreateCandidatesJob)
			v1.GET("/metadata/candidates/jobs/:id", metadataHandler.GetCandidatesJob)
			v1.POST("/metadata/apply", metadataHandler.Apply)
			v1.GET("/metadata/jobs/:id", metadataHandler.GetJob)
		}
	}

	return r
}
