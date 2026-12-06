package model

import "time"

type ExternalPlaylist struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Creator     string `json:"creator"`
	CoverURL    string `json:"cover_url"`
	TrackCount  int    `json:"track_count"`
	Description string `json:"description,omitempty"`
}

type ExternalTrack struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Artist   string `json:"artist"`
	Album    string `json:"album"`
	CoverURL string `json:"cover_url,omitempty"`
	PicID    string `json:"pic_id,omitempty"`
	Track    int    `json:"track_number"`
	Duration int    `json:"duration_ms"`
}

type PlaylistImportTrack struct {
	ExternalTrack
	JobID  string
	SongID string
}

const (
	PlaylistImportPending = "pending"
	PlaylistImportRunning = "running"
	PlaylistImportDone    = "done"
	PlaylistImportPartial = "partial"
	PlaylistImportFailed  = "failed"
)

type PlaylistImport struct {
	ID           string                `json:"id"`
	ExternalID   string                `json:"external_id" gorm:"uniqueIndex:playlist_import_target"`
	LibraryID    string                `json:"library_id" gorm:"uniqueIndex:playlist_import_target"`
	Name         string                `json:"name"`
	PlaylistID   string                `json:"playlist_id,omitempty"`
	PlaylistName string                `json:"playlist_name,omitempty"`
	Status       string                `json:"status" gorm:"index"`
	Total        int                   `json:"total"`
	Added        int                   `json:"added"`
	Failed       int                   `json:"failed"`
	Error        string                `json:"error,omitempty"`
	UpdatedAt    time.Time             `json:"updated_at"`
	Tracks       []PlaylistImportTrack `json:"-" gorm:"serializer:json"`
	Published    []string              `json:"-" gorm:"serializer:json"`
	Publishing   []string              `json:"-" gorm:"serializer:json"`
	Prepared     bool                  `json:"-"`
	Unavailable  int                   `json:"-"`
	IndexChecks  int                   `json:"-"`
	Attempts     int                   `json:"-"`
	NextCheck    time.Time             `json:"-" gorm:"index"`
	LeaseOwner   string                `json:"-"`
	LeaseUntil   *time.Time            `json:"-"`
}
