package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
	"github.com/robfig/cron/v3"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	MinRetentionOlderThanDays   = 1
	DefaultRetentionSampleLimit = 20
	MaxRetentionSampleLimit     = 100
	maxRetentionRuleNameRunes   = 120
	maxRetentionExprBytes       = 1024
	maxRetentionExprNodes       = 128
	maxRetentionPriority        = 9999
	defaultRetentionPriority    = 100
)

// retentionCronParser accepts strictly standard 5-field cron expressions
// (minute hour dom month dow); descriptors and CRON_TZ overrides are rejected
// so execution always follows the server's configured timezone.
var retentionCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// allowedRetentionExprBuiltins restricts expr-lang/expr to a small pure,
// bounded allowlist (excluding repeat/fromJSON/toJSON/now/get/type, etc.).
var allowedRetentionExprBuiltins = []string{
	"all", "none", "any", "one", "count",
	"len", "abs", "ceil", "floor", "round", "min", "max",
	"lower", "upper", "trim", "trimPrefix", "trimSuffix", "hasPrefix", "hasSuffix",
	"int", "float", "string",
}

// RetentionExprEnv defines the read-only sandbox context exposed to expr-lang/expr rules.
type RetentionExprEnv struct {
	AgeDays          float64  `expr:"age_days"`
	Kind             string   `expr:"kind"`
	SourceType       string   `expr:"source_type"`
	DurationMin      float64  `expr:"duration_min"`
	SelfTalkSec      float64  `expr:"self_talk_sec"`
	SelfParticipated bool     `expr:"self_participated"`
	Tags             []string `expr:"tags"`
	HasPendingDrafts bool     `expr:"has_pending_drafts"`
	AudioSizeMB      float64  `expr:"audio_size_mb"`
}

type RetentionConfigView struct {
	Enabled             bool   `json:"enabled"`
	CronExpr            string `json:"cron_expr"`
	Timezone            string `json:"timezone"`
	NextRunAt           string `json:"next_run_at,omitempty"`
	LastRunAt           string `json:"last_run_at,omitempty"`
	LastRunTrigger      string `json:"last_run_trigger,omitempty"`
	LastRunSessions     int    `json:"last_run_sessions,omitzero"`
	LastRunFilesDeleted int    `json:"last_run_files_deleted,omitzero"`
	LastRunBytesFreed   int64  `json:"last_run_bytes_freed,omitzero"`
	LastRunFilesSkipped int    `json:"last_run_files_skipped,omitzero"`
	LastRunError        string `json:"last_run_error,omitempty"`
}

type RetentionStateOutput struct {
	Config       RetentionConfigView `json:"config"`
	Rules        []db.RetentionRule  `json:"rules"`
	ProtectedTag string              `json:"protected_tag"`
	SavedRule    *db.RetentionRule   `json:"saved_rule,omitempty"`
}

type RetentionRuleInput struct {
	ID                      string   `json:"id,omitempty"`
	Name                    string   `json:"name"`
	Enabled                 bool     `json:"enabled"`
	Priority                *int     `json:"priority,omitempty"`
	OlderThanDays           int      `json:"older_than_days"`
	Kinds                   []string `json:"kinds,omitempty"`
	SourceTypes             []string `json:"source_types,omitempty"`
	OnlySelfNotParticipated bool     `json:"only_self_not_participated"`
	ExcludeTags             []string `json:"exclude_tags,omitempty"`
	Expr                    string   `json:"expr,omitempty"`
}

type UpdateRetentionRequest struct {
	Enabled  *bool                `json:"enabled,omitempty"`
	CronExpr *string              `json:"cron_expr,omitempty"`
	Rule     *RetentionRuleInput  `json:"rule,omitempty"`
	Rules    []RetentionRuleInput `json:"rules,omitempty"`
}

type RetentionDryRunRequest struct {
	Rule        *RetentionRuleInput  `json:"rule,omitempty"`
	Rules       []RetentionRuleInput `json:"rules,omitempty"`
	RuleID      string               `json:"rule_id,omitempty"`
	SampleLimit int                  `json:"sample_limit,omitempty"`
}

type RetentionGuardrailSkips struct {
	NotDone           int `json:"not_done"`
	PendingDrafts     int `json:"pending_drafts"`
	ProtectedTag      int `json:"protected_tag"`
	YoungerThanMinAge int `json:"younger_than_min_age"`
}

type RetentionRuleMatchSummary struct {
	RuleID              string `json:"rule_id"`
	RuleName            string `json:"rule_name"`
	MatchedSessions     int    `json:"matched_sessions"`
	EstimatedBytesFreed int64  `json:"estimated_bytes_freed"`
}

type RetentionSampleSession struct {
	SessionID        string   `json:"session_id"`
	Title            string   `json:"title"`
	Kind             string   `json:"kind"`
	SourceType       string   `json:"source_type"`
	StartedAt        string   `json:"started_at"`
	EndedAt          string   `json:"ended_at"`
	AgeDays          float64  `json:"age_days"`
	DurationMs       int64    `json:"duration_ms"`
	SelfParticipated bool     `json:"self_participated"`
	Tags             []string `json:"tags"`
	AudioBytes       int64    `json:"audio_bytes"`
	SharedAudioFile  bool     `json:"shared_audio_file,omitzero"`
	MatchedRuleID    string   `json:"matched_rule_id"`
	MatchedRuleName  string   `json:"matched_rule_name"`
}

