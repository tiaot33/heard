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

type LocalInferRuntime struct {
	Backend          string `json:"backend,omitempty"`
	Threads          int    `json:"threads"`
	Preload          bool   `json:"preload"`
	IdleUnloadSec    uint64 `json:"idle_unload_sec"`
	MaxUploadBytes   uint64 `json:"max_upload_bytes"`
	UploadTimeoutSec uint64 `json:"upload_timeout_sec"`
	AutoDownload     bool   `json:"auto_download"`
}

type LocalInferPipeline struct {
	VADThreshold      float64 `json:"vad_threshold"`
	VADMinSpeechMs    int     `json:"vad_min_speech_ms"`
	VADMinSilenceMs   int     `json:"vad_min_silence_ms"`
	VADSpeechPadMs    int     `json:"vad_speech_pad_ms"`
	MaxChunkSec       float64 `json:"max_chunk_sec"`
	MergeGapSec       float64 `json:"merge_gap_sec"`
	OverlapSec        float64 `json:"overlap_sec"`
	TurnMinOverlapSec float64 `json:"turn_min_overlap_sec"`
	TurnMinSliceSec   float64 `json:"turn_min_slice_sec"`
	MergePauseSec     float64 `json:"merge_pause_sec"`
	MaxMergedSec      float64 `json:"max_merged_sec"`
}

