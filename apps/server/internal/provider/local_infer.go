package provider

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	LocalInferServiceIdentity           = "heard-local-infer"
	DefaultLocalInferProbeTimeout       = 150 * time.Millisecond
	DefaultLocalInferRemoteProbeTimeout = 5 * time.Second
	DefaultLocalInferDiscoveryInterval  = 3 * time.Second
	maxLocalInferHealthBytes            = 32 << 10
)

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

type LocalInferHealth struct {
	Service           string `json:"service"`
	Status            string `json:"status"`
	Device            string `json:"device,omitempty"`
	ModelsLoaded      bool   `json:"models_loaded"`
	ActiveJobs        int    `json:"active_jobs"`
	QueuedJobs        int    `json:"queued_jobs"`
	MaxQueueSize      int    `json:"max_queue_size"`
	VoiceprintModelID string `json:"voiceprint_model_id,omitempty"`
	VoiceprintDim     int    `json:"voiceprint_dim,omitzero"`
}

type LocalInferStatus struct {
	URL               string
	Configured        bool
	Discovered        bool
	Active            bool
	Online            bool
	Device            string
	ModelsLoaded      bool
	ActiveJobs        int
	QueuedJobs        int
	MaxQueueSize      int
	QueueDepth        int
	VoiceprintModelID string
	VoiceprintDim     int
	LastCheckedAt     time.Time
	LastError         string
}

// ProbeLocalInferHealth checks <rootURL>/healthz and returns true ONLY when the endpoint responds
// with HTTP 200 JSON carrying status=="ok" and service=="heard-local-infer".
func ProbeLocalInferHealth(ctx context.Context, rootURL string, client *http.Client) (LocalInferHealth, bool) {
	health, err := ProbeLocalInferHealthDetail(ctx, rootURL, client)
	return health, err == nil
}

