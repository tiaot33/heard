package service

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/search"
	"github.com/tiaot33/heard/apps/server/internal/stats"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

const (
	DefaultSessionsLimit       = 20
	MaxSessionsLimit           = 100
	DefaultSpeakersLimit       = 50
	MaxSpeakersLimit           = 200
	DefaultPipelineRecentLimit = 10
	MaxPipelineRecentLimit     = 50
	DefaultDraftsLimit         = 20
	MaxDraftsLimit             = 100
	DefaultTranscriptPageRunes = 350
	MinTranscriptPageRunes     = 200
	MaxTranscriptPageRunes     = 500
	summaryPreviewMaxRunes     = 160
	maxTopTags                 = 20
	maxInlinePendingDrafts     = 20
	maxInlinePendingDraftRunes = 240
	maxPipelineErrorRunes      = 200
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrGone     = errors.New("gone")
)

type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string {
	return e.Msg
}

func validationErrorf(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// CodedError represents a structured, user-facing domain error with a stable
// machine-readable code (e.g. "audio_pruned", "budget_exceeded",
// "relisten_unconfigured", "llm_unconfigured") and optional HTTP status hint.
type CodedError struct {
	Code    string
	Message string
	Status  int
	Err     error
}

func (e *CodedError) Error() string {
	if strings.TrimSpace(e.Message) != "" {
		if strings.TrimSpace(e.Code) != "" {
			return e.Code + ": " + e.Message
		}
		return e.Message
	}
	return e.Code
}

func (e *CodedError) Unwrap() error {
	return e.Err
}

type Service struct {
	store            *db.Store
	searcher         *search.Searcher
	vpMu             sync.RWMutex
	vp               VoiceprintConfig
	llmMu            sync.RWMutex
	digestLLM        provider.DigestProvider
	relistenLLM      provider.AudioRelistener
	dataDir          string
	ffmpegBin        string
	storageCfg       StorageOpsConfig
	backupMu         sync.Mutex
	retentionRunMu   sync.Mutex
	retentionSchedMu sync.RWMutex
	retentionSched   *RetentionScheduler
	modelsDevMu      sync.RWMutex
	modelsDevCache   *db.ModelsDevPricingCache
	modelsDevLoaded  bool
	modelsDevLastErr string
	modelsDevURL     string
	modelsDevClient  *http.Client
	defaultLoc       *time.Location
	runtimeStatusFn  func() PipelineRuntimeStatus
	now              func() time.Time
}

// Store returns the underlying SQLite Store backing this Service.
func (s *Service) Store() *db.Store {
	if s == nil {
		return nil
	}
	return s.store
}

// UpdateEmbedder atomically replaces the semantic search embedding provider after a runtime config hot-swap.
func (s *Service) UpdateEmbedder(embedder provider.EmbeddingProvider) {
	if s == nil || s.searcher == nil {
		return
	}
	s.searcher.SetEmbedder(embedder)
}

// UpdateLLM atomically replaces the on-demand digest and multimodal relisten LLM
// providers after a runtime config hot-swap.
func (s *Service) UpdateLLM(digestLLM provider.DigestProvider, relistenLLM provider.AudioRelistener) {
	if s == nil {
		return
	}
	s.llmMu.Lock()
	s.digestLLM = digestLLM
	s.relistenLLM = relistenLLM
	s.llmMu.Unlock()
}

func WithLLM(digestLLM provider.DigestProvider, relistenLLM provider.AudioRelistener) Option {
	return func(s *Service) {
		s.digestLLM = digestLLM
		s.relistenLLM = relistenLLM
	}
}

func WithDataDir(dataDir string) Option {
	return func(s *Service) {
		s.dataDir = strings.TrimSpace(dataDir)
	}
}

func WithFFmpegBin(bin string) Option {
	return func(s *Service) {
		s.ffmpegBin = strings.TrimSpace(bin)
	}
}

func (s *Service) currentDigestLLM() provider.DigestProvider {
	if s == nil {
		return nil
	}
	s.llmMu.RLock()
	defer s.llmMu.RUnlock()
	return s.digestLLM
}

func (s *Service) currentRelistenLLM() provider.AudioRelistener {
	if s == nil {
		return nil
	}
	s.llmMu.RLock()
	defer s.llmMu.RUnlock()
	return s.relistenLLM
}

func (s *Service) resolveDataDir() string {
	if s == nil {
		return ""
	}
	if d := strings.TrimSpace(s.dataDir); d != "" {
		return d
	}
	if arch := strings.TrimSpace(s.storageCfg.ArchiveDir); arch != "" {
		clean := filepath.Clean(arch)
		if filepath.Base(clean) == "archive" {
			return filepath.Dir(clean)
		}
		return clean
	}
	return ""
}

func (s *Service) resolveFFmpegBin() string {
	if s == nil {
		return "ffmpeg"
	}
	return cmp.Or(strings.TrimSpace(s.ffmpegBin), "ffmpeg")
}

// FFmpegBin returns the configured ffmpeg executable path (defaulting to "ffmpeg").
func (s *Service) FFmpegBin() string {
	return s.resolveFFmpegBin()
}

func WithRuntimeStatus(fn func() PipelineRuntimeStatus) Option {
	return func(s *Service) {
		s.runtimeStatusFn = fn
	}
}

func WithNow(fn func() time.Time) Option {
	return func(s *Service) {
		if fn != nil {
			s.now = fn
		}
	}
}

func New(store *db.Store, embedder provider.EmbeddingProvider, opts ...Option) (*Service, error) {
	if store == nil {
		return nil, errors.New("store is required")
	}
	svc := &Service{
		store:      store,
		searcher:   search.NewSearcher(store, embedder),
		defaultLoc: time.UTC,
		vp: VoiceprintConfig{
			Mode:                 "disabled",
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: voiceprint.DefaultMaxPerSpk,
		},
		now: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	svc.searcher.SetUsageRecorder(svc.RecordUsageEvent)
	return svc, nil
}

func (s *Service) defaultLocation() *time.Location {
	if s != nil && s.defaultLoc != nil {
		return s.defaultLoc
	}
	return time.UTC
}

type SearchMemoriesInput struct {
	Query             string `json:"query" jsonschema:"Search query text in Chinese or English"`
	Date              string `json:"date,omitempty" jsonschema:"Optional calendar day filter (YYYY-MM-DD); cannot be combined with from/to"`
	Timezone          string `json:"timezone,omitempty" jsonschema:"Optional IANA timezone (e.g. Asia/Shanghai) or ±HH:MM offset for date (defaults to server timezone)"`
	From              string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp filter"`
	To                string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp filter"`
	SourceType        string `json:"source_type,omitempty" jsonschema:"Optional source type filter (desktop_macos, desktop_windows, offline_bean, phone_memo, phone_call, manual_import)"`
	SourceApp         string `json:"source_app,omitempty" jsonschema:"Optional app filter (tencent_meeting, feishu, dingtalk, wechat, zoom, teams, browser, unknown)"`
	Speaker           string `json:"speaker,omitempty" jsonschema:"Optional speaker label or confirmed display name filter (supports '[我]' and '我')"`
	Kind              string `json:"kind,omitempty" jsonschema:"Optional session kind filter (meeting, conversation, voice_note, media_or_noise)"`
	IncludeNoise      bool   `json:"include_noise,omitzero" jsonschema:"Include media_or_noise sessions when kind is omitted (excluded by default)"`
	IncludeDuplicates bool   `json:"include_duplicates,omitzero" jsonschema:"Include folded duplicate sessions (excluded by default)"`
	Limit             int    `json:"limit,omitzero" jsonschema:"Maximum results to return (default 10, max 100)"`
}

type SearchMemoriesOutput struct {
	Results              []search.Hit `json:"results"`
	Total                int          `json:"total"`
	HiddenNoiseCount     int          `json:"hidden_noise_count,omitzero"`
	HiddenDuplicateCount int          `json:"hidden_duplicate_count,omitzero"`
}

func (s *Service) SearchMemories(ctx context.Context, in SearchMemoriesInput) (SearchMemoriesOutput, error) {
	from := in.From
	to := in.To
	halfOpen := false
	if strings.TrimSpace(in.Date) != "" {
		if strings.TrimSpace(in.From) != "" || strings.TrimSpace(in.To) != "" {
			return SearchMemoriesOutput{}, validationErrorf("cannot combine date with from or to")
		}
		dayFrom, nextDayStart, err := resolveDayWindowInLocation(in.Date, in.Timezone, s.defaultLocation())
		if err != nil {
			return SearchMemoriesOutput{}, err
		}
		from = db.FormatTimestamp(dayFrom)
		to = db.FormatTimestamp(nextDayStart)
		halfOpen = true
	} else if strings.TrimSpace(in.Timezone) != "" {
		if _, err := parseTimezoneLocation(in.Timezone); err != nil {
			return SearchMemoriesOutput{}, err
		}
	}

	baseQuery := search.Query{
		Query:             in.Query,
		From:              from,
		To:                to,
		HalfOpen:          halfOpen,
		SourceType:        in.SourceType,
		SourceApp:         in.SourceApp,
		Speaker:           in.Speaker,
		Kind:              in.Kind,
		IncludeNoise:      in.IncludeNoise,
		IncludeDuplicates: in.IncludeDuplicates,
		Limit:             in.Limit,
	}
	res, err := s.searcher.SearchWithCounts(ctx, baseQuery)
	if err != nil {
		if valErr, ok := errors.AsType[*search.ValidationError](err); ok {
			return SearchMemoriesOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return SearchMemoriesOutput{}, err
	}
	hits := res.Hits
	if hits == nil {
		hits = []search.Hit{}
	}

	return SearchMemoriesOutput{
		Results:              hits,
		Total:                len(hits),
		HiddenNoiseCount:     res.HiddenNoiseCount,
		HiddenDuplicateCount: res.HiddenDuplicateCount,
	}, nil
}

type ListSessionsInput struct {
	Date                   string `json:"date,omitempty" jsonschema:"Optional calendar day filter (YYYY-MM-DD) for chronological daily timeline; cannot be combined with from/to"`
	Timezone               string `json:"timezone,omitempty" jsonschema:"Optional IANA timezone (e.g. Asia/Shanghai) or ±HH:MM offset for date (defaults to server timezone)"`
	Order                  string `json:"order,omitempty" jsonschema:"Sort order by started_at: asc or desc (defaults to asc when date is set, desc otherwise)"`
	From                   string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp filter"`
	To                     string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp filter"`
	SourceType             string `json:"source_type,omitempty" jsonschema:"Optional source type filter"`
	SourceApp              string `json:"source_app,omitempty" jsonschema:"Optional app filter (use 'unknown' to match sessions with empty or unknown source_app)"`
	Speaker                string `json:"speaker,omitempty" jsonschema:"Optional speaker label, speaker_id, or confirmed display name filter (supports '[我]' and '我')"`
	Kind                   string `json:"kind,omitempty" jsonschema:"Optional session kind filter (meeting, conversation, voice_note, media_or_noise)"`
	IncludeNoise           bool   `json:"include_noise,omitzero" jsonschema:"Include media_or_noise sessions when kind is omitted (folded by default)"`
	IncludeDuplicates      bool   `json:"include_duplicates,omitzero" jsonschema:"Include folded duplicate sessions (folded by default)"`
	IncludeNotParticipated bool   `json:"include_not_participated,omitzero" jsonschema:"Include sessions where self did not participate (self_participated=false, folded by default)"`
	SelfParticipated       *bool  `json:"self_participated,omitempty" jsonschema:"Optional explicit filter on self_participated (true or false); overrides default folding"`
	Tag                    string `json:"tag,omitempty" jsonschema:"Optional tag filter"`
	Limit                  int    `json:"limit,omitzero" jsonschema:"Maximum sessions per page (default 20, max 100)"`
	Cursor                 string `json:"cursor,omitempty" jsonschema:"Opaque keyset pagination cursor from previous response"`
}

type SessionSummary struct {
	SessionID            string   `json:"session_id"`
	Title                string   `json:"title"`
	Kind                 string   `json:"kind"`
	SelfParticipated     bool     `json:"self_participated"`
	DuplicateOfSessionID string   `json:"duplicate_of_session_id,omitempty"`
	StartedAt            string   `json:"started_at"`
	EndedAt              string   `json:"ended_at"`
	DurationMs           int64    `json:"duration_ms"`
	SourceType           string   `json:"source_type"`
	SourceApp            string   `json:"source_app"`
	Status               string   `json:"status"`
	Tags                 []string `json:"tags"`
	SummaryPreview       string   `json:"summary_preview"`
}

type ListSessionsOutput struct {
	Sessions                   []SessionSummary `json:"sessions"`
	NextCursor                 string           `json:"next_cursor,omitempty"`
	HasMore                    bool             `json:"has_more"`
	HiddenNoiseCount           int              `json:"hidden_noise_count,omitzero"`
	HiddenDuplicateCount       int              `json:"hidden_duplicate_count,omitzero"`
	HiddenNotParticipatedCount int              `json:"hidden_not_participated_count,omitzero"`
}

type sessionCursor struct {
	StartedAt string `json:"started_at"`
	ID        string `json:"id"`
	Order     string `json:"order,omitempty"`
}

func encodeSessionCursor(startedAt, id, order string) string {
	b, err := json.Marshal(sessionCursor{StartedAt: startedAt, ID: id, Order: order})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeSessionCursor(raw, expectedOrder string) (sessionCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return sessionCursor{}, validationErrorf("invalid cursor encoding")
	}
	var cur sessionCursor
	if err := json.Unmarshal(decoded, &cur, json.RejectUnknownMembers(true)); err != nil {
		return sessionCursor{}, validationErrorf("invalid cursor payload")
	}
	if strings.TrimSpace(cur.StartedAt) == "" || strings.TrimSpace(cur.ID) == "" {
		return sessionCursor{}, validationErrorf("cursor missing required fields")
	}
	if _, err := time.Parse(time.RFC3339Nano, cur.StartedAt); err != nil {
		return sessionCursor{}, validationErrorf("cursor has invalid started_at")
	}
	curOrder := strings.ToLower(strings.TrimSpace(cur.Order))
	if curOrder == "" {
		curOrder = "desc"
	}
	if curOrder != "asc" && curOrder != "desc" {
		return sessionCursor{}, validationErrorf("cursor has invalid order")
	}
	if expectedOrder != "" && curOrder != expectedOrder {
		return sessionCursor{}, validationErrorf("cursor order %q does not match requested order %q", curOrder, expectedOrder)
	}
	cur.Order = curOrder
	return cur, nil
}

func (s *Service) ListSessions(ctx context.Context, in ListSessionsInput) (ListSessionsOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = DefaultSessionsLimit
	}
	if limit > MaxSessionsLimit {
		limit = MaxSessionsLimit
	}

	var (
		fromTime time.Time
		toTime   time.Time
		hasFrom  bool
		hasTo    bool
	)

	hasDate := strings.TrimSpace(in.Date) != ""
	if hasDate {
		if strings.TrimSpace(in.From) != "" || strings.TrimSpace(in.To) != "" {
			return ListSessionsOutput{}, validationErrorf("cannot combine date with from or to")
		}
		var err error
		fromTime, toTime, err = resolveDayWindowInLocation(in.Date, in.Timezone, s.defaultLocation())
		if err != nil {
			return ListSessionsOutput{}, err
		}
		hasFrom = true
		hasTo = true
	} else {
		if strings.TrimSpace(in.Timezone) != "" {
			if _, err := parseTimezoneLocation(in.Timezone); err != nil {
				return ListSessionsOutput{}, err
			}
		}
		if raw := strings.TrimSpace(in.From); raw != "" {
			t, err := parseTimestampArg("from", raw)
			if err != nil {
				return ListSessionsOutput{}, err
			}
			fromTime = t
			hasFrom = true
		}
		if raw := strings.TrimSpace(in.To); raw != "" {
			t, err := parseTimestampArg("to", raw)
			if err != nil {
				return ListSessionsOutput{}, err
			}
			toTime = t
			hasTo = true
		}
		if hasFrom && hasTo && fromTime.After(toTime) {
			return ListSessionsOutput{}, validationErrorf("from must be <= to")
		}
	}

	order := strings.ToLower(strings.TrimSpace(in.Order))
	if order == "" {
		if hasDate {
			order = "asc"
		} else {
			order = "desc"
		}
	}
	if order != "asc" && order != "desc" {
		return ListSessionsOutput{}, validationErrorf("invalid order %q (expected asc or desc)", in.Order)
	}

	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind != "" && !db.IsValidSessionKind(kind) {
		return ListSessionsOutput{}, validationErrorf("invalid kind %q (expected meeting, conversation, voice_note, or media_or_noise)", in.Kind)
	}

	var (
		baseWhere strings.Builder
		baseArgs  []any
	)
	startSub := db.SQLSubsecExpr("started_at")
	endSub := db.SQLSubsecExpr("ended_at")
	if hasDate {
		fromSec, fromFrac := db.SplitTimestampSecFrac(fromTime)
		toSec, toFrac := db.SplitTimestampSecFrac(toTime)
		baseWhere.WriteString(` AND ((unixepoch(ended_at), ` + endSub + `) > (?, ?) OR ((unixepoch(ended_at), ` + endSub + `) = (unixepoch(started_at), ` + startSub + `) AND (unixepoch(started_at), ` + startSub + `) >= (?, ?)))`)
		baseArgs = append(baseArgs, fromSec, fromFrac, fromSec, fromFrac)
		baseWhere.WriteString(` AND (unixepoch(started_at), ` + startSub + `) < (?, ?)`)
		baseArgs = append(baseArgs, toSec, toFrac)
	} else {
		if hasFrom {
			fromSec, fromFrac := db.SplitTimestampSecFrac(fromTime)
			baseWhere.WriteString(` AND (unixepoch(ended_at), ` + endSub + `) >= (?, ?)`)
			baseArgs = append(baseArgs, fromSec, fromFrac)
		}
		if hasTo {
			toSec, toFrac := db.SplitTimestampSecFrac(toTime)
			baseWhere.WriteString(` AND (unixepoch(started_at), ` + startSub + `) <= (?, ?)`)
			baseArgs = append(baseArgs, toSec, toFrac)
		}
	}
	if st := strings.TrimSpace(in.SourceType); st != "" {
		baseWhere.WriteString(` AND source_type = ?`)
		baseArgs = append(baseArgs, st)
	}
	if app := strings.TrimSpace(in.SourceApp); app != "" {
		if strings.EqualFold(app, "unknown") {
			baseWhere.WriteString(` AND (TRIM(source_app) = '' OR LOWER(TRIM(source_app)) = 'unknown')`)
		} else {
			baseWhere.WriteString(` AND source_app = ?`)
			baseArgs = append(baseArgs, app)
		}
	}
	if speaker := strings.TrimSpace(in.Speaker); speaker != "" {
		switch speaker {
		case stats.SelfSpeakerLabel, stats.SelfDisplayName:
			baseWhere.WriteString(` AND (EXISTS(SELECT 1 FROM session_speakers ss LEFT JOIN speakers spk ON spk.id = ss.speaker_id WHERE ss.session_id = sessions.id AND (ss.speaker_label = ? OR spk.is_self = 1)) OR EXISTS(SELECT 1 FROM transcript_segments ts WHERE ts.session_id = sessions.id AND ts.speaker_label = ?))`)
			baseArgs = append(baseArgs, stats.SelfSpeakerLabel, stats.SelfSpeakerLabel)
		default:
			baseWhere.WriteString(` AND (EXISTS(SELECT 1 FROM session_speakers ss LEFT JOIN speakers spk ON spk.id = ss.speaker_id WHERE ss.session_id = sessions.id AND (ss.speaker_label = ? OR ss.display_name = ? OR ss.speaker_id = ? OR spk.display_name = ?)) OR EXISTS(SELECT 1 FROM transcript_segments ts WHERE ts.session_id = sessions.id AND ts.speaker_label = ?))`)
			baseArgs = append(baseArgs, speaker, speaker, speaker, speaker, speaker)
		}
	}
	if tag := strings.TrimSpace(in.Tag); tag != "" {
		baseWhere.WriteString(` AND EXISTS(SELECT 1 FROM json_each(tags_json) WHERE type = 'text' AND trim(value, ' ' || char(9) || char(10) || char(13)) = ?)`)
		baseArgs = append(baseArgs, tag)
	}

	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ListSessionsOutput{}, fmt.Errorf("begin list sessions read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	foldNotParticipated := in.SelfParticipated == nil && !in.IncludeNotParticipated

	hiddenNoiseCount := 0
	if kind == "" && !in.IncludeNoise {
		noiseQuery := `SELECT COUNT(*) FROM sessions WHERE 1 = 1` + baseWhere.String() + ` AND kind = ?`
		if !in.IncludeDuplicates {
			noiseQuery += ` AND duplicate_of_session_id = ''`
		}
		if foldNotParticipated {
			noiseQuery += ` AND self_participated = 1`
		} else if in.SelfParticipated != nil {
			if *in.SelfParticipated {
				noiseQuery += ` AND self_participated = 1`
			} else {
				noiseQuery += ` AND self_participated = 0`
			}
		}
		noiseArgs := append(slices.Clone(baseArgs), db.SessionKindMediaOrNoise)
		if err := tx.QueryRowContext(ctx, noiseQuery, noiseArgs...).Scan(&hiddenNoiseCount); err != nil {
			return ListSessionsOutput{}, fmt.Errorf("count hidden noise sessions: %w", err)
		}
	}

	hiddenDuplicateCount := 0
	if !in.IncludeDuplicates {
		dupQuery := `SELECT COUNT(*) FROM sessions WHERE 1 = 1` + baseWhere.String() + ` AND duplicate_of_session_id != ''`
		dupArgs := slices.Clone(baseArgs)
		if kind != "" {
			dupQuery += ` AND kind = ?`
			dupArgs = append(dupArgs, kind)
		} else if !in.IncludeNoise {
			dupQuery += ` AND kind != ?`
			dupArgs = append(dupArgs, db.SessionKindMediaOrNoise)
		}
		if foldNotParticipated {
			dupQuery += ` AND self_participated = 1`
		} else if in.SelfParticipated != nil {
			if *in.SelfParticipated {
				dupQuery += ` AND self_participated = 1`
			} else {
				dupQuery += ` AND self_participated = 0`
			}
		}
		if err := tx.QueryRowContext(ctx, dupQuery, dupArgs...).Scan(&hiddenDuplicateCount); err != nil {
			return ListSessionsOutput{}, fmt.Errorf("count hidden duplicate sessions: %w", err)
		}
	}

	hiddenNotParticipatedCount := 0
	if foldNotParticipated {
		npQuery := `SELECT COUNT(*) FROM sessions WHERE 1 = 1` + baseWhere.String() + ` AND self_participated = 0`
		npArgs := slices.Clone(baseArgs)
		if kind != "" {
			npQuery += ` AND kind = ?`
			npArgs = append(npArgs, kind)
		} else if !in.IncludeNoise {
			npQuery += ` AND kind != ?`
			npArgs = append(npArgs, db.SessionKindMediaOrNoise)
		}
		if !in.IncludeDuplicates {
			npQuery += ` AND duplicate_of_session_id = ''`
		}
		if err := tx.QueryRowContext(ctx, npQuery, npArgs...).Scan(&hiddenNotParticipatedCount); err != nil {
			return ListSessionsOutput{}, fmt.Errorf("count hidden not-participated sessions: %w", err)
		}
	}

	var sqlBuf strings.Builder
	args := slices.Clone(baseArgs)
	sqlBuf.WriteString(`
		SELECT id, title, kind, self_participated, duplicate_of_session_id, started_at, ended_at, duration_ms, source_type, source_app, status, tags_json, summary
		FROM sessions
		WHERE 1 = 1
	`)
	sqlBuf.WriteString(baseWhere.String())

	if kind != "" {
		sqlBuf.WriteString(` AND kind = ?`)
		args = append(args, kind)
	} else if !in.IncludeNoise {
		sqlBuf.WriteString(` AND kind != ?`)
		args = append(args, db.SessionKindMediaOrNoise)
	}
	if !in.IncludeDuplicates {
		sqlBuf.WriteString(` AND duplicate_of_session_id = ''`)
	}
	if in.SelfParticipated != nil {
		if *in.SelfParticipated {
			sqlBuf.WriteString(` AND self_participated = 1`)
		} else {
			sqlBuf.WriteString(` AND self_participated = 0`)
		}
	} else if !in.IncludeNotParticipated {
		sqlBuf.WriteString(` AND self_participated = 1`)
	}

	if rawCur := strings.TrimSpace(in.Cursor); rawCur != "" {
		cur, err := decodeSessionCursor(rawCur, order)
		if err != nil {
			return ListSessionsOutput{}, err
		}
		curTime, err := time.Parse(time.RFC3339Nano, cur.StartedAt)
		if err != nil {
			return ListSessionsOutput{}, validationErrorf("cursor has invalid started_at")
		}
		curSec, curFrac := db.SplitTimestampSecFrac(curTime)
		if order == "asc" {
			sqlBuf.WriteString(` AND (unixepoch(started_at), ` + startSub + `, id) > (?, ?, ?)`)
		} else {
			sqlBuf.WriteString(` AND (unixepoch(started_at), ` + startSub + `, id) < (?, ?, ?)`)
		}
		args = append(args, curSec, curFrac, cur.ID)
	}

	if order == "asc" {
		sqlBuf.WriteString(` ORDER BY unixepoch(started_at) ASC, ` + startSub + ` ASC, id ASC LIMIT ?`)
	} else {
		sqlBuf.WriteString(` ORDER BY unixepoch(started_at) DESC, ` + startSub + ` DESC, id DESC LIMIT ?`)
	}
	args = append(args, limit+1)

	rows, err := tx.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return ListSessionsOutput{}, fmt.Errorf("list sessions query: %w", err)
	}
	defer rows.Close()

	sessions := make([]SessionSummary, 0, min(limit, 32))
	for rows.Next() {
		var (
			item                SessionSummary
			selfParticipatedInt int
			tagsJSON            string
			summary             string
		)
		if err := rows.Scan(
			&item.SessionID, &item.Title, &item.Kind, &selfParticipatedInt, &item.DuplicateOfSessionID, &item.StartedAt, &item.EndedAt,
			&item.DurationMs, &item.SourceType, &item.SourceApp, &item.Status,
			&tagsJSON, &summary,
		); err != nil {
			return ListSessionsOutput{}, fmt.Errorf("scan session summary: %w", err)
		}
		item.SelfParticipated = selfParticipatedInt != 0
		item.Tags = parseNormalizedTagsJSON(tagsJSON)
		item.SummaryPreview = truncateRunes(strings.TrimSpace(summary), summaryPreviewMaxRunes)
		sessions = append(sessions, item)
	}
	if err := rows.Err(); err != nil {
		return ListSessionsOutput{}, fmt.Errorf("iterate session summaries: %w", err)
	}

	var (
		hasMore    bool
		nextCursor string
	)
	if len(sessions) > limit {
		hasMore = true
		sessions = sessions[:limit]
		last := sessions[len(sessions)-1]
		nextCursor = encodeSessionCursor(last.StartedAt, last.SessionID, order)
	}

	return ListSessionsOutput{
		Sessions:                   sessions,
		NextCursor:                 nextCursor,
		HasMore:                    hasMore,
		HiddenNoiseCount:           hiddenNoiseCount,
		HiddenDuplicateCount:       hiddenDuplicateCount,
		HiddenNotParticipatedCount: hiddenNotParticipatedCount,
	}, nil
}

type SpeakerOverview struct {
	SpeakerLabel     string  `json:"speaker_label"`
	SpeakerID        string  `json:"speaker_id,omitempty"`
	DisplayName      string  `json:"display_name,omitempty"`
	IsSelf           bool    `json:"is_self,omitzero"`
	TalkDurationMs   int64   `json:"talk_duration_ms"`
	TurnCount        int     `json:"turn_count"`
	TalkRatio        float64 `json:"talk_ratio"`
	ResolutionSource string  `json:"resolution_source,omitempty"`
	Confidence       float64 `json:"confidence,omitzero"`
	ConfirmedAt      string  `json:"confirmed_at,omitempty"`
	SampleStartMs    int64   `json:"sample_start_ms,omitzero"`
	SampleEndMs      int64   `json:"sample_end_ms,omitzero"`
}

type PendingDraftSummary struct {
	DraftID     string `json:"draft_id"`
	EditType    string `json:"edit_type"`
	DiffPreview string `json:"diff_preview"`
	Reason      string `json:"reason"`
	Source      string `json:"source"`
	CreatedAt   string `json:"created_at"`
}

type DuplicateSessionRef struct {
	SessionID  string `json:"session_id"`
	Title      string `json:"title"`
	SourceType string `json:"source_type"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
	DurationMs int64  `json:"duration_ms"`
	Status     string `json:"status"`
}

type SessionOverview struct {
	SessionID            string                `json:"session_id"`
	Title                string                `json:"title"`
	Kind                 string                `json:"kind"`
	SelfParticipated     bool                  `json:"self_participated"`
	DuplicateOfSessionID string                `json:"duplicate_of_session_id,omitempty"`
	DedupDismissed       bool                  `json:"dedup_dismissed,omitzero"`
	DuplicateSessions    []DuplicateSessionRef `json:"duplicate_sessions,omitempty"`
	StartedAt            string                `json:"started_at"`
	EndedAt              string                `json:"ended_at"`
	DurationMs           int64                 `json:"duration_ms"`
	SourceType           string                `json:"source_type"`
	SourceApp            string                `json:"source_app"`
	Status               string                `json:"status"`
	Summary              string                `json:"summary"`
	KeyConclusions       []string              `json:"key_conclusions"`
	Tags                 []string              `json:"tags"`
	Speakers             []SpeakerOverview     `json:"speakers"`
	Stats                stats.SessionStats    `json:"stats"`
	EchoDetected         bool                  `json:"echo_detected,omitzero"`
	EchoSegmentsRemoved  int                   `json:"echo_segments_removed,omitzero"`
	EchoBleedRatio       float64               `json:"echo_bleed_ratio,omitzero"`
	AudioPruned          bool                  `json:"audio_pruned,omitzero"`
	ASRProvider          string                `json:"asr_provider,omitempty"`
	CorrectionMode       string                `json:"correction_mode,omitempty"`
	HasRawTranscript     bool                  `json:"has_raw_transcript,omitzero"`
	HasManualEdits       bool                  `json:"has_manual_edits,omitzero"`
	RefinementSummary    *db.RefinementSummary `json:"refinement_summary,omitempty"`
	TranscriptTotalPages int                   `json:"transcript_total_pages"`
	PendingDrafts        []PendingDraftSummary `json:"pending_drafts"`
	PendingDraftsCount   int                   `json:"pending_drafts_count"`
}

func (s *Service) GetSessionOverview(ctx context.Context, sessionID string) (SessionOverview, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SessionOverview{}, validationErrorf("session_id is required")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionOverview{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return SessionOverview{}, fmt.Errorf("get session: %w", err)
	}

	dbSpeakers, err := s.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list session speakers: %w", err)
	}
	speakers := make([]SpeakerOverview, len(dbSpeakers))
	for i, sp := range dbSpeakers {
		speakers[i] = SpeakerOverview{
			SpeakerLabel:     sp.SpeakerLabel,
			SpeakerID:        sp.SpeakerID,
			DisplayName:      sp.DisplayName,
			IsSelf:           sp.IsSelf,
			TalkDurationMs:   sp.TalkDurationMs,
			TurnCount:        sp.TurnCount,
			TalkRatio:        sp.TalkRatio,
			ResolutionSource: sp.ResolutionSource,
			Confidence:       sp.Confidence,
			ConfirmedAt:      sp.ConfirmedAt,
		}
	}

	segs, err := s.store.ListTranscriptSegments(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list session segments: %w", err)
	}
	_, pages := paginateSegments(segs, DefaultTranscriptPageRunes)

	if len(speakers) > 0 {
		sampleSpans, spanErr := s.store.ListSessionSpeakerSampleSpans(ctx, sessionID, s.voiceprintModelID())
		if spanErr != nil {
			sampleSpans = nil
		}
		var missingLabels []string
		for i := range speakers {
			if span, ok := sampleSpans[speakers[i].SpeakerLabel]; ok && span[1] > span[0] {
				speakers[i].SampleStartMs = span[0]
				speakers[i].SampleEndMs = span[1]
			} else {
				missingLabels = append(missingLabels, speakers[i].SpeakerLabel)
			}
		}
		if len(missingLabels) > 0 && len(segs) > 0 {
			cleanSpans := voiceprint.SelectCleanSpans(segs, missingLabels)
			for i := range speakers {
				if speakers[i].SampleEndMs > speakers[i].SampleStartMs {
					continue
				}
				if sel, ok := cleanSpans[speakers[i].SpeakerLabel]; ok && sel.SampleEndMs > sel.SampleStartMs {
					speakers[i].SampleStartMs = sel.SampleStartMs
					speakers[i].SampleEndMs = sel.SampleEndMs
					continue
				}
				var bestStart, bestEnd int64
				for _, seg := range segs {
					if strings.TrimSpace(seg.SpeakerLabel) != speakers[i].SpeakerLabel {
						continue
					}
					st := max(int64(0), seg.StartMs)
					if seg.EndMs-st > bestEnd-bestStart {
						bestStart = st
						bestEnd = seg.EndMs
					}
				}
				if bestEnd > bestStart {
					speakers[i].SampleStartMs = bestStart
					speakers[i].SampleEndMs = bestEnd
				}
			}
		}
	}

	draftRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, edit_type, diff_preview, reason, source, created_at, COUNT(*) OVER() AS total_count
		FROM edit_drafts
		WHERE session_id = ? AND status = 'pending_review'
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, sessionID, maxInlinePendingDrafts)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list pending drafts: %w", err)
	}
	defer draftRows.Close()

	pendingDrafts := []PendingDraftSummary{}
	pendingCount := 0
	for draftRows.Next() {
		var d PendingDraftSummary
		if err := draftRows.Scan(&d.DraftID, &d.EditType, &d.DiffPreview, &d.Reason, &d.Source, &d.CreatedAt, &pendingCount); err != nil {
			return SessionOverview{}, fmt.Errorf("scan pending draft: %w", err)
		}
		d.DiffPreview = truncateRunes(strings.TrimSpace(d.DiffPreview), maxInlinePendingDraftRunes)
		d.Reason = truncateRunes(strings.TrimSpace(d.Reason), maxInlinePendingDraftRunes)
		pendingDrafts = append(pendingDrafts, d)
	}
	if err := draftRows.Err(); err != nil {
		return SessionOverview{}, fmt.Errorf("iterate pending drafts: %w", err)
	}

	dupRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, title, source_type, started_at, ended_at, duration_ms, status
		FROM sessions
		WHERE duplicate_of_session_id = ?
		ORDER BY unixepoch(started_at, 'subsec') ASC, id ASC
	`, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list duplicate sessions: %w", err)
	}
	defer dupRows.Close()

	var duplicateSessions []DuplicateSessionRef
	for dupRows.Next() {
		var ref DuplicateSessionRef
		if err := dupRows.Scan(&ref.SessionID, &ref.Title, &ref.SourceType, &ref.StartedAt, &ref.EndedAt, &ref.DurationMs, &ref.Status); err != nil {
			return SessionOverview{}, fmt.Errorf("scan duplicate session ref: %w", err)
		}
		duplicateSessions = append(duplicateSessions, ref)
	}
	if err := dupRows.Err(); err != nil {
		return SessionOverview{}, fmt.Errorf("iterate duplicate sessions: %w", err)
	}

	var sessStats stats.SessionStats
	if strings.TrimSpace(sess.StatsJSON) != "" && strings.TrimSpace(sess.StatsJSON) != "{}" {
		_ = json.Unmarshal([]byte(sess.StatsJSON), &sessStats)
	}
	sessStats = stats.ApplySelfStatsFromSessionSpeakers(sessStats, dbSpeakers)

	qFlags, err := s.store.GetSessionQualityFlags(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("get session quality flags: %w", err)
	}

	hasRawRows, err := s.store.HasRawTranscriptSegments(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("check raw transcript segments: %w", err)
	}
	hasLegacyCorrected := false
	hasManualEdits := false
	for _, seg := range segs {
		if strings.TrimSpace(seg.CorrectedText) != "" {
			hasLegacyCorrected = true
		}
		if seg.ManualEdited || strings.HasPrefix(seg.RefinementKind, "manual_") {
			hasManualEdits = true
		}
	}
	var refinementSummary *db.RefinementSummary
	if trimmed := strings.TrimSpace(sess.RefinementSummaryJSON); trimmed != "" && trimmed != "{}" {
		var rs db.RefinementSummary
		if err := json.Unmarshal([]byte(trimmed), &rs); err == nil {
			if rs.Rewritten > 0 || rs.SplitSources > 0 || rs.SplitSegments > 0 || rs.SpeakerFixed > 0 || rs.Dropped > 0 {
				refinementSummary = &rs
			}
		}
	}

	return SessionOverview{
		SessionID:            sess.ID,
		Title:                sess.Title,
		Kind:                 sess.Kind,
		SelfParticipated:     sess.SelfParticipated,
		DuplicateOfSessionID: sess.DuplicateOfSessionID,
		DedupDismissed:       sess.DedupDismissed,
		DuplicateSessions:    duplicateSessions,
		StartedAt:            sess.StartedAt,
		EndedAt:              sess.EndedAt,
		DurationMs:           sess.DurationMs,
		SourceType:           sess.SourceType,
		SourceApp:            sess.SourceApp,
		Status:               sess.Status,
		Summary:              sess.Summary,
		KeyConclusions:       parseStringSliceJSON(sess.KeyConclusionsJSON),
		Tags:                 parseNormalizedTagsJSON(sess.TagsJSON),
		Speakers:             speakers,
		Stats:                sessStats,
		EchoDetected:         qFlags.EchoDetected,
		EchoSegmentsRemoved:  qFlags.EchoSegmentsRemoved,
		EchoBleedRatio:       qFlags.EchoBleedRatio,
		AudioPruned:          qFlags.AudioPruned,
		ASRProvider:          sess.ASRProvider,
		CorrectionMode:       sess.CorrectionMode,
		HasRawTranscript:     hasRawRows || hasLegacyCorrected,
		HasManualEdits:       hasManualEdits,
		RefinementSummary:    refinementSummary,
		TranscriptTotalPages: len(pages),
		PendingDrafts:        pendingDrafts,
		PendingDraftsCount:   pendingCount,
	}, nil
}

type SessionAudioAsset struct {
	AssetID          string `json:"asset_id"`
	ChunkIndex       int    `json:"chunk_index"`
	Role             string `json:"role"`
	SourceType       string `json:"source_type"`
	ChannelLayout    string `json:"channel_layout"`
	Codec            string `json:"codec"`
	SampleRateHz     int    `json:"sample_rate_hz"`
	DurationMs       int64  `json:"duration_ms"`
	ByteSize         int64  `json:"byte_size"`
	OriginalFilename string `json:"original_filename"`
	StartedAt        string `json:"started_at"`
	EndedAt          string `json:"ended_at"`
	SourceOffsetMs   int64  `json:"source_offset_ms,omitzero"`
	SourceEndMs      int64  `json:"source_end_ms,omitzero"`
	AudioPruned      bool   `json:"audio_pruned,omitzero"`
}

func (s *Service) ListSessionAudioAssets(ctx context.Context, sessionID string) ([]SessionAudioAsset, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, validationErrorf("session_id is required")
	}
	if _, err := s.store.GetSession(ctx, sessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return nil, fmt.Errorf("get session: %w", err)
	}

	assets, err := s.store.ListSessionAudioAssets(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list session audio assets: %w", err)
	}
	prunedMap, err := s.store.GetAudioAssetPrunedMap(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("get audio asset pruned flags: %w", err)
	}
	out := make([]SessionAudioAsset, len(assets))
	for i, a := range assets {
		out[i] = SessionAudioAsset{
			AssetID:          a.ID,
			ChunkIndex:       a.ChunkIndex,
			Role:             a.Role,
			SourceType:       a.SourceType,
			ChannelLayout:    a.ChannelLayout,
			Codec:            a.Codec,
			SampleRateHz:     a.SampleRateHz,
			DurationMs:       a.DurationMs,
			ByteSize:         a.ByteSize,
			OriginalFilename: a.OriginalFilename,
			StartedAt:        a.StartedAt,
			EndedAt:          a.EndedAt,
			SourceOffsetMs:   a.SourceOffsetMs,
			SourceEndMs:      a.SourceEndMs,
			AudioPruned:      prunedMap[a.ID],
		}
	}
	return out, nil
}

