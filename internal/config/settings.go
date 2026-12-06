package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var ErrInvalidSettings = errors.New("配置无效")

const (
	DownloadProviderGDStudio        = "gdstudio"
	DownloadProviderNeteaseEnhanced = "netease_enhanced"
)

type SettingsView struct {
	GDBaseURL                 string `json:"gd_base_url"`
	DownloadProvider          string `json:"download_provider"`
	NeteaseEnhancedConfigured bool   `json:"netease_enhanced_configured"`
	NavidromeBaseURL          string `json:"navidrome_base_url"`
	NavidromeUsername         string `json:"navidrome_username"`
	NavidromePasswordSet      bool   `json:"navidrome_password_set"`
	MusicDir                  string `json:"music_dir"`
	MaxConcurrent             int    `json:"max_concurrent"`
	PollInterval              string `json:"poll_interval"`
	DownloadTimeout           string `json:"download_timeout"`
	RestartRequired           bool   `json:"restart_required"`
}

// Nil fields inherit deployment configuration. An explicit empty password clears it.
type SettingsPatch struct {
	GDBaseURL         *string `json:"gd_base_url"`
	DownloadProvider  *string `json:"download_provider"`
	NavidromeBaseURL  *string `json:"navidrome_base_url"`
	NavidromeUsername *string `json:"navidrome_username"`
	NavidromePassword *string `json:"navidrome_password"`
	MusicDir          *string `json:"music_dir"`
	MaxConcurrent     *int    `json:"max_concurrent"`
	PollInterval      *string `json:"poll_interval"`
	DownloadTimeout   *string `json:"download_timeout"`
}

type settingsRow struct {
	ID            int
	SettingsPatch `gorm:"embedded"`
}

func (settingsRow) TableName() string { return "embed_settings" }

type SettingsStore struct {
	db     *gorm.DB
	base   Config
	active Config
}

