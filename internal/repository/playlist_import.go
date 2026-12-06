package repository

import (
	"context"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PlaylistImportRepository struct{ db *gorm.DB }

func NewPlaylistImportRepository(db *gorm.DB) *PlaylistImportRepository {
	return &PlaylistImportRepository{db: db}
}

func (r *PlaylistImportRepository) Get(ctx context.Context, externalID, libraryID string) (*model.PlaylistImport, error) {
	var job model.PlaylistImport
	err := r.db.WithContext(ctx).Where("external_id = ? AND library_id = ?", externalID, libraryID).First(&job).Error
	return &job, err
}

func (r *PlaylistImportRepository) Create(ctx context.Context, batch *model.PlaylistImport) (*model.PlaylistImport, error) {
	result := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "external_id"}, {Name: "library_id"}}, DoNothing: true,
	}).Create(batch)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return r.Get(ctx, batch.ExternalID, batch.LibraryID)
	}
	return batch, nil
}

func (r *PlaylistImportRepository) Retry(ctx context.Context, batch *model.PlaylistImport) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		result := tx.Model(batch).Where("status IN ?", []string{model.PlaylistImportPartial, model.PlaylistImportFailed}).
			Updates(map[string]any{"status": model.PlaylistImportPending, "error": "", "attempts": 0,
				"prepared": false, "index_checks": 0, "next_check": now})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		ids := make([]string, 0, len(batch.Tracks))
		for _, track := range batch.Tracks {
			if track.JobID != "" && track.SongID == "" {
				ids = append(ids, track.JobID)
			}
		}
		for start := 0; start < len(ids); start += 400 {
			if err := tx.Model(&model.Job{}).Where("id IN ? AND status = ?", ids[start:min(start+400, len(ids))], model.JobStatusFailed).
				Updates(map[string]any{"status": model.JobStatusQueued, "error": "", "message": "retrying",
					"speed_bytes_per_second": 0, "retry_count": gorm.Expr("retry_count + 1"),
					"last_retry_at": now, "lease_owner": "", "lease_expires_at": nil}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *PlaylistImportRepository) Claim(ctx context.Context, owner string, duration time.Duration) (*model.PlaylistImport, error) {
	now := time.Now()
	scope := r.db.WithContext(ctx).Model(&model.PlaylistImport{}).
		Where("status IN ? AND next_check <= ? AND (lease_until IS NULL OR lease_until <= ?)",
			[]string{model.PlaylistImportPending, model.PlaylistImportRunning}, now, now).Session(&gorm.Session{})
	var batch model.PlaylistImport
	result := scope.Order("next_check, id").Limit(1).Find(&batch)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	until := now.Add(duration)
	result = scope.Where("id = ?", batch.ID).Updates(map[string]any{
		"status": model.PlaylistImportRunning, "lease_owner": owner, "lease_until": until,
	})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	batch.Status, batch.LeaseOwner, batch.LeaseUntil = model.PlaylistImportRunning, owner, &until
	return &batch, nil
}

func (r *PlaylistImportRepository) Update(ctx context.Context, batch *model.PlaylistImport, release bool) error {
	owner := batch.LeaseOwner
	copy := *batch
	if release {
		copy.LeaseOwner, copy.LeaseUntil = "", nil
	}
	result := r.db.WithContext(ctx).Model(&model.PlaylistImport{}).
		Where("id = ? AND lease_owner = ?", batch.ID, owner).
		Select("PlaylistID", "PlaylistName", "Prepared", "Tracks", "Published", "Publishing", "Status", "Error", "Added", "Failed",
			"IndexChecks", "Attempts", "NextCheck", "LeaseOwner", "LeaseUntil", "UpdatedAt").Updates(&copy)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (r *JobRepository) EnsurePlaylistJob(ctx context.Context, job *model.Job) (*model.Job, error) {
	result := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "idempotency_key"}}, DoNothing: true,
	}).Create(job)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		var existing model.Job
		err := r.db.WithContext(ctx).Where("idempotency_key = ?", job.IdempotencyKey).First(&existing).Error
		return &existing, err
	}
	return job, nil
}

func (r *JobRepository) PlaylistJobs(ctx context.Context, ids []string) (map[string]model.Job, error) {
	jobs := make(map[string]model.Job, len(ids))
	for start := 0; start < len(ids); start += 400 {
		var rows []model.Job
		if err := r.db.WithContext(ctx).Where("id IN ?", ids[start:min(start+400, len(ids))]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, job := range rows {
			jobs[job.ID] = job
		}
	}
	return jobs, nil
}