func (s *Service) ResolveSessionAudioAsset(ctx context.Context, sessionID, assetID string) (db.AudioAsset, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return db.AudioAsset{}, validationErrorf("session_id is required")
	}
	assetID = strings.TrimSpace(assetID)

	if assetID != "" {
		asset, err := s.store.GetAudioAsset(ctx, assetID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return db.AudioAsset{}, fmt.Errorf("audio asset %q: %w", assetID, ErrNotFound)
			}
			return db.AudioAsset{}, fmt.Errorf("get audio asset: %w", err)
		}
		if asset.SessionID != sessionID {
			return db.AudioAsset{}, fmt.Errorf("audio asset %q for session %q: %w", assetID, sessionID, ErrNotFound)
		}
		if pruned, pErr := s.store.IsAudioAssetPruned(ctx, asset.ID); pErr == nil && pruned {
			return db.AudioAsset{}, fmt.Errorf("audio for session %q has been pruned; transcript remains intact: %w", sessionID, ErrGone)
		}
		return asset, nil
	}

	if _, err := s.store.GetSession(ctx, sessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.AudioAsset{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return db.AudioAsset{}, fmt.Errorf("get session: %w", err)
	}
	if qFlags, qErr := s.store.GetSessionQualityFlags(ctx, sessionID); qErr == nil && qFlags.AudioPruned {
		return db.AudioAsset{}, fmt.Errorf("audio for session %q has been pruned; transcript remains intact: %w", sessionID, ErrGone)
	}

	assets, err := s.store.ListSessionAudioAssets(ctx, sessionID)
	if err != nil {
		return db.AudioAsset{}, fmt.Errorf("list session audio assets: %w", err)
	}
	if len(assets) == 0 {
		return db.AudioAsset{}, fmt.Errorf("audio assets for session %q: %w", sessionID, ErrNotFound)
	}
	if pruned, pErr := s.store.IsAudioAssetPruned(ctx, assets[0].ID); pErr == nil && pruned {
		return db.AudioAsset{}, fmt.Errorf("audio for session %q has been pruned; transcript remains intact: %w", sessionID, ErrGone)
	}
	return assets[0], nil
}