type RetentionDryRunOutput struct {
	EvaluatedSessions     int                         `json:"evaluated_sessions"`
	MatchedSessions       int                         `json:"matched_sessions"`
	EstimatedFilesDeleted int                         `json:"estimated_files_deleted"`
	EstimatedBytesFreed   int64                       `json:"estimated_bytes_freed"`
	SkippedGuardrails     RetentionGuardrailSkips     `json:"skipped_guardrails"`
	RuleMatches           []RetentionRuleMatchSummary `json:"rule_matches"`
	Samples               []RetentionSampleSession    `json:"samples"`
	ExprValid             bool                        `json:"expr_valid"`
}

type RetentionRunOutput struct {
	TriggeredAt     string                      `json:"triggered_at"`
	Trigger         string                      `json:"trigger"`
	MatchedSessions int                         `json:"matched_sessions"`
	SessionsPruned  int                         `json:"sessions_pruned"`
	FilesDeleted    int                         `json:"files_deleted"`
	BytesFreed      int64                       `json:"bytes_freed"`
	FilesSkipped    int                         `json:"files_skipped,omitzero"`
	RuleMatches     []RetentionRuleMatchSummary `json:"rule_matches"`
	Config          RetentionConfigView         `json:"config"`
}

func isValidRetentionSourceType(st string) bool {
	switch st {
	case "desktop_macos", "desktop_windows", "offline_bean", "phone_memo", "phone_call", "manual_import":
		return true
	default:
		return false
	}
}

// ValidateRetentionCronExpr validates a standard 5-field cron expression
// (minute hour dom month dow) without timezone/descriptor overrides.
func ValidateRetentionCronExpr(raw string) (string, cron.Schedule, error) {
	spec := strings.TrimSpace(raw)
	if spec == "" {
		return "", nil, validationErrorf("cron_expr is required (standard 5-field cron, e.g. \"0 3 * * *\")")
	}
	upper := strings.ToUpper(spec)
	if strings.HasPrefix(upper, "CRON_TZ=") || strings.HasPrefix(upper, "TZ=") || strings.HasPrefix(spec, "@") {
		return "", nil, validationErrorf("cron_expr must be a standard 5-field expression (minute hour day month weekday) without timezone or @descriptor prefixes")
	}
	fields := strings.Fields(spec)
	if len(fields) != 5 {
		return "", nil, validationErrorf("cron_expr must contain exactly 5 fields (minute hour day month weekday), got %d", len(fields))
	}
	normalized := strings.Join(fields, " ")
	sched, err := retentionCronParser.Parse(normalized)
	if err != nil {
		return "", nil, validationErrorf("invalid cron_expr %q: %v", normalized, err)
	}
	return normalized, sched, nil
}

var errRetentionExprArithmetic = errors.New("retention expr arithmetic error")

const safeDivFuncName = "__safe_div"

type checkedDivPatcher struct{}

func (checkedDivPatcher) Visit(node *ast.Node) {
	bin, ok := (*node).(*ast.BinaryNode)
	if !ok || bin.Operator != "/" {
		return
	}
	ast.Patch(node, &ast.CallNode{
		Callee:    &ast.IdentifierNode{Value: safeDivFuncName},
		Arguments: []ast.Node{bin.Left, bin.Right},
	})
}

