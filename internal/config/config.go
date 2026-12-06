package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Config 应用配置
type Config struct {
	Server           ServerConfig          `mapstructure:"server"`
	GDStudio         GDStudioConfig        `mapstructure:"gdstudio"`
	NeteaseEnhanced  NeteaseEnhancedConfig `mapstructure:"netease_enhanced"`
	Navidrome        NavidromeConfig       `mapstructure:"navidrome"`
	Storage          StorageConfig         `mapstructure:"storage"`
	Worker           WorkerConfig          `mapstructure:"worker"`
	Database         DatabaseConfig        `mapstructure:"database"`
	Security         SecurityConfig        `mapstructure:"security"`
	Logging          LoggingConfig         `mapstructure:"logging"`
	Metrics          MetricsConfig         `mapstructure:"metrics"`
	downloadProvider string
}

type ServerConfig struct {
	Port int    `mapstructure:"port"`
	Mode string `mapstructure:"mode"` // debug / release
}

type GDStudioConfig struct {
	BaseURL    string        `mapstructure:"base_url"`
	Timeout    time.Duration `mapstructure:"timeout"`
	RetryCount int           `mapstructure:"retry_count"`
}

type NeteaseEnhancedConfig struct {
	BaseURL string `mapstructure:"base_url"`
}

type NavidromeConfig struct {
	BaseURL    string `mapstructure:"base_url"`
	Username   string `mapstructure:"username"`
	Password   string `mapstructure:"password"`
	Token      string `mapstructure:"token"`
	Salt       string `mapstructure:"salt"`
	APIVersion string `mapstructure:"api_version"`
}

type StorageConfig struct {
	WorkDir           string          `mapstructure:"work_dir"`
	MusicDir          string          `mapstructure:"music_dir"`
	Libraries         []LibraryConfig `mapstructure:"libraries"`
	PathTemplate      string          `mapstructure:"path_template"`
	AllowedExtensions []string        `mapstructure:"allowed_extensions"`
}

type WorkerConfig struct {
	MaxConcurrent    int           `mapstructure:"max_concurrent"`
	PollInterval     time.Duration `mapstructure:"poll_interval"`
	DownloadTimeout  time.Duration `mapstructure:"download_timeout"`
	TagWriteTimeout  time.Duration `mapstructure:"tag_write_timeout"`
	MoveTimeout      time.Duration `mapstructure:"move_timeout"`
	ScanTimeout      time.Duration `mapstructure:"scan_timeout"`
	RetryMaxAttempts int           `mapstructure:"retry_max_attempts"`
	RetryDelay       time.Duration `mapstructure:"retry_delay"`
}

type DatabaseConfig struct {
	Driver          string        `mapstructure:"driver"` // sqlite
	DSN             string        `mapstructure:"dsn"`
	MaxIdleConns    int           `mapstructure:"max_idle_conns"`
	MaxOpenConns    int           `mapstructure:"max_open_conns"`
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
}

type SecurityConfig struct {
	APIKeys              []APIKey  `mapstructure:"api_keys"`
	RateLimit            RateLimit `mapstructure:"rate_limit"`
	AllowedDownloadHosts []string  `mapstructure:"allowed_download_hosts"`
}

type APIKey struct {
	Key  string `mapstructure:"key"`
	Name string `mapstructure:"name"`
}

type RateLimit struct {
	Enabled           bool `mapstructure:"enabled"`
	RequestsPerMinute int  `mapstructure:"requests_per_minute"`
}

type LoggingConfig struct {
	Level    string `mapstructure:"level"`  // debug / info / warn / error
	Format   string `mapstructure:"format"` // json / console
	Output   string `mapstructure:"output"` // stdout / file
	FilePath string `mapstructure:"file_path"`
}

type MetricsConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Port    int    `mapstructure:"port"`
	Path    string `mapstructure:"path"`
}

