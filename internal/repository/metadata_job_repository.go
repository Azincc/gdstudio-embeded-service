package repository

import (
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/gorm"
)

// MetadataJobRepository manages metadata apply jobs.
type MetadataJobRepository struct {
	db *gorm.DB
}

func NewMetadataJobRepository(db *gorm.DB) *MetadataJobRepository {
	return &MetadataJobRepository{db: db}
}

func (r *MetadataJobRepository) Create(job *model.MetadataJob) error {
	return r.db.Create(job).Error
}

func (r *MetadataJobRepository) FindByID(id string) (*model.MetadataJob, error) {
	var job model.MetadataJob
	if err := r.db.Where("id = ?", id).First(&job).Error; err != nil {
		return nil, err
	}
	return &job, nil
}

func (r *MetadataJobRepository) UpdateStatus(id, leaseOwner, status, message string) error {
	updates := map[string]interface{}{
		"status":     status,
		"updated_at": time.Now(),
	}
	if message != "" {
		updates["message"] = message
	}
	result := r.db.Model(&model.MetadataJob{}).
		Where("id = ? AND lease_owner = ?", id, leaseOwner).
		Updates(updates)
	return metadataLeaseUpdateError(result)
}

func (r *MetadataJobRepository) MarkFailed(id, leaseOwner string, err error) error {
	result := r.db.Model(&model.MetadataJob{}).
		Where("id = ? AND lease_owner = ?", id, leaseOwner).
		Updates(map[string]interface{}{
			"status":           model.MetadataJobStatusFailed,
			"error":            err.Error(),
			"lease_owner":      "",
			"lease_expires_at": nil,
			"updated_at":       time.Now(),
		})
	return metadataLeaseUpdateError(result)
}

func (r *MetadataJobRepository) MarkDone(id, leaseOwner, filePath, message string) error {
	updates := map[string]interface{}{
		"status":           model.MetadataJobStatusDone,
		"file_path":        filePath,
		"lease_owner":      "",
		"lease_expires_at": nil,
		"updated_at":       time.Now(),
	}
	if message != "" {
		updates["message"] = message
	}
	result := r.db.Model(&model.MetadataJob{}).
		Where("id = ? AND lease_owner = ?", id, leaseOwner).
		Updates(updates)
	return metadataLeaseUpdateError(result)
}

func (r *MetadataJobRepository) ClaimNextQueued(owner string, leaseDuration time.Duration) (*model.MetadataJob, error) {
	now := time.Now()
	recoverableStatuses := []string{
		model.MetadataJobStatusReading,
		model.MetadataJobStatusResolvingCover,
		model.MetadataJobStatusResolvingLyrics,
		model.MetadataJobStatusTagging,
		model.MetadataJobStatusScanning,
	}
	eligible := r.db.Where("status = ? OR (status IN ? AND (lease_expires_at IS NULL OR lease_expires_at <= ?))",
		model.MetadataJobStatusQueued, recoverableStatuses, now)
	return claimOldest[model.MetadataJob](r.db, eligible, map[string]interface{}{
		"status":           model.MetadataJobStatusReading,
		"message":          "",
		"error":            "",
		"lease_owner":      owner,
		"lease_expires_at": now.Add(leaseDuration),
		"updated_at":       now,
	})
}

func (r *MetadataJobRepository) RenewLease(id, owner string, leaseDuration time.Duration) error {
	result := r.db.Model(&model.MetadataJob{}).
		Where("id = ? AND lease_owner = ? AND status NOT IN ?", id, owner, []string{
			model.MetadataJobStatusDone,
			model.MetadataJobStatusFailed,
		}).
		Update("lease_expires_at", time.Now().Add(leaseDuration))
	return metadataLeaseUpdateError(result)
}

func (r *MetadataJobRepository) ReleaseLease(id, owner string) error {
	return r.db.Model(&model.MetadataJob{}).
		Where("id = ? AND lease_owner = ?", id, owner).
		Updates(map[string]interface{}{
			"lease_owner":      "",
			"lease_expires_at": nil,
		}).Error
}

func metadataLeaseUpdateError(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrLeaseLost
	}
	return nil
}