func toFiniteFloat64(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case int32:
		f = float64(x)
	case uint:
		f = float64(x)
	case uint64:
		f = float64(x)
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func safeRetentionDiv(params ...any) (any, error) {
	if len(params) != 2 {
		return nil, errRetentionExprArithmetic
	}
	a, okA := toFiniteFloat64(params[0])
	b, okB := toFiniteFloat64(params[1])
	if !okA || !okB || b == 0 {
		return nil, fmt.Errorf("division by zero or non-finite operand: %w", errRetentionExprArithmetic)
	}
	q := a / b
	if math.IsNaN(q) || math.IsInf(q, 0) {
		return nil, fmt.Errorf("non-finite division result: %w", errRetentionExprArithmetic)
	}
	return q, nil
}

// CompileRetentionExpr compiles and type-checks an optional expr-lang/expr rule
// against the read-only RetentionExprEnv sandbox and requires a bool return value.
// It runs a strict pre-check pass first (without checkedDivPatcher or __safe_div
// and with Optimize(false)) so typos, unknown variables, disallowed builtins, and
// direct __safe_div calls inside division operands are always rejected at compile
// time; then it compiles the executable program with checkedDivPatcher so zero
// division (including constant 1 / 0) fails safe to non-matching instead of +Inf.
func CompileRetentionExpr(raw string) (*vm.Program, error) {
	src := strings.TrimSpace(raw)
	if src == "" {
		return nil, nil
	}
	if len(src) > maxRetentionExprBytes {
		return nil, validationErrorf("expr exceeds maximum length of %d bytes", maxRetentionExprBytes)
	}
	baseOpts := make([]expr.Option, 0, 5+len(allowedRetentionExprBuiltins))
	baseOpts = append(baseOpts,
		expr.Env(RetentionExprEnv{}),
		expr.AsBool(),
		expr.MaxNodes(maxRetentionExprNodes),
		expr.DisableAllBuiltins(),
	)
	for _, name := range allowedRetentionExprBuiltins {
		baseOpts = append(baseOpts, expr.EnableBuiltin(name))
	}

	checkOpts := append(slices.Clone(baseOpts), expr.Optimize(false))
	if _, err := expr.Compile(src, checkOpts...); err != nil {
		return nil, validationErrorf("invalid retention expr: %v", err)
	}

	execOpts := append(slices.Clone(baseOpts),
		expr.Patch(checkedDivPatcher{}),
		expr.Function(
			safeDivFuncName,
			safeRetentionDiv,
			new(func(float64, float64) (float64, error)),
			new(func(int, int) (float64, error)),
			new(func(int, float64) (float64, error)),
			new(func(float64, int) (float64, error)),
		),
	)
	prog, err := expr.Compile(src, execOpts...)
	if err != nil {
		return nil, validationErrorf("invalid retention expr: %v", err)
	}
	return prog, nil
}

func validateAndNormalizeRetentionRule(in RetentionRuleInput) (db.RetentionRule, *vm.Program, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return db.RetentionRule{}, nil, validationErrorf("rule name is required")
	}
	if utf8.RuneCountInString(name) > maxRetentionRuleNameRunes {
		return db.RetentionRule{}, nil, validationErrorf("rule name must not exceed %d characters", maxRetentionRuleNameRunes)
	}
	// Hard guardrail: disallow < 1 day retention to prevent accidental same-day mass audio deletion.
	if in.OlderThanDays < MinRetentionOlderThanDays || in.OlderThanDays > MaxPruneOlderThanDays {
		return db.RetentionRule{}, nil, validationErrorf(
			"older_than_days must be between %d and %d (at least 1 day is required to prevent accidental deletion of recent recordings)",
			MinRetentionOlderThanDays, MaxPruneOlderThanDays,
		)
	}

	priority := defaultRetentionPriority
	if in.Priority != nil {
		if *in.Priority < 1 || *in.Priority > maxRetentionPriority {
			return db.RetentionRule{}, nil, validationErrorf("priority must be between 1 and %d", maxRetentionPriority)
		}
		priority = *in.Priority
	}

	kinds := make([]string, 0, len(in.Kinds))
	for _, rawKind := range in.Kinds {
		k := strings.ToLower(strings.TrimSpace(rawKind))
		if k == "" {
			continue
		}
		if !db.IsValidSessionKind(k) {
			return db.RetentionRule{}, nil, validationErrorf("invalid kind %q (expected meeting, conversation, voice_note, or media_or_noise)", rawKind)
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}

	sourceTypes := make([]string, 0, len(in.SourceTypes))
	for _, rawST := range in.SourceTypes {
		st := strings.ToLower(strings.TrimSpace(rawST))
		if st == "" {
			continue
		}
		if !isValidRetentionSourceType(st) {
			return db.RetentionRule{}, nil, validationErrorf("invalid source_type %q", rawST)
		}
		if !slices.Contains(sourceTypes, st) {
			sourceTypes = append(sourceTypes, st)
		}
	}

	excludeTags := make([]string, 0, len(in.ExcludeTags)+1)
	hasProtected := false
	for _, rawTag := range in.ExcludeTags {
		t := strings.TrimSpace(rawTag)
		if t == "" {
			continue
		}
		if strings.EqualFold(t, db.ProtectedAudioTag) {
			if !hasProtected {
				excludeTags = append(excludeTags, db.ProtectedAudioTag)
				hasProtected = true
			}
			continue
		}
		dup := false
		for _, existing := range excludeTags {
			if strings.EqualFold(existing, t) {
				dup = true
				break
			}
		}
		if !dup {
			excludeTags = append(excludeTags, t)
		}
	}
	if !hasProtected {
		excludeTags = append([]string{db.ProtectedAudioTag}, excludeTags...)
	}

	exprStr := strings.TrimSpace(in.Expr)
	prog, err := CompileRetentionExpr(exprStr)
	if err != nil {
		return db.RetentionRule{}, nil, err
	}

	return db.RetentionRule{
		ID:                      strings.TrimSpace(in.ID),
		Name:                    name,
		Enabled:                 in.Enabled,
		Priority:                priority,
		OlderThanDays:           in.OlderThanDays,
		Kinds:                   kinds,
		SourceTypes:             sourceTypes,
		OnlySelfNotParticipated: in.OnlySelfNotParticipated,
		ExcludeTags:             excludeTags,
		Expr:                    exprStr,
	}, prog, nil
}

func (s *Service) AttachRetentionScheduler(sched *RetentionScheduler) {
	s.retentionSchedMu.Lock()
	s.retentionSched = sched
	s.retentionSchedMu.Unlock()
}

func (s *Service) reloadRetentionScheduler(ctx context.Context) error {
	s.retentionSchedMu.RLock()
	sched := s.retentionSched
	s.retentionSchedMu.RUnlock()
	if sched == nil {
		return nil
	}
	return sched.Reload(ctx)
}

func (s *Service) buildRetentionConfigView(cfg db.RetentionScheduleConfig) RetentionConfigView {
	loc := s.defaultLocation()
	tzName := loc.String()
	nextRunAt := ""
	if cfg.Enabled {
		if _, sched, err := ValidateRetentionCronExpr(cfg.CronExpr); err == nil {
			next := sched.Next(s.now().In(loc))
			if !next.IsZero() {
				nextRunAt = next.Format(time.RFC3339)
			}
		}
	}
	return RetentionConfigView{
		Enabled:             cfg.Enabled,
		CronExpr:            cmp.Or(strings.TrimSpace(cfg.CronExpr), db.DefaultRetentionCronExpr),
		Timezone:            tzName,
		NextRunAt:           nextRunAt,
		LastRunAt:           cfg.LastRunAt,
		LastRunTrigger:      cfg.LastRunTrigger,
		LastRunSessions:     cfg.LastRunSessions,
		LastRunFilesDeleted: cfg.LastRunFilesDeleted,
		LastRunBytesFreed:   cfg.LastRunBytesFreed,
		LastRunFilesSkipped: cfg.LastRunFilesSkipped,
		LastRunError:        cfg.LastRunError,
	}
}

func (s *Service) GetRetentionState(ctx context.Context) (RetentionStateOutput, error) {
	cfg, err := s.store.EnsureRetentionPresets(ctx, s.now())
	if err != nil {
		return RetentionStateOutput{}, fmt.Errorf("ensure retention presets: %w", err)
	}
	rules, err := s.store.ListRetentionRules(ctx)
	if err != nil {
		return RetentionStateOutput{}, fmt.Errorf("list retention rules: %w", err)
	}
	return RetentionStateOutput{
		Config:       s.buildRetentionConfigView(cfg),
		Rules:        rules,
		ProtectedTag: db.ProtectedAudioTag,
	}, nil
}

func (s *Service) UpdateRetention(ctx context.Context, req UpdateRetentionRequest) (RetentionStateOutput, error) {
	if req.Enabled == nil && req.CronExpr == nil && req.Rule == nil && req.Rules == nil {
		return RetentionStateOutput{}, validationErrorf("at least one of enabled, cron_expr, rule, or rules is required")
	}

	cfg, err := s.store.EnsureRetentionPresets(ctx, s.now())
	if err != nil {
		return RetentionStateOutput{}, fmt.Errorf("ensure retention presets: %w", err)
	}

	// Validate everything BEFORE writing anything to SQLite.
	scheduleChanged := false
	nextCfg := cfg
	if req.CronExpr != nil {
		normalizedCron, _, err := ValidateRetentionCronExpr(*req.CronExpr)
		if err != nil {
			return RetentionStateOutput{}, err
		}
		nextCfg.CronExpr = normalizedCron
		scheduleChanged = true
	}
	if req.Enabled != nil {
		nextCfg.Enabled = *req.Enabled
		scheduleChanged = true
	}

	var (
		validatedSingle *db.RetentionRule
		validatedBatch  []db.RetentionRule
	)
	if req.Rule != nil {
		r, _, err := validateAndNormalizeRetentionRule(*req.Rule)
		if err != nil {
			return RetentionStateOutput{}, err
		}
		validatedSingle = &r
	}
	if req.Rules != nil {
		validatedBatch = make([]db.RetentionRule, 0, len(req.Rules))
		for _, inRule := range req.Rules {
			r, _, err := validateAndNormalizeRetentionRule(inRule)
			if err != nil {
				return RetentionStateOutput{}, err
			}
			validatedBatch = append(validatedBatch, r)
		}
	}

	now := s.now()
	if scheduleChanged {
		if err := s.store.SaveRetentionScheduleConfig(ctx, nextCfg, now); err != nil {
			return RetentionStateOutput{}, fmt.Errorf("save retention schedule config: %w", err)
		}
	}

	var savedRule *db.RetentionRule
	if validatedSingle != nil {
		saved, err := s.store.UpsertRetentionRule(ctx, *validatedSingle, now)
		if err != nil {
			return RetentionStateOutput{}, fmt.Errorf("save retention rule: %w", err)
		}
		savedRule = &saved
	}
	for _, r := range validatedBatch {
		if _, err := s.store.UpsertRetentionRule(ctx, r, now); err != nil {
			return RetentionStateOutput{}, fmt.Errorf("save retention rule %q: %w", r.Name, err)
		}
	}

	if scheduleChanged {
		if err := s.reloadRetentionScheduler(ctx); err != nil {
			return RetentionStateOutput{}, fmt.Errorf("reload retention scheduler: %w", err)
		}
	}

	state, err := s.GetRetentionState(ctx)
	if err != nil {
		return RetentionStateOutput{}, err
	}
	state.SavedRule = savedRule
	return state, nil
}

func (s *Service) DeleteRetentionRule(ctx context.Context, ruleID string) (RetentionStateOutput, error) {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return RetentionStateOutput{}, validationErrorf("rule_id is required")
	}
	if _, err := s.store.EnsureRetentionPresets(ctx, s.now()); err != nil {
		return RetentionStateOutput{}, fmt.Errorf("ensure retention presets: %w", err)
	}
	if err := s.store.DeleteRetentionRule(ctx, ruleID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RetentionStateOutput{}, fmt.Errorf("retention rule %q: %w", ruleID, ErrNotFound)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return RetentionStateOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return RetentionStateOutput{}, fmt.Errorf("delete retention rule: %w", err)
	}
	return s.GetRetentionState(ctx)
}

