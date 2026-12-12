package config

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListenAddr        = "127.0.0.1:8080"
	DefaultDataDir           = "./data"
	DefaultInboxPollInterval = 2 * time.Second
	DefaultMaxUploadBytes    = int64(256 << 20) // 256 MiB
)

type Config struct {
	ListenAddr        string
	DataDir           string
	InboxDir          string
	InboxPollInterval time.Duration
	AuthToken         string
	MaxUploadBytes    int64
}

func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "heard.db")
}

func (c Config) ArchiveDir() string {
	return filepath.Join(c.DataDir, "archive")
}

func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.ListenAddr) == "" {
		errs = append(errs, errors.New("listen address must not be empty"))
	}
	if strings.TrimSpace(c.DataDir) == "" {
		errs = append(errs, errors.New("data directory must not be empty"))
	}
	if strings.TrimSpace(c.InboxDir) == "" {
		errs = append(errs, errors.New("inbox directory must not be empty"))
	}
	if c.InboxPollInterval <= 0 {
		errs = append(errs, errors.New("inbox poll interval must be positive"))
	}
	if strings.TrimSpace(c.AuthToken) == "" {
		errs = append(errs, errors.New("HEARD_AUTH_TOKEN (or --auth-token) is required"))
	}
	if c.MaxUploadBytes <= 0 {
		errs = append(errs, errors.New("max upload bytes must be positive"))
	}
	return errors.Join(errs...)
}

// Load parses configuration from environment variables (via getenv) and CLI
// flag overrides, returning a validated Config.
func Load(args []string, getenv func(string) string) (Config, error) {
	cfg := Config{
		ListenAddr:        cmp.Or(strings.TrimSpace(getenv("HEARD_LISTEN_ADDR")), DefaultListenAddr),
		DataDir:           cmp.Or(strings.TrimSpace(getenv("HEARD_DATA_DIR")), DefaultDataDir),
		InboxPollInterval: DefaultInboxPollInterval,
		AuthToken:         strings.TrimSpace(getenv("HEARD_AUTH_TOKEN")),
		MaxUploadBytes:    DefaultMaxUploadBytes,
	}

	if raw := strings.TrimSpace(getenv("HEARD_INBOX_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_INBOX_POLL_INTERVAL %q: %w", raw, err)
		}
		cfg.InboxPollInterval = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_MAX_UPLOAD_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_MAX_UPLOAD_BYTES %q: %w", raw, err)
		}
		cfg.MaxUploadBytes = n
	}

	envInboxDir := strings.TrimSpace(getenv("HEARD_INBOX_DIR"))

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory for SQLite DB and archives")
	fs.StringVar(&cfg.InboxDir, "inbox-dir", envInboxDir, "Inbox directory to watch for dropped audio files")
	fs.DurationVar(&cfg.InboxPollInterval, "inbox-poll-interval", cfg.InboxPollInterval, "Inbox polling interval")
	fs.StringVar(&cfg.AuthToken, "auth-token", cfg.AuthToken, "Bearer token required for API requests")
	fs.Int64Var(&cfg.MaxUploadBytes, "max-upload-bytes", cfg.MaxUploadBytes, "Maximum allowed HTTP upload size in bytes")

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	if strings.TrimSpace(cfg.InboxDir) == "" {
		cfg.InboxDir = filepath.Join(cfg.DataDir, "inbox")
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
