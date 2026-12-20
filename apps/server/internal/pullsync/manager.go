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
	DeletedCount        int                    `json:"deleted_count,omitzero"`
	FailedCount         int                    `json:"failed_count,omitzero"`
	Token               *PlaudTokenStatus      `json:"token,omitempty"`
	Binary              *AnkerLarkBinaryStatus `json:"binary,omitempty"`
}

type ClearTombstonesResult struct {
	Source      string `json:"source"`
	Status      string `json:"status"`
	ExternalID  string `json:"external_id,omitempty"`
	Cleared     int64  `json:"cleared"`
	CursorReset bool   `json:"cursor_reset,omitzero"`
}

type Manager struct {
	store             *db.Store
	runner            *Runner
	scheduler         *Scheduler
	sources           map[string]SourceConfig
	plaudTokenFile    string
	plaudClientID     string
	ankerLarkBin      string
	now               func() time.Time
	fallbackPlaudLock chan struct{}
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
		plaudTokenFile:    strings.TrimSpace(cfg.PlaudTokenFile),
		plaudClientID:     strings.TrimSpace(cfg.PlaudClientID),
		ankerLarkBin:      cmp.Or(strings.TrimSpace(cfg.AnkerLarkBin), DefaultAnkerLarkBin),
		now:               nowFn,
		fallbackPlaudLock: make(chan struct{}, 1),
	}, nil
}

func (m *Manager) Scheduler() *Scheduler {
	return m.scheduler
}

func (m *Manager) knownSecrets() []string {
	return PlaudTokenSecrets(m.plaudTokenFile)
}

func (m *Manager) SanitizeError(err error) string {
	return SanitizeErrorWithSecrets(err, m.knownSecrets()...)
}

func (m *Manager) lockPlaud(ctx context.Context) (func(), error) {
	if m.runner != nil {
		return m.runner.LockSource(ctx, PlaudSourceName)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case m.fallbackPlaudLock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-m.fallbackPlaudLock
		return nil, err
	}
	return func() {
		<-m.fallbackPlaudLock
	}, nil
}

func (m *Manager) Status(ctx context.Context) (StatusResponse, error) {
	out := make([]SourceStatus, 0, len(builtinSources))
	now := m.now().UTC()
	secrets := m.knownSecrets()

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
			LastError:  SanitizeMessageWithSecrets(cur.LastError, secrets...),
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
		if delCnt, failCnt, cntErr := m.store.CountPullSyncItemsByStatus(ctx, name); cntErr == nil {
			st.DeletedCount = delCnt
			st.FailedCount = failCnt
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
		if errors.Is(err, db.ErrPullSyncCursorConflict) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return stats, err
		}
		return stats, errors.New(SanitizeErrorWithSecrets(err, m.knownSecrets()...))
	}
	if m.scheduler != nil {
		m.scheduler.ResetBackoff(name)
	}
	return stats, nil
}

func (m *Manager) ImportPlaudToken(ctx context.Context, raw []byte) (PlaudTokenStatus, error) {
	if err := ctx.Err(); err != nil {
		return PlaudTokenStatus{}, err
	}
	tok, err := parseAndValidatePlaudTokenJSON(raw, m.plaudClientID)
	if err != nil {
		return PlaudTokenStatus{}, err
	}

	unlock, err := m.lockPlaud(ctx)
	if err != nil {
		return PlaudTokenStatus{}, err
	}
	defer unlock()

	summary, err := saveImportedPlaudToken(ctx, tok, m.plaudTokenFile, m.plaudClientID)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return PlaudTokenStatus{}, err
		}
		secrets := append(m.knownSecrets(), tok.AccessToken, tok.RefreshToken)
		return PlaudTokenStatus{}, errors.New(SanitizeErrorWithSecrets(err, secrets...))
	}
	if m.scheduler != nil {
		m.scheduler.ResetBackoff(PlaudSourceName)
	}
	return summary.toStatus(), nil
}

func (m *Manager) ListItems(ctx context.Context, source, status string, limit int) ([]db.PullSyncItem, error) {
	name := strings.TrimSpace(source)
	if _, ok := m.sources[name]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSource, safeLogIdentifier(name))
	}
	return m.store.ListPullSyncItems(ctx, name, status, limit)
}

func (m *Manager) ClearTombstones(ctx context.Context, source, externalID, status string, resetCursor bool) (ClearTombstonesResult, error) {
	name := strings.TrimSpace(source)
	if _, ok := m.sources[name]; !ok {
		return ClearTombstonesResult{}, fmt.Errorf("%w: %s", ErrUnknownSource, safeLogIdentifier(name))
	}
	targetStatus := cmp.Or(strings.TrimSpace(status), db.PullSyncItemStatusDeleted)
	cleared, err := m.store.ClearPullSyncItems(ctx, name, externalID, targetStatus)
	if err != nil {
		return ClearTombstonesResult{}, err
	}
	cursorWasReset := false
	if resetCursor {
		var unlock func()
		if m.runner != nil {
			u, lockErr := m.runner.LockSource(ctx, name)
			if lockErr != nil {
				return ClearTombstonesResult{}, lockErr
			}
			unlock = u
		}
		if unlock != nil {
			defer unlock()
		}
		if err := m.store.SavePullSyncCursorSuccess(ctx, name, "", m.now().UTC()); err != nil {
			return ClearTombstonesResult{}, err
		}
		cursorWasReset = true
	}
	return ClearTombstonesResult{
		Source:      name,
		Status:      targetStatus,
		ExternalID:  externalID,
		Cleared:     cleared,
		CursorReset: cursorWasReset,
	}, nil
}