type compiledRetentionRule struct {
	rule db.RetentionRule
	prog *vm.Program
}

type retentionEvaluation struct {
	output            RetentionDryRunOutput
	matchedSessionIDs []string
	guardsBySession   map[string]db.RetentionSessionGuard
}

func compileRulesForEvaluation(rules []db.RetentionRule, includeDisabled bool) ([]compiledRetentionRule, error) {
	compiled := make([]compiledRetentionRule, 0, len(rules))
	for _, r := range rules {
		if !includeDisabled && !r.Enabled {
			continue
		}
		// Defensive guardrail: never evaluate a rule with < 1 day threshold.
		if r.OlderThanDays < MinRetentionOlderThanDays {
			return nil, validationErrorf("rule %q has invalid older_than_days=%d (must be >= %d)", r.Name, r.OlderThanDays, MinRetentionOlderThanDays)
		}
		prog, err := CompileRetentionExpr(r.Expr)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", r.Name, err)
		}
		compiled = append(compiled, compiledRetentionRule{rule: r, prog: prog})
	}
	return compiled, nil
}

func (s *Service) evaluateRetentionRules(
	ctx context.Context,
	compiled []compiledRetentionRule,
	archiveDir string,
	sampleLimit int,
) (retentionEvaluation, error) {
	if sampleLimit <= 0 {
		sampleLimit = DefaultRetentionSampleLimit
	}
	sampleLimit = min(sampleLimit, MaxRetentionSampleLimit)

	snap, err := s.store.LoadRetentionCandidates(ctx)
	if err != nil {
		return retentionEvaluation{}, fmt.Errorf("load retention candidates: %w", err)
	}

	absArchive := ""
	if resolved := s.effectiveArchiveDir(archiveDir); resolved != "" {
		if abs, absErr := filepath.Abs(resolved); absErr == nil {
			absArchive = abs
		}
	}

	// Cache per-path byte size once per evaluation pass.
	pathSizeCache := make(map[string]int64)
	resolvePathSize := func(storagePath string, fallbackBytes int64) int64 {
		if sz, ok := pathSizeCache[storagePath]; ok {
			return sz
		}
		var sz int64
		if absArchive != "" {
			diskSize, exists, statErr := statConfinedArchiveFile(absArchive, storagePath)
			if statErr == nil && exists {
				sz = diskSize
			} else if !exists {
				sz = 0
			} else {
				sz = max(int64(0), fallbackBytes)
			}
		} else {
			sz = max(int64(0), fallbackBytes)
		}
		pathSizeCache[storagePath] = sz
		return sz
	}

	now := s.now().UTC()
	out := RetentionDryRunOutput{
		EvaluatedSessions: len(snap.Candidates),
		RuleMatches:       make([]RetentionRuleMatchSummary, 0, len(compiled)),
		Samples:           make([]RetentionSampleSession, 0, min(sampleLimit, len(snap.Candidates))),
		ExprValid:         true,
	}
	ruleIdxByID := make(map[string]int, len(compiled))
	for i, cr := range compiled {
		ruleIdxByID[cr.rule.ID] = i
		out.RuleMatches = append(out.RuleMatches, RetentionRuleMatchSummary{
			RuleID:   cr.rule.ID,
			RuleName: cr.rule.Name,
		})
	}

	type matchedEntry struct {
		candidate  db.RetentionCandidate
		rule       db.RetentionRule
		ageDays    float64
		audioBytes int64
		uniquePath []string
	}
	matchedEntries := make([]matchedEntry, 0)
	matchedSet := make(map[string]bool)
	guardsBySession := make(map[string]db.RetentionSessionGuard)

	for _, c := range snap.Candidates {
		// Hard anti-accidental-deletion guardrails — CANNOT be bypassed by any rule or expr.
		if c.Status != "done" || c.HasActiveJob {
			out.SkippedGuardrails.NotDone++
			continue
		}
		if c.PendingDrafts > 0 {
			out.SkippedGuardrails.PendingDrafts++
			continue
		}
		if db.HasAnyTagFold(c.Tags, []string{db.ProtectedAudioTag}) {
			out.SkippedGuardrails.ProtectedTag++
			continue
		}

		ageDays := computeSessionAgeDays(now, c.EndedAt, c.StartedAt)
		if ageDays < float64(MinRetentionOlderThanDays) {
			out.SkippedGuardrails.YoungerThanMinAge++
			continue
		}

		var (
			audioBytes int64
			seenPaths  = make(map[string]struct{}, len(c.Assets))
			uniquePath = make([]string, 0, len(c.Assets))
		)
		for _, a := range c.Assets {
			if _, dup := seenPaths[a.StoragePath]; dup {
				continue
			}
			seenPaths[a.StoragePath] = struct{}{}
			uniquePath = append(uniquePath, a.StoragePath)
			audioBytes += resolvePathSize(a.StoragePath, a.ByteSize)
		}

		env := RetentionExprEnv{
			AgeDays:          ageDays,
			Kind:             c.Kind,
			SourceType:       c.SourceType,
			DurationMin:      float64(max(int64(0), c.DurationMs)) / 60000.0,
			SelfTalkSec:      float64(max(int64(0), c.SelfTalkMs)) / 1000.0,
			SelfParticipated: c.SelfParticipated,
			Tags:             c.Tags,
			HasPendingDrafts: c.PendingDrafts > 0,
			AudioSizeMB:      float64(audioBytes) / (1024.0 * 1024.0),
		}

		excludedByRuleTag := false
		for _, cr := range compiled {
			matched, skippedByTag, err := matchCompiledRetentionRule(cr, c, ageDays, env)
			if err != nil {
				return retentionEvaluation{}, err
			}
			if skippedByTag {
				excludedByRuleTag = true
				continue
			}
			if !matched {
				continue
			}
			matchedEntries = append(matchedEntries, matchedEntry{
				candidate:  c,
				rule:       cr.rule,
				ageDays:    ageDays,
				audioBytes: audioBytes,
				uniquePath: uniquePath,
			})
			matchedSet[c.SessionID] = true
			guardsBySession[c.SessionID] = db.RetentionSessionGuard{
				ExcludedTags:     cr.rule.ExcludeTags,
				HasSnapshot:      true,
				Kind:             c.Kind,
				SourceType:       c.SourceType,
				SelfParticipated: c.SelfParticipated,
				StartedAt:        c.StartedAt,
				EndedAt:          c.EndedAt,
				DurationMs:       c.DurationMs,
				SelfTalkMs:       c.SelfTalkMs,
				TagsJSON:         c.TagsJSON,
			}
			if idx, ok := ruleIdxByID[cr.rule.ID]; ok {
				out.RuleMatches[idx].MatchedSessions++
			}
			excludedByRuleTag = false
			break
		}
		if excludedByRuleTag {
			out.SkippedGuardrails.ProtectedTag++
		}
	}

	// Determine which archive paths are exclusively referenced by matchedSet
	// (matching PruneSessionIDsAudioWithUnlink semantics) so EstimatedBytesFreed
	// and EstimatedFilesDeleted accurately reflect real disk reclamation.
	pathExclusive := make(map[string]bool)
	pathCounted := make(map[string]bool)
	for _, me := range matchedEntries {
		hasShared := false
		for _, p := range me.uniquePath {
			exclusive, known := pathExclusive[p]
			if !known {
				exclusive = !snap.ActiveRawPaths[p]
				if exclusive {
					for refSID := range snap.PathSessionRefs[p] {
						if !matchedSet[refSID] {
							exclusive = false
							break
						}
					}
				}
				pathExclusive[p] = exclusive
			}
			if !exclusive {
				hasShared = true
				continue
			}
			if !pathCounted[p] {
				pathCounted[p] = true
				sz := pathSizeCache[p]
				out.EstimatedFilesDeleted++
				out.EstimatedBytesFreed += sz
				if idx, ok := ruleIdxByID[me.rule.ID]; ok {
					out.RuleMatches[idx].EstimatedBytesFreed += sz
				}
			}
		}

		if len(out.Samples) < sampleLimit {
			out.Samples = append(out.Samples, RetentionSampleSession{
				SessionID:        me.candidate.SessionID,
				Title:            me.candidate.Title,
				Kind:             me.candidate.Kind,
				SourceType:       me.candidate.SourceType,
				StartedAt:        me.candidate.StartedAt,
				EndedAt:          me.candidate.EndedAt,
				AgeDays:          math.Round(me.ageDays*10) / 10,
				DurationMs:       me.candidate.DurationMs,
				SelfParticipated: me.candidate.SelfParticipated,
				Tags:             me.candidate.Tags,
				AudioBytes:       me.audioBytes,
				SharedAudioFile:  hasShared,
				MatchedRuleID:    me.rule.ID,
				MatchedRuleName:  me.rule.Name,
			})
		}
	}

	out.MatchedSessions = len(matchedEntries)
	matchedIDs := make([]string, len(matchedEntries))
	for i, me := range matchedEntries {
		matchedIDs[i] = me.candidate.SessionID
	}

	return retentionEvaluation{
		output:            out,
		matchedSessionIDs: matchedIDs,
		guardsBySession:   guardsBySession,
	}, nil
}

