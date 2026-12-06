package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/database"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/service/gdstudio"
	"github.com/azin/gdstudio-embed-service/internal/service/metadata"
	"github.com/azin/gdstudio-embed-service/internal/service/navidrome"
	"github.com/azin/gdstudio-embed-service/internal/service/tagger"
	"github.com/azin/gdstudio-embed-service/internal/worker"
	"github.com/azin/gdstudio-embed-service/pkg/logger"
	"go.uber.org/zap"
)

var (
	Version   = "0.2.12"
	CommitSHA = "unknown"
	BuildDate = "unknown"
)

func main() {
	cfg, err := config.Load("")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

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
		logger.Error("worker stopped", zap.Error(err))
		logger.Sync()
		os.Exit(1)
	}
}

func run(cfg *config.Config, log *zap.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	db, err := database.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer database.Close(db, log)

	settingsStore, err := config.LoadSettings(db, cfg)
	if err != nil {
		return fmt.Errorf("load management settings: %w", err)
	}

	log.Info("starting embed-service Worker",
		zap.String("version", Version),
		zap.String("commit", CommitSHA),
		zap.String("build_date", BuildDate),
		zap.Int("concurrency", cfg.Worker.MaxConcurrent),
		zap.Duration("poll_interval", cfg.Worker.PollInterval))

	jobRepo := repository.NewJobRepository(db)
	metadataJobRepo := repository.NewMetadataJobRepository(db)
	gdClient := gdstudio.NewClient(&cfg.GDStudio, log, Version, cfg.Security.AllowedDownloadHosts...)
	gdClient.ConfigureDownloadProviders(cfg.NeteaseEnhanced.BaseURL, settingsStore.DownloadProvider)
	naviClient := navidrome.NewClient(&cfg.Navidrome, log)
	taggerService := tagger.NewTagger(log)

	if err := naviClient.PingContext(ctx); err != nil {
		log.Warn("navidrome ping failed", zap.Error(err))
	} else {
		log.Info("navidrome connection successful")
	}

	if err := os.MkdirAll(cfg.Storage.WorkDir, 0755); err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}

	downloadTask := worker.NewDownloadTask(
		cfg,
		jobRepo,
		gdClient,
		naviClient,
		taggerService,
		log,
	)
	runner := worker.NewRunner(
		jobRepo,
		downloadTask,
		log,
		cfg.Worker.MaxConcurrent,
		cfg.Worker.PollInterval,
	)
	metadataResolver := metadata.NewResolver(cfg, gdClient, log)
	metadataTask := worker.NewMetadataApplyTask(
		cfg,
		metadataJobRepo,
		metadataResolver,
		taggerService,
		naviClient,
		log,
	)
	metadataRunner := worker.NewMetadataRunner(
		metadataJobRepo,
		metadataTask,
		log,
		cfg.Worker.PollInterval,
	)
	playlistImports := worker.NewPlaylistImportRunner(repository.NewPlaylistImportRepository(db), jobRepo, naviClient, cfg.Storage, log)

	candidatesRunner := worker.NewCandidatesRunner(repository.NewMetadataCandidatesJobRepository(db), metadataResolver, log)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		candidatesRunner.Run(ctx, cfg.Worker.MaxConcurrent, cfg.Worker.PollInterval)
	}()
	go func() {
		defer wg.Done()
		runner.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		metadataRunner.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		playlistImports.Run(ctx)
	}()

	log.Info("worker started", zap.Int("concurrency", cfg.Worker.MaxConcurrent))

	<-ctx.Done()
	log.Info("shutting down worker...")
	wg.Wait()
	return nil
}