type GetTranscriptPageInput struct {
	SessionID         string `json:"session_id" jsonschema:"Target session ID"`
	Page              *int   `json:"page,omitempty" jsonschema:"1-based page number (defaults to 1 when from_ms and from_seq are omitted)"`
	FromMs            *int64 `json:"from_ms,omitempty" jsonschema:"Optional offset in milliseconds to jump to the page containing that timestamp"`
	FromSeq           *int   `json:"from_seq,omitempty" jsonschema:"Optional transcript segment sequence number to jump to the exact page containing that segment"`
	PageSize          int    `json:"page_size,omitzero" jsonschema:"Target runes per page, clamped to 200..500 (default 350)"`
	IncludeRawSources bool   `json:"-"`
}

type RawTranscriptSource struct {
	Text         string `json:"text"`
	SpeakerLabel string `json:"speaker_label"`
	StartMs      int64  `json:"start_ms"`
	EndMs        int64  `json:"end_ms"`
}

type TranscriptEntry struct {
	Seq             int    `json:"seq"`
	Speaker         string `json:"speaker"`
	SpeakerLabel    string `json:"speaker_label"`
	Channel         string `json:"channel,omitempty"`
	StartMs         int64  `json:"start_ms"`
	EndMs           int64  `json:"end_ms"`
	StartAt         string `json:"start_at,omitempty"`
	EndAt           string `json:"end_at,omitempty"`
	Text            string `json:"text"`
	RawText         string `json:"raw_text,omitempty"`
	RefinementKind  string `json:"refinement_kind,omitempty"`
	SourceRawID     int64  `json:"source_raw_id,omitzero"`
	IsTruncatedPart bool   `json:"is_truncated_part,omitzero"`
}

type TranscriptPageOutput struct {
	SessionID         string                         `json:"session_id"`
	StartedAt         string                         `json:"started_at,omitempty"`
	Entries           []TranscriptEntry              `json:"entries"`
	RawSources        map[string]RawTranscriptSource `json:"raw_sources,omitempty"`
	TranscriptVersion string                         `json:"transcript_version,omitempty"`
	Page              int                            `json:"page"`
	TotalPages        int                            `json:"total_pages"`
	HasMore           bool                           `json:"has_more"`
	NextPage          *int                           `json:"next_page,omitempty"`
	NextFromMs        *int64                         `json:"next_from_ms,omitempty"`
}

type transcriptSlice struct {
	seq             int
	speakerLabel    string
	channel         string
	startMs         int64
	endMs           int64
	text            string
	rawText         string
	refinementKind  string
	sourceRawID     int64
	isTruncatedPart bool
}

type segmentPage struct {
	startIdx int
	endIdx   int
}

func splitOversizedSegments(segs []db.TranscriptSegment, pageSize int) []transcriptSlice {
	if len(segs) == 0 {
		return nil
	}
	pageSize = clampTranscriptPageSize(pageSize)
	out := make([]transcriptSlice, 0, len(segs))
	for _, seg := range segs {
		effective := seg.EffectiveText()
		rawText := ""
		if seg.CorrectedText != "" && seg.CorrectedText != seg.Text {
			rawText = seg.Text
		}
		if utf8.RuneCountInString(effective) <= pageSize {
			out = append(out, transcriptSlice{
				seq:            seg.Seq,
				speakerLabel:   seg.SpeakerLabel,
				channel:        seg.Channel,
				startMs:        seg.StartMs,
				endMs:          seg.EndMs,
				text:           effective,
				rawText:        rawText,
				refinementKind: seg.RefinementKind,
				sourceRawID:    seg.SourceRawID,
			})
			continue
		}
		parts := splitTextByRunes(effective, pageSize)
		isTruncated := len(parts) > 1
		var alignedRaw []string
		if rawText != "" {
			alignedRaw = splitAlignedRawParts(rawText, parts, pageSize)
		}
		for i, part := range parts {
			partRaw := ""
			if i < len(alignedRaw) {
				partRaw = alignedRaw[i]
			}
			out = append(out, transcriptSlice{
				seq:             seg.Seq,
				speakerLabel:    seg.SpeakerLabel,
				channel:         seg.Channel,
				startMs:         seg.StartMs,
				endMs:           seg.EndMs,
				text:            part,
				rawText:         partRaw,
				refinementKind:  seg.RefinementKind,
				sourceRawID:     seg.SourceRawID,
				isTruncatedPart: isTruncated,
			})
		}
	}
	return out
}

func splitAlignedRawParts(rawText string, effParts []string, pageSize int) []string {
	k := len(effParts)
	if k == 0 {
		return nil
	}
	rawRunes := []rune(rawText)
	effOffsets := make([]int, k+1)
	totalEff := 0
	for i, part := range effParts {
		totalEff += utf8.RuneCountInString(part)
		effOffsets[i+1] = totalEff
	}
	effRunes := make([]rune, 0, totalEff)
	for _, part := range effParts {
		effRunes = append(effRunes, []rune(part)...)
	}

	rawOffsets := make([]int, k+1)
	rawOffsets[k] = len(rawRunes)
	radius := max(64, pageSize)
	for i := 1; i < k; i++ {
		minR := rawOffsets[i-1]
		expectedR := min(len(rawRunes), max(minR, minR+(effOffsets[i]-effOffsets[i-1])))
		rawOffsets[i] = findAlignedRawBoundary(rawRunes, effRunes, effOffsets[i-1], effOffsets[i], minR, expectedR, radius)
	}

	out := make([]string, k)
	for i := range k {
		rawPart := string(rawRunes[rawOffsets[i]:rawOffsets[i+1]])
		if rawPart != effParts[i] {
			out[i] = rawPart
		}
	}
	return out
}

func findAlignedRawBoundary(rawRunes, effRunes []rune, prevEff, curEff, minR, expectedR, radius int) int {
	const (
		anchorLen = 16
		minAnchor = 4
	)
	searchRight := func(effPos, shift int) (int, bool) {
		aLen := min(anchorLen, len(effRunes)-effPos)
		if aLen < minAnchor {
			return 0, false
		}
		anchor := effRunes[effPos : effPos+aLen]
		target := expectedR + shift
		lo := max(minR, target-radius)
		hi := min(len(rawRunes)-aLen, target+radius)
		if lo > hi {
			return 0, false
		}
		for d := 0; d <= radius; d++ {
			for _, sign := range []int{-1, 1} {
				if d == 0 && sign == 1 {
					continue
				}
				pos := target + sign*d
				if pos < lo || pos > hi {
					continue
				}
				if slices.Equal(rawRunes[pos:pos+aLen], anchor) {
					return min(len(rawRunes), max(minR, pos-shift)), true
				}
			}
		}
		return 0, false
	}

	if pos, ok := searchRight(curEff, 0); ok {
		return pos
	}

	leftLen := min(anchorLen, curEff-prevEff)
	if leftLen >= minAnchor {
		anchor := effRunes[curEff-leftLen : curEff]
		lo := max(minR+leftLen, expectedR-radius)
		hi := min(len(rawRunes), expectedR+radius)
		for d := 0; d <= radius; d++ {
			for _, sign := range []int{-1, 1} {
				if d == 0 && sign == 1 {
					continue
				}
				endPos := expectedR + sign*d
				if endPos < lo || endPos > hi {
					continue
				}
				if slices.Equal(rawRunes[endPos-leftLen:endPos], anchor) {
					return endPos
				}
			}
		}
	}

	for _, shift := range []int{4, 8, 12, 16} {
		if curEff+shift < len(effRunes) {
			if pos, ok := searchRight(curEff+shift, shift); ok {
				return pos
			}
		}
	}

	if len(effRunes) == 0 {
		return minR
	}
	return min(len(rawRunes), max(minR, (curEff*len(rawRunes))/len(effRunes)))
}

func splitTextByRunes(text string, maxRunes int) []string {
	runes := []rune(text)
	if len(runes) <= maxRunes || maxRunes <= 0 {
		return []string{text}
	}
	var parts []string
	for len(runes) > maxRunes {
		cut := findSentenceOrRuneBreak(runes, maxRunes)
		parts = append(parts, string(runes[:cut]))
		runes = runes[cut:]
	}
	if len(runes) > 0 {
		parts = append(parts, string(runes))
	}
	return parts
}

func findSentenceOrRuneBreak(runes []rune, maxRunes int) int {
	minBreak := maxRunes / 2
	for i := maxRunes; i > minBreak; i-- {
		switch runes[i-1] {
		case '。', '！', '？', '.', '!', '?', '\n', '；', ';':
			return i
		}
	}
	for i := maxRunes; i > minBreak; i-- {
		switch runes[i-1] {
		case '，', ',', '、', ' ', '\t':
			return i
		}
	}
	return maxRunes
}

