package provider

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	LocalInferServiceIdentity         = "heard-local-infer"
	DefaultLocalInferProbeTimeout     = 150 * time.Millisecond
	DefaultLocalInferDiscoveryInterval = 3 * time.Second
	maxLocalInferHealthBytes          = 32 << 10
)

type LocalInferHealth struct {
	Service           string `json:"service"`
	Status            string `json:"status"`
	Device            string `json:"device,omitempty"`
	ModelsLoaded      bool   `json:"models_loaded"`
	ActiveJobs        int    `json:"active_jobs"`
	QueuedJobs        int    `json:"queued_jobs"`
	MaxQueueSize      int    `json:"max_queue_size"`
	VoiceprintModelID string `json:"voiceprint_model_id,omitempty"`
}

type LocalInferStatus struct {
	URL               string
	Configured        bool
	Discovered        bool
	Active            bool
	Online            bool
	ModelsLoaded      bool
	VoiceprintModelID string
}

// ProbeLocalInferHealth checks <rootURL>/healthz and returns true ONLY when the endpoint responds
// with HTTP 200 JSON carrying status=="ok" and service=="heard-local-infer".
func ProbeLocalInferHealth(ctx context.Context, rootURL string, client *http.Client) (LocalInferHealth, bool) {
	base := strings.TrimRight(strings.TrimSpace(rootURL), "/")
	if base == "" {
		return LocalInferHealth{}, false
	}
	if lower := strings.ToLower(base); strings.HasSuffix(lower, "/v1") {
		base = strings.TrimRight(base[:len(base)-3], "/")
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultLocalInferProbeTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return LocalInferHealth{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return LocalInferHealth{}, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxLocalInferHealthBytes))
		return LocalInferHealth{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalInferHealthBytes))
	if err != nil {
		return LocalInferHealth{}, false
	}
	var health LocalInferHealth
	if err := json.Unmarshal(raw, &health); err != nil {
		return LocalInferHealth{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(health.Status), "ok") {
		return LocalInferHealth{}, false
	}
	if strings.TrimSpace(health.Service) != LocalInferServiceIdentity {
		return LocalInferHealth{}, false
	}
	health.VoiceprintModelID = strings.TrimSpace(health.VoiceprintModelID)
	return health, true
}

type LocalInferMonitorConfig struct {
	URL          string
	Configured   bool
	ProbeTimeout time.Duration
	PollInterval time.Duration
	HTTPClient   *http.Client
	Logger       *slog.Logger
}

type LocalInferMonitor struct {
	url          string
	configured   bool
	probeTimeout time.Duration
	pollInterval time.Duration
	client       *http.Client
	logger       *slog.Logger

	mu                sync.RWMutex
	discovered        bool
	online            bool
	modelsLoaded      bool
	voiceprintModelID string
}

func NewLocalInferMonitor(cfg LocalInferMonitorConfig) *LocalInferMonitor {
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultLocalInferProbeTimeout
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
		url:          strings.TrimRight(strings.TrimSpace(cfg.URL), "/"),
		configured:   cfg.Configured,
		probeTimeout: probeTimeout,
		pollInterval: pollInterval,
		client:       client,
		logger:       logger,
	}
}

func (m *LocalInferMonitor) ProbeOnce(ctx context.Context) LocalInferStatus {
	probeCtx, cancel := context.WithTimeout(ctx, m.probeTimeout)
	defer cancel()

	health, ok := ProbeLocalInferHealth(probeCtx, m.url, m.client)

	m.mu.Lock()
	wasOnline := m.online
	wasDiscovered := m.discovered
	if ok {
		m.online = true
		m.modelsLoaded = health.ModelsLoaded
		if health.VoiceprintModelID != "" {
			m.voiceprintModelID = health.VoiceprintModelID
		}
		if !m.configured {
			m.discovered = true
		}
	} else {
		m.online = false
		m.modelsLoaded = false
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
		m.logger.Warn("heard-local-infer went offline", "url", m.url)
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
		ModelsLoaded:      m.modelsLoaded,
		VoiceprintModelID: m.voiceprintModelID,
	}
}
