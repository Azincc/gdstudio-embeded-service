package repository

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Select and lease in one UPDATE. SQLite acquires the write lock before it
// reads the candidate, even when another process is polling the same queue.
func claimOldest[T any](db, eligible *gorm.DB, changes map[string]interface{}) (*T, error) {
	candidate := eligible.Model(new(T)).Select("id").Order("created_at ASC, id ASC").Limit(1)
	var job T
	result := db.Model(&job).Where("id = (?)", candidate).Clauses(clause.Returning{}).Updates(changes)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	return &job, nil
}

const (
	DefaultLeaseDuration  = 30 * time.Second
	DefaultLeaseHeartbeat = 10 * time.Second
)

var (
	ErrJobCancelled     = errors.New("job cancelled")
	ErrJobPaused        = errors.New("job paused")
	ErrJobStateConflict = errors.New("invalid job state for action")
	ErrLowestQuality    = errors.New("job already uses the lowest quality tier")
	ErrLeaseLost        = errors.New("job lease lost")
)
