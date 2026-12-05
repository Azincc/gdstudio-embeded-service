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