// LoadSettings applies saved overrides before either process constructs its clients and workers.
func LoadSettings(db *gorm.DB, cfg *Config) (*SettingsStore, error) {
	// SQL parameters may contain a Navidrome password, including on slow/error logs.
	db = db.Session(&gorm.Session{Logger: db.Logger.LogMode(logger.Silent)})
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS embed_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		gd_base_url TEXT, navidrome_base_url TEXT, navidrome_username TEXT, navidrome_password TEXT,
		music_dir TEXT, max_concurrent INTEGER, poll_interval TEXT, download_timeout TEXT, download_provider TEXT
	)`).Error; err != nil {
		return nil, err
	}
	// Existing deployments may start the API and worker on the same database concurrently.
	migrator := db.Migrator()
	if !migrator.HasColumn(&settingsRow{}, "DownloadProvider") {
		if err := migrator.AddColumn(&settingsRow{}, "DownloadProvider"); err != nil && !migrator.HasColumn(&settingsRow{}, "DownloadProvider") {
			return nil, err
		}
	}
	s := &SettingsStore{db: db, base: *cfg}
	active, err := s.read(db)
	if err != nil {
		return nil, err
	}
	s.active = active
	*cfg = active
	return s, nil
}

func (s *SettingsStore) read(db *gorm.DB) (Config, error) {
	var row settingsRow
	if err := db.Where("id = 1").Limit(1).Find(&row).Error; err != nil {
		return Config{}, err
	}
	cfg := s.base
	cfg.downloadProvider = DownloadProviderGDStudio
	if err := row.SettingsPatch.apply(&cfg); err != nil {
		return Config{}, err
	}
	if cfg.NeteaseEnhanced.BaseURL == "" {
		cfg.downloadProvider = DownloadProviderGDStudio
	}
	// Inherited credentials follow their deployment origin, even if that origin
	// changes after a previously saved same-origin path override.
	if row.NavidromeBaseURL != nil && row.NavidromePassword == nil &&
		!sameOrigin(s.base.Navidrome.BaseURL, cfg.Navidrome.BaseURL) {
		cfg.Navidrome.Password = ""
		cfg.Navidrome.Token, cfg.Navidrome.Salt = "", ""
	}
	return cfg, nil
}

func (s *SettingsStore) Get(ctx context.Context) (SettingsView, error) {
	cfg, err := s.read(s.db.WithContext(ctx))
	if err != nil {
		return SettingsView{}, err
	}
	return s.view(cfg), nil
}

// DownloadProvider reads the committed choice when a worker starts a download.
// API and worker may be separate processes with their own SettingsStore.
func (s *SettingsStore) DownloadProvider(ctx context.Context) (string, error) {
	if s.base.NeteaseEnhanced.BaseURL == "" {
		return DownloadProviderGDStudio, nil
	}
	var row settingsRow
	if err := s.db.WithContext(ctx).Select("download_provider").Where("id = 1").Limit(1).Find(&row).Error; err != nil {
		return "", err
	}
	if row.DownloadProvider == nil {
		return DownloadProviderGDStudio, nil
	}
	return *row.DownloadProvider, nil
}

func (s *SettingsStore) Update(ctx context.Context, patch SettingsPatch) (SettingsView, error) {
	var view SettingsView
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Acquire SQLite's write lock before reading the saved destination and password.
		if err := tx.Exec("INSERT INTO embed_settings (id) VALUES (1) ON CONFLICT(id) DO NOTHING").Error; err != nil {
			return err
		}
		cfg, err := s.read(tx)
		if err != nil {
			return err
		}
		previous := cfg.Navidrome
		if patch.DownloadProvider != nil && *patch.DownloadProvider == DownloadProviderNeteaseEnhanced && cfg.NeteaseEnhanced.BaseURL == "" {
			return fmt.Errorf("%w：请先在部署环境中配置网易云增强 API 地址", ErrInvalidSettings)
		}
		if err := patch.apply(&cfg); err != nil {
			return err
		}
		if patch.NavidromeBaseURL != nil && patch.NavidromePassword == nil && (previous.Password != "" || previous.Token != "") &&
			!sameOrigin(previous.BaseURL, cfg.Navidrome.BaseURL) {
			return fmt.Errorf("%w：变更 Navidrome 服务器时，请输入新密码或清除当前凭据", ErrInvalidSettings)
		}
		if err := tx.Model(&settingsRow{ID: 1}).Updates(patch).Error; err != nil {
			return err
		}
		view = s.view(cfg)
		return nil
	})
	if err != nil {
		return SettingsView{}, err
	}
	return view, nil
}

func (s *SettingsStore) view(cfg Config) SettingsView {
	return SettingsView{
		GDBaseURL:                 publicBaseURL(cfg.GDStudio.BaseURL),
		DownloadProvider:          cfg.downloadProvider,
		NeteaseEnhancedConfigured: cfg.NeteaseEnhanced.BaseURL != "",
		NavidromeBaseURL:          publicBaseURL(cfg.Navidrome.BaseURL),
		NavidromeUsername:         cfg.Navidrome.Username,
		NavidromePasswordSet:      cfg.Navidrome.Password != "" || cfg.Navidrome.Token != "",
		MusicDir:                  cfg.Storage.MusicDir,
		MaxConcurrent:             cfg.Worker.MaxConcurrent,
		PollInterval:              cfg.Worker.PollInterval.String(),
		DownloadTimeout:           cfg.Worker.DownloadTimeout.String(),
		RestartRequired: cfg.GDStudio.BaseURL != s.active.GDStudio.BaseURL || cfg.Navidrome != s.active.Navidrome ||
			cfg.Storage.MusicDir != s.active.Storage.MusicDir || cfg.Worker != s.active.Worker,
	}
}

func (p SettingsPatch) apply(cfg *Config) error {
	if p.DownloadProvider != nil {
		switch *p.DownloadProvider {
		case DownloadProviderGDStudio, DownloadProviderNeteaseEnhanced:
			cfg.downloadProvider = *p.DownloadProvider
		default:
			return fmt.Errorf("%w：未知的网易云下载接口", ErrInvalidSettings)
		}
	}
	for _, field := range []struct {
		value  *string
		target *string
		label  string
	}{
		{p.GDBaseURL, &cfg.GDStudio.BaseURL, "GD Studio"},
		{p.NavidromeBaseURL, &cfg.Navidrome.BaseURL, "Navidrome"},
	} {
		if field.value == nil {
			continue
		}
		baseURL, ok := cleanBaseURL(*field.value)
		if !ok {
			return fmt.Errorf("%w：%s 地址应为不含登录信息、查询参数或片段的 HTTP(S) 地址", ErrInvalidSettings, field.label)
		}
		*field.target = baseURL
	}
	if p.NavidromeUsername != nil {
		cfg.Navidrome.Username = strings.TrimSpace(*p.NavidromeUsername)
	}
	if p.NavidromePassword != nil {
		cfg.Navidrome.Password = *p.NavidromePassword
		cfg.Navidrome.Token, cfg.Navidrome.Salt = "", ""
	}
	if p.MusicDir != nil {
		dir := strings.TrimSpace(*p.MusicDir)
		if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
			return fmt.Errorf("%w：音乐目录应为服务端的绝对路径", ErrInvalidSettings)
		}
		cfg.Storage.MusicDir = filepath.Clean(dir)
	}
	if p.MaxConcurrent != nil {
		if *p.MaxConcurrent < 1 || *p.MaxConcurrent > 256 {
			return fmt.Errorf("%w：并发数必须是 1 至 256 之间的整数", ErrInvalidSettings)
		}
		cfg.Worker.MaxConcurrent = *p.MaxConcurrent
	}
	for _, field := range []struct {
		value  *string
		target *time.Duration
		label  string
	}{
		{p.PollInterval, &cfg.Worker.PollInterval, "轮询间隔"},
		{p.DownloadTimeout, &cfg.Worker.DownloadTimeout, "下载超时"},
	} {
		if field.value == nil {
			continue
		}
		value, err := time.ParseDuration(strings.TrimSpace(*field.value))
		if err != nil || value <= 0 {
			return fmt.Errorf("%w：%s必须为带单位的正时长，例如 2s 或 10m", ErrInvalidSettings, field.label)
		}
		*field.target = value
	}
	return nil
}

func cleanBaseURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return strings.TrimRight(raw, "/"), true
}

func publicBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	return u.String()
}

func sameOrigin(left, right string) bool {
	a, err := url.Parse(left)
	if err != nil {
		return false
	}
	b, err := url.Parse(right)
	if err != nil || a.Scheme != b.Scheme || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if value := u.Port(); value != "" {
			return value
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return port(a) == port(b)
}
