package model

import (
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"
)

// DownloadQuality is the starting GDStudio quality tier for new downloads.
const DownloadQuality = 999

var downloadQualityTiers = [...]int{DownloadQuality, 740, 320, 192, 128}

// RequestedDownloadQuality maps saved job settings, including legacy values, to a tier.
func RequestedDownloadQuality(quality string) int {
	tier, _ := strconv.Atoi(quality)
	if slices.Contains(downloadQualityTiers[:], tier) {
		return tier
	}
	return DownloadQuality
}

// LowerDownloadQuality returns the next tier or zero at the lowest tier.
func LowerDownloadQuality(quality string) int {
	index := slices.Index(downloadQualityTiers[:], RequestedDownloadQuality(quality))
	if index == len(downloadQualityTiers)-1 {
		return 0
	}
	return downloadQualityTiers[index+1]
}

// Job 下载任务模型
type Job struct {
	ID             string `gorm:"primaryKey;size:64" json:"id"`
	IdempotencyKey string `gorm:"uniqueIndex;size:255;not null" json:"idempotency_key"`
	Source         string `gorm:"size:32;not null" json:"source"`
	TrackID        string `gorm:"size:64;not null" json:"track_id"`
	PicID          string `gorm:"size:64" json:"pic_id"`
	LyricID        string `gorm:"size:64" json:"lyric_id"`
	LibraryID      string `gorm:"size:64;not null" json:"library_id"`
	Quality        string `gorm:"size:16" json:"quality"`

	// 元数据
	Title       string `gorm:"size:255" json:"title"`
	Artist      string `gorm:"size:255" json:"artist"`
	AlbumArtist string `gorm:"size:255" json:"album_artist"`
	// AlbumArtistSource 标记本地 Album Artist 回退策略。
	AlbumArtistSource string `gorm:"size:32" json:"-"`
	Album             string `gorm:"size:255" json:"album"`
	TrackNumber       int    `json:"track_number"`
	Year              int    `json:"year"`

	// 任务状态
	Status  string `gorm:"size:32;not null;index" json:"status"`
	Message string `gorm:"size:512" json:"message"`

	// 进度信息
	Progress            int   `json:"progress"` // 0-100
	TotalBytes          int64 `json:"total_bytes"`
	CompletedBytes      int64 `json:"completed_bytes"`
	SpeedBytesPerSecond int64 `json:"speed_bytes_per_second"`

	// 结果信息
	FilePath string `gorm:"size:512" json:"file_path"`
	FileSize int64  `json:"file_size"`
	Duration int    `json:"duration"` // 秒
	Bitrate  int    `json:"bitrate"`  // kbps

	// 错误信息
	Error       string     `gorm:"size:1024" json:"error"`
	RetryCount  int        `json:"retry_count"`
	LastRetryAt *time.Time `json:"last_retry_at"`

	// 租约信息用于防止多个 Worker 重复处理，并让崩溃后的任务可被重新领取。
	LeaseOwner     string     `gorm:"size:128;index" json:"-"`
	LeaseExpiresAt *time.Time `gorm:"index" json:"-"`

	// 时间戳
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	DeletedAt gorm.DeletedAt `gorm:"index" json:"-"`
}

// TableName 表名
func (Job) TableName() string {
	return "jobs"
}

// TrackMetadata 曲目元数据
type TrackMetadata struct {
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	TrackNumber int
	DiscNumber  int
	Year        int
	Date        string
	Genre       string
	Composer    string
	Label       string
	Comment     string
	CoverURL    string
	CoverData   []byte
	Lyrics      string
	Translation string              // 翻译歌词
	ClearFields MetadataClearFields // nil for downloads: merge supplied values only
	// Locally derived download defaults only fill missing source tags.
	TitleFallback       bool
	AlbumArtistFallback bool
}

// JobStatus 任务状态常量
const (
	AlbumArtistSourceFallbackFirstArtist = "fallback_first_artist"
	AlbumArtistSourceFallbackArtist      = "fallback_artist"
)

const (
	JobStatusQueued      = "queued"
	JobStatusResolving   = "resolving"
	JobStatusDownloading = "downloading"
	JobStatusPaused      = "paused"
	JobStatusTagging     = "tagging"
	JobStatusMoving      = "moving"
	JobStatusScanning    = "scanning"
	JobStatusDone        = "done"
	JobStatusFailed      = "failed"
	JobStatusCancelled   = "cancelled"
)
