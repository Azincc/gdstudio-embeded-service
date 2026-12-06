package repository

import (
	"fmt"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// JobRepository 任务仓库
type JobRepository struct {
	db *gorm.DB
}

var downloadableStatuses = []string{model.JobStatusQueued, model.JobStatusResolving, model.JobStatusDownloading}

var processingStatuses = []string{
	model.JobStatusResolving, model.JobStatusDownloading,
	model.JobStatusTagging, model.JobStatusMoving, model.JobStatusScanning,
}

// NewJobRepository 创建任务仓库
func NewJobRepository(db *gorm.DB) *JobRepository {
	return &JobRepository{db: db}
}

// Create 创建任务
func (r *JobRepository) Create(job *model.Job) error {
	return r.db.Create(job).Error
}

// FindByID 根据 ID 查询任务
func (r *JobRepository) FindByID(id string) (*model.Job, error) {
	var job model.Job
	err := r.db.Where("id = ?", id).First(&job).Error
	if err != nil {
		return nil, err
	}
	return &job, nil
}

// CreateOrReuse returns the row for this idempotency key and the ID of any
// replaced job whose temporary files can be removed after the commit.
func (r *JobRepository) CreateOrReuse(candidate model.Job, force bool) (*model.Job, string, error) {
	var replaced model.Job
	err := r.db.Transaction(func(tx *gorm.DB) error {
		// Old soft-deleted rows also hold the unique idempotency key.
		replaceable := []string{model.JobStatusFailed, model.JobStatusCancelled}
		if force {
			replaceable = append(replaceable, model.JobStatusDone)
		}
		obsolete := tx.Unscoped().Where("idempotency_key = ?", candidate.IdempotencyKey).
			Where("deleted_at IS NOT NULL OR status IN ?", replaceable)
		if err := obsolete.Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).Delete(&replaced).Error; err != nil {
			return err
		}
		// Repeated requests refresh only the timestamp and receive the existing row.
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "idempotency_key"}},
			DoUpdates: clause.AssignmentColumns([]string{"updated_at"}),
		}, clause.Returning{}).Create(&candidate).Error
	})
	if err != nil {
		return nil, "", err
	}
	return &candidate, replaced.ID, nil
}

// Worker writes are fenced even while a paused task is still winding down.
func (r *JobRepository) activeLease(id, owner string) *gorm.DB {
	return r.db.Model(&model.Job{}).Where("id = ? AND lease_owner = ? AND status IN ?", id, owner, processingStatuses)
}

// UpdateLeased 更新任务业务字段，传输计数由 UpdateProgress 单独写入。
func (r *JobRepository) UpdateLeased(job *model.Job, leaseOwner string) error {
	updates := map[string]interface{}{
		"pic_id":              job.PicID,
		"lyric_id":            job.LyricID,
		"quality":             job.Quality,
		"title":               job.Title,
		"artist":              job.Artist,
		"album_artist":        job.AlbumArtist,
		"album_artist_source": job.AlbumArtistSource,
		"album":               job.Album,
		"track_number":        job.TrackNumber,
		"year":                job.Year,
		"message":             job.Message,
		"file_path":           job.FilePath,
		"file_size":           job.FileSize,
		"duration":            job.Duration,
		"bitrate":             job.Bitrate,
		"updated_at":          time.Now(),
	}
	result := r.activeLease(job.ID, leaseOwner).Updates(updates)
	return r.leasedUpdateError(result, job.ID)
}

func (r *JobRepository) Pause(id string) error {
	result := r.db.Model(&model.Job{}).Where("id = ? AND status IN ?", id, downloadableStatuses).
		Updates(map[string]interface{}{
			"status": model.JobStatusPaused, "message": "", "speed_bytes_per_second": 0,
		})
	return r.transitionResult(result, id, model.JobStatusPaused)
}

