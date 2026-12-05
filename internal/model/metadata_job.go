package model

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// SongMetadataReference identifies a library song to inspect or edit.
type SongMetadataReference struct {
	ID          string `json:"id"`
	Path        string `json:"path"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"albumArtist"`
	TrackNumber int    `json:"trackNumber"`
	DiscNumber  int    `json:"discNumber"`
	Year        int    `json:"year"`
	Genre       string `json:"genre"`
	Suffix      string `json:"suffix"`
	LibraryID   string `json:"libraryId"`
}

// MetadataSearchOptions describes the fields explicitly selected by the user
// for a metadata search. Dimensions may contain title, album, and artist.
type MetadataSearchOptions struct {
	Dimensions []string `json:"dimensions"`
	Title      string   `json:"title"`
	Album      string   `json:"album"`
	Artist     string   `json:"artist"`
}

type MetadataCandidatesRequest struct {
	Song   SongMetadataReference `json:"song" binding:"required"`
	Search MetadataSearchOptions `json:"search"`
}

// EditableMetadata is the JSON payload exchanged with Echoes for metadata editing.
type EditableMetadata struct {
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"albumArtist"`
	TrackNumber int    `json:"trackNumber"`
	DiscNumber  int    `json:"discNumber"`
	Year        int    `json:"year"`
	Genre       string `json:"genre"`
	Lyrics      string `json:"lyrics"`
	CoverURL    string `json:"coverUrl"`
	Comment     string `json:"comment"`
	Composer    string `json:"composer"`
	Label       string `json:"label"`
}

// MetadataEdit is the metadata object of an apply request and its queued job.
// Older Echo clients send default values even for fields they have never read.
// Blank strings and non-positive numbers therefore mean "leave unchanged".
// clearFields lists optional fields to remove; clearing takes precedence over a
// supplied value. Lyrics includes the .lrc sidecar, but not the translation.
// Title and artist remain required, and a missing cover never removes artwork.
// Keep write intent out of candidate responses.
type MetadataEdit struct {
	EditableMetadata
	Translation string              `json:"translation,omitempty"`
	ClearFields MetadataClearFields `json:"clearFields,omitempty"`
	// Echo's Song form copies artist into albumArtist without reading it.
	// Set this to intentionally replace an existing album artist with artist.
	SetAlbumArtist bool `json:"setAlbumArtist,omitempty"`
}

type MetadataClearFields []string

func (fields MetadataClearFields) Has(field string) bool { return slices.Contains(fields, field) }

func (fields MetadataClearFields) Validate() error {
	for _, field := range fields {
		switch field {
		case "album", "albumArtist", "trackNumber", "discNumber", "year", "genre", "lyrics", "translation", "comment", "composer", "label":
		default:
			return fmt.Errorf("unsupported metadata.clearFields entry: %q", field)
		}
	}
	return nil
}

// RecordingYear returns the leading year of a recording date (YYYY, YYYY-MM,
// or a full date/timestamp). Never interpret a track number or arbitrary text
// as a year. When an invalid DATE is followed by a valid YEAR, use the latter.
func RecordingYear(dates ...string) int {
	for _, date := range dates {
		date = strings.TrimSpace(date)
		if len(date) < 4 || (len(date) > 4 && date[4] != '-' && date[4] != '/') {
			continue
		}
		if year, err := strconv.ParseUint(date[:4], 10, 16); err == nil && year != 0 {
			return int(year)
		}
	}
	return 0
}

func (r SongMetadataReference) ToEditableMetadata() EditableMetadata {
	return EditableMetadata{
		Title:       r.Title,
		Artist:      r.Artist,
		Album:       r.Album,
		AlbumArtist: r.AlbumArtist,
		TrackNumber: r.TrackNumber,
		DiscNumber:  r.DiscNumber,
		Year:        r.Year,
		Genre:       r.Genre,
	}
}

// MetadataCandidate is a candidate option returned to Echoes.
type MetadataCandidate struct {
	Source     string           `json:"source"`
	TrackID    string           `json:"track_id,omitempty"`
	Confidence float64          `json:"confidence"`
	Metadata   EditableMetadata `json:"metadata"`
}

// MetadataCandidatesResponse is returned by /v1/metadata/candidates.
type MetadataCandidatesResponse struct {
	Current    EditableMetadata    `json:"current"`
	Candidates []MetadataCandidate `json:"candidates"`
}

// MetadataCandidatesJob stores async metadata candidate lookup work.
type MetadataCandidatesJob struct {
	ID             string         `gorm:"primaryKey;size:64" json:"job_id"`
	SongID         string         `gorm:"size:128;index" json:"song_id"`
	LibraryID      string         `gorm:"size:64;index" json:"library_id"`
	SongPath       string         `gorm:"size:1024" json:"song_path"`
	RequestJSON    string         `gorm:"type:text" json:"-"`
	Status         string         `gorm:"size:32;index" json:"status"`
	Message        string         `gorm:"size:512" json:"message"`
	Error          string         `gorm:"size:1024" json:"error"`
	ResultJSON     string         `gorm:"type:text" json:"-"`
	LeaseOwner     string         `gorm:"size:128;index" json:"-"`
	LeaseExpiresAt *time.Time     `gorm:"index" json:"-"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	DeletedAt      gorm.DeletedAt `gorm:"index" json:"-"`
}

