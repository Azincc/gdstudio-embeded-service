package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadWithoutYAML(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	t.Setenv("WORK_DIR", dir)
	t.Setenv("NAVIDROME_TOKEN", "test-token")
	t.Setenv("NAVIDROME_SALT", "test-salt")
	t.Setenv("RATE_LIMIT_ENABLED", "true")
	t.Setenv("RATE_LIMIT_REQUESTS_PER_MINUTE", "7")
	t.Setenv("API_KEY", "test-key")
	t.Setenv("NETEASE_ENHANCED_BASE_URL", "http://ncm-api:3000/")
	t.Setenv("SCAN_TIMEOUT", "")

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.WorkDir != dir || cfg.Navidrome.Token != "test-token" || cfg.Navidrome.Salt != "test-salt" ||
		cfg.NeteaseEnhanced.BaseURL != "http://ncm-api:3000" ||
		!cfg.Security.RateLimit.Enabled || cfg.Security.RateLimit.RequestsPerMinute != 7 ||
		cfg.Worker.ScanTimeout != 5*time.Minute || len(cfg.Security.APIKeys) != 1 || cfg.Security.APIKeys[0].Key != "test-key" {
		t.Fatal("missing environment overrides or scan timeout default")
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("an explicitly requested file must exist")
	}
	if err := os.WriteFile("config.yaml", []byte("worker: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(""); err == nil {
		t.Fatal("a malformed discovered config must fail")
	}
}

func TestScanTimeoutPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, worker, env string
		want              time.Duration
	}{
		{"legacy seconds", "", "", 40 * time.Second},
		{"worker override", "worker:\n  scan_timeout: 2m\n", "", 2 * time.Minute},
		{"environment override", "worker:\n  scan_timeout: 2m\n", "3", 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCAN_TIMEOUT", tc.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("navidrome:\n  scan_timeout: 40\n"+tc.worker), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Worker.ScanTimeout != tc.want {
				t.Errorf("scan timeout = %v, want %v", cfg.Worker.ScanTimeout, tc.want)
			}
		})
	}
}

func TestLibraryPathAcceptsCanonicalPathUnderLinkedRoot(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "library")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	cfg := StorageConfig{MusicDir: link}
	want := filepath.Join(link, "Album", "Track.flac")
	got, err := cfg.LibraryPath("default", filepath.Join(root, "Album", "Track.flac"))
	if err != nil || got != want {
		t.Fatalf("canonical path: got %q, %v; want %q", got, err, want)
	}
}
