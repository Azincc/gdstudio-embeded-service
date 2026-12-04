package repository

import (
	"errors"
	"time"
)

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