func computeSessionAgeDays(now time.Time, endedAt, startedAt string) float64 {
	raw := cmp.Or(strings.TrimSpace(endedAt), strings.TrimSpace(startedAt))
	if raw == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return 0
	}
	diff := now.Sub(t.UTC()).Hours() / 24.0
	if diff < 0 {
		return 0
	}
	return diff
}

func matchCompiledRetentionRule(
	cr compiledRetentionRule,
	c db.RetentionCandidate,
	ageDays float64,
	env RetentionExprEnv,
) (matched bool, skippedByTag bool, err error) {
	r := cr.rule
	if r.OlderThanDays < MinRetentionOlderThanDays {
		return false, false, nil
	}
	if ageDays < float64(r.OlderThanDays) {
		return false, false, nil
	}
	if len(r.Kinds) > 0 && !slices.Contains(r.Kinds, c.Kind) {
		return false, false, nil
	}
	if len(r.SourceTypes) > 0 && !slices.Contains(r.SourceTypes, c.SourceType) {
		return false, false, nil
	}
	if r.OnlySelfNotParticipated && c.SelfParticipated {
		return false, false, nil
	}
	if db.HasAnyTagFold(c.Tags, r.ExcludeTags) {
		return false, true, nil
	}
	if cr.prog != nil {
		res, runErr := expr.Run(cr.prog, env)
		if runErr != nil {
			// Fail-safe on runtime arithmetic/evaluation errors (e.g. division or modulo by zero
			// on a session with self_talk_sec == 0): conservatively treat as non-matching instead
			// of producing +Inf or aborting cleanup of other valid sessions.
			return false, false, nil
		}
		ok, isBool := res.(bool)
		if !isBool {
			return false, false, validationErrorf("retention expr for rule %q must return bool", r.Name)
		}
		if !ok {
			return false, false, nil
		}
	}
	return true, false, nil
}