// Load 加载配置
func Load(configPath string) (*Config, error) {
	v := viper.New()

	// 设置配置文件
	if configPath != "" {
		v.SetConfigFile(configPath)
	} else {
		v.SetConfigName("config")
		v.SetConfigType("yaml")
		v.AddConfigPath("./configs")
		v.AddConfigPath(".")
	}

	// 自动读取环境变量
	v.AutomaticEnv()
	v.SetDefault("security.rate_limit.enabled", true)
	v.SetDefault("security.rate_limit.requests_per_minute", 60)
	v.SetDefault("security.allowed_download_hosts", []string{
		"*.163.com", "*.music.126.net", "*.kuwo.cn", "*.gdstudio.xyz", "*.qq.com", "*.kugou.com", "*.migu.cn",
	})

	// 环境变量覆盖
	v.BindEnv("server.port", "PORT")
	v.BindEnv("gdstudio.base_url", "GD_API_BASE")
	v.BindEnv("netease_enhanced.base_url", "NETEASE_ENHANCED_BASE_URL")
	v.BindEnv("navidrome.base_url", "NAVIDROME_BASE_URL")
	v.BindEnv("navidrome.username", "NAVIDROME_USER")
	v.BindEnv("navidrome.password", "NAVIDROME_PASSWORD")
	v.BindEnv("navidrome.token", "NAVIDROME_TOKEN")
	v.BindEnv("navidrome.salt", "NAVIDROME_SALT")
	v.BindEnv("storage.work_dir", "WORK_DIR")
	v.BindEnv("storage.music_dir", "NAVIDROME_MUSIC_DIR")
	v.BindEnv("database.dsn", "DATABASE_URL")
	v.BindEnv("worker.max_concurrent", "MAX_CONCURRENT_JOBS")
	v.BindEnv("worker.poll_interval", "JOB_POLL_INTERVAL")
	v.BindEnv("worker.download_timeout", "DOWNLOAD_TIMEOUT")
	v.BindEnv("security.allowed_download_hosts", "ALLOWED_DOWNLOAD_HOSTS")
	v.BindEnv("worker.scan_timeout", "SCAN_TIMEOUT")
	v.BindEnv("security.rate_limit.enabled", "RATE_LIMIT_ENABLED")
	v.BindEnv("security.rate_limit.requests_per_minute", "RATE_LIMIT_REQUESTS_PER_MINUTE")
	v.BindEnv("logging.level", "LOG_LEVEL")

	// 读取配置文件
	if err := v.ReadInConfig(); err != nil {
		var missing viper.ConfigFileNotFoundError
		if configPath != "" || !errors.As(err, &missing) {
			return nil, fmt.Errorf("failed to read config: %w", err)
		}
	}

	// 旧部署可能仅配置了 navidrome.scan_timeout。
	if !v.IsSet("worker.scan_timeout") && v.IsSet("navidrome.scan_timeout") {
		v.Set("worker.scan_timeout", v.Get("navidrome.scan_timeout"))
	}
	// 兼容纯数字秒值（例如 DOWNLOAD_TIMEOUT=600）
	normalizeDurationValues(v, []string{
		"gdstudio.timeout",
		"worker.download_timeout",
		"worker.poll_interval",
		"worker.tag_write_timeout",
		"worker.move_timeout",
		"worker.scan_timeout",
		"worker.retry_delay",
		"database.conn_max_lifetime",
	})

	// 解析配置
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	if (cfg.Navidrome.Token == "") != (cfg.Navidrome.Salt == "") {
		return nil, errors.New("navidrome.token and navidrome.salt must be configured together")
	}
	if raw := strings.TrimSpace(cfg.NeteaseEnhanced.BaseURL); raw != "" {
		baseURL, ok := cleanBaseURL(raw)
		if !ok {
			return nil, errors.New("netease_enhanced.base_url must be an HTTP(S) address without credentials, query or fragment")
		}
		cfg.NeteaseEnhanced.BaseURL = baseURL
	} else {
		cfg.NeteaseEnhanced.BaseURL = ""
	}

	// 应用默认值
	setDefaults(&cfg)
	if err := cfg.Storage.validateLibraries(); err != nil {
		return nil, err
	}

	// 从环境变量覆盖首个 API Key，便于 Docker Compose 从 .env 注入。
	applyAPIKeyOverride(v, &cfg)
	if cfg.Security.RateLimit.Enabled && cfg.Security.RateLimit.RequestsPerMinute <= 0 {
		return nil, fmt.Errorf("security.rate_limit.requests_per_minute must be positive when rate limiting is enabled")
	}

	return &cfg, nil
}

