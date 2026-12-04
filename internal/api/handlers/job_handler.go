package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/azin/gdstudio-embed-service/internal/model"
	"github.com/azin/gdstudio-embed-service/internal/repository"
	"github.com/azin/gdstudio-embed-service/internal/worker"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// JobHandler 任务处理器
type JobHandler struct {
	cfg     *config.Config
	repo    *repository.JobRepository
	logger  *zap.Logger
	version string
}

// NewJobHandler 创建处理器
func NewJobHandler(
	cfg *config.Config,
	repo *repository.JobRepository,
	logger *zap.Logger,
	version string,
) *JobHandler {
	return &JobHandler{
		cfg:     cfg,
		repo:    repo,
		logger:  logger,
		version: version,
	}
}

// CreateJobRequest 创建任务请求
type CreateJobRequest struct {
	Source         string                 `json:"source" binding:"required"`
	TrackID        string                 `json:"track_id" binding:"required"`
	PicID          string                 `json:"pic_id"`
	LyricID        string                 `json:"lyric_id"`
	LibraryID      string                 `json:"library_id" binding:"required"`
	IdempotencyKey string                 `json:"idempotency_key"`
	Force          bool                   `json:"force"`
	PathPolicy     map[string]interface{} `json:"path_policy"`

	// 可选的元数据（如果客户端已知）
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	TrackNumber int    `json:"track_number"`
	Year        int    `json:"year"`
}