func paginateSegments(segs []db.TranscriptSegment, pageSize int) ([]transcriptSlice, []segmentPage) {
	if len(segs) == 0 {
		return nil, nil
	}
	pageSize = clampTranscriptPageSize(pageSize)
	slicesOut := splitOversizedSegments(segs, pageSize)

	var pages []segmentPage
	i := 0
	for i < len(slicesOut) {
		start := i
		runes := utf8.RuneCountInString(slicesOut[i].text)
		i++
		for i < len(slicesOut) {
			nextRunes := utf8.RuneCountInString(slicesOut[i].text)
			if runes+nextRunes > pageSize {
				break
			}
			runes += nextRunes
			i++
		}
		pages = append(pages, segmentPage{startIdx: start, endIdx: i})
	}
	return slicesOut, pages
}

func resolvePageForFromSeq(pages []segmentPage, slices []transcriptSlice, targetSeq int) int {
	segIdx := -1
	for idx, sl := range slices {
		if sl.seq == targetSeq {
			segIdx = idx
			break
		}
	}
	if segIdx < 0 {
		for idx, sl := range slices {
			if sl.seq >= targetSeq {
				segIdx = idx
				break
			}
		}
	}
	if segIdx < 0 {
		return -1
	}
	for pIdx, pg := range pages {
		if segIdx >= pg.startIdx && segIdx < pg.endIdx {
			return pIdx
		}
	}
	return -1
}

func resolvePageForFromMs(pages []segmentPage, slices []transcriptSlice, targetMs int64) int {
	segIdx := -1
	for idx, sl := range slices {
		if sl.startMs == targetMs {
			segIdx = idx
			break
		}
	}
	if segIdx < 0 {
		for idx, sl := range slices {
			if sl.startMs >= targetMs || sl.endMs > targetMs {
				segIdx = idx
				break
			}
		}
	}
	if segIdx < 0 {
		return -1
	}
	for pIdx, pg := range pages {
		if segIdx >= pg.startIdx && segIdx < pg.endIdx {
			return pIdx
		}
	}
	return -1
}

func computeNextFromMs(pages []segmentPage, slices []transcriptSlice, targetPageIdx int, currentFromMs *int64) *int64 {
	nextPageIdx := targetPageIdx + 1
	if nextPageIdx >= len(pages) {
		return nil
	}
	curPg := pages[targetPageIdx]
	nextPg := pages[nextPageIdx]

	curMaxStart := slices[curPg.startIdx].startMs
	curMaxEnd := slices[curPg.startIdx].endMs
	for _, sl := range slices[curPg.startIdx:curPg.endIdx] {
		if sl.startMs > curMaxStart {
			curMaxStart = sl.startMs
		}
		if sl.endMs > curMaxEnd {
			curMaxEnd = sl.endMs
		}
	}
	nextFirstStart := slices[nextPg.startIdx].startMs

	candidates := []int64{
		nextFirstStart,
		curMaxEnd,
		curMaxStart + 1,
		max(curMaxEnd, nextFirstStart) + 1,
	}
	if currentFromMs != nil {
		candidates = append(candidates, *currentFromMs+1)
	}

	for _, cand := range candidates {
		if cand < 0 {
			continue
		}
		if currentFromMs != nil && cand <= *currentFromMs {
			continue
		}
		if resolvePageForFromMs(pages, slices, cand) == nextPageIdx {
			return new(cand)
		}
	}
	return nil
}

func clampTranscriptPageSize(size int) int {
	if size <= 0 {
		return DefaultTranscriptPageRunes
	}
	if size < MinTranscriptPageRunes {
		return MinTranscriptPageRunes
	}
	if size > MaxTranscriptPageRunes {
		return MaxTranscriptPageRunes
	}
	return size
}

func (s *Service) GetTranscriptPage(ctx context.Context, in GetTranscriptPageInput) (TranscriptPageOutput, error) {
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		return TranscriptPageOutput{}, validationErrorf("session_id is required")
	}
	jumpModes := 0
	if in.Page != nil {
		jumpModes++
	}
	if in.FromMs != nil {
		jumpModes++
	}
	if in.FromSeq != nil {
		jumpModes++
	}
	if jumpModes > 1 {
		return TranscriptPageOutput{}, validationErrorf("specify at most one of page, from_ms, or from_seq")
	}
	if in.Page != nil && *in.Page < 1 {
		return TranscriptPageOutput{}, validationErrorf("page must be >= 1")
	}
	if in.FromMs != nil && *in.FromMs < 0 {
		return TranscriptPageOutput{}, validationErrorf("from_ms must be >= 0")
	}
	if in.FromSeq != nil && *in.FromSeq < 0 {
		return TranscriptPageOutput{}, validationErrorf("from_seq must be >= 0")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TranscriptPageOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return TranscriptPageOutput{}, fmt.Errorf("get session: %w", err)
	}

	segs, err := s.store.ListTranscriptSegments(ctx, sessionID)
	if err != nil {
		return TranscriptPageOutput{}, fmt.Errorf("list transcript segments: %w", err)
	}

	dbSpeakers, err := s.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil {
		return TranscriptPageOutput{}, fmt.Errorf("list session speakers: %w", err)
	}
	displayNames := make(map[string]string, len(dbSpeakers))
	for _, sp := range dbSpeakers {
		if sp.DisplayName != "" {
			displayNames[sp.SpeakerLabel] = sp.DisplayName
		}
	}

	slicesOut, pages := paginateSegments(segs, in.PageSize)
	totalPages := len(pages)
	if totalPages == 0 {
		p := 1
		if in.Page != nil {
			p = *in.Page
		}
		return TranscriptPageOutput{
			SessionID:  sessionID,
			StartedAt:  sess.StartedAt,
			Entries:    []TranscriptEntry{},
			Page:       p,
			TotalPages: 0,
			HasMore:    false,
		}, nil
	}

	targetPageIdx := 0
	if in.FromSeq != nil {
		pIdx := resolvePageForFromSeq(pages, slicesOut, *in.FromSeq)
		if pIdx < 0 {
			return TranscriptPageOutput{
				SessionID:  sessionID,
				StartedAt:  sess.StartedAt,
				Entries:    []TranscriptEntry{},
				Page:       totalPages,
				TotalPages: totalPages,
				HasMore:    false,
			}, nil
		}
		targetPageIdx = pIdx
	} else if in.FromMs != nil {
		pIdx := resolvePageForFromMs(pages, slicesOut, *in.FromMs)
		if pIdx < 0 {
			return TranscriptPageOutput{
				SessionID:  sessionID,
				StartedAt:  sess.StartedAt,
				Entries:    []TranscriptEntry{},
				Page:       totalPages,
				TotalPages: totalPages,
				HasMore:    false,
			}, nil
		}
		targetPageIdx = pIdx
	} else if in.Page != nil {
		targetPageIdx = *in.Page - 1
		if targetPageIdx >= totalPages {
			return TranscriptPageOutput{
				SessionID:  sessionID,
				StartedAt:  sess.StartedAt,
				Entries:    []TranscriptEntry{},
				Page:       *in.Page,
				TotalPages: totalPages,
				HasMore:    false,
			}, nil
		}
	}

	pg := pages[targetPageIdx]
	entries := make([]TranscriptEntry, 0, pg.endIdx-pg.startIdx)
	var rawIDs []int64
	for _, sl := range slicesOut[pg.startIdx:pg.endIdx] {
		entries = append(entries, TranscriptEntry{
			Seq:             sl.seq,
			Speaker:         cmp.Or(displayNames[sl.speakerLabel], sl.speakerLabel),
			SpeakerLabel:    sl.speakerLabel,
			Channel:         sl.channel,
			StartMs:         sl.startMs,
			EndMs:           sl.endMs,
			StartAt:         db.ComputeWallClockRFC3339(sess.StartedAt, sl.startMs),
			EndAt:           db.ComputeWallClockRFC3339(sess.StartedAt, sl.endMs),
			Text:            sl.text,
			RawText:         sl.rawText,
			RefinementKind:  sl.refinementKind,
			SourceRawID:     sl.sourceRawID,
			IsTruncatedPart: sl.isTruncatedPart,
		})
		if in.IncludeRawSources && sl.sourceRawID > 0 {
			rawIDs = append(rawIDs, sl.sourceRawID)
		}
	}

	var rawSources map[string]RawTranscriptSource
	if in.IncludeRawSources && len(rawIDs) > 0 {
		rawByID, err := s.store.GetRawSegmentsByIDs(ctx, sessionID, rawIDs)
		if err != nil {
			return TranscriptPageOutput{}, fmt.Errorf("load raw transcript sources: %w", err)
		}
		if len(rawByID) > 0 {
			rawSources = make(map[string]RawTranscriptSource, len(rawByID))
			for id, rawSeg := range rawByID {
				rawSources[strconv.FormatInt(id, 10)] = RawTranscriptSource{
					Text:         rawSeg.Text,
					SpeakerLabel: rawSeg.SpeakerLabel,
					StartMs:      rawSeg.StartMs,
					EndMs:        rawSeg.EndMs,
				}
			}
		}
	}

	var transcriptVersion string
	if in.IncludeRawSources {
		transcriptVersion = db.ComputeTranscriptVersionFromSegments(segs)
	}

	pageNum := targetPageIdx + 1
	out := TranscriptPageOutput{
		SessionID:         sessionID,
		StartedAt:         sess.StartedAt,
		Entries:           entries,
		RawSources:        rawSources,
		TranscriptVersion: transcriptVersion,
		Page:              pageNum,
		TotalPages:        totalPages,
		HasMore:           pageNum < totalPages,
	}
	if out.HasMore {
		nextPage := pageNum + 1
		out.NextPage = new(nextPage)
		out.NextFromMs = computeNextFromMs(pages, slicesOut, targetPageIdx, in.FromMs)
	}
	return out, nil
}

type GetVoiceStatsInput struct {
	Period            string `json:"period" jsonschema:"Aggregation period: day, week, month (calendar boundaries in the resolved timezone), 24h, 7d, 30d (rolling windows ending at current time), or custom"`
	Timezone          string `json:"timezone,omitempty" jsonschema:"Optional IANA timezone (e.g. Asia/Shanghai) or ±HH:MM offset (defaults to server timezone)"`
	From              string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp (required for custom period)"`
	To                string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp (defaults to current time)"`
	IncludeNoise      bool   `json:"include_noise,omitzero" jsonschema:"Include media_or_noise sessions in aggregated statistics (excluded by default)"`
	IncludeDuplicates bool   `json:"include_duplicates,omitzero" jsonschema:"Include folded duplicate sessions in aggregated statistics (excluded by default)"`
}

type SourceBreakdown struct {
	SessionCount int     `json:"session_count"`
	DurationMs   int64   `json:"duration_ms"`
	Ratio        float64 `json:"ratio"`
}

type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type VoiceStatsOutput struct {
	Period               string                     `json:"period"`
	From                 string                     `json:"from"`
	To                   string                     `json:"to"`
	TotalDurationMs      int64                      `json:"total_duration_ms"`
	SessionCount         int                        `json:"session_count"`
	HiddenNoiseCount     int                        `json:"hidden_noise_count,omitzero"`
	HiddenDuplicateCount int                        `json:"hidden_duplicate_count,omitzero"`
	ByKind               map[string]SourceBreakdown `json:"by_kind"`
	BySourceType         map[string]SourceBreakdown `json:"by_source_type"`
	BySourceApp          map[string]SourceBreakdown `json:"by_source_app"`
	SelfTalkDurationMs   int64                      `json:"self_talk_duration_ms"`
	SelfTalkRatio        float64                    `json:"self_talk_ratio"`
	RemoteTalkDuration   int64                      `json:"remote_talk_duration_ms"`
	TotalTurns           int                        `json:"total_turns"`
	TopTags              []TagCount                 `json:"top_tags"`
}

func calendarPeriodBounds(refLocal time.Time, period string, loc *time.Location) (time.Time, time.Time) {
	y, m, d := refLocal.Date()
	switch period {
	case "day":
		start := startOfLocalDay(y, m, d, loc)
		next := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		end := startOfLocalDay(next.Year(), next.Month(), next.Day(), loc)
		return start, end
	case "week":
		// ISO calendar week: Monday 00:00:00 through next Monday 00:00:00 in loc.
		daysSinceMonday := (int(refLocal.Weekday()) + 6) % 7
		weekStart := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -daysSinceMonday)
		start := startOfLocalDay(weekStart.Year(), weekStart.Month(), weekStart.Day(), loc)
		nextWeek := weekStart.AddDate(0, 0, 7)
		end := startOfLocalDay(nextWeek.Year(), nextWeek.Month(), nextWeek.Day(), loc)
		return start, end
	case "month":
		start := startOfLocalDay(y, m, 1, loc)
		nextMonth := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		end := startOfLocalDay(nextMonth.Year(), nextMonth.Month(), 1, loc)
		return start, end
	default:
		return refLocal, refLocal
	}
}

func addCalendarPeriod(fromLocal time.Time, period string, loc *time.Location) time.Time {
	y, m, d := fromLocal.Date()
	hh, mm, ss := fromLocal.Clock()
	ns := fromLocal.Nanosecond()

	var (
		ty int
		tm time.Month
		td int
	)
	switch period {
	case "day":
		t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		ty, tm, td = t.Date()
	case "week":
		t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 7)
		ty, tm, td = t.Date()
	case "month":
		firstOfNext := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		lastDayOfNext := firstOfNext.AddDate(0, 1, -1).Day()
		ty, tm, td = firstOfNext.Year(), firstOfNext.Month(), min(d, lastDayOfNext)
	default:
		return fromLocal
	}

	if hh == 0 && mm == 0 && ss == 0 && ns == 0 {
		return startOfLocalDay(ty, tm, td, loc)
	}
	return time.Date(ty, tm, td, hh, mm, ss, ns, loc)
}

func rollingLocalDaysStart(refLocal time.Time, days int, loc *time.Location) time.Time {
	y, m, d := refLocal.Date()
	startDate := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(days - 1))
	return startOfLocalDay(startDate.Year(), startDate.Month(), startDate.Day(), loc)
}

func addLocalDays(fromLocal time.Time, days int, loc *time.Location) time.Time {
	y, m, d := fromLocal.Date()
	hh, mm, ss := fromLocal.Clock()
	ns := fromLocal.Nanosecond()
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days)
	ty, tm, td := t.Date()
	if hh == 0 && mm == 0 && ss == 0 && ns == 0 {
		return startOfLocalDay(ty, tm, td, loc)
	}
	return time.Date(ty, tm, td, hh, mm, ss, ns, loc)
}

