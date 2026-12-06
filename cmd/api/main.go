package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/api"
	"github.com/azin/gdstudio-embed-service/internal/api/handlers"
	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/database"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/azin/gdstudio-embed-service/pkg/logger"
	"go.uber.org/zap"
)

var (
	Version   = "0.2.12"
	CommitSHA = "unknown"
	BuildDate = "unknown"
)

func main() {
	// 加载配置
	cfg, err := config.Load("")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// 初始化日志
	if err := logger.Init(
		cfg.Logging.Level,
		cfg.Logging.Format,
		cfg.Logging.Output,
		cfg.Logging.FilePath,
	); err != nil {
		log.Fatalf("Failed to init logger: %v", err)
	}
	defer logger.Sync()

	if err := run(cfg, logger.Get()); err != nil {
		logger.Error("API stopped", zap.Error(err))
		logger.Sync()
		os.Exit(1)
	}
}

func run(cfg *config.Config, log *zap.Logger) error {
	startedAt := time.Now()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("starting embed-service API",
		zap.String("version", Version),
		zap.String("commit", CommitSHA),
		zap.String("build_date", BuildDate),
		zap.Int("port", cfg.Server.Port),
		zap.String("mode", cfg.Server.Mode))

	// 初始化数据库
	db, err := database.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer database.Close(db, log)

	settingsStore, err := config.LoadSettings(db, cfg)
	if err != nil {
		return fmt.Errorf("load management settings: %w", err)
	}

	// 初始化仓库
	jobRepo := repository.NewJobRepository(db)
	metadataJobRepo := repository.NewMetadataJobRepository(db)
	metadataCandidatesJobRepo := repository.NewMetadataCandidatesJobRepository(db)

	gdClient := gdstudio.NewClient(&cfg.GDStudio, log, Version, cfg.Security.AllowedDownloadHosts...)
	gdClient.ConfigureDownloadProviders(cfg.NeteaseEnhanced.BaseURL, settingsStore.DownloadProvider)
	metadataResolver := metadata.NewResolver(cfg, gdClient, log)

	// 初始化 Handler
	jobHandler := handlers.NewJobHandler(cfg, jobRepo, log, Version, startedAt)
	metadataHandler := handlers.NewMetadataHandler(
		cfg.Storage,
		metadataResolver,
		metadataJobRepo,
		metadataCandidatesJobRepo,
		log,
	)

	// 设置路由
	playlistHandler := handlers.NewPlaylistHandler(cfg.Storage, gdClient, repository.NewPlaylistImportRepository(db), log)
	router := api.SetupRouter(cfg, jobHandler, metadataHandler, handlers.NewSettingsHandler(settingsStore), playlistHandler, handlers.NewTrackSearchHandler(gdClient, log))

	// 启动服务器
	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	log.Info("server listening", zap.String("addr", addr))
	server := &http.Server{
		Addr:              addr,
		Handler:           router,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ErrorLog:          zap.NewStdLog(log),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listen: %w", err)
		}
	case <-ctx.Done():
	}

	log.Info("shutting down server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		server.Close()
		return fmt.Errorf("server shutdown: %w", err)
	}
	return nil
}
