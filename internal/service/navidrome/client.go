package navidrome

import (
	"context"
	"crypto/md5"
	"fmt"
	"strings"
	"time"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/go-resty/resty/v2"
	"go.uber.org/zap"
)

// Client Navidrome/Subsonic API 客户端
type Client struct {
	cfg    *config.NavidromeConfig
	client *resty.Client
	logger *zap.Logger
	token  string
	salt   string

	scanGate         chan struct{}
	scanPollInterval time.Duration
}

// NewClient 创建客户端
func NewClient(cfg *config.NavidromeConfig, logger *zap.Logger) *Client {
	client := resty.New().
		SetTimeout(30*time.Second).
		SetHeader("User-Agent", "echo-embed/1.0")

	token, salt := cfg.Token, cfg.Salt
	if token == "" {
		salt = generateSalt()
		token = generateToken(cfg.Password, salt)
	}

	return &Client{
		cfg:    cfg,
		client: client,
		logger: logger,
		token:  token,
		salt:   salt,

		scanGate:         make(chan struct{}, 1),
		scanPollInterval: 3 * time.Second,
	}
}

// ScanStatus 扫描状态
type ScanStatus struct {
	Scanning bool      `json:"scanning"`
	Count    int64     `json:"count"`
	LastScan time.Time `json:"lastScan"`
	Error    string    `json:"error"`
}

// ScanAfterChange must be called after publishing the file/tags. Navidrome
// does not enqueue startScan if a scan is already reading the library.
func (c *Client) ScanAfterChange(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Downloads and metadata edits share this client. The caller owns the
	// whole cycle; no goroutine or pending trigger outlives its context.
	select {
	case c.scanGate <- struct{}{}:
		defer func() { <-c.scanGate }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// Also drain a scan started by Navidrome itself or a previous worker.
	idle, err := c.waitForStatus(ctx, func(s *ScanStatus) bool { return !s.Scanning })
	if err != nil {
		return fmt.Errorf("wait for idle scanner: %w", err)
	}
	status, err := c.scanRequest(ctx, "startScan")
	if err != nil {
		return err
	}

	// startScan is asynchronous: an unchanged idle snapshot can predate
	// startup. A fast scan can finish between polls; lastScan is the server's
	// completion marker, not a timestamp to compare with the worker's clock.
	var sawRunning bool
	finished := func(s *ScanStatus) bool {
		if s.Scanning {
			sawRunning = true
			return false
		}
		return sawRunning || s.LastScan.After(idle.LastScan)
	}
	if !finished(status) {
		status, err = c.waitForStatus(ctx, finished)
		if err != nil {
			return fmt.Errorf("wait for fresh scan: %w", err)
		}
	}
	if status.Error != "" {
		return fmt.Errorf("navidrome scan failed: %s", status.Error)
	}
	return nil
}

// StartScan is a raw asynchronous trigger. For a published change use ScanAfterChange.
func (c *Client) StartScan() error {
	return c.StartScanContext(context.Background())
}

func (c *Client) StartScanContext(ctx context.Context) error {
	_, err := c.scanRequest(ctx, "startScan")
	return err
}

// GetScanStatus 查询扫描状态
func (c *Client) GetScanStatus() (*ScanStatus, error) {
	return c.GetScanStatusContext(context.Background())
}

// GetScanStatusContext 查询扫描状态，并支持取消请求。
func (c *Client) GetScanStatusContext(ctx context.Context) (*ScanStatus, error) {
	return c.scanRequest(ctx, "getScanStatus")
}

// Both scan endpoints return a snapshot of the same global scanner.
func (c *Client) scanRequest(ctx context.Context, method string) (*ScanStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result struct {
		SubsonicResponse struct {
			Status     string      `json:"status"`
			ScanStatus *ScanStatus `json:"scanStatus"`
		} `json:"subsonic-response"`
	}
	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParams(c.authParams()).
		SetResult(&result).
		Get(c.cfg.BaseURL + "/rest/" + method)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", method, err)
	}
	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("%s: unexpected status code: %d", method, resp.StatusCode())
	}
	if result.SubsonicResponse.Status != "ok" || result.SubsonicResponse.ScanStatus == nil {
		return nil, fmt.Errorf("%s: invalid scan response (status=%q)", method, result.SubsonicResponse.Status)
	}
	return result.SubsonicResponse.ScanStatus, nil
}

// WaitForScan 等待扫描完成
func (c *Client) WaitForScan(timeout time.Duration) error {
	return c.WaitForScanContext(context.Background(), timeout)
}

// WaitForScanContext 等待扫描完成，并支持取消。
func (c *Client) WaitForScanContext(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := c.waitForStatus(ctx, func(s *ScanStatus) bool { return !s.Scanning })
	return err
}

func (c *Client) waitForStatus(ctx context.Context, ready func(*ScanStatus) bool) (*ScanStatus, error) {
	ticker := time.NewTicker(c.scanPollInterval)
	defer ticker.Stop()
	for {
		status, err := c.GetScanStatusContext(ctx)
		if err == nil && ready(status) {
			return status, nil
		}
		if err != nil && ctx.Err() == nil {
			c.logger.Warn("failed to get scan status", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Ping 测试连接
func (c *Client) Ping() error {
	return c.PingContext(context.Background())
}

func (c *Client) PingContext(ctx context.Context) error {
	c.logger.Debug("pinging navidrome")

	var result struct {
		SubsonicResponse struct {
			Status  string `json:"status"`
			Version string `json:"version"`
		} `json:"subsonic-response"`
	}

	resp, err := c.client.R().
		SetContext(ctx).
		SetQueryParams(c.authParams()).
		SetResult(&result).
		Get(c.cfg.BaseURL + "/rest/ping")

	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode() != 200 {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode())
	}

	if result.SubsonicResponse.Status != "ok" {
		return fmt.Errorf("ping failed: status=%s", result.SubsonicResponse.Status)
	}

	c.logger.Info("ping successful", zap.String("version", result.SubsonicResponse.Version))
	return nil
}

// authParams 生成认证参数
func (c *Client) authParams() map[string]string {
	return map[string]string{
		"u": c.cfg.Username,
		"t": c.token,
		"s": c.salt,
		"v": c.cfg.APIVersion,
		"c": "echo-embed",
		"f": "json",
	}
}

// generateSalt 生成随机 salt
func generateSalt() string {
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// generateToken 生成认证 token
func generateToken(password, salt string) string {
	hash := md5.Sum([]byte(password + salt))
	return fmt.Sprintf("%x", hash)
}

// NormalizeURL 标准化 URL（移除尾部斜杠）
func NormalizeURL(urlStr string) string {
	return strings.TrimRight(urlStr, "/")
}