func (s *Service) GetVoiceStats(ctx context.Context, in GetVoiceStatsInput) (VoiceStatsOutput, error) {
	period := strings.ToLower(strings.TrimSpace(in.Period))
	if period == "" {
		return VoiceStatsOutput{}, validationErrorf("period is required (day, week, month, 24h, 7d, 30d, or custom)")
	}

	loc := s.defaultLocation()
	if strings.TrimSpace(in.Timezone) != "" {
		var err error
		loc, err = parseTimezoneLocation(in.Timezone)
		if err != nil {
			return VoiceStatsOutput{}, err
		}
	}

	now := s.now().UTC()
	var (
		fromTime       time.Time
		toTime         time.Time
		leftExclusive  bool
		rightExclusive bool
		err            error
	)

	hasFrom := strings.TrimSpace(in.From) != ""
	hasTo := strings.TrimSpace(in.To) != ""

	switch period {
	case "day", "week", "month":
		switch {
		case !hasFrom && !hasTo:
			fromLocal, toLocal := calendarPeriodBounds(now.In(loc), period, loc)
			fromTime = fromLocal.UTC()
			toTime = toLocal.UTC()
			leftExclusive = true
			rightExclusive = true
		case hasFrom && hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
		case hasFrom && !hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime = addCalendarPeriod(fromTime.In(loc), period, loc).UTC()
			leftExclusive = true
			rightExclusive = true
		default:
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toLocal := toTime.In(loc)
			fromLocal, _ := calendarPeriodBounds(toLocal, period, loc)
			if toLocal.Equal(fromLocal) {
				fromLocal, _ = calendarPeriodBounds(toLocal.Add(-time.Nanosecond).In(loc), period, loc)
				leftExclusive = true
				rightExclusive = true
			}
			fromTime = fromLocal.UTC()
		}
	case "24h":
		switch {
		case !hasFrom && !hasTo:
			fromTime = now.Add(-24 * time.Hour)
			toTime = now
			leftExclusive = true
		case hasFrom && hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
		case hasFrom && !hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime = fromTime.Add(24 * time.Hour)
			leftExclusive = true
			rightExclusive = true
		default:
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			fromTime = toTime.Add(-24 * time.Hour)
			leftExclusive = true
		}
	case "7d", "30d":
		days := 7
		if period == "30d" {
			days = 30
		}
		switch {
		case !hasFrom && !hasTo:
			fromTime = rollingLocalDaysStart(now.In(loc), days, loc).UTC()
			toTime = now
			leftExclusive = true
		case hasFrom && hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
		case hasFrom && !hasTo:
			fromTime, err = parseTimestampArg("from", in.From)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toTime = addLocalDays(fromTime.In(loc), days, loc).UTC()
			leftExclusive = true
			rightExclusive = true
		default:
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
			toLocal := toTime.In(loc)
			dayStart, _ := calendarPeriodBounds(toLocal, "day", loc)
			if toLocal.Equal(dayStart) {
				fromTime = rollingLocalDaysStart(toLocal.Add(-time.Nanosecond).In(loc), days, loc).UTC()
				leftExclusive = true
				rightExclusive = true
			} else {
				fromTime = rollingLocalDaysStart(toLocal, days, loc).UTC()
				leftExclusive = true
			}
		}
	case "custom":
		if !hasFrom {
			return VoiceStatsOutput{}, validationErrorf("from is required when period is custom")
		}
		fromTime, err = parseTimestampArg("from", in.From)
		if err != nil {
			return VoiceStatsOutput{}, err
		}
		if hasTo {
			toTime, err = parseTimestampArg("to", in.To)
			if err != nil {
				return VoiceStatsOutput{}, err
			}
		} else {
			toTime = now
		}
	default:
		return VoiceStatsOutput{}, validationErrorf("invalid period %q (expected day, week, month, 24h, 7d, 30d, or custom)", in.Period)
	}

	if fromTime.After(toTime) {
		return VoiceStatsOutput{}, validationErrorf("from must be <= to")
	}

	fromISO := fromTime.In(loc).Format(time.RFC3339Nano)
	toISO := toTime.In(loc).Format(time.RFC3339Nano)

	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return VoiceStatsOutput{}, fmt.Errorf("begin voice stats read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	fromSec, fromFrac := db.SplitTimestampSecFrac(fromTime)
	toSec, toFrac := db.SplitTimestampSecFrac(toTime)

	buildTimeWhere := func(prefix string) (string, []any) {
		startCol := prefix + "started_at"
		endCol := prefix + "ended_at"
		startSub := db.SQLSubsecExpr(startCol)
		endSub := db.SQLSubsecExpr(endCol)

		var (
			clauses []string
			args    []any
		)
		if leftExclusive {
			clauses = append(clauses, `((unixepoch(`+endCol+`), `+endSub+`) > (?, ?) OR ((unixepoch(`+endCol+`), `+endSub+`) = (unixepoch(`+startCol+`), `+startSub+`) AND (unixepoch(`+startCol+`), `+startSub+`) >= (?, ?)))`)
			args = append(args, fromSec, fromFrac, fromSec, fromFrac)
		} else {
			clauses = append(clauses, `(unixepoch(`+endCol+`), `+endSub+`) >= (?, ?)`)
			args = append(args, fromSec, fromFrac)
		}
		if rightExclusive {
			clauses = append(clauses, `(unixepoch(`+startCol+`), `+startSub+`) < (?, ?)`)
		} else {
			clauses = append(clauses, `(unixepoch(`+startCol+`), `+startSub+`) <= (?, ?)`)
		}
		args = append(args, toSec, toFrac)
		return strings.Join(clauses, " AND "), args
	}

	sessTimeClause, sessTimeArgs := buildTimeWhere("")
	rows, err := tx.QueryContext(ctx, `
		SELECT id, kind, source_type, source_app, duration_ms, tags_json, duplicate_of_session_id
		FROM sessions
		WHERE status = 'done'
		  AND `+sessTimeClause, sessTimeArgs...)
	if err != nil {
		return VoiceStatsOutput{}, fmt.Errorf("query sessions for voice stats: %w", err)
	}

	var (
		sessionIDs           []string
		totalDurationMs      int64
		hiddenNoiseCount     int
		hiddenDuplicateCount int
	)
	byKind := make(map[string]SourceBreakdown)
	bySourceType := make(map[string]SourceBreakdown)
	bySourceApp := make(map[string]SourceBreakdown)
	tagCounts := make(map[string]int)

	for rows.Next() {
		var (
			id, kind, srcType, srcApp string
			durMs                     int64
			tagsJSON                  string
			duplicateOf               string
		)
		if err := rows.Scan(&id, &kind, &srcType, &srcApp, &durMs, &tagsJSON, &duplicateOf); err != nil {
			_ = rows.Close()
			return VoiceStatsOutput{}, fmt.Errorf("scan voice stats session: %w", err)
		}
		if !in.IncludeNoise && kind == db.SessionKindMediaOrNoise {
			if in.IncludeDuplicates || duplicateOf == "" {
				hiddenNoiseCount++
			}
			continue
		}
		if !in.IncludeDuplicates && duplicateOf != "" {
			hiddenDuplicateCount++
			continue
		}
		sessionIDs = append(sessionIDs, id)
		clampedDur := max(int64(0), durMs)
		totalDurationMs += clampedDur

		kindKey := cmp.Or(strings.TrimSpace(kind), db.SessionKindMeeting)
		bk := byKind[kindKey]
		bk.SessionCount++
		bk.DurationMs += clampedDur
		byKind[kindKey] = bk

		st := bySourceType[srcType]
		st.SessionCount++
		st.DurationMs += clampedDur
		bySourceType[srcType] = st

		appKey := cmp.Or(strings.TrimSpace(srcApp), "unknown")
		sa := bySourceApp[appKey]
		sa.SessionCount++
		sa.DurationMs += clampedDur
		bySourceApp[appKey] = sa

		for _, tag := range parseNormalizedTagsJSON(tagsJSON) {
			tagCounts[tag]++
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return VoiceStatsOutput{}, fmt.Errorf("iterate voice stats sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return VoiceStatsOutput{}, fmt.Errorf("close voice stats sessions: %w", err)
	}

	var (
		selfTalkMs   int64
		remoteTalkMs int64
		totalTurns   int
	)
	if len(sessionIDs) > 0 {
		spTimeClause, spArgs := buildTimeWhere("s.")
		spQuery := `
			SELECT sp.speaker_label, COALESCE(spk.is_self, 0), sp.talk_duration_ms, sp.turn_count
			FROM session_speakers sp
			JOIN sessions s ON s.id = sp.session_id
			LEFT JOIN speakers spk ON spk.id = sp.speaker_id
			WHERE s.status = 'done'
			  AND ` + spTimeClause
		if !in.IncludeNoise {
			spQuery += ` AND s.kind != ?`
			spArgs = append(spArgs, db.SessionKindMediaOrNoise)
		}
		if !in.IncludeDuplicates {
			spQuery += ` AND s.duplicate_of_session_id = ''`
		}
		spRows, err := tx.QueryContext(ctx, spQuery, spArgs...)
		if err != nil {
			return VoiceStatsOutput{}, fmt.Errorf("query speakers for voice stats: %w", err)
		}
		defer spRows.Close()

		for spRows.Next() {
			var (
				label     string
				isSelfInt int
				durMs     int64
				turns     int
			)
			if err := spRows.Scan(&label, &isSelfInt, &durMs, &turns); err != nil {
				return VoiceStatsOutput{}, fmt.Errorf("scan speaker voice stats: %w", err)
			}
			totalTurns += max(0, turns)
			if label == stats.SelfSpeakerLabel || isSelfInt != 0 {
				selfTalkMs += max(int64(0), durMs)
			} else {
				remoteTalkMs += max(int64(0), durMs)
			}
		}
		if err := spRows.Err(); err != nil {
			return VoiceStatsOutput{}, fmt.Errorf("iterate speaker voice stats: %w", err)
		}
	}

	for k, v := range byKind {
		if totalDurationMs > 0 {
			v.Ratio = float64(v.DurationMs) / float64(totalDurationMs)
		} else if len(sessionIDs) > 0 {
			v.Ratio = float64(v.SessionCount) / float64(len(sessionIDs))
		}
		byKind[k] = v
	}
	for k, v := range bySourceType {
		if totalDurationMs > 0 {
			v.Ratio = float64(v.DurationMs) / float64(totalDurationMs)
		} else if len(sessionIDs) > 0 {
			v.Ratio = float64(v.SessionCount) / float64(len(sessionIDs))
		}
		bySourceType[k] = v
	}
	for k, v := range bySourceApp {
		if totalDurationMs > 0 {
			v.Ratio = float64(v.DurationMs) / float64(totalDurationMs)
		} else if len(sessionIDs) > 0 {
			v.Ratio = float64(v.SessionCount) / float64(len(sessionIDs))
		}
		bySourceApp[k] = v
	}

	var selfRatio float64
	if spoken := selfTalkMs + remoteTalkMs; spoken > 0 {
		selfRatio = float64(selfTalkMs) / float64(spoken)
	}

	topTags := make([]TagCount, 0, len(tagCounts))
	for tag, count := range tagCounts {
		topTags = append(topTags, TagCount{Tag: tag, Count: count})
	}
	slices.SortFunc(topTags, func(a, b TagCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Tag, b.Tag)
	})
	if len(topTags) > maxTopTags {
		topTags = topTags[:maxTopTags]
	}

	return VoiceStatsOutput{
		Period:               period,
		From:                 fromISO,
		To:                   toISO,
		TotalDurationMs:      totalDurationMs,
		SessionCount:         len(sessionIDs),
		HiddenNoiseCount:     hiddenNoiseCount,
		HiddenDuplicateCount: hiddenDuplicateCount,
		ByKind:               byKind,
		BySourceType:         bySourceType,
		BySourceApp:          bySourceApp,
		SelfTalkDurationMs:   selfTalkMs,
		SelfTalkRatio:        selfRatio,
		RemoteTalkDuration:   remoteTalkMs,
		TotalTurns:           totalTurns,
		TopTags:              topTags,
	}, nil
}

type JobStatusOutput struct {
	JobID     string `json:"job_id"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Stage     string `json:"stage"`
	Error     string `json:"error,omitempty"`
}

func (s *Service) GetJobStatus(ctx context.Context, jobID string) (JobStatusOutput, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return JobStatusOutput{}, validationErrorf("job_id is required")
	}
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobStatusOutput{}, fmt.Errorf("job %q: %w", jobID, ErrNotFound)
		}
		return JobStatusOutput{}, fmt.Errorf("get job status: %w", err)
	}
	return JobStatusOutput{
		JobID:     job.ID,
		SessionID: job.SessionID,
		Status:    job.Status,
		Stage:     job.Stage,
		Error:     job.LastError,
	}, nil
}

type ListSpeakersInput struct {
	Query  string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter on speaker display_name or notes"`
	Limit  int    `json:"limit,omitzero" jsonschema:"Maximum speakers to return (default 50, max 200)"`
	Offset int    `json:"offset,omitzero" jsonschema:"Optional 0-based pagination offset"`
}

type ListSpeakersOutput struct {
	Speakers []SpeakerDirectoryItem `json:"speakers"`
	Total    int                    `json:"total"`
	HasMore  bool                   `json:"has_more"`
}

func (s *Service) ListSpeakersDirectory(ctx context.Context, in ListSpeakersInput) (ListSpeakersOutput, error) {
	if in.Offset < 0 {
		return ListSpeakersOutput{}, validationErrorf("offset must be >= 0")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = DefaultSpeakersLimit
	}
	if limit > MaxSpeakersLimit {
		limit = MaxSpeakersLimit
	}

	all, err := s.ListSpeakers(ctx)
	if err != nil {
		return ListSpeakersOutput{}, err
	}

	q := strings.ToLower(strings.TrimSpace(in.Query))
	filtered := all
	if q != "" {
		filtered = make([]SpeakerDirectoryItem, 0, len(all))
		for _, sp := range all {
			if strings.Contains(strings.ToLower(sp.DisplayName), q) || strings.Contains(strings.ToLower(sp.Notes), q) {
				filtered = append(filtered, sp)
			}
		}
	}

	total := len(filtered)
	start := min(in.Offset, total)
	end := min(start+limit, total)
	page := filtered[start:end]
	if page == nil {
		page = []SpeakerDirectoryItem{}
	}
	return ListSpeakersOutput{
		Speakers: page,
		Total:    total,
		HasMore:  end < total,
	}, nil
}

type PipelineRuntimeStatus struct {
	ASRConfigured           bool   `json:"asr_configured"`
	ASRBackend              string `json:"asr_backend,omitempty"`
	LocalInferActive        bool   `json:"local_infer_active,omitzero"`
	LocalInferOnline        bool   `json:"local_infer_online,omitzero"`
	LLMConfigured           bool   `json:"llm_configured"`
	CorrectionEnabled       bool   `json:"correction_enabled"`
	CorrectionAudioGrounded bool   `json:"correction_audio_grounded,omitzero"`
	CorrectionAudioMode     string `json:"correction_audio_mode,omitempty"`
	EmbeddingConfigured     bool   `json:"embedding_configured"`
	VoiceprintEnabled       bool   `json:"voiceprint_enabled"`
}

type PipelineJobCounts struct {
	Queued     int `json:"queued"`
	Processing int `json:"processing"`
	Failed     int `json:"failed"`
	Done       int `json:"done"`
}

type PipelineActiveJob struct {
	JobID          string `json:"job_id"`
	SessionID      string `json:"session_id,omitempty"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	JobType        string `json:"job_type"`
	Stage          string `json:"stage"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"max_attempts"`
	UpdatedAt      string `json:"updated_at"`
}

type PipelineFailedJob struct {
	JobID          string `json:"job_id"`
	SessionID      string `json:"session_id,omitempty"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	JobType        string `json:"job_type"`
	Stage          string `json:"stage"`
	FailedStage    string `json:"failed_stage,omitempty"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"max_attempts"`
	ErrorSummary   string `json:"error_summary"`
	UpdatedAt      string `json:"updated_at"`
}

type GetPipelineStatusInput struct {
	RecentLimit int `json:"recent_limit,omitzero" jsonschema:"Maximum active and recent failed jobs to return (default 10, max 50)"`
}

type PipelineStatusOutput struct {
	Healthy      bool                   `json:"healthy"`
	Jobs         PipelineJobCounts      `json:"jobs"`
	ActiveJobs   []PipelineActiveJob    `json:"active_jobs"`
	RecentFailed []PipelineFailedJob    `json:"recent_failed"`
	Runtime      *PipelineRuntimeStatus `json:"runtime,omitempty"`
}

func (s *Service) GetPipelineStatus(ctx context.Context, in GetPipelineStatusInput) (PipelineStatusOutput, error) {
	if in.RecentLimit < 0 {
		return PipelineStatusOutput{}, validationErrorf("recent_limit must be >= 0")
	}
	recentLimit := in.RecentLimit
	if recentLimit == 0 {
		recentLimit = DefaultPipelineRecentLimit
	}
	if recentLimit > MaxPipelineRecentLimit {
		recentLimit = MaxPipelineRecentLimit
	}

	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("begin pipeline status read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var counts PipelineJobCounts
	countRows, err := tx.QueryContext(ctx, `SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("count pipeline jobs: %w", err)
	}
	for countRows.Next() {
		var (
			status string
			n      int
		)
		if err := countRows.Scan(&status, &n); err != nil {
			_ = countRows.Close()
			return PipelineStatusOutput{}, fmt.Errorf("scan pipeline job count: %w", err)
		}
		switch status {
		case "queued":
			counts.Queued = n
		case "processing":
			counts.Processing = n
		case "failed":
			counts.Failed = n
		case "done":
			counts.Done = n
		}
	}
	if err := countRows.Err(); err != nil {
		_ = countRows.Close()
		return PipelineStatusOutput{}, fmt.Errorf("iterate pipeline job counts: %w", err)
	}
	if err := countRows.Close(); err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("close pipeline job counts: %w", err)
	}

	activeJobs := []PipelineActiveJob{}
	activeRows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(session_id, ''), COALESCE(raw_recording_id, ''), job_type, stage, attempts, max_attempts, updated_at
		FROM jobs
		WHERE status = 'processing'
		ORDER BY updated_at DESC, id DESC
		LIMIT ?
	`, recentLimit)
	if err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("query active pipeline jobs: %w", err)
	}
	for activeRows.Next() {
		var item PipelineActiveJob
		if err := activeRows.Scan(
			&item.JobID, &item.SessionID, &item.RawRecordingID, &item.JobType,
			&item.Stage, &item.Attempts, &item.MaxAttempts, &item.UpdatedAt,
		); err != nil {
			_ = activeRows.Close()
			return PipelineStatusOutput{}, fmt.Errorf("scan active pipeline job: %w", err)
		}
		activeJobs = append(activeJobs, item)
	}
	if err := activeRows.Err(); err != nil {
		_ = activeRows.Close()
		return PipelineStatusOutput{}, fmt.Errorf("iterate active pipeline jobs: %w", err)
	}
	if err := activeRows.Close(); err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("close active pipeline jobs: %w", err)
	}

	recentFailed := []PipelineFailedJob{}
	failedRows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(session_id, ''), COALESCE(raw_recording_id, ''), job_type,
		       COALESCE(NULLIF(failed_stage, ''), stage),
		       COALESCE(failed_stage, ''),
		       attempts, max_attempts, last_error, updated_at
		FROM jobs
		WHERE status = 'failed'
		ORDER BY updated_at DESC, id DESC
		LIMIT ?
	`, recentLimit)
	if err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("query failed pipeline jobs: %w", err)
	}
	for failedRows.Next() {
		var (
			item   PipelineFailedJob
			rawErr string
		)
		if err := failedRows.Scan(
			&item.JobID, &item.SessionID, &item.RawRecordingID, &item.JobType,
			&item.Stage, &item.FailedStage, &item.Attempts, &item.MaxAttempts, &rawErr, &item.UpdatedAt,
		); err != nil {
			_ = failedRows.Close()
			return PipelineStatusOutput{}, fmt.Errorf("scan failed pipeline job: %w", err)
		}
		item.ErrorSummary = sanitizePipelineErrorSummary(rawErr)
		recentFailed = append(recentFailed, item)
	}
	if err := failedRows.Err(); err != nil {
		_ = failedRows.Close()
		return PipelineStatusOutput{}, fmt.Errorf("iterate failed pipeline jobs: %w", err)
	}
	if err := failedRows.Close(); err != nil {
		return PipelineStatusOutput{}, fmt.Errorf("close failed pipeline jobs: %w", err)
	}

	out := PipelineStatusOutput{
		Jobs:         counts,
		ActiveJobs:   activeJobs,
		RecentFailed: recentFailed,
	}
	if s.runtimeStatusFn != nil {
		rt := s.runtimeStatusFn()
		out.Runtime = &rt
	}
	out.Healthy = counts.Failed == 0 && (out.Runtime == nil || !out.Runtime.LocalInferActive || out.Runtime.LocalInferOnline)
	return out, nil
}

const pipelineSecretKeyPattern = `access_token|refresh_token|id_token|api[_-]?key|client_secret|password|passwd|secret|token|auth|signature|sig|credential|cookie|session|sid|download_ticket|ticket`

var (
	rePipelineFileURI        = regexp.MustCompile(`(?i)\bfile:(?://)?(?:"[^"\r\n]+"|'[^'\r\n]+'|[^\s"',;)\]}<>]+)`)
	rePipelineURL            = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>\\)\]}]+`)
	rePipelineHeaderSecret   = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|cookie|set-cookie|x-api-key|x-auth-token)\s*:\s*[^\r\n]+`)
	rePipelineAuthScheme     = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+(?:\[REDACTED[^\]]*\]|[A-Za-z0-9._~+/=-]+)`)
	rePipelineSecretQuotedD  = regexp.MustCompile(`(?i)("?(?:` + pipelineSecretKeyPattern + `)"?\s*[:=]\s*")[^"]*(")`)
	rePipelineSecretQuotedS  = regexp.MustCompile(`(?i)('?(?:` + pipelineSecretKeyPattern + `)'?\s*[:=]\s*')[^']*(')`)
	rePipelineSecretKV       = regexp.MustCompile(`(?i)((?:` + pipelineSecretKeyPattern + `)\s*[:=]\s*)([^\s&"',;}\]]+)`)
	rePipelineJWT            = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	rePipelineKeyPrefix      = regexp.MustCompile(`\b(?:sk|pk|ghp|gho|glpat|xoxb|xoxp|dg)-[A-Za-z0-9._-]{8,}\b`)
	rePipelineQuotedUnixPath = regexp.MustCompile(`"(/[^\r\n"]+)"`)
	rePipelineSingleUnixPath = regexp.MustCompile(`'(/[^\r\n']+)'`)
	rePipelineQuotedWinPath  = regexp.MustCompile(`(?i)"((?:[A-Za-z]:[\\/]|\\\\)[^\r\n"]+)"`)
	rePipelineSingleWinPath  = regexp.MustCompile(`(?i)'((?:[A-Za-z]:[\\/]|\\\\)[^\r\n']+)'`)
	rePipelineWinPath        = regexp.MustCompile(`(?i)(^|[\s=:(,\[])(?:[A-Za-z]:[\\/]|\\\\[^\s"'<>|:,;)\]}\\/]+\\)(?:[^\s"'<>|:,;)\]}\\/]+(?:[ \t]+[^\s"'<>|:,;)\]}\\/]+)*[\\/])*[^\s"'<>|:,;)\]}\\/]+`)
	rePipelineUnixPath       = regexp.MustCompile(`(^|[\s=:(,\[])/(?:[^\s"'<>|:,;)\]}\\/]+(?:[ \t]+[^\s"'<>|:,;)\]}\\/]+)*/)+[^\s"'<>|:,;)\]}\\/]+`)
	rePipelineRootUnixPath   = regexp.MustCompile(`(^|[\s=:(,\[])/(?:tmp|var|etc|opt|home|usr|bin|sbin|dev|proc|sys|mnt|media|data|root|private|Users|Library|Applications|Volumes)\b[^\s"'<>|:,;)\]}]*`)
)