func (s *Service) DryRunRetention(ctx context.Context, archiveDir string, req RetentionDryRunRequest) (RetentionDryRunOutput, error) {
	var (
		compiled []compiledRetentionRule
		err      error
	)
	switch {
	case req.Rule != nil:
		r, prog, valErr := validateAndNormalizeRetentionRule(*req.Rule)
		if valErr != nil {
			return RetentionDryRunOutput{}, valErr
		}
		if r.ID == "" {
			r.ID = "draft"
		}
		compiled = []compiledRetentionRule{{rule: r, prog: prog}}
	case req.Rules != nil:
		rules := make([]db.RetentionRule, 0, len(req.Rules))
		for i, inRule := range req.Rules {
			r, _, valErr := validateAndNormalizeRetentionRule(inRule)
			if valErr != nil {
				return RetentionDryRunOutput{}, valErr
			}
			if r.ID == "" {
				r.ID = fmt.Sprintf("draft-%d", i+1)
			}
			rules = append(rules, r)
		}
		compiled, err = compileRulesForEvaluation(rules, false)
		if err != nil {
			return RetentionDryRunOutput{}, err
		}
	case strings.TrimSpace(req.RuleID) != "":
		if _, err := s.store.EnsureRetentionPresets(ctx, s.now()); err != nil {
			return RetentionDryRunOutput{}, fmt.Errorf("ensure retention presets: %w", err)
		}
		r, getErr := s.store.GetRetentionRule(ctx, req.RuleID)
		if getErr != nil {
			if errors.Is(getErr, sql.ErrNoRows) {
				return RetentionDryRunOutput{}, fmt.Errorf("retention rule %q: %w", req.RuleID, ErrNotFound)
			}
			return RetentionDryRunOutput{}, fmt.Errorf("load retention rule: %w", getErr)
		}
		compiled, err = compileRulesForEvaluation([]db.RetentionRule{r}, true)
		if err != nil {
			return RetentionDryRunOutput{}, err
		}
	default:
		if _, err := s.store.EnsureRetentionPresets(ctx, s.now()); err != nil {
			return RetentionDryRunOutput{}, fmt.Errorf("ensure retention presets: %w", err)
		}
		rules, listErr := s.store.ListRetentionRules(ctx)
		if listErr != nil {
			return RetentionDryRunOutput{}, fmt.Errorf("list retention rules: %w", listErr)
		}
		compiled, err = compileRulesForEvaluation(rules, false)
		if err != nil {
			return RetentionDryRunOutput{}, err
		}
	}

	eval, err := s.evaluateRetentionRules(ctx, compiled, archiveDir, req.SampleLimit)
	if err != nil {
		return RetentionDryRunOutput{}, err
	}
	return eval.output, nil
}