func (MetadataCandidatesJob) TableName() string {
	return "metadata_candidate_jobs"
}

// MetadataCandidatesJobResponse is returned by the async candidates job API.
type MetadataCandidatesJobResponse struct {
	JobID     string                      `json:"job_id"`
	Status    string                      `json:"status"`
	Message   string                      `json:"message,omitempty"`
	Error     string                      `json:"error,omitempty"`
	Result    *MetadataCandidatesResponse `json:"result,omitempty"`
	CreatedAt time.Time                   `json:"created_at"`
	UpdatedAt time.Time                   `json:"updated_at"`
}

// MetadataJob stores async metadata apply work.
type MetadataJob struct {
	ID             string         `gorm:"primaryKey;size:64" json:"job_id"`
	SongID         string         `gorm:"size:128;index" json:"song_id"`
	LibraryID      string         `gorm:"size:64;index" json:"library_id"`
	SongPath       string         `gorm:"size:1024" json:"song_path"`
	MetadataJSON   string         `gorm:"type:text" json:"-"`
	Status         string         `gorm:"size:32;index" json:"status"`
	Message        string         `gorm:"size:512" json:"message"`
	Error          string         `gorm:"size:1024" json:"error"`
	FilePath       string         `gorm:"size:1024" json:"file_path"`
	LeaseOwner     string         `gorm:"size:128;index" json:"-"`
	LeaseExpiresAt *time.Time     `gorm:"index" json:"-"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	DeletedAt      gorm.DeletedAt `gorm:"index" json:"-"`
}

func (MetadataJob) TableName() string {
	return "metadata_jobs"
}

const (
	MetadataCandidatesJobStatusQueued        = "queued"
	MetadataCandidatesJobStatusSearchingSong = "searching_song"
	MetadataCandidatesJobStatusMergingData   = "merging_data"
	MetadataCandidatesJobStatusDone          = "done"
	MetadataCandidatesJobStatusFailed        = "failed"

	MetadataJobStatusQueued          = "queued"
	MetadataJobStatusReading         = "reading"
	MetadataJobStatusResolvingCover  = "resolving_cover"
	MetadataJobStatusResolvingLyrics = "resolving_lyrics"
	MetadataJobStatusTagging         = "tagging"
	MetadataJobStatusScanning        = "scanning"
	MetadataJobStatusDone            = "done"
	MetadataJobStatusFailed          = "failed"
)