func sanitizePipelineErrorSummary(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, needle := range []string{
		"sqlite",
		"sql:",
		"sql logic",
		"no such table",
		"no such column",
		"constraint failed",
		"database is locked",
		"database is closed",
		"database or disk is full",
		"readonly database",
		"unable to open database",
		"disk i/o error",
		"malformed",
		"fts5:",
		"foreign key",
		"syntax error",
		"goroutine ",
		"panic:",
		"runtime error:",
	} {
		if strings.Contains(lower, needle) {
			return "internal database error"
		}
	}

	s := rePipelineHeaderSecret.ReplaceAllString(trimmed, `${1}: [REDACTED]`)
	s = rePipelineFileURI.ReplaceAllString(s, `<path>`)
	s = rePipelineURL.ReplaceAllString(s, `<url>`)
	s = rePipelineAuthScheme.ReplaceAllString(s, `${1} [REDACTED]`)
	s = rePipelineSecretQuotedD.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	s = rePipelineSecretQuotedS.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	s = rePipelineSecretKV.ReplaceAllStringFunc(s, func(match string) string {
		sub := rePipelineSecretKV.FindStringSubmatch(match)
		if len(sub) != 3 || strings.HasPrefix(sub[2], "[REDACTED") {
			return match
		}
		return sub[1] + "[REDACTED]"
	})
	s = rePipelineJWT.ReplaceAllString(s, `[REDACTED_JWT]`)
	s = rePipelineKeyPrefix.ReplaceAllString(s, `[REDACTED_KEY]`)

	s = rePipelineQuotedWinPath.ReplaceAllString(s, `"<path>"`)
	s = rePipelineSingleWinPath.ReplaceAllString(s, `'<path>'`)
	s = rePipelineQuotedUnixPath.ReplaceAllString(s, `"<path>"`)
	s = rePipelineSingleUnixPath.ReplaceAllString(s, `'<path>'`)
	s = rePipelineWinPath.ReplaceAllString(s, `${1}<path>`)
	s = rePipelineUnixPath.ReplaceAllString(s, `${1}<path>`)
	s = rePipelineRootUnixPath.ReplaceAllString(s, `${1}<path>`)

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return truncateRunes(strings.Join(strings.Fields(b.String()), " "), maxPipelineErrorRunes)
}

type ProposeEditInput struct {
	SessionID string         `json:"session_id" jsonschema:"Target session ID"`
	EditType  string         `json:"edit_type" jsonschema:"Edit type: rename_speaker, update_title, update_summary, update_kind, or update_tags"`
	Payload   map[string]any `json:"payload" jsonschema:"Typed edit payload matching edit_type"`
	Reason    string         `json:"reason" jsonschema:"Reason explaining the proposed edit"`
}

type ProposeEditOutput struct {
	DraftID     string `json:"draft_id"`
	DiffPreview string `json:"diff_preview"`
	Status      string `json:"status"`
}

type renameSpeakerPayload struct {
	SpeakerLabel string `json:"speaker_label"`
	DisplayName  string `json:"display_name"`
}

type updateTitlePayload struct {
	Title string `json:"title"`
}

type updateSummaryPayload struct {
	Summary        string    `json:"summary"`
	KeyConclusions *[]string `json:"key_conclusions,omitzero"`
}

type updateKindPayload struct {
	Kind string `json:"kind"`
}

type updateTagsPayload struct {
	Tags []string `json:"tags"`
}

type renameSpeakerBase struct {
	DisplayName string `json:"display_name"`
}

type updateTitleBase struct {
	Title string `json:"title"`
}

type updateSummaryBase struct {
	Summary        string    `json:"summary"`
	KeyConclusions *[]string `json:"key_conclusions,omitzero"`
}

type updateKindBase struct {
	Kind string `json:"kind"`
}

type updateTagsBase struct {
	Tags []string `json:"tags"`
}

type EditDraftItem struct {
	DraftID                  string                                `json:"draft_id"`
	SessionID                string                                `json:"session_id"`
	SessionTitle             string                                `json:"session_title,omitempty"`
	EditType                 string                                `json:"edit_type"`
	PayloadJSON              string                                `json:"payload_json"`
	DiffPreview              string                                `json:"diff_preview"`
	Reason                   string                                `json:"reason"`
	Status                   string                                `json:"status"`
	Source                   string                                `json:"source"`
	CreatedAt                string                                `json:"created_at"`
	ReviewedAt               string                                `json:"reviewed_at,omitempty"`
	Voiceprint               *voiceprint.RenameSpeakerDraftPayload `json:"voiceprint,omitempty"`
	RetroactiveDraftsCreated int                                   `json:"retroactive_drafts_created,omitzero"`
}

type ListDraftsInput struct {
	SessionID string `json:"session_id,omitempty"`
	Status    string `json:"status,omitempty"`
	Limit     int    `json:"limit,omitzero"`
}

func (s *Service) ProposeEdit(ctx context.Context, in ProposeEditInput) (ProposeEditOutput, error) {
	if in.Payload == nil {
		return ProposeEditOutput{}, validationErrorf("payload is required")
	}
	rawPayload, err := json.Marshal(in.Payload)
	if err != nil {
		return ProposeEditOutput{}, validationErrorf("invalid payload: %v", err)
	}
	return s.ProposeEditRawPayload(ctx, in.SessionID, in.EditType, rawPayload, in.Reason)
}

func (s *Service) ProposeEditRawPayload(ctx context.Context, sessionID, editType string, rawPayload []byte, reason string) (ProposeEditOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ProposeEditOutput{}, validationErrorf("session_id is required")
	}
	editType = strings.TrimSpace(editType)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ProposeEditOutput{}, validationErrorf("reason is required")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ProposeEditOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return ProposeEditOutput{}, fmt.Errorf("get session for propose_edit: %w", err)
	}

	var (
		canonicalPayload []byte
		baseSnapshot     []byte
		diffPreview      string
	)

	switch editType {
	case "rename_speaker":
		var raw struct {
			SpeakerLabel jsontext.Value `json:"speaker_label"`
			DisplayName  jsontext.Value `json:"display_name"`
		}
		if err := json.Unmarshal(rawPayload, &raw, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid rename_speaker payload: %v", err)
		}
		var p renameSpeakerPayload
		if err := unmarshalRequiredString(raw.SpeakerLabel, "speaker_label", &p.SpeakerLabel); err != nil {
			return ProposeEditOutput{}, err
		}
		if err := unmarshalRequiredString(raw.DisplayName, "display_name", &p.DisplayName); err != nil {
			return ProposeEditOutput{}, err
		}
		p.SpeakerLabel = strings.TrimSpace(p.SpeakerLabel)
		p.DisplayName = strings.TrimSpace(p.DisplayName)
		if p.SpeakerLabel == "" {
			return ProposeEditOutput{}, validationErrorf("rename_speaker requires non-empty speaker_label")
		}
		if p.SpeakerLabel == stats.SelfSpeakerLabel {
			return ProposeEditOutput{}, validationErrorf("cannot rename self speaker label %q", stats.SelfSpeakerLabel)
		}
		if p.DisplayName == "" {
			return ProposeEditOutput{}, validationErrorf("rename_speaker requires non-empty display_name")
		}

		exists, currentDisplay, err := s.lookupSessionSpeakerLabel(ctx, sessionID, p.SpeakerLabel)
		if err != nil {
			return ProposeEditOutput{}, err
		}
		if !exists {
			return ProposeEditOutput{}, validationErrorf("speaker_label %q not found in session %q", p.SpeakerLabel, sessionID)
		}
		fromLabel := cmp.Or(currentDisplay, p.SpeakerLabel)
		diffPreview = fmt.Sprintf("%s: %s -> %s", p.SpeakerLabel, fromLabel, p.DisplayName)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal rename_speaker payload: %w", err)
		}
		baseSnapshot, err = json.Marshal(renameSpeakerBase{DisplayName: currentDisplay})
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal rename_speaker base snapshot: %w", err)
		}

	case "update_title":
		var raw struct {
			Title jsontext.Value `json:"title"`
		}
		if err := json.Unmarshal(rawPayload, &raw, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_title payload: %v", err)
		}
		var p updateTitlePayload
		if err := unmarshalRequiredString(raw.Title, "title", &p.Title); err != nil {
			return ProposeEditOutput{}, err
		}
		p.Title = strings.TrimSpace(p.Title)
		if p.Title == "" {
			return ProposeEditOutput{}, validationErrorf("update_title requires non-empty title")
		}
		oldTitle := cmp.Or(strings.TrimSpace(sess.Title), "(untitled)")
		diffPreview = fmt.Sprintf("%s -> %s", oldTitle, p.Title)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_title payload: %w", err)
		}
		baseSnapshot, err = json.Marshal(updateTitleBase{Title: sess.Title})
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_title base snapshot: %w", err)
		}

	case "update_summary":
		var raw struct {
			Summary        jsontext.Value `json:"summary"`
			KeyConclusions jsontext.Value `json:"key_conclusions"`
		}
		if err := json.Unmarshal(rawPayload, &raw, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_summary payload: %v", err)
		}
		var p updateSummaryPayload
		if err := unmarshalRequiredString(raw.Summary, "summary", &p.Summary); err != nil {
			return ProposeEditOutput{}, err
		}
		p.Summary = strings.TrimSpace(p.Summary)
		if p.Summary == "" {
			return ProposeEditOutput{}, validationErrorf("update_summary requires non-empty summary")
		}
		if len(raw.KeyConclusions) > 0 {
			if raw.KeyConclusions.Kind() != '[' {
				return ProposeEditOutput{}, validationErrorf("key_conclusions must be an array of strings")
			}
			var rawElems []jsontext.Value
			if err := json.Unmarshal(raw.KeyConclusions, &rawElems); err != nil {
				return ProposeEditOutput{}, validationErrorf("invalid key_conclusions array: %v", err)
			}
			kc := make([]string, len(rawElems))
			for i, elem := range rawElems {
				if elem.Kind() != '"' {
					return ProposeEditOutput{}, validationErrorf("key_conclusions[%d] must be a string", i)
				}
				var item string
				if err := json.Unmarshal(elem, &item); err != nil {
					return ProposeEditOutput{}, validationErrorf("invalid key_conclusions[%d]: %v", i, err)
				}
				kc[i] = strings.TrimSpace(item)
			}
			p.KeyConclusions = &kc
		}

		oldSummary := cmp.Or(truncateRunes(strings.TrimSpace(sess.Summary), 80), "(empty)")
		newSummary := truncateRunes(p.Summary, 80)
		baseObj := updateSummaryBase{Summary: sess.Summary}
		if p.KeyConclusions != nil {
			diffPreview = fmt.Sprintf("summary: %s -> %s (key_conclusions: %d)", oldSummary, newSummary, len(*p.KeyConclusions))
			oldKC := parseStringSliceJSON(sess.KeyConclusionsJSON)
			baseObj.KeyConclusions = &oldKC
		} else {
			diffPreview = fmt.Sprintf("summary: %s -> %s", oldSummary, newSummary)
		}
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_summary payload: %w", err)
		}
		baseSnapshot, err = json.Marshal(baseObj)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_summary base snapshot: %w", err)
		}

	case "update_kind":
		var raw struct {
			Kind jsontext.Value `json:"kind"`
		}
		if err := json.Unmarshal(rawPayload, &raw, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_kind payload: %v", err)
		}
		var p updateKindPayload
		if err := unmarshalRequiredString(raw.Kind, "kind", &p.Kind); err != nil {
			return ProposeEditOutput{}, err
		}
		p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
		if !db.IsValidSessionKind(p.Kind) {
			return ProposeEditOutput{}, validationErrorf("invalid kind %q (expected meeting, conversation, voice_note, or media_or_noise)", p.Kind)
		}
		oldKind := cmp.Or(strings.TrimSpace(sess.Kind), db.SessionKindMeeting)
		diffPreview = fmt.Sprintf("kind: %s -> %s", oldKind, p.Kind)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_kind payload: %w", err)
		}
		baseSnapshot, err = json.Marshal(updateKindBase{Kind: sess.Kind})
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_kind base snapshot: %w", err)
		}

	case "update_tags":
		var raw struct {
			Tags jsontext.Value `json:"tags"`
		}
		if err := json.Unmarshal(rawPayload, &raw, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_tags payload: %v", err)
		}
		if len(raw.Tags) == 0 {
			return ProposeEditOutput{}, validationErrorf("tags is required")
		}
		if raw.Tags.Kind() != '[' {
			return ProposeEditOutput{}, validationErrorf("tags must be an array of strings")
		}
		var rawElems []jsontext.Value
		if err := json.Unmarshal(raw.Tags, &rawElems); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid tags array: %v", err)
		}
		cleaned := make([]string, 0, len(rawElems))
		for i, elem := range rawElems {
			if elem.Kind() != '"' {
				return ProposeEditOutput{}, validationErrorf("tags[%d] must be a string", i)
			}
			var item string
			if err := json.Unmarshal(elem, &item); err != nil {
				return ProposeEditOutput{}, validationErrorf("invalid tags[%d]: %v", i, err)
			}
			tag := strings.TrimSpace(item)
			if tag == "" {
				return ProposeEditOutput{}, validationErrorf("tags[%d] must not be empty", i)
			}
			if !slices.Contains(cleaned, tag) {
				cleaned = append(cleaned, tag)
			}
		}
		p := updateTagsPayload{Tags: cleaned}
		oldTags := parseNormalizedTagsJSON(sess.TagsJSON)
		diffPreview = fmt.Sprintf("tags: [%s] -> [%s]", strings.Join(oldTags, ", "), strings.Join(p.Tags, ", "))
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_tags payload: %w", err)
		}
		baseSnapshot, err = json.Marshal(updateTagsBase{Tags: oldTags})
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_tags base snapshot: %w", err)
		}

	default:
		return ProposeEditOutput{}, validationErrorf("invalid edit_type %q (expected rename_speaker, update_title, update_summary, update_kind, or update_tags)", editType)
	}

	draftID := uuid.NewV7().String()
	nowStr := db.FormatTimestamp(s.now())

	canonicalStr := string(canonicalPayload)
	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, payload_json
			FROM edit_drafts
			WHERE session_id = ? AND edit_type = ? AND status = 'pending_review'
			ORDER BY created_at ASC, id ASC
		`, sessionID, editType)
		if err != nil {
			return fmt.Errorf("check duplicate pending draft: %w", err)
		}
		var existingID string
		for rows.Next() {
			var id, payloadJSON string
			if err := rows.Scan(&id, &payloadJSON); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan pending draft for dedup: %w", err)
			}
			if payloadJSON == canonicalStr || canonicalizeStoredDraftPayload(editType, payloadJSON) == canonicalStr {
				existingID = id
				break
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate pending drafts for dedup: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close pending drafts for dedup: %w", err)
		}
		if existingID != "" {
			return fmt.Errorf("duplicate pending %s draft %q already exists for session %q: %w", editType, existingID, sessionID, ErrConflict)
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (
				id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at
			) VALUES (?, ?, ?, ?, ?, ?, 'pending_review', 'external', ?, ?)
		`, draftID, sessionID, editType, canonicalStr, diffPreview, reason, string(baseSnapshot), nowStr)
		if err != nil {
			return fmt.Errorf("insert edit draft: %w", err)
		}
		if editType == "rename_speaker" {
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, s.voiceprintModelID(), nowStr); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return ProposeEditOutput{}, err
	}

	return ProposeEditOutput{
		DraftID:     draftID,
		DiffPreview: diffPreview,
		Status:      "pending_review",
	}, nil
}