func setDefaults(cfg *Config) {
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8080
	}
	if cfg.Server.Mode == "" {
		cfg.Server.Mode = "release"
	}
	if cfg.GDStudio.Timeout == 0 {
		cfg.GDStudio.Timeout = 15 * time.Second
	}
	if cfg.GDStudio.BaseURL == "" {
		cfg.GDStudio.BaseURL = "https://music-api.gdstudio.xyz"
	}
	if cfg.Storage.WorkDir == "" {
		cfg.Storage.WorkDir = "/work/tmp"
	}
	if cfg.Storage.MusicDir == "" {
		cfg.Storage.MusicDir = "/music/library"
	}
	if cfg.Navidrome.APIVersion == "" {
		cfg.Navidrome.APIVersion = "1.16.1"
	}
	if cfg.Worker.MaxConcurrent == 0 {
		cfg.Worker.MaxConcurrent = 3
	}
	if cfg.Worker.PollInterval == 0 {
		cfg.Worker.PollInterval = 2 * time.Second
	}
	if cfg.Worker.DownloadTimeout == 0 {
		cfg.Worker.DownloadTimeout = 600 * time.Second
	}
	if cfg.Worker.TagWriteTimeout <= 0 {
		cfg.Worker.TagWriteTimeout = 30 * time.Second
	}
	if cfg.Worker.MoveTimeout <= 0 {
		cfg.Worker.MoveTimeout = 10 * time.Second
	}
	if cfg.Worker.ScanTimeout <= 0 {
		cfg.Worker.ScanTimeout = 5 * time.Minute
	}
	if cfg.Database.Driver == "" {
		cfg.Database.Driver = "sqlite"
	}
	if cfg.Database.DSN == "" {
		cfg.Database.DSN = "file:/work/data/embed.db?_journal_mode=WAL&_busy_timeout=5000"
	}
	if cfg.Database.MaxIdleConns == 0 {
		cfg.Database.MaxIdleConns = 1
	}
	if cfg.Database.MaxOpenConns == 0 {
		cfg.Database.MaxOpenConns = 1
	}
	if cfg.Database.ConnMaxLifetime == 0 {
		cfg.Database.ConnMaxLifetime = time.Hour
	}
	if cfg.Logging.Level == "" {
		cfg.Logging.Level = "info"
	}
	if cfg.Logging.Format == "" {
		cfg.Logging.Format = "json"
	}
	if cfg.Logging.Output == "" {
		cfg.Logging.Output = "stdout"
	}
}

func applyAPIKeyOverride(v *viper.Viper, cfg *Config) {
	apiKey := strings.TrimSpace(v.GetString("API_KEY"))
	if apiKey == "" {
		return
	}

	keyName := strings.TrimSpace(v.GetString("API_KEY_NAME"))
	if keyName == "" {
		keyName = "echo-client"
		if len(cfg.Security.APIKeys) > 0 {
			existingName := strings.TrimSpace(cfg.Security.APIKeys[0].Name)
			if existingName != "" {
				keyName = existingName
			}
		}
	}

	if len(cfg.Security.APIKeys) == 0 {
		cfg.Security.APIKeys = []APIKey{{Key: apiKey, Name: keyName}}
		return
	}

	cfg.Security.APIKeys[0].Key = apiKey
	if strings.TrimSpace(cfg.Security.APIKeys[0].Name) == "" {
		cfg.Security.APIKeys[0].Name = keyName
	}
}

func normalizeDurationValues(v *viper.Viper, keys []string) {
	for _, key := range keys {
		raw := strings.TrimSpace(v.GetString(key))
		if raw == "" {
			continue
		}
		if _, err := time.ParseDuration(raw); err == nil {
			continue
		}
		if isDigits(raw) {
			v.Set(key, raw+"s")
		}
	}
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