func cloneLocalInferRuntime(in *LocalInferRuntime) *LocalInferRuntime {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func cloneLocalInferPipeline(in *LocalInferPipeline) *LocalInferPipeline {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

type LocalInferHealth struct {
	Service           string              `json:"service"`
	Status            string              `json:"status"`
	Device            string              `json:"device,omitempty"`
	VADBackend        string              `json:"vad_backend,omitempty"`
	ASRBackend        string              `json:"asr_backend,omitempty"`
	DiarizerBackend   string              `json:"diarizer_backend,omitempty"`
	ModelsLoaded      bool                `json:"models_loaded"`
	ActiveJobs        int                 `json:"active_jobs"`
	QueuedJobs        int                 `json:"queued_jobs"`
	MaxQueueSize      int                 `json:"max_queue_size"`
	VoiceprintModelID string              `json:"voiceprint_model_id,omitempty"`
	VoiceprintDim     int                 `json:"voiceprint_dim,omitzero"`
	Runtime           *LocalInferRuntime  `json:"runtime,omitempty"`
	Pipeline          *LocalInferPipeline `json:"pipeline,omitempty"`
}

type LocalInferStatus struct {
	URL               string
	Configured        bool
	Discovered        bool
	Active            bool
	Online            bool
	Device            string
	VADBackend        string
	ASRBackend        string
	DiarizerBackend   string
	ModelsLoaded      bool
	ActiveJobs        int
	QueuedJobs        int
	MaxQueueSize      int
	QueueDepth        int
	VoiceprintModelID string
	VoiceprintDim     int
	Runtime           *LocalInferRuntime
	Pipeline          *LocalInferPipeline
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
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
	health.VADBackend = strings.TrimSpace(health.VADBackend)
	health.ASRBackend = strings.TrimSpace(health.ASRBackend)
	health.DiarizerBackend = strings.TrimSpace(health.DiarizerBackend)
	health.VoiceprintModelID = strings.TrimSpace(health.VoiceprintModelID)
	if health.Runtime != nil {
		health.Runtime.Backend = strings.TrimSpace(health.Runtime.Backend)
	}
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
	pollInterval time.Duration
	logger       *slog.Logger

	mu                sync.RWMutex
	url               string
	configured        bool
	probeTimeout      time.Duration
	client            *http.Client
	customHTTPClient  bool
	gen               uint64
	onOnline          func(LocalInferStatus)
	probeFlight       *localInferProbeFlight
	discovered        bool
	online            bool
	device            string
	vadBackend        string
	asrBackend        string
	diarizerBackend   string
	modelsLoaded      bool
	activeJobs        int
	queuedJobs        int
	maxQueueSize      int
	voiceprintModelID string
	voiceprintDim     int
	runtime           *LocalInferRuntime
	pipeline          *LocalInferPipeline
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
	customClient := client != nil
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
		url:              trimmedURL,
		configured:       cfg.Configured,
		probeTimeout:     probeTimeout,
		pollInterval:     pollInterval,
		client:           client,
		customHTTPClient: customClient,
		logger:           logger,
		onOnline:         cfg.OnOnline,
	}
}

// Reconfigure atomically updates the monitored local-infer target URL and configured state
// without restarting the server. Pass an empty url to pause active probing.
func (m *LocalInferMonitor) Reconfigure(rawURL string, configured bool) {
	if m == nil {
		return
	}
	trimmedURL := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if lower := strings.ToLower(trimmedURL); strings.HasSuffix(lower, "/v1") {
		trimmedURL = strings.TrimRight(trimmedURL[:len(trimmedURL)-3], "/")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.url == trimmedURL && m.configured == configured {
		return
	}
	m.gen++
	m.url = trimmedURL
	m.configured = configured
	m.probeFlight = nil
	if !m.customHTTPClient {
		if configured || !isLoopbackURL(trimmedURL) {
			m.probeTimeout = DefaultLocalInferRemoteProbeTimeout
		} else {
			m.probeTimeout = DefaultLocalInferProbeTimeout
		}
		m.client = &http.Client{
			Timeout: m.probeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	// Reset cached status from the previous target so stale health never leaks across URL changes.
	m.discovered = false
	m.online = false
	m.device = ""
	m.vadBackend = ""
	m.asrBackend = ""
	m.diarizerBackend = ""
	m.modelsLoaded = false
	m.activeJobs = 0
	m.queuedJobs = 0
	m.maxQueueSize = 0
	m.voiceprintModelID = ""
	m.voiceprintDim = 0
	m.runtime = nil
	m.pipeline = nil
	m.lastCheckedAt = time.Time{}
	m.lastError = ""
}

func (m *LocalInferMonitor) ProbeTimeout() time.Duration {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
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

func sanitizeLocalInferProbeError(err error) string {
	if err == nil {
		return ""
	}
	raw := strings.TrimSpace(err.Error())
	if raw == "" {
		return "healthz probe failed"
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "connection refused"):
		return "connection refused"
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "client.timeout"):
		return "healthz request timed out"
	case strings.Contains(lower, "no such host"):
		return "host lookup failed"
	case strings.HasPrefix(lower, "healthz returned http "):
		return raw
	case strings.HasPrefix(lower, "decode healthz json"):
		return "invalid healthz JSON response"
	case strings.HasPrefix(lower, "healthz status "):
		return "healthz status is not ok"
	case strings.HasPrefix(lower, "unexpected service identity"):
		return "unexpected service identity on target port"
	case strings.Contains(lower, "eof"):
		return "connection closed unexpectedly"
	}
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		if b.Len() >= 140 {
			break
		}
	}
	cleaned := strings.Join(strings.Fields(b.String()), " ")
	if cleaned == "" {
		return "healthz probe failed"
	}
	return cleaned
}

type localInferProbeFlight struct {
	done chan struct{}
	st   LocalInferStatus
}

func (m *LocalInferMonitor) ProbeOnce(ctx context.Context) LocalInferStatus {
	if m == nil {
		return LocalInferStatus{}
	}

	m.mu.Lock()
	if m.url == "" {
		st := m.statusLocked()
		m.mu.Unlock()
		return st
	}
	if flight := m.probeFlight; flight != nil {
		m.mu.Unlock()
		select {
		case <-flight.done:
			return flight.st
		case <-ctx.Done():
			return m.Status()
		}
	}
	flight := &localInferProbeFlight{done: make(chan struct{})}
	m.probeFlight = flight
	targetURL := m.url
	probeTimeout := m.probeTimeout
	client := m.client
	gen := m.gen
	m.mu.Unlock()

	// Run the actual HTTP probe on an independent timeout context so a caller cancelling its
	// own HTTP request (e.g., closing the desktop settings window) never aborts the shared
	// health check or falsely marks a healthy local-infer node offline.
	go func() {
		probeCtx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()

		health, probeErr := ProbeLocalInferHealthDetail(probeCtx, targetURL, client)
		ok := probeErr == nil
		checkedAt := time.Now().UTC()

		m.mu.Lock()
		if m.gen != gen {
			// Target was reconfigured while this probe was in flight; discard stale result.
			flight.st = m.statusLocked()
			m.mu.Unlock()
			close(flight.done)
			return
		}
		wasOnline := m.online
		wasDiscovered := m.discovered
		configured := m.configured
		onOnline := m.onOnline
		m.lastCheckedAt = checkedAt
		if ok {
			m.online = true
			m.device = health.Device
			m.vadBackend = health.VADBackend
			m.asrBackend = health.ASRBackend
			m.diarizerBackend = health.DiarizerBackend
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
			m.runtime = cloneLocalInferRuntime(health.Runtime)
			m.pipeline = cloneLocalInferPipeline(health.Pipeline)
			m.lastError = ""
			if !m.configured {
				m.discovered = true
			}
		} else {
			m.online = false
			m.modelsLoaded = false
			m.activeJobs = 0
			m.queuedJobs = 0
			m.lastError = sanitizeLocalInferProbeError(probeErr)
		}
		st := m.statusLocked()
		flight.st = st
		m.probeFlight = nil
		m.mu.Unlock()

		// Close flight.done after logging and onOnline complete (with m.mu already unlocked)
		// so ProbeOnce callers observe completed recovery callbacks without risk of deadlock.
		defer close(flight.done)

		if ok && !configured && !wasDiscovered {
			m.logger.Info("discovered local heard-local-infer service",
				"url", targetURL,
				"device", cmp.Or(health.Device, "unknown"),
				"voiceprint_model_id", health.VoiceprintModelID,
			)
		} else if ok && !wasOnline && (configured || wasDiscovered) {
			m.logger.Info("heard-local-infer online", "url", targetURL)
		} else if !ok && wasOnline {
			m.logger.Warn("heard-local-infer went offline", "url", targetURL, "err", probeErr)
		}
		if ok && !wasOnline && onOnline != nil {
			onOnline(st)
		}
	}()

	select {
	case <-flight.done:
		return flight.st
	case <-ctx.Done():
		return m.Status()
	}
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
		VADBackend:        m.vadBackend,
		ASRBackend:        m.asrBackend,
		DiarizerBackend:   m.diarizerBackend,
		ModelsLoaded:      m.modelsLoaded,
		ActiveJobs:        m.activeJobs,
		QueuedJobs:        m.queuedJobs,
		MaxQueueSize:      m.maxQueueSize,
		QueueDepth:        m.queuedJobs,
		VoiceprintModelID: m.voiceprintModelID,
		VoiceprintDim:     m.voiceprintDim,
		Runtime:           cloneLocalInferRuntime(m.runtime),
		Pipeline:          cloneLocalInferPipeline(m.pipeline),
		LastCheckedAt:     m.lastCheckedAt,
		LastError:         m.lastError,
	}
}
