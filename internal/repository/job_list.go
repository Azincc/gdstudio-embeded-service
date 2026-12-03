package repository

import (
	"github.com/azin/gdstudio-embed-service/internal/model"
	"gorm.io/gorm"
)

type JobPage struct {
	Jobs         []*model.Job
	Total        int64
	StatusCounts map[string]int64
}

// FindPage reads the page, filtered total and optional global counts from one snapshot.
func (r *JobRepository) FindPage(status string, limit, offset int, includeCounts bool) (JobPage, error) {
	var page JobPage
	err := r.db.Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&model.Job{})
		if status != "" {
			query = query.Where("status = ?", status)
		}
		if includeCounts {
			var counts []struct {
				Status string
				Count  int64
			}
			if err := tx.Model(&model.Job{}).Select("status, COUNT(*) AS count").Group("status").Scan(&counts).Error; err != nil {
				return err
			}
			page.StatusCounts = make(map[string]int64, len(counts))
			for _, row := range counts {
				page.StatusCounts[row.Status] = row.Count
				if status == "" || status == row.Status {
					page.Total += row.Count
				}
			}
		} else if err := query.Count(&page.Total).Error; err != nil {
			return err
		}
		return query.Order("created_at DESC, id DESC").Offset(offset).Limit(limit).Find(&page.Jobs).Error
	})
	return page, err
}
