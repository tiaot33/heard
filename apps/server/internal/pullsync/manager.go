package pullsync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

var (
	ErrUnknownSource  = errors.New("unknown pullsync source")
	ErrSourceDisabled = errors.New("pullsync source is disabled")
)

type SourceConfig struct {
	Adapter      SourceAdapter
	Enabled      bool
	PollInterval time.Duration
}

type ManagerConfig struct {
	Store          *db.Store
	Runner         *Runner
	Scheduler      *Scheduler
	Plaud          SourceConfig
	PlaudTokenFile string
	PlaudClientID  string
	AnkerLark      SourceConfig
	AnkerLarkBin   string
	Now            func() time.Time
}

type StatusResponse struct {
	Sources []SourceStatus `json:"sources"`
}

type SourceStatus struct {
	Source              string                 `json:"source"`
	Enabled             bool                   `json:"enabled"`
	PollInterval        string                 `json:"poll_interval,omitempty"`
	Cursor              string                 `json:"cursor"`
	LastSyncAt          string                 `json:"last_sync_at,omitempty"`
	LastError           string                 `json:"last_error,omitempty"`
	Running             bool                   `json:"running"`
	ConsecutiveFailures int                    `json:"consecutive_failures"`
	NextAttemptAt       string                 `json:"next_attempt_at,omitempty"`
	Token               *PlaudTokenStatus      `json:"token,omitempty"`
	Binary              *AnkerLarkBinaryStatus `json:"binary,omitempty"`
}

type Manager struct {
	store          *db.Store
	runner         *Runner
	scheduler      *Scheduler
	sources        map[string]SourceConfig
	plaudTokenFile string
	plaudClientID  string
	ankerLarkBin   string
	now            func() time.Time
}

var builtinSources = []string{PlaudSourceName, AnkerLarkSourceName}

func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("pullsync manager store is required")
	}
	if (cfg.Plaud.Enabled || cfg.AnkerLark.Enabled) && cfg.Runner == nil {
		return nil, errors.New("pullsync manager runner is required when any source is enabled")
	}
	if cfg.Plaud.Enabled && cfg.Plaud.Adapter == nil {
		return nil, errors.New("plaud adapter is required when plaud is enabled")
	}
	if cfg.AnkerLark.Enabled && cfg.AnkerLark.Adapter == nil {
		return nil, errors.New("anker_lark adapter is required when anker_lark is enabled")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Manager{
		store:     cfg.Store,
		runner:    cfg.Runner,
		scheduler: cfg.Scheduler,
		sources: map[string]SourceConfig{
			PlaudSourceName:     cfg.Plaud,
			AnkerLarkSourceName: cfg.AnkerLark,
		},
		plaudTokenFile: strings.TrimSpace(cfg.PlaudTokenFile),
		plaudClientID:  strings.TrimSpace(cfg.PlaudClientID),
		ankerLarkBin:   cmp.Or(strings.TrimSpace(cfg.AnkerLarkBin), DefaultAnkerLarkBin),
		now:            nowFn,
	}, nil
}

func (m *Manager) Scheduler() *Scheduler {
	return m.scheduler
}

func (m *Manager) Status(ctx context.Context) (StatusResponse, error) {
	out := make([]SourceStatus, 0, len(builtinSources))
	now := m.now().UTC()
	for _, name := range builtinSources {
		cfg := m.sources[name]
		cur, _, err := m.store.GetPullSyncCursor(ctx, name)
		if err != nil {
			return StatusResponse{}, fmt.Errorf("load pullsync status for %s: %w", name, err)
		}

		pollInterval := cfg.PollInterval
		if m.scheduler != nil {
			if schedInterval := m.scheduler.PollInterval(name); schedInterval > 0 {
				pollInterval = schedInterval
			}
		}

		st := SourceStatus{
			Source:     name,
			Enabled:    cfg.Enabled,
			Cursor:     cur.Cursor,
			LastSyncAt: cur.LastSyncedAt,
			LastError:  SanitizeErrorMessage(cur.LastError),
		}
		if pollInterval > 0 {
			st.PollInterval = pollInterval.String()
		}
		if m.runner != nil {
			st.Running = m.runner.IsRunning(name)
		}
		if m.scheduler != nil {
			st.ConsecutiveFailures = m.scheduler.ConsecutiveFailures(name)
			if next := m.scheduler.NextAttemptAt(name); !next.IsZero() {
				st.NextAttemptAt = next.UTC().Format(time.RFC3339)
			}
		}

		switch name {
		case PlaudSourceName:
			tokStatus := InspectPlaudTokenStatus(m.plaudTokenFile, now, m.plaudClientID)
			st.Token = &tokStatus
		case AnkerLarkSourceName:
			binStatus := CheckAnkerLarkBinary(m.ankerLarkBin)
			st.Binary = &binStatus
		}

		out = append(out, st)
	}
	return StatusResponse{Sources: out}, nil
}

func (m *Manager) SyncSource(ctx context.Context, source string) (SyncStats, error) {
	name := strings.TrimSpace(source)
	cfg, ok := m.sources[name]
	if !ok {
		return SyncStats{}, fmt.Errorf("%w: %s", ErrUnknownSource, safeLogIdentifier(name))
	}
	if !cfg.Enabled || cfg.Adapter == nil {
		return SyncStats{}, fmt.Errorf("%w: %s", ErrSourceDisabled, name)
	}
	stats, err := m.runner.SyncOnce(ctx, cfg.Adapter)
	if err != nil {
		return stats, err
	}
	if m.scheduler != nil {
		m.scheduler.ResetBackoff(name)
	}
	return stats, nil
}

func (m *Manager) ImportPlaudToken(raw []byte) (PlaudTokenStatus, error) {
	summary, err := ImportPlaudTokenJSON(raw, m.plaudTokenFile, m.plaudClientID)
	if err != nil {
		return PlaudTokenStatus{}, err
	}
	if m.scheduler != nil {
		m.scheduler.ResetBackoff(PlaudSourceName)
	}
	return summary.toStatus(), nil
}