func (r *JobRepository) Resume(id string) error {
	// Keep an in-flight lease until the old writer closes its file and releases
	// it. If the process died, ClaimNextQueued can take over after expiration.
	result := r.db.Model(&model.Job{}).Where("id = ? AND status = ?", id, model.JobStatusPaused).
		Updates(map[string]interface{}{"status": model.JobStatusQueued, "message": "", "error": ""})
	return r.transitionResult(result, id, model.JobStatusQueued)
}

// ResetForRetry requeues a failed job at its current tier or one tier lower.
func (r *JobRepository) ResetForRetry(id string, lowerQuality bool, expectedRetryCount *int) (int, error) {
	job, err := r.FindByID(id)
	if err != nil {
		return 0, err
	}
	if job.Status != model.JobStatusFailed || (expectedRetryCount != nil && job.RetryCount != *expectedRetryCount) {
		return 0, ErrJobStateConflict
	}
	now := time.Now()
	updates := map[string]interface{}{
		"status":                 model.JobStatusQueued,
		"error":                  "",
		"message":                "retrying",
		"speed_bytes_per_second": 0,
		"retry_count":            gorm.Expr("retry_count + 1"),
		"last_retry_at":          now,
		"lease_owner":            "",
		"lease_expires_at":       nil,
		"updated_at":             now,
	}
	quality := model.RequestedDownloadQuality(job.Quality)
	if lowerQuality {
		quality = model.LowerDownloadQuality(job.Quality)
		if quality == 0 {
			return 0, ErrLowestQuality
		}
		updates["quality"] = fmt.Sprint(quality)
		updates["progress"], updates["completed_bytes"], updates["total_bytes"] = 0, 0, 0
		updates["bitrate"], updates["file_path"], updates["file_size"] = 0, "", 0
	}
	result := r.db.Model(&model.Job{}).
		Where("id = ? AND status = ? AND retry_count = ?", id, model.JobStatusFailed, job.RetryCount).
		Updates(updates)
	return quality, r.transitionResult(result, id, "")
}

// Cancel 将非终态任务原子标记为取消，并立即撤销其租约。
func (r *JobRepository) Cancel(id string) error {
	result := r.db.Model(&model.Job{}).
		Where("id = ? AND status NOT IN ?", id, []string{
			model.JobStatusDone,
			model.JobStatusFailed,
			model.JobStatusCancelled,
		}).
		Updates(map[string]interface{}{
			"status":                 model.JobStatusCancelled,
			"message":                "cancelled by user",
			"speed_bytes_per_second": 0,
			"lease_owner":            "",
			"lease_expires_at":       nil,
			"updated_at":             time.Now(),
		})
	return r.transitionResult(result, id, model.JobStatusCancelled)
}

func (r *JobRepository) transitionResult(result *gorm.DB, id, idempotentStatus string) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}

	job, err := r.FindByID(id)
	if err != nil {
		return err
	}
	if idempotentStatus != "" && job.Status == idempotentStatus {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrJobStateConflict, job.Status)
}

// LeaseActive detects cancellations, pauses, and paused tasks queued again
// before their previous worker has observed the pause.
func (r *JobRepository) LeaseActive(id, owner string) (bool, error) {
	var count int64
	err := r.activeLease(id, owner).Count(&count).Error
	return count != 0, err
}

// WithMoveLock serializes the final filesystem renames and reservation cleanup
// with lease changes in other worker/API processes. Callers do all copying and
// content verification before entering this short critical section.
func (r *JobRepository) WithMoveLock(fn func(*JobRepository) error) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		// SQLite reserves the writer lock on the first write statement, even
		// when no row matches. No job or timestamp needs to be modified.
		if err := tx.Exec("UPDATE jobs SET status = status WHERE 0").Error; err != nil {
			return err
		}
		return fn(NewJobRepository(tx))
	})
}

// UpdateStatus 更新租约持有者所处理任务的状态。
func (r *JobRepository) UpdateStatus(id, leaseOwner, status, message string) error {
	updates := map[string]interface{}{
		"status":     status,
		"updated_at": time.Now(),
	}
	if message != "" {
		updates["message"] = message
	}

	result := r.activeLease(id, leaseOwner).Updates(updates)
	return r.leasedUpdateError(result, id)
}