func canonicalizeStoredDraftPayload(editType, raw string) string {
	switch editType {
	case "rename_speaker":
		var p renameSpeakerPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return ""
		}
		p.SpeakerLabel = strings.TrimSpace(p.SpeakerLabel)
		p.DisplayName = strings.TrimSpace(p.DisplayName)
		b, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		return string(b)
	case "update_title":
		var p updateTitlePayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return ""
		}
		p.Title = strings.TrimSpace(p.Title)
		b, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		return string(b)
	case "update_summary":
		var p updateSummaryPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return ""
		}
		p.Summary = strings.TrimSpace(p.Summary)
		if p.KeyConclusions != nil {
			kc := make([]string, len(*p.KeyConclusions))
			for i, item := range *p.KeyConclusions {
				kc[i] = strings.TrimSpace(item)
			}
			p.KeyConclusions = &kc
		}
		b, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		return string(b)
	case "update_kind":
		var p updateKindPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return ""
		}
		p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
		b, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		return string(b)
	case "update_tags":
		var p updateTagsPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return ""
		}
		cleaned := make([]string, 0, len(p.Tags))
		for _, item := range p.Tags {
			if tag := strings.TrimSpace(item); tag != "" && !slices.Contains(cleaned, tag) {
				cleaned = append(cleaned, tag)
			}
		}
		p.Tags = cleaned
		b, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		return string(b)
	default:
		return ""
	}
}

func (s *Service) ListDrafts(ctx context.Context, in ListDraftsInput) ([]EditDraftItem, error) {
	status := strings.TrimSpace(in.Status)
	if status != "" && status != "pending_review" && status != "approved" && status != "rejected" {
		return nil, validationErrorf("invalid status %q (expected pending_review, approved, or rejected)", status)
	}
	if in.Limit < 0 {
		return nil, validationErrorf("limit must be >= 0")
	}

	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`
		SELECT d.id, d.session_id, COALESCE(s.title, ''), d.edit_type, d.payload_json, d.diff_preview, d.reason, d.status, d.source, d.created_at, d.reviewed_at
		FROM edit_drafts d
		LEFT JOIN sessions s ON s.id = d.session_id
		WHERE 1 = 1
	`)
	if sessID := strings.TrimSpace(in.SessionID); sessID != "" {
		sqlBuf.WriteString(` AND d.session_id = ?`)
		args = append(args, sessID)
	}
	if status != "" {
		sqlBuf.WriteString(` AND d.status = ?`)
		args = append(args, status)
	}
	sqlBuf.WriteString(` ORDER BY d.created_at DESC, d.id DESC`)
	if in.Limit > 0 {
		sqlBuf.WriteString(` LIMIT ?`)
		args = append(args, min(in.Limit, MaxDraftsLimit))
	}

	rows, err := s.store.Reader().QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list edit drafts: %w", err)
	}
	defer rows.Close()

	out := []EditDraftItem{}
	for rows.Next() {
		var (
			item       EditDraftItem
			reviewedAt sql.NullString
		)
		if err := rows.Scan(
			&item.DraftID, &item.SessionID, &item.SessionTitle, &item.EditType, &item.PayloadJSON, &item.DiffPreview,
			&item.Reason, &item.Status, &item.Source, &item.CreatedAt, &reviewedAt,
		); err != nil {
			return nil, fmt.Errorf("scan edit draft: %w", err)
		}
		if reviewedAt.Valid {
			item.ReviewedAt = reviewedAt.String
		}
		populateDraftVoiceprintMeta(&item)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate edit drafts: %w", err)
	}
	return out, nil
}

func (s *Service) CountDrafts(ctx context.Context, sessionID, status string) (int, error) {
	status = strings.TrimSpace(status)
	if status != "" && status != "pending_review" && status != "approved" && status != "rejected" {
		return 0, validationErrorf("invalid status %q (expected pending_review, approved, or rejected)", status)
	}
	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`SELECT COUNT(*) FROM edit_drafts WHERE 1 = 1`)
	if sessID := strings.TrimSpace(sessionID); sessID != "" {
		sqlBuf.WriteString(` AND session_id = ?`)
		args = append(args, sessID)
	}
	if status != "" {
		sqlBuf.WriteString(` AND status = ?`)
		args = append(args, status)
	}
	var count int
	if err := s.store.Reader().QueryRowContext(ctx, sqlBuf.String(), args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count edit drafts: %w", err)
	}
	return count, nil
}

func (s *Service) ApproveDraft(ctx context.Context, draftID string) (EditDraftItem, error) {
	return s.ApproveDraftForSession(ctx, draftID, "")
}

func (s *Service) ApproveDraftForSession(ctx context.Context, draftID, expectedSessionID string) (EditDraftItem, error) {
	draftID = strings.TrimSpace(draftID)
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if draftID == "" {
		return EditDraftItem{}, validationErrorf("draft_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var approved EditDraftItem

	err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		loaded, err := loadDraftTx(ctx, tx, draftID)
		if err != nil {
			return err
		}
		d := loaded.item
		if expectedSessionID != "" && d.SessionID != expectedSessionID {
			return fmt.Errorf("draft %q belongs to session %q, not %q: %w", draftID, d.SessionID, expectedSessionID, ErrConflict)
		}
		if d.Status != "pending_review" {
			return fmt.Errorf("draft %q is already %s: %w", draftID, d.Status, ErrConflict)
		}

		var (
			retroCreated      int
			recomputeSelfPart bool
			recomputeVPModel  string
		)
		switch d.EditType {
		case "rename_speaker":
			var p voiceprint.RenameSpeakerDraftPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode rename_speaker payload: %w", err)
			}
			p.SpeakerLabel = strings.TrimSpace(p.SpeakerLabel)
			p.DisplayName = strings.TrimSpace(p.DisplayName)
			p.SpeakerID = strings.TrimSpace(p.SpeakerID)
			if p.SpeakerLabel == "" || p.SpeakerLabel == stats.SelfSpeakerLabel || (p.DisplayName == "" && p.SpeakerID == "") {
				return validationErrorf("invalid rename_speaker draft payload")
			}

			inSessionSpeakers, inSegments, currentDisplay, err := lookupSessionSpeakerTx(ctx, tx, d.SessionID, p.SpeakerLabel)
			if err != nil {
				return err
			}
			if !inSessionSpeakers && !inSegments {
				return fmt.Errorf("speaker_label %q no longer exists in session %q: %w", p.SpeakerLabel, d.SessionID, ErrConflict)
			}
			if loaded.baseSnapshot != "" {
				var base renameSpeakerBase
				if err := json.Unmarshal([]byte(loaded.baseSnapshot), &base); err == nil {
					if currentDisplay != base.DisplayName {
						return fmt.Errorf("speaker %q in session %q changed since draft %q was proposed: %w", p.SpeakerLabel, d.SessionID, draftID, ErrConflict)
					}
				}
			}

			var (
				speakerID   string
				displayName = p.DisplayName
			)
			if p.SpeakerID != "" {
				var spkName string
				err := tx.QueryRowContext(ctx, `SELECT display_name FROM speakers WHERE id = ?`, p.SpeakerID).Scan(&spkName)
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("speaker %q referenced by draft %q no longer exists: %w", p.SpeakerID, draftID, ErrConflict)
				}
				if err != nil {
					return fmt.Errorf("lookup speaker %q: %w", p.SpeakerID, err)
				}
				spkName = strings.TrimSpace(spkName)
				if p.DisplayName != "" && spkName != p.DisplayName {
					return fmt.Errorf("speaker %q display_name changed from %q to %q since draft %q was proposed: %w", p.SpeakerID, p.DisplayName, spkName, draftID, ErrConflict)
				}
				speakerID = p.SpeakerID
				displayName = cmp.Or(spkName, displayName)
			}
			if speakerID == "" {
				var err error
				speakerID, displayName, _, err = resolveOrUpsertSpeakerByNameTx(ctx, tx, displayName, nowStr)
				if err != nil {
					return err
				}
			}
			if inSessionSpeakers {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_speakers
					SET speaker_id = ?, display_name = ?,
					    resolution_source = 'manual', confidence = 1.0, confirmed_at = ?, updated_at = ?
					WHERE session_id = ? AND speaker_label = ?
				`, speakerID, displayName, nowStr, nowStr, d.SessionID, p.SpeakerLabel); err != nil {
					return fmt.Errorf("apply rename_speaker draft: %w", err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO session_speakers (
						session_id, speaker_label, speaker_id, display_name,
						talk_duration_ms, turn_count, talk_ratio,
						resolution_source, confidence, confirmed_at, updated_at
					) VALUES (?, ?, ?, ?, 0, 0, 0, 'manual', 1.0, ?, ?)
				`, d.SessionID, p.SpeakerLabel, speakerID, displayName, nowStr, nowStr); err != nil {
					return fmt.Errorf("apply rename_speaker draft: %w", err)
				}
			}

			if err := db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, d.SessionID, p.SpeakerLabel, currentDisplay, displayName); err != nil {
				return err
			}
			if err := cleanupPendingRenameDraftsForSpeakerTx(ctx, tx, d.SessionID, p.SpeakerLabel, draftID); err != nil {
				return err
			}

			if err := db.DemoteConflictingSpeakerEmbeddingsTx(ctx, tx, d.SessionID, p.SpeakerLabel, speakerID); err != nil {
				return err
			}

			vpSnap := s.voiceprintSnapshot()
			if vpSnap.enabled && vpSnap.modelID != "" {
				promotedModels, err := db.PromoteSpeakerEmbeddingTx(ctx, tx, d.SessionID, p.SpeakerLabel, speakerID, vpSnap.modelID, vpSnap.maxSamplesPerSpeaker())
				if err != nil {
					return err
				}
				if len(promotedModels) > 0 {
					retroCreated, err = voiceprint.RunRetroactiveMatchTx(ctx, tx, vpSnap.modelID, vpSnap.cfg.Thresholds, nowStr)
					if err != nil {
						return err
					}
				}
			}
			recomputeSelfPart = true
			recomputeVPModel = vpSnap.modelID

		case "update_title":
			var p updateTitlePayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_title payload: %w", err)
			}
			newTitle := strings.TrimSpace(p.Title)
			if newTitle == "" {
				return validationErrorf("invalid update_title draft payload")
			}
			var curTitle string
			if err := tx.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ?`, d.SessionID).Scan(&curTitle); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("session %q: %w", d.SessionID, ErrNotFound)
				}
				return fmt.Errorf("load session title for stale check: %w", err)
			}
			if loaded.baseSnapshot != "" {
				var base updateTitleBase
				if err := json.Unmarshal([]byte(loaded.baseSnapshot), &base); err == nil {
					if curTitle != base.Title {
						return fmt.Errorf("session %q title changed since draft %q was proposed: %w", d.SessionID, draftID, ErrConflict)
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?
			`, newTitle, nowStr, d.SessionID); err != nil {
				return fmt.Errorf("apply update_title draft: %w", err)
			}
			if err := recordManualHotwordDiffTx(ctx, tx, d.SessionID, curTitle, newTitle, nowStr); err != nil {
				return err
			}

		case "update_summary":
			var p updateSummaryPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_summary payload: %w", err)
			}
			newSummary := strings.TrimSpace(p.Summary)
			if newSummary == "" {
				return validationErrorf("invalid update_summary draft payload")
			}
			var curSummary, curKCJSON string
			if err := tx.QueryRowContext(ctx, `SELECT summary, key_conclusions_json FROM sessions WHERE id = ?`, d.SessionID).Scan(&curSummary, &curKCJSON); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("session %q: %w", d.SessionID, ErrNotFound)
				}
				return fmt.Errorf("load session summary for stale check: %w", err)
			}
			if loaded.baseSnapshot != "" {
				var base updateSummaryBase
				if err := json.Unmarshal([]byte(loaded.baseSnapshot), &base); err == nil {
					if curSummary != base.Summary {
						return fmt.Errorf("session %q summary changed since draft %q was proposed: %w", d.SessionID, draftID, ErrConflict)
					}
					if base.KeyConclusions != nil && !slices.Equal(parseStringSliceJSON(curKCJSON), *base.KeyConclusions) {
						return fmt.Errorf("session %q key_conclusions changed since draft %q was proposed: %w", d.SessionID, draftID, ErrConflict)
					}
				}
			}
			if p.KeyConclusions != nil {
				kc := *p.KeyConclusions
				if kc == nil {
					kc = []string{}
				}
				kcBytes, err := json.Marshal(kc)
				if err != nil {
					return fmt.Errorf("marshal key_conclusions: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET summary = ?, key_conclusions_json = ?, updated_at = ? WHERE id = ?
				`, newSummary, string(kcBytes), nowStr, d.SessionID); err != nil {
					return fmt.Errorf("apply update_summary draft with conclusions: %w", err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET summary = ?, updated_at = ? WHERE id = ?
				`, newSummary, nowStr, d.SessionID); err != nil {
					return fmt.Errorf("apply update_summary draft: %w", err)
				}
			}
			if err := recordManualHotwordDiffTx(ctx, tx, d.SessionID, curSummary, newSummary, nowStr); err != nil {
				return err
			}

		case "update_kind":
			var p updateKindPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_kind payload: %w", err)
			}
			p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
			if !db.IsValidSessionKind(p.Kind) {
				return validationErrorf("invalid update_kind draft payload")
			}
			var hasActiveJob bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM jobs
					WHERE session_id = ?
					  AND job_type != 'voiceprint'
					  AND status IN ('queued', 'processing')
				)
			`, d.SessionID).Scan(&hasActiveJob); err != nil {
				return fmt.Errorf("check active jobs for update_kind draft: %w", err)
			}
			if hasActiveJob {
				return fmt.Errorf("session %q has an active processing job; wait for processing to finish before approving kind update: %w", d.SessionID, ErrConflict)
			}
			var (
				curKind        string
				sessStatus     string
				primaryAssetID sql.NullString
			)
			if err := tx.QueryRowContext(ctx, `SELECT kind, status, primary_asset_id FROM sessions WHERE id = ?`, d.SessionID).Scan(&curKind, &sessStatus, &primaryAssetID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("session %q: %w", d.SessionID, ErrNotFound)
				}
				return fmt.Errorf("load session kind for stale check: %w", err)
			}
			if loaded.baseSnapshot != "" {
				var base updateKindBase
				if err := json.Unmarshal([]byte(loaded.baseSnapshot), &base); err == nil {
					if curKind != base.Kind {
						return fmt.Errorf("session %q kind changed since draft %q was proposed: %w", d.SessionID, draftID, ErrConflict)
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET kind = ?,
				    duplicate_of_session_id = CASE WHEN ? = ? THEN '' ELSE duplicate_of_session_id END,
				    updated_at = ?
				WHERE id = ?
			`, p.Kind, p.Kind, db.SessionKindMediaOrNoise, nowStr, d.SessionID); err != nil {
				return fmt.Errorf("apply update_kind draft: %w", err)
			}
			if err := db.ReconcileSessionDuplicatesTx(ctx, tx, d.SessionID, nowStr); err != nil {
				return fmt.Errorf("reconcile duplicates after update_kind draft: %w", err)
			}
			if curKind == db.SessionKindMediaOrNoise && p.Kind != db.SessionKindMediaOrNoise && sessStatus == "done" && s.voiceprintEnabled() {
				if _, _, err := db.EnqueueVoiceprintJobTx(ctx, tx, d.SessionID, primaryAssetID.String, "queued", nowStr); err != nil {
					return fmt.Errorf("enqueue voiceprint job after kind rescue: %w", err)
				}
			}

		case "update_tags":
			var p updateTagsPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_tags payload: %w", err)
			}
			cleaned := make([]string, 0, len(p.Tags))
			for _, rawTag := range p.Tags {
				if tag := strings.TrimSpace(rawTag); tag != "" && !slices.Contains(cleaned, tag) {
					cleaned = append(cleaned, tag)
				}
			}
			if loaded.baseSnapshot != "" {
				var curTagsJSON string
				if err := tx.QueryRowContext(ctx, `SELECT tags_json FROM sessions WHERE id = ?`, d.SessionID).Scan(&curTagsJSON); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("session %q: %w", d.SessionID, ErrNotFound)
					}
					return fmt.Errorf("load session tags for stale check: %w", err)
				}
				var base updateTagsBase
				if err := json.Unmarshal([]byte(loaded.baseSnapshot), &base); err == nil {
					if !slices.Equal(parseNormalizedTagsJSON(curTagsJSON), base.Tags) {
						return fmt.Errorf("session %q tags changed since draft %q was proposed: %w", d.SessionID, draftID, ErrConflict)
					}
				}
			}
			tagsBytes, err := json.Marshal(cleaned)
			if err != nil {
				return fmt.Errorf("marshal tags for update_tags draft: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET tags_json = ?, updated_at = ? WHERE id = ?
			`, string(tagsBytes), nowStr, d.SessionID); err != nil {
				return fmt.Errorf("apply update_tags draft: %w", err)
			}

		default:
			return validationErrorf("unsupported edit_type %q", d.EditType)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE edit_drafts SET status = 'approved', reviewed_at = ? WHERE id = ?
		`, nowStr, draftID); err != nil {
			return fmt.Errorf("mark draft approved: %w", err)
		}
		if recomputeSelfPart {
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, d.SessionID, recomputeVPModel, nowStr); err != nil {
				return err
			}
			if _, err := db.RestoreFoldedMonoSessionsWithoutSelfGalleryTx(ctx, tx); err != nil {
				return err
			}
		}

		d.Status = "approved"
		d.ReviewedAt = nowStr
		d.RetroactiveDraftsCreated = retroCreated
		populateDraftVoiceprintMeta(&d)
		approved = d
		return nil
	})
	if err != nil {
		return EditDraftItem{}, err
	}
	return approved, nil
}

