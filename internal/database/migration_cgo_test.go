//go:build cgo

package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestConcurrentStartupMigratesSharedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "embed.db")
	cfg := &config.Config{Database: config.DatabaseConfig{
		Driver: "sqlite", MaxOpenConns: 1, MaxIdleConns: 1,
		DSN: "file:" + filepath.ToSlash(path) + "?_journal_mode=WAL&_busy_timeout=5000",
	}}
	// Version 1 predates playlist imports. Both processes may attempt the upgrade.
	old, err := sql.Open("sqlite3", cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("CREATE TABLE embed_schema_migrations (version INTEGER PRIMARY KEY); INSERT INTO embed_schema_migrations VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			db, err := Open(context.Background(), cfg)
			if err == nil {
				err = db.Exec("SELECT id FROM metadata_candidate_jobs UNION ALL SELECT id FROM playlist_imports LIMIT 1").Error
				Close(db, zap.NewNop())
			}
			results <- err
		}()
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected last connection to checkpoint and remove the WAL, stat error: %v", err)
	}
}

func TestStartupWaitsForSchemaWriter(t *testing.T) {
	cfg := &config.Config{Database: config.DatabaseConfig{
		Driver: "sqlite", MaxOpenConns: 1, MaxIdleConns: 1,
		DSN: "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "busy.db")) + "?_journal_mode=WAL&_busy_timeout=10",
	}}
	peer, err := sql.Open("sqlite3", cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	tx, err := peer.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TABLE existing_data (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		db, err := Open(ctx, cfg)
		if err == nil {
			Close(db, zap.NewNop())
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("open finished while the peer held the schema lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