// UpdateProgress 更新任务进度
func (r *JobRepository) UpdateProgress(id, leaseOwner string, progress int, completedBytes, totalBytes, speedBytesPerSecond int64) error {
	values := map[string]interface{}{
		"progress": progress, "completed_bytes": completedBytes,
		"total_bytes": totalBytes, "speed_bytes_per_second": speedBytesPerSecond,
	}
	result := r.db.Model(&model.Job{}).
		Where("id = ? AND lease_owner = ? AND status = ?", id, leaseOwner, model.JobStatusDownloading).
		Updates(values)
	if result.Error != nil || result.RowsAffected > 0 {
		return result.Error
	}
	// A stopping writer can report the bytes it flushed before yielding the
	// lease. It cannot reactivate the job, publish speed or overwrite a new owner.
	values["speed_bytes_per_second"] = 0
	result = r.db.Model(&model.Job{}).
		Where("id = ? AND lease_owner = ? AND status IN ?", id, leaseOwner, []string{model.JobStatusPaused, model.JobStatusQueued}).
		Updates(values)
	if result.Error == nil && result.RowsAffected > 0 {
		return ErrJobPaused
	}
	return r.leasedUpdateError(result, id)
}

// MarkFailed 标记任务失败
func (r *JobRepository) MarkFailed(id, leaseOwner string, err error) error {
	result := r.activeLease(id, leaseOwner).Updates(map[string]interface{}{
		"status":                 model.JobStatusFailed,
		"speed_bytes_per_second": 0,
		"error":                  err.Error(),
		"lease_owner":            "",
		"lease_expires_at":       nil,
		"updated_at":             time.Now(),
	})
	return r.leasedUpdateError(result, id)
}

// MarkDone 标记任务完成
func (r *JobRepository) MarkDone(id, leaseOwner, filePath string, fileSize int64) error {
	result := r.activeLease(id, leaseOwner).Updates(map[string]interface{}{
		"status":                 model.JobStatusDone,
		"speed_bytes_per_second": 0,
		"file_path":              filePath,
		"file_size":              fileSize,
		"progress":               100,
		"lease_owner":            "",
		"lease_expires_at":       nil,
		"updated_at":             time.Now(),
	})
	return r.leasedUpdateError(result, id)
}

// ClaimNextPostProcess 原子领取一条可处理或租约已过期的后处理任务。
func (r *JobRepository) ClaimNextPostProcess(owner string, leaseDuration time.Duration, statuses []string) (*model.Job, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	now := time.Now()
	eligible := r.db.Where("status IN ? AND (lease_expires_at IS NULL OR lease_expires_at <= ?)", statuses, now)
	return claimOldest[model.Job](r.db, eligible, map[string]interface{}{
		"lease_owner":      owner,
		"lease_expires_at": now.Add(leaseDuration),
		"updated_at":       now,
	})
}

// CountByStatus 统计指定状态的任务数量
func (r *JobRepository) CountByStatus(status string) (int64, error) {
	var count int64
	err := r.db.Model(&model.Job{}).Where("status = ?", status).Count(&count).Error
	return count, err
}

// ClaimNextQueued 原子领取一条最老的排队任务，或恢复租约已过期的下载任务。
func (r *JobRepository) ClaimNextQueued(owner string, leaseDuration time.Duration) (*model.Job, error) {
	now := time.Now()
	eligible := r.db.Where("status IN ? AND (lease_expires_at IS NULL OR lease_expires_at <= ?)", downloadableStatuses, now)
	return claimOldest[model.Job](r.db, eligible, map[string]interface{}{
		"status":                 model.JobStatusResolving,
		"message":                "",
		"error":                  "",
		"speed_bytes_per_second": 0,
		"lease_owner":            owner,
		"lease_expires_at":       now.Add(leaseDuration),
		"updated_at":             now,
	})
}