// ProbeLocalInferHealthDetail checks <rootURL>/healthz and returns the parsed health
// payload or a descriptive error explaining why the node is considered offline.
func ProbeLocalInferHealthDetail(ctx context.Context, rootURL string, client *http.Client) (LocalInferHealth, error) {
	base := strings.TrimRight(strings.TrimSpace(rootURL), "/")
	if base == "" {
		return LocalInferHealth{}, errors.New("local_infer URL is empty")
	}
	if lower := strings.ToLower(base); strings.HasSuffix(lower, "/v1") {
		base = strings.TrimRight(base[:len(base)-3], "/")
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultLocalInferProbeTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return LocalInferHealth{}, fmt.Errorf("build healthz request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return LocalInferHealth{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		if body != "" {
			return LocalInferHealth{}, fmt.Errorf("healthz returned HTTP %d: %s", resp.StatusCode, body)
		}
		return LocalInferHealth{}, fmt.Errorf("healthz returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalInferHealthBytes))
	if err != nil {
		return LocalInferHealth{}, fmt.Errorf("read healthz response: %w", err)
	}
	var health LocalInferHealth
	if err := json.Unmarshal(raw, &health); err != nil {
		return LocalInferHealth{}, fmt.Errorf("decode healthz JSON: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(health.Status), "ok") {
		return LocalInferHealth{}, fmt.Errorf("healthz status %q is not ok", strings.TrimSpace(health.Status))
	}
	if strings.TrimSpace(health.Service) != LocalInferServiceIdentity {
		return LocalInferHealth{}, fmt.Errorf("unexpected service identity %q", strings.TrimSpace(health.Service))
	}
	health.Device = strings.TrimSpace(health.Device)
	health.VoiceprintModelID = strings.TrimSpace(health.VoiceprintModelID)
	return health, nil
}

type LocalInferMonitorConfig struct {
	URL          string
	Configured   bool
	ProbeTimeout time.Duration
	PollInterval time.Duration
	HTTPClient   *http.Client
	Logger       *slog.Logger
	OnOnline     func(LocalInferStatus)
}

type LocalInferMonitor struct {
	url          string
	configured   bool
	probeTimeout time.Duration
	pollInterval time.Duration
	client       *http.Client
	logger       *slog.Logger

	mu                sync.RWMutex
	onOnline          func(LocalInferStatus)
	discovered        bool
	online            bool
	device            string
	modelsLoaded      bool
	activeJobs        int
	queuedJobs        int
	maxQueueSize      int
	voiceprintModelID string
	voiceprintDim     int
	lastCheckedAt     time.Time
	lastError         string
}

func NewLocalInferMonitor(cfg LocalInferMonitorConfig) *LocalInferMonitor {
	trimmedURL := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		if cfg.Configured || !isLoopbackURL(trimmedURL) {
			probeTimeout = DefaultLocalInferRemoteProbeTimeout
		} else {
			probeTimeout = DefaultLocalInferProbeTimeout
		}
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultLocalInferDiscoveryInterval
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: probeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &LocalInferMonitor{
		url:          trimmedURL,
		configured:   cfg.Configured,
		probeTimeout: probeTimeout,
		pollInterval: pollInterval,
		client:       client,
		logger:       logger,
		onOnline:     cfg.OnOnline,
	}
}

func (m *LocalInferMonitor) ProbeTimeout() time.Duration {
	if m == nil {
		return 0
	}
	return m.probeTimeout
}

func (m *LocalInferMonitor) SetOnOnline(fn func(LocalInferStatus)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onOnline = fn
	m.mu.Unlock()
}

func (m *LocalInferMonitor) ProbeOnce(ctx context.Context) LocalInferStatus {
	probeCtx, cancel := context.WithTimeout(ctx, m.probeTimeout)
	defer cancel()

	health, probeErr := ProbeLocalInferHealthDetail(probeCtx, m.url, m.client)
	ok := probeErr == nil
	checkedAt := time.Now().UTC()

	m.mu.Lock()
	wasOnline := m.online
	wasDiscovered := m.discovered
	onOnline := m.onOnline
	m.lastCheckedAt = checkedAt
	if ok {
		m.online = true
		m.device = health.Device
		m.modelsLoaded = health.ModelsLoaded
		m.activeJobs = health.ActiveJobs
		m.queuedJobs = health.QueuedJobs
		m.maxQueueSize = health.MaxQueueSize
		if health.VoiceprintModelID != "" {
			m.voiceprintModelID = health.VoiceprintModelID
		}
		if health.VoiceprintDim > 0 {
			m.voiceprintDim = health.VoiceprintDim
		}
		m.lastError = ""
		if !m.configured {
			m.discovered = true
		}
	} else {
		m.online = false
		m.modelsLoaded = false
		m.activeJobs = 0
		m.queuedJobs = 0
		m.lastError = probeErr.Error()
	}
	st := m.statusLocked()
	m.mu.Unlock()

	if ok && !m.configured && !wasDiscovered {
		m.logger.Info("discovered local heard-local-infer service",
			"url", m.url,
			"device", cmp.Or(health.Device, "unknown"),
			"voiceprint_model_id", health.VoiceprintModelID,
		)
	} else if ok && !wasOnline && (m.configured || wasDiscovered) {
		m.logger.Info("heard-local-infer online", "url", m.url)
	} else if !ok && wasOnline {
		m.logger.Warn("heard-local-infer went offline", "url", m.url, "err", probeErr)
	}
	if ok && !wasOnline && onOnline != nil {
		onOnline(st)
	}
	return st
}

func (m *LocalInferMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ProbeOnce(ctx)
		}
	}
}

func (m *LocalInferMonitor) Status() LocalInferStatus {
	if m == nil {
		return LocalInferStatus{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.statusLocked()
}

func (m *LocalInferMonitor) IsActive() bool {
	return m.Status().Active
}

func (m *LocalInferMonitor) IsOnline() bool {
	return m.Status().Online
}

func (m *LocalInferMonitor) statusLocked() LocalInferStatus {
	return LocalInferStatus{
		URL:               m.url,
		Configured:        m.configured,
		Discovered:        m.discovered,
		Active:            m.configured || m.discovered,
		Online:            m.online,
		Device:            m.device,
		ModelsLoaded:      m.modelsLoaded,
		ActiveJobs:        m.activeJobs,
		QueuedJobs:        m.queuedJobs,
		MaxQueueSize:      m.maxQueueSize,
		QueueDepth:        m.queuedJobs,
		VoiceprintModelID: m.voiceprintModelID,
		VoiceprintDim:     m.voiceprintDim,
		LastCheckedAt:     m.lastCheckedAt,
		LastError:         m.lastError,
	}
}