// RunRetention evaluates all currently enabled rules and atomically prunes matched
// archive audio files via PruneSessionIDsAudioWithUnlink while preserving all
// text transcripts, summaries, search indexes, and voiceprint embeddings.
// Concurrent invocations are rejected immediately with ErrConflict.
func (s *Service) RunRetention(ctx context.Context, archiveDir, trigger string) (RetentionRunOutput, error) {
	if !s.retentionRunMu.TryLock() {
		return RetentionRunOutput{}, fmt.Errorf("audio retention cleanup is already running: %w", ErrConflict)
	}
	defer s.retentionRunMu.Unlock()

	trigger = cmp.Or(strings.TrimSpace(trigger), "manual")
	now := s.now().UTC()
	if _, err := s.store.EnsureRetentionPresets(ctx, now); err != nil {
		return RetentionRunOutput{}, fmt.Errorf("ensure retention presets: %w", err)
	}

	rules, err := s.store.ListRetentionRules(ctx)
	if err != nil {
		return RetentionRunOutput{}, fmt.Errorf("list retention rules: %w", err)
	}
	compiled, err := compileRulesForEvaluation(rules, false)
	if err != nil {
		_, _ = s.store.RecordRetentionRunResult(ctx, trigger, 0, 0, 0, 0, err.Error(), now)
		return RetentionRunOutput{}, err
	}

	eval, err := s.evaluateRetentionRules(ctx, compiled, archiveDir, 1)
	if err != nil {
		_, _ = s.store.RecordRetentionRunResult(ctx, trigger, 0, 0, 0, 0, err.Error(), now)
		return RetentionRunOutput{}, err
	}

	var pruneRes db.PruneDBResult
	if len(eval.matchedSessionIDs) > 0 {
		var unlinkFn func(storagePath string) (bool, int64, error)
		if resolvedArchive := s.effectiveArchiveDir(archiveDir); resolvedArchive != "" {
			absArchive, absErr := filepath.Abs(resolvedArchive)
			if absErr != nil {
				_, _ = s.store.RecordRetentionRunResult(ctx, trigger, 0, 0, 0, 0, absErr.Error(), now)
				return RetentionRunOutput{}, fmt.Errorf("resolve archive directory: %w", absErr)
			}
			unlinkFn = func(storagePath string) (bool, int64, error) {
				return removeConfinedArchiveFileWithSize(absArchive, storagePath)
			}
		}
		pruneRes, err = s.store.PruneSessionIDsAudioWithUnlink(
			ctx,
			eval.matchedSessionIDs,
			eval.guardsBySession,
			now,
			unlinkFn,
		)
		if err != nil {
			_, _ = s.store.RecordRetentionRunResult(ctx, trigger, 0, 0, 0, 0, err.Error(), now)
			return RetentionRunOutput{}, fmt.Errorf("prune retention sessions audio: %w", err)
		}
	}

	updatedCfg, recErr := s.store.RecordRetentionRunResult(
		ctx,
		trigger,
		pruneRes.SessionsPruned,
		pruneRes.FilesDeleted,
		pruneRes.BytesFreed,
		pruneRes.FilesSkipped,
		"",
		now,
	)
	if recErr != nil {
		return RetentionRunOutput{}, fmt.Errorf("record retention run summary: %w", recErr)
	}

	return RetentionRunOutput{
		TriggeredAt:     db.FormatTimestamp(now),
		Trigger:         trigger,
		MatchedSessions: len(eval.matchedSessionIDs),
		SessionsPruned:  pruneRes.SessionsPruned,
		FilesDeleted:    pruneRes.FilesDeleted,
		BytesFreed:      pruneRes.BytesFreed,
		FilesSkipped:    pruneRes.FilesSkipped,
		RuleMatches:     eval.output.RuleMatches,
		Config:          s.buildRetentionConfigView(updatedCfg),
	}, nil
}

