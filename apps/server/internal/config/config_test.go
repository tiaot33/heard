package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadRequiresAuthToken(t *testing.T) {
	_, err := Load(nil, func(string) string { return "" })
	if err == nil {
		t.Fatal("expected error when HEARD_AUTH_TOKEN is missing")
	}
	if !strings.Contains(err.Error(), "HEARD_AUTH_TOKEN") {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err = Load([]string{"--auth-token", "   "}, func(string) string { return "" })
	if err == nil {
		t.Fatal("expected error when auth token is whitespace")
	}
}

func TestLoadEnvAndFlagPrecedence(t *testing.T) {
	env := map[string]string{
		"HEARD_LISTEN_ADDR":         "0.0.0.0:9090",
		"HEARD_DATA_DIR":            "/var/lib/heard",
		"HEARD_INBOX_POLL_INTERVAL": "5s",
		"HEARD_AUTH_TOKEN":          "env-secret",
		"HEARD_MAX_UPLOAD_BYTES":    "1048576",
	}
	getenv := func(k string) string { return env[k] }

	cfg, err := Load(nil, getenv)
	if err != nil {
		t.Fatalf("Load from env failed: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:9090" {
		t.Errorf("ListenAddr = %q, want 0.0.0.0:9090", cfg.ListenAddr)
	}
	if cfg.InboxDir != filepath.Join("/var/lib/heard", "inbox") {
		t.Errorf("InboxDir = %q, want %q", cfg.InboxDir, filepath.Join("/var/lib/heard", "inbox"))
	}
	if cfg.InboxPollInterval != 5*time.Second {
		t.Errorf("InboxPollInterval = %v, want 5s", cfg.InboxPollInterval)
	}
	if cfg.MaxUploadBytes != 1048576 {
		t.Errorf("MaxUploadBytes = %d, want 1048576", cfg.MaxUploadBytes)
	}

	// CLI flags override env.
	cfg2, err := Load([]string{
		"--listen", "127.0.0.1:7777",
		"--inbox-dir", "/tmp/custom-inbox",
		"--auth-token", "flag-secret",
	}, getenv)
	if err != nil {
		t.Fatalf("Load with flags failed: %v", err)
	}
	if cfg2.ListenAddr != "127.0.0.1:7777" || cfg2.InboxDir != "/tmp/custom-inbox" || cfg2.AuthToken != "flag-secret" {
		t.Fatalf("flags did not override env: %+v", cfg2)
	}
}

func TestLoadRejectsInvalidEnv(t *testing.T) {
	_, err := Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_INBOX_POLL_INTERVAL":
			return "not-a-duration"
		default:
			return ""
		}
	})
	if err == nil {
		t.Fatal("expected error for invalid poll interval")
	}

	_, err = Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_MAX_UPLOAD_BYTES":
			return "-10"
		default:
			return ""
		}
	})
	if err == nil {
		t.Fatal("expected error for negative max upload bytes")
	}
}