// QueuePostProcess 把下载完成的任务交给独立后处理循环，并释放当前租约。
func (r *JobRepository) QueuePostProcess(id, leaseOwner string) error {
	result := r.activeLease(id, leaseOwner).Updates(map[string]interface{}{
		"status":                 model.JobStatusTagging,
		"speed_bytes_per_second": 0,
		"lease_owner":            "",
		"lease_expires_at":       nil,
		"updated_at":             time.Now(),
	})
	return r.leasedUpdateError(result, id)
}

// RenewLease 延长任务租约。
func (r *JobRepository) RenewLease(id, leaseOwner string, leaseDuration time.Duration) error {
	result := r.activeLease(id, leaseOwner).
		Update("lease_expires_at", time.Now().Add(leaseDuration))
	return r.leasedUpdateError(result, id)
}

// ReleaseLease 主动释放租约，让其他 Worker 可以立即恢复任务。
func (r *JobRepository) ReleaseLease(id, leaseOwner string) error {
	return r.db.Model(&model.Job{}).
		Where("id = ? AND lease_owner = ?", id, leaseOwner).
		Updates(map[string]interface{}{
			"lease_owner":            "",
			"lease_expires_at":       nil,
			"speed_bytes_per_second": 0,
		}).Error
}

func (r *JobRepository) leasedUpdateError(result *gorm.DB, id string) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}

	job, err := r.FindByID(id)
	if err != nil {
		return err
	}
	if job.Status == model.JobStatusCancelled {
		return ErrJobCancelled
	}
	if job.Status == model.JobStatusPaused || job.Status == model.JobStatusQueued {
		return ErrJobPaused
	}
	return ErrLeaseLost
}

// Delete 永久删除任务（用于 force 重新下载时清除幂等记录）
func (r *JobRepository) Delete(id string) error {
	result := r.db.Unscoped().Where("id = ?", id).Delete(&model.Job{})
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// DeleteOldJobs 删除旧任务（已完成或失败超过指定天数）
func (r *JobRepository) DeleteOldJobs(days int) error {
	cutoff := time.Now().AddDate(0, 0, -days)
	return r.db.Where("status IN (?, ?) AND updated_at < ?",
		model.JobStatusDone,
		model.JobStatusFailed,
		cutoff).
		Delete(&model.Job{}).Error
}

// InitDB 初始化数据库
func InitDB(db *gorm.DB) error {
	// A migration and its version marker commit together. The first INSERT is
	// a write, so concurrent processes serialize before inspecting the schema.
	if err := db.Exec("CREATE TABLE IF NOT EXISTS embed_schema_migrations (version INTEGER PRIMARY KEY)").Error; err != nil {
		return err
	}
	const schemaVersion = 2 // Increment when the job schema or its indexes change.
	return db.Transaction(func(tx *gorm.DB) error {
		claimed := tx.Exec("INSERT INTO embed_schema_migrations(version) VALUES (?) ON CONFLICT(version) DO NOTHING", schemaVersion)
		if claimed.Error != nil || claimed.RowsAffected == 0 {
			return claimed.Error
		}
		return migrateJobTables(tx)
	})
}

func migrateJobTables(db *gorm.DB) error {
	// 自动迁移表结构
	if err := db.AutoMigrate(&model.Job{}, &model.MetadataJob{}, &model.MetadataCandidatesJob{}, &model.PlaylistImport{}); err != nil {
		return fmt.Errorf("failed to migrate database: %w", err)
	}

	// 创建索引
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_jobs_history ON jobs(deleted_at, created_at DESC, id DESC) WHERE deleted_at IS NULL").Error; err != nil {
		return fmt.Errorf("failed to create job history index: %w", err)
	}
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_jobs_status_created ON jobs(status, created_at DESC)").Error; err != nil {
		return fmt.Errorf("failed to create index: %w", err)
	}
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_metadata_jobs_status_created ON metadata_jobs(status, created_at DESC)").Error; err != nil {
		return fmt.Errorf("failed to create metadata job index: %w", err)
	}
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_metadata_candidate_jobs_status_created ON metadata_candidate_jobs(status, created_at DESC)").Error; err != nil {
		return fmt.Errorf("failed to create metadata candidate job index: %w", err)
	}

	return nil
}