// CreateJobResponse 创建任务响应
type CreateJobResponse struct {
	JobID   string `json:"job_id"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type jobResponse struct {
	*model.Job
	RequestedQuality int `json:"requested_quality"`
	NextLowerQuality int `json:"next_lower_quality,omitempty"`
}

func describeJob(job *model.Job) jobResponse {
	response := jobResponse{Job: job, RequestedQuality: model.RequestedDownloadQuality(job.Quality)}
	if job.Status == model.JobStatusFailed {
		response.NextLowerQuality = model.LowerDownloadQuality(job.Quality)
	}
	return response
}

// Create 创建任务
func (h *JobHandler) Create(c *gin.Context) {
	var req CreateJobRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 生成幂等键
	idempotencyKey := req.IdempotencyKey
	if idempotencyKey == "" {
		idempotencyKey = fmt.Sprintf("%s:%s:%s", req.Source, req.TrackID, req.LibraryID)
	}

	// 检查是否已存在
	existing, err := h.repo.FindByIdempotencyKey(idempotencyKey)
	if err != nil {
		h.logger.Error("failed to check idempotency", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	if existing != nil {
		// 支持 force 参数：允许重新下载已完成/已取消/失败的任务
		canForce := existing.Status == model.JobStatusDone ||
			existing.Status == model.JobStatusCancelled ||
			existing.Status == model.JobStatusFailed
		if req.Force && canForce {
			h.logger.Info("force re-download, removing old job",
				zap.String("old_job_id", existing.ID),
				zap.String("old_status", existing.Status))
			if err := h.repo.Delete(existing.ID); err != nil {
				h.logger.Error("failed to delete old job", zap.Error(err))
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to remove old job"})
				return
			}
			h.removeDownloadParts(existing.ID)
			// 继续创建新任务
		} else {
			h.logger.Info("job already exists", zap.String("job_id", existing.ID))
			if err := h.repo.Touch(existing.ID); err != nil {
				h.logger.Warn("failed to touch existing job",
					zap.String("job_id", existing.ID),
					zap.Error(err))
			}
			c.JSON(http.StatusOK, CreateJobResponse{
				JobID:   existing.ID,
				Status:  existing.Status,
				Message: "job already exists",
			})
			return
		}
	}

	// 创建新任务
	job := &model.Job{
		ID:             uuid.New().String(),
		IdempotencyKey: idempotencyKey,
		Source:         req.Source,
		TrackID:        req.TrackID,
		PicID:          req.PicID,
		LyricID:        req.LyricID,
		LibraryID:      req.LibraryID,
		Quality:        strconv.Itoa(model.DownloadQuality),
		Title:          req.Title,
		Artist:         req.Artist,
		Album:          req.Album,
		TrackNumber:    req.TrackNumber,
		Year:           req.Year,
		Status:         model.JobStatusQueued,
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}

	if err := h.repo.Create(job); err != nil {
		h.logger.Error("failed to create job", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create job"})
		return
	}

	h.logger.Info("job created and queued",
		zap.String("job_id", job.ID),
		zap.String("source", job.Source),
		zap.String("track_id", job.TrackID))

	c.JSON(http.StatusOK, CreateJobResponse{
		JobID:   job.ID,
		Status:  model.JobStatusQueued,
		Message: "job created successfully",
	})
}

// Get 查询任务
func (h *JobHandler) Get(c *gin.Context) {
	jobID := c.Param("id")

	job, err := h.repo.FindByID(jobID)
	if err != nil {
		h.logger.Error("failed to find job", zap.String("job_id", jobID), zap.Error(err))
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	c.JSON(http.StatusOK, describeJob(job))
}

// List 列出任务
func (h *JobHandler) List(c *gin.Context) {
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, offsetErr := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if limitErr != nil || offsetErr != nil || limit < 1 || limit > 100 || offset < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be 1–100 and offset must be non-negative"})
		return
	}
	includeCounts, err := strconv.ParseBool(c.DefaultQuery("include_counts", "false"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "include_counts must be a boolean"})
		return
	}
	page, err := h.repo.FindPage(c.Query("status"), limit, offset, includeCounts)
	if err != nil {
		h.logger.Error("failed to list jobs", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list jobs"})
		return
	}

	jobs := make([]jobResponse, 0, len(page.Jobs))
	for _, job := range page.Jobs {
		jobs = append(jobs, describeJob(job))
	}
	response := gin.H{
		"jobs":     jobs,
		"count":    len(page.Jobs),
		"total":    page.Total,
		"has_more": page.Total-int64(offset) > int64(len(page.Jobs)),
	}
	if includeCounts {
		response["status_counts"] = page.StatusCounts
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, response)
}

func (h *JobHandler) Pause(c *gin.Context) {
	h.changeState(c, h.repo.Pause, model.JobStatusPaused, "job paused")
}

func (h *JobHandler) Resume(c *gin.Context) {
	h.changeState(c, h.repo.Resume, model.JobStatusQueued, "job queued to resume")
}

func (h *JobHandler) Retry(c *gin.Context) {
	var request struct {
		LowerQuality bool `json:"lower_quality"`
		RetryCount   *int `json:"retry_count"`
	}
	if err := c.ShouldBindJSON(&request); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的重试参数"})
		return
	}
	id := c.Param("id")
	quality, err := h.repo.ResetForRetry(id, request.LowerQuality, request.RetryCount)
	if err != nil {
		h.writeJobStateError(c, id, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"job_id": id, "status": model.JobStatusQueued, "message": "job queued for retry", "requested_quality": quality,
	})
}

func (h *JobHandler) changeState(c *gin.Context, update func(string) error, status, message string) {
	id := c.Param("id")
	if err := update(id); err != nil {
		h.writeJobStateError(c, id, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"job_id": id, "status": status, "message": message})
}

func (h *JobHandler) writeJobStateError(c *gin.Context, id string, err error) {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
	case errors.Is(err, repository.ErrLowestQuality):
		c.JSON(http.StatusConflict, gin.H{"error": "当前已是最低音质，可直接重试"})
	case errors.Is(err, repository.ErrJobStateConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "任务状态已更改，请刷新后重试"})
	default:
		h.logger.Error("failed to update job state", zap.String("job_id", id), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新任务状态失败"})
	}
}

// Cancel 取消任务
func (h *JobHandler) Cancel(c *gin.Context) {
	jobID := c.Param("id")

	job, err := h.repo.FindByID(jobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	// 只能取消进行中的任务
	if job.Status == model.JobStatusDone || job.Status == model.JobStatusFailed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot cancel completed or failed job"})
		return
	}

	if err := h.repo.Cancel(job.ID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	h.removeDownloadParts(job.ID)

	c.JSON(http.StatusOK, gin.H{
		"job_id":  job.ID,
		"status":  model.JobStatusCancelled,
		"message": "job cancelled successfully",
	})
}

// Delete 删除单个任务
func (h *JobHandler) Delete(c *gin.Context) {
	jobID := c.Param("id")

	_, err := h.repo.FindByID(jobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	if err := h.repo.Delete(jobID); err != nil {
		h.logger.Error("failed to delete job", zap.String("job_id", jobID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete job"})
		return
	}
	h.removeDownloadParts(jobID)

	c.JSON(http.StatusOK, gin.H{
		"message": "job deleted successfully",
	})
}

// BatchDelete 批量删除任务
func (h *JobHandler) BatchDelete(c *gin.Context) {
	var req struct {
		IDs []string `json:"ids" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: ids is required"})
		return
	}

	if len(req.IDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ids cannot be empty"})
		return
	}

	var deleted, failed int
	for _, id := range req.IDs {
		if err := h.repo.Delete(id); err != nil {
			h.logger.Warn("batch delete: failed to delete job", zap.String("job_id", id), zap.Error(err))
			failed++
		} else {
			h.removeDownloadParts(id)
			deleted++
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"deleted": deleted,
		"failed":  failed,
		"message": fmt.Sprintf("deleted %d jobs, %d failed", deleted, failed),
	})
}

func (h *JobHandler) removeDownloadParts(id string) {
	if err := worker.RemoveDownloadParts(h.cfg.Storage.WorkDir, id); err != nil {
		h.logger.Warn("could not remove temporary download data", zap.String("job_id", id), zap.Error(err))
	}
}

// Health 健康检查
func (h *JobHandler) Health(c *gin.Context) {
	// 检查数据库
	count, err := h.repo.CountByStatus(model.JobStatusQueued)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "unhealthy",
			"error":  "database connection failed",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  "healthy",
		"version": h.version,
		"uptime":  time.Since(time.Now()).Seconds(),
		"components": gin.H{
			"database": "healthy",
			"queue":    "embedded",
		},
		"stats": gin.H{
			"queued_jobs": count,
		},
	})
}