func (s *Service) RejectDraft(ctx context.Context, draftID string) (EditDraftItem, error) {
	return s.RejectDraftForSession(ctx, draftID, "")
}

func (s *Service) RejectDraftForSession(ctx context.Context, draftID, expectedSessionID string) (EditDraftItem, error) {
	draftID = strings.TrimSpace(draftID)
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if draftID == "" {
		return EditDraftItem{}, validationErrorf("draft_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var rejected EditDraftItem

	err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		loaded, err := loadDraftTx(ctx, tx, draftID)
		if err != nil {
			return err
		}
		d := loaded.item
		if expectedSessionID != "" && d.SessionID != expectedSessionID {
			return fmt.Errorf("draft %q belongs to session %q, not %q: %w", draftID, d.SessionID, expectedSessionID, ErrConflict)
		}
		if d.Status != "pending_review" {
			return fmt.Errorf("draft %q is already %s: %w", draftID, d.Status, ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE edit_drafts SET status = 'rejected', reviewed_at = ? WHERE id = ?
		`, nowStr, draftID); err != nil {
			return fmt.Errorf("mark draft rejected: %w", err)
		}
		if d.EditType == "rename_speaker" {
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, d.SessionID, s.voiceprintModelID(), nowStr); err != nil {
				return err
			}
		}
		d.Status = "rejected"
		d.ReviewedAt = nowStr
		populateDraftVoiceprintMeta(&d)
		rejected = d
		return nil
	})
	if err != nil {
		return EditDraftItem{}, err
	}
	return rejected, nil
}

type loadedDraft struct {
	item         EditDraftItem
	baseSnapshot string
}

func loadDraftTx(ctx context.Context, tx *sql.Tx, draftID string) (loadedDraft, error) {
	var (
		out        loadedDraft
		reviewedAt sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at, reviewed_at
		FROM edit_drafts
		WHERE id = ?
	`, draftID).Scan(
		&out.item.DraftID, &out.item.SessionID, &out.item.EditType, &out.item.PayloadJSON, &out.item.DiffPreview,
		&out.item.Reason, &out.item.Status, &out.item.Source, &out.baseSnapshot, &out.item.CreatedAt, &reviewedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return loadedDraft{}, fmt.Errorf("draft %q: %w", draftID, ErrNotFound)
	}
	if err != nil {
		return loadedDraft{}, fmt.Errorf("load draft %q: %w", draftID, err)
	}
	if reviewedAt.Valid {
		out.item.ReviewedAt = reviewedAt.String
	}
	return out, nil
}

func lookupSessionSpeakerTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel string) (inSessionSpeakers, inSegments bool, displayName string, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT display_name FROM session_speakers WHERE session_id = ? AND speaker_label = ?
	`, sessionID, speakerLabel).Scan(&displayName)
	if err == nil {
		return true, true, displayName, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, false, "", fmt.Errorf("lookup session speaker: %w", err)
	}
	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM transcript_segments WHERE session_id = ? AND speaker_label = ?)
	`, sessionID, speakerLabel).Scan(&inSegments)
	if err != nil {
		return false, false, "", fmt.Errorf("lookup transcript speaker: %w", err)
	}
	return false, inSegments, "", nil
}

func unmarshalRequiredString(raw jsontext.Value, field string, dst *string) error {
	if len(raw) == 0 {
		return validationErrorf("%s is required", field)
	}
	if raw.Kind() != '"' {
		return validationErrorf("%s must be a string", field)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return validationErrorf("invalid %s: %v", field, err)
	}
	return nil
}

// resolveOrUpsertSpeakerByNameTx resolves displayName against the canonical self speaker
// first (supporting custom renamed self names as well as "我"/"[我]"), then existing
// non-self speakers, creating a new non-self speaker only when no match exists.
func resolveOrUpsertSpeakerByNameTx(ctx context.Context, tx *sql.Tx, displayName, nowStr string) (speakerID string, finalName string, isSelf bool, err error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == stats.SelfDisplayName || displayName == stats.SelfSpeakerLabel {
		selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return "", "", false, err
		}
		return selfSpk.ID, selfSpk.DisplayName, true, nil
	}

	var (
		selfID   string
		selfName string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT id, display_name FROM speakers WHERE is_self = 1 ORDER BY created_at ASC, id ASC LIMIT 1
	`).Scan(&selfID, &selfName)
	if err == nil && strings.TrimSpace(selfName) == displayName {
		if _, updErr := tx.ExecContext(ctx, `UPDATE speakers SET updated_at = ? WHERE id = ?`, nowStr, selfID); updErr != nil {
			return "", "", false, fmt.Errorf("touch self speaker %s: %w", selfID, updErr)
		}
		return selfID, strings.TrimSpace(selfName), true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", false, fmt.Errorf("lookup canonical self speaker: %w", err)
	}

	id, err := upsertSpeakerTx(ctx, tx, displayName, nowStr)
	if err != nil {
		return "", "", false, err
	}
	return id, displayName, false, nil
}

func cleanupPendingRenameDraftsForSpeakerTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, excludeDraftID string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, payload_json
		FROM edit_drafts
		WHERE session_id = ?
		  AND edit_type = 'rename_speaker'
		  AND status = 'pending_review'
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query pending rename drafts for cleanup (%s/%s): %w", sessionID, speakerLabel, err)
	}
	var toDelete []string
	for rows.Next() {
		var id, payloadJSON string
		if err := rows.Scan(&id, &payloadJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan pending rename draft for cleanup: %w", err)
		}
		if excludeDraftID != "" && id == excludeDraftID {
			continue
		}
		var p voiceprint.RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err == nil && strings.TrimSpace(p.SpeakerLabel) == speakerLabel {
			toDelete = append(toDelete, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range toDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, id); err != nil {
			return fmt.Errorf("delete stale pending rename draft %s: %w", id, err)
		}
	}
	return nil
}

func upsertSpeakerTx(ctx context.Context, tx *sql.Tx, displayName, nowStr string) (string, error) {
	var existingID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM speakers WHERE display_name = ? AND is_self = 0 ORDER BY created_at ASC LIMIT 1
	`, displayName).Scan(&existingID)
	if err == nil {
		if _, updErr := tx.ExecContext(ctx, `UPDATE speakers SET updated_at = ? WHERE id = ?`, nowStr, existingID); updErr != nil {
			return "", fmt.Errorf("touch speaker %s: %w", existingID, updErr)
		}
		return existingID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("lookup speaker %q: %w", displayName, err)
	}

	speakerID := uuid.NewV7().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES (?, ?, 0, '', ?, ?)
	`, speakerID, displayName, nowStr, nowStr); err != nil {
		return "", fmt.Errorf("insert speaker %q: %w", displayName, err)
	}
	return speakerID, nil
}

func (s *Service) lookupSessionSpeakerLabel(ctx context.Context, sessionID, speakerLabel string) (bool, string, error) {
	var displayName string
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT display_name FROM session_speakers WHERE session_id = ? AND speaker_label = ?
	`, sessionID, speakerLabel).Scan(&displayName)
	if err == nil {
		return true, displayName, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", fmt.Errorf("lookup session speaker: %w", err)
	}

	var exists bool
	if err := s.store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM transcript_segments WHERE session_id = ? AND speaker_label = ?)
	`, sessionID, speakerLabel).Scan(&exists); err != nil {
		return false, "", fmt.Errorf("lookup transcript speaker: %w", err)
	}
	return exists, "", nil
}

func parseTimestampArg(name, raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, validationErrorf("invalid %s timestamp (expected RFC 3339): %v", name, err)
	}
	return t.UTC(), nil
}

func ComputeWallClockRFC3339(sessionStartedAt string, offsetMs int64) string {
	return db.ComputeWallClockRFC3339(sessionStartedAt, offsetMs)
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func parseTimezoneLocation(raw string) (*time.Location, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "UTC") || strings.EqualFold(trimmed, "Z") {
		return time.UTC, nil
	}
	if len(trimmed) == 6 && (trimmed[0] == '+' || trimmed[0] == '-') && trimmed[3] == ':' {
		if !isASCIIDigit(trimmed[1]) || !isASCIIDigit(trimmed[2]) || !isASCIIDigit(trimmed[4]) || !isASCIIDigit(trimmed[5]) {
			return nil, validationErrorf("invalid timezone %q (expected IANA name or ±HH:MM)", raw)
		}
		hh := int(trimmed[1]-'0')*10 + int(trimmed[2]-'0')
		mm := int(trimmed[4]-'0')*10 + int(trimmed[5]-'0')
		if hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return nil, validationErrorf("invalid timezone %q (expected IANA name or ±HH:MM)", raw)
		}
		sign := 1
		if trimmed[0] == '-' {
			sign = -1
		}
		return time.FixedZone(trimmed, sign*(hh*3600+mm*60)), nil
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, validationErrorf("invalid timezone %q: %v", raw, err)
	}
	return loc, nil
}

func startOfLocalDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	t := time.Date(year, month, day, 0, 0, 0, 0, loc)
	if y, m, d := t.Date(); y == year && m == month && d == day {
		return t
	}
	lo := t.UnixNano()
	hi := time.Date(year, month, day, 12, 0, 0, 0, loc).UnixNano()
	for lo < hi {
		mid := lo + (hi-lo)/2
		mt := time.Unix(0, mid).In(loc)
		my, mm, md := mt.Date()
		if my > year || (my == year && (mm > month || (mm == month && md >= day))) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return time.Unix(0, lo).In(loc)
}

func resolveDayWindow(dateStr, tzStr string) (time.Time, time.Time, error) {
	return resolveDayWindowInLocation(dateStr, tzStr, time.UTC)
}

func resolveDayWindowInLocation(dateStr, tzStr string, defaultLoc *time.Location) (time.Time, time.Time, error) {
	trimmed := strings.TrimSpace(dateStr)
	if len(trimmed) != 10 {
		return time.Time{}, time.Time{}, validationErrorf("invalid date %q (expected YYYY-MM-DD)", dateStr)
	}
	var (
		loc *time.Location
		err error
	)
	if strings.TrimSpace(tzStr) == "" && defaultLoc != nil {
		loc = defaultLoc
	} else {
		loc, err = parseTimezoneLocation(tzStr)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	d, err := time.ParseInLocation("2006-01-02", trimmed, time.UTC)
	if err != nil {
		return time.Time{}, time.Time{}, validationErrorf("invalid date %q (expected YYYY-MM-DD)", dateStr)
	}
	dayStart := startOfLocalDay(d.Year(), d.Month(), d.Day(), loc)
	nextDate := d.AddDate(0, 0, 1)
	nextDayStart := startOfLocalDay(nextDate.Year(), nextDate.Month(), nextDate.Day(), loc)
	return dayStart.UTC(), nextDayStart.UTC(), nil
}

func parseNormalizedTagsJSON(raw string) []string {
	tags := parseStringSliceJSON(raw)
	if len(tags) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		t := strings.TrimSpace(tag)
		if t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func parseStringSliceJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

type HotwordItem struct {
	Term      string `json:"term"`
	CreatedAt string `json:"created_at"`
}

type AddHotwordsOutput struct {
	Added    int           `json:"added"`
	Total    int           `json:"total"`
	Hotwords []HotwordItem `json:"hotwords"`
}

type DeleteHotwordsOutput struct {
	Deleted  int           `json:"deleted"`
	Total    int           `json:"total"`
	Hotwords []HotwordItem `json:"hotwords"`
}

func toHotwordItems(rows []db.Hotword) []HotwordItem {
	out := make([]HotwordItem, len(rows))
	for i, hw := range rows {
		out[i] = HotwordItem{
			Term:      hw.Term,
			CreatedAt: hw.CreatedAt,
		}
	}
	return out
}

type ManageHotwordsInput struct {
	Add    []string `json:"add,omitempty" jsonschema:"Optional personal ASR hotwords to add (trimmed and deduplicated)"`
	Delete []string `json:"delete,omitempty" jsonschema:"Optional personal ASR hotwords to delete (trimmed and deduplicated)"`
}

type ManageHotwordsOutput struct {
	Added    int           `json:"added"`
	Deleted  int           `json:"deleted"`
	Total    int           `json:"total"`
	Hotwords []HotwordItem `json:"hotwords"`
}

func (s *Service) ManageHotwords(ctx context.Context, in ManageHotwordsInput) (ManageHotwordsOutput, error) {
	added, deleted, rows, err := s.store.ManageHotwords(ctx, in.Add, in.Delete, s.now())
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return ManageHotwordsOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return ManageHotwordsOutput{}, fmt.Errorf("manage hotwords: %w", err)
	}
	items := toHotwordItems(rows)
	return ManageHotwordsOutput{
		Added:    added,
		Deleted:  deleted,
		Total:    len(items),
		Hotwords: items,
	}, nil
}

func (s *Service) ListHotwords(ctx context.Context) ([]HotwordItem, error) {
	rows, err := s.store.ListHotwords(ctx)
	if err != nil {
		return nil, fmt.Errorf("list hotwords: %w", err)
	}
	return toHotwordItems(rows), nil
}

func (s *Service) AddHotwords(ctx context.Context, terms []string) (AddHotwordsOutput, error) {
	if len(terms) == 0 {
		return AddHotwordsOutput{}, validationErrorf("at least one hotword term is required")
	}
	added, rows, err := s.store.AddHotwords(ctx, terms, s.now())
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return AddHotwordsOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return AddHotwordsOutput{}, fmt.Errorf("add hotwords: %w", err)
	}
	items := toHotwordItems(rows)
	return AddHotwordsOutput{
		Added:    added,
		Total:    len(items),
		Hotwords: items,
	}, nil
}

func (s *Service) DeleteHotwords(ctx context.Context, terms []string) (DeleteHotwordsOutput, error) {
	if len(terms) == 0 {
		return DeleteHotwordsOutput{}, validationErrorf("at least one hotword term is required")
	}
	deleted, rows, err := s.store.DeleteHotwords(ctx, terms)
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return DeleteHotwordsOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return DeleteHotwordsOutput{}, fmt.Errorf("delete hotwords: %w", err)
	}
	items := toHotwordItems(rows)
	return DeleteHotwordsOutput{
		Deleted:  deleted,
		Total:    len(items),
		Hotwords: items,
	}, nil
}

func (s *Service) ListHotwordSuggestions(ctx context.Context) ([]db.HotwordSuggestion, error) {
	items, err := s.store.ListHotwordSuggestions(ctx, db.DefaultHotwordSuggestionMinSessions, db.DefaultHotwordSuggestionsLimit)
	if err != nil {
		return nil, fmt.Errorf("list hotword suggestions: %w", err)
	}
	return items, nil
}

func (s *Service) DismissHotwordSuggestion(ctx context.Context, term string) error {
	if err := s.store.DismissHotwordSuggestion(ctx, term, s.now()); err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return &ValidationError{Msg: valErr.Msg}
		}
		return fmt.Errorf("dismiss hotword suggestion: %w", err)
	}
	return nil
}
