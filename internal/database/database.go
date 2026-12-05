package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Open 初始化内置 SQLite 数据库。
func Open(ctx context.Context, cfg *config.Config) (*gorm.DB, error) {
	if !strings.EqualFold(strings.TrimSpace(cfg.Database.Driver), "sqlite") {
		return nil, fmt.Errorf("unsupported database driver: %s", cfg.Database.Driver)
	}

	if err := ensureSQLiteDir(cfg.Database.DSN); err != nil {
		return nil, err
	}

	sqlDB, err := sql.Open(sqlite.DriverName, cfg.Database.DSN)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	sqlDB.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	sqlDB.SetMaxOpenConns(cfg.Database.MaxOpenConns)
	sqlDB.SetConnMaxLifetime(cfg.Database.ConnMaxLifetime)

	// Two first connections can race while SQLite switches a new file to WAL.
	// That lock upgrade may return SQLITE_BUSY without invoking busy_timeout.
	if err := waitForSQLite(ctx, func() error { return sqlDB.PingContext(ctx) }); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("initialize database connection: %w", err)
	}
	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{})
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := waitForSQLite(ctx, func() error { return repository.InitDB(db.WithContext(ctx)) }); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return db, nil
}

// A peer upgrading an older database can hold the write lock for longer than
// the DSN's busy_timeout. Only retry a lock conflict, until shutdown.
func waitForSQLite(ctx context.Context, operation func() error) error {
	for {
		err := operation()
		if err == nil || err.Error() != "database is locked" {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Close releases all connections. SQLite checkpoints the WAL when the last
// process closes its connection to the database.
func Close(db *gorm.DB, log *zap.Logger) {
	sqlDB, err := db.DB()
	if err == nil {
		err = sqlDB.Close()
	}
	if err != nil {
		log.Warn("close database failed", zap.Error(err))
	}
}

func ensureSQLiteDir(dsn string) error {
	dbPath := sqliteFilePath(dsn)
	if dbPath == "" {
		return nil
	}

	dir := filepath.Dir(dbPath)
	if dir == "." || dir == "" {
		return nil
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create sqlite dir %q: %w", dir, err)
	}
	return nil
}

func sqliteFilePath(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return ""
	}

	if strings.HasPrefix(dsn, "file:") {
		dsn = strings.TrimPrefix(dsn, "file:")
	}
	if idx := strings.Index(dsn, "?"); idx >= 0 {
		dsn = dsn[:idx]
	}

	dsn = strings.TrimSpace(dsn)
	if dsn == ":memory:" || dsn == "" {
		return ""
	}

	return filepath.Clean(dsn)
}
