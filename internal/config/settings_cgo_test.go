//go:build cgo

package config

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSettingsPersistWithoutSavingInheritedSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "embed.db")
	open := func(cfg *Config) *SettingsStore {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		store, err := LoadSettings(db, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}

	ctx := context.Background()
	deployment := Config{
		Navidrome: NavidromeConfig{BaseURL: "http://nav:4533", Password: "from-environment", Token: "inherited-token", Salt: "inherited-salt"},
		Worker:    WorkerConfig{MaxConcurrent: 3, PollInterval: 2 * time.Second},
	}
	active := deployment
	store := open(&active)
	workers := 257
	if _, err := store.Update(ctx, SettingsPatch{MaxConcurrent: &workers}); !errors.Is(err, ErrInvalidSettings) {
		t.Fatal("an excessive number of workers must be rejected before restart")
	}
	workers = 5
	view, err := store.Update(ctx, SettingsPatch{MaxConcurrent: &workers})
	if err != nil || !view.RestartRequired || active.Worker.MaxConcurrent != 3 {
		t.Fatalf("saving should leave active workers unchanged: view=%+v err=%v", view, err)
	}
	var saved settingsRow
	if err := store.db.First(&saved).Error; err != nil {
		t.Fatal(err)
	}
	if saved.NavidromePassword != nil {
		t.Fatal("saving a worker setting persisted the environment password")
	}
	encoded, err := json.Marshal(view)
	if err != nil || !view.NavidromePasswordSet || strings.Contains(string(encoded), deployment.Navidrome.Password) {
		t.Fatal("settings response must only report whether a password is configured")
	}
	newServer := "https://new.example.test"
	workers = 8
	if _, err := store.Update(ctx, SettingsPatch{MaxConcurrent: &workers, NavidromeBaseURL: &newServer}); !errors.Is(err, ErrInvalidSettings) {
		t.Fatal("changing the destination must require an explicit password decision")
	}
	view, err = store.Get(ctx)
	if err != nil || view.MaxConcurrent != 5 || view.NavidromeBaseURL != deployment.Navidrome.BaseURL {
		t.Fatal("a rejected update must leave every saved field unchanged")
	}
	empty := ""
	if _, err = store.Update(ctx, SettingsPatch{NavidromeBaseURL: &newServer, NavidromePassword: &empty}); err != nil {
		t.Fatal(err)
	}

	restarted := deployment
	restarted.Worker.PollInterval = time.Second
	worker := open(&restarted)
	view, err = worker.Get(ctx)
	if err != nil || view.RestartRequired || view.NavidromePasswordSet ||
		restarted.Navidrome.BaseURL != newServer || restarted.Navidrome.Password != "" ||
		restarted.Navidrome.Token != "" || restarted.Navidrome.Salt != "" ||
		restarted.Worker.MaxConcurrent != 5 || restarted.Worker.PollInterval != time.Second {
		t.Fatalf("saved overrides and current deployment defaults must survive restart: view=%+v err=%v", view, err)
	}
}

func TestDownloadProviderHotSwitchOnExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "embed.db")
	openDB := func() *gorm.DB {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return db
	}
	db := openDB()
	// Settings saved by a version without provider selection.
	if err := db.Exec(`CREATE TABLE embed_settings (
		id INTEGER PRIMARY KEY, gd_base_url TEXT, navidrome_base_url TEXT, navidrome_username TEXT,
		navidrome_password TEXT, music_dir TEXT, max_concurrent INTEGER, poll_interval TEXT, download_timeout TEXT
	)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO embed_settings (id, max_concurrent) VALUES (1, 4)").Error; err != nil {
		t.Fatal(err)
	}
	deployment := Config{NeteaseEnhanced: NeteaseEnhancedConfig{BaseURL: "http://ncm-api:3000"}}
	load := func(db *gorm.DB, cfg Config) *SettingsStore {
		t.Helper()
		store, err := LoadSettings(db, &cfg)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	api, worker := load(db, deployment), load(openDB(), deployment)
	ctx := context.Background()
	view, err := api.Get(ctx)
	if err != nil || view.DownloadProvider != DownloadProviderGDStudio || !view.NeteaseEnhancedConfigured || view.MaxConcurrent != 4 {
		t.Fatalf("legacy settings migration: view=%+v err=%v", view, err)
	}
	preferred := DownloadProviderNeteaseEnhanced
	view, err = api.Update(ctx, SettingsPatch{DownloadProvider: &preferred})
	if err != nil || view.DownloadProvider != preferred || view.RestartRequired {
		t.Fatalf("saving live preference: view=%+v err=%v", view, err)
	}
	for _, store := range []*SettingsStore{worker, load(openDB(), deployment)} {
		if got, err := store.DownloadProvider(ctx); err != nil || got != preferred {
			t.Fatalf("worker read %q, want %q: %v", got, preferred, err)
		}
	}
	bad := "unknown"
	if _, err := api.Update(ctx, SettingsPatch{DownloadProvider: &bad}); !errors.Is(err, ErrInvalidSettings) {
		t.Fatalf("invalid provider: %v", err)
	}
	disabled := load(db, Config{})
	view, err = disabled.Get(ctx)
	if err != nil || view.NeteaseEnhancedConfigured || view.DownloadProvider != DownloadProviderGDStudio {
		t.Fatalf("without deployment endpoint: view=%+v err=%v", view, err)
	}
	if _, err := disabled.Update(ctx, SettingsPatch{DownloadProvider: &preferred}); !errors.Is(err, ErrInvalidSettings) {
		t.Fatalf("selecting unconfigured provider: %v", err)
	}
}