// RetentionScheduler manages the live robfig/cron/v3 background scheduler for
// SQLite-configured audio retention rules with zero-restart hot-reload and
// graceful shutdown.
type RetentionScheduler struct {
	svc        *Service
	archiveDir string
	logger     *slog.Logger

	mu       sync.Mutex
	cron     *cron.Cron
	entryID  cron.EntryID
	runCtx   context.Context
	started  bool
	enabled  bool
	cronExpr string
}

func NewRetentionScheduler(svc *Service, archiveDir string, logger *slog.Logger) *RetentionScheduler {
	if logger == nil {
		logger = slog.Default()
	}
	sched := &RetentionScheduler{
		svc:        svc,
		archiveDir: strings.TrimSpace(archiveDir),
		logger:     logger,
	}
	if svc != nil {
		svc.AttachRetentionScheduler(sched)
	}
	return sched
}

// Run starts the cron scheduler, loads the persisted SQLite schedule, waits for
// ctx cancellation, and gracefully drains any running scheduled cleanup before returning.
func (rs *RetentionScheduler) Run(ctx context.Context) {
	loc := rs.svc.defaultLocation()
	c := cron.New(
		cron.WithLocation(loc),
		cron.WithParser(retentionCronParser),
		cron.WithChain(
			cron.SkipIfStillRunning(cron.DiscardLogger),
			cron.Recover(cron.DiscardLogger),
		),
	)

	rs.mu.Lock()
	rs.cron = c
	rs.runCtx = ctx
	rs.started = true
	rs.mu.Unlock()

	c.Start()
	if err := rs.Reload(ctx); err != nil && ctx.Err() == nil {
		rs.logger.Warn("initial audio retention schedule load failed", "err", err)
	}

	<-ctx.Done()

	rs.mu.Lock()
	rs.started = false
	activeCron := rs.cron
	rs.cron = nil
	rs.entryID = 0
	rs.mu.Unlock()

	if activeCron != nil {
		stopCtx := activeCron.Stop()
		<-stopCtx.Done()
	}
}

// Reload atomically re-reads the persisted retention schedule config from SQLite
// and updates the live robfig/cron/v3 entry without restarting the server.
func (rs *RetentionScheduler) Reload(ctx context.Context) error {
	cfg, err := rs.svc.store.EnsureRetentionPresets(ctx, rs.svc.now())
	if err != nil {
		return err
	}

	rs.mu.Lock()
	defer rs.mu.Unlock()

	rs.enabled = cfg.Enabled
	rs.cronExpr = cmp.Or(strings.TrimSpace(cfg.CronExpr), db.DefaultRetentionCronExpr)

	if !rs.started || rs.cron == nil {
		return nil
	}

	if rs.entryID != 0 {
		rs.cron.Remove(rs.entryID)
		rs.entryID = 0
	}

	if !cfg.Enabled {
		rs.logger.Info("audio retention cron disabled")
		return nil
	}

	normalizedExpr, _, err := ValidateRetentionCronExpr(rs.cronExpr)
	if err != nil {
		return err
	}
	baseCtx := rs.runCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	entryID, err := rs.cron.AddFunc(normalizedExpr, func() {
		// Derive from scheduler lifecycle context so graceful shutdown cancels cleanly.
		runCtx, cancel := context.WithTimeout(baseCtx, 30*time.Minute)
		defer cancel()
		res, runErr := rs.svc.RunRetention(runCtx, rs.archiveDir, "scheduled")
		if runErr != nil {
			if errors.Is(runErr, ErrConflict) {
				rs.logger.Info("scheduled audio retention skipped: another run is already in progress")
				return
			}
			if baseCtx.Err() != nil {
				return
			}
			rs.logger.Warn("scheduled audio retention run failed", "err", runErr)
			return
		}
		rs.logger.Info("scheduled audio retention run completed",
			"matched_sessions", res.MatchedSessions,
			"sessions_pruned", res.SessionsPruned,
			"files_deleted", res.FilesDeleted,
			"bytes_freed", res.BytesFreed,
			"files_skipped", res.FilesSkipped,
		)
	})
	if err != nil {
		return fmt.Errorf("register retention cron %q: %w", normalizedExpr, err)
	}
	rs.entryID = entryID
	nextRun := rs.cron.Entry(entryID).Next
	rs.logger.Info("audio retention cron scheduled",
		"cron_expr", normalizedExpr,
		"timezone", rs.svc.defaultLocation().String(),
		"next_run_at", nextRun.Format(time.RFC3339),
	)
	return nil
}

type RetentionSchedulerSnapshot struct {
	Started   bool
	Enabled   bool
	CronExpr  string
	Timezone  string
	NextRunAt time.Time
}

func (rs *RetentionScheduler) Snapshot() RetentionSchedulerSnapshot {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	snap := RetentionSchedulerSnapshot{
		Started:  rs.started,
		Enabled:  rs.enabled,
		CronExpr: rs.cronExpr,
		Timezone: rs.svc.defaultLocation().String(),
	}
	if rs.cron != nil && rs.entryID != 0 {
		snap.NextRunAt = rs.cron.Entry(rs.entryID).Next
	}
	return snap
}
