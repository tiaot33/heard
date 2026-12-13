package cli

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/mcp"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

const UsageText = "usage: heard <serve|mcp|search|sessions|overview|transcript|stats|ingest|job|propose-edit|drafts|hotwords|plaud> [flags]"

type IO struct {
	Getenv func(string) string
	Stdin  io.ReadCloser
	Stdout io.Writer
	Stderr io.Writer
}

type localFlags struct {
	dataDir          string
	embeddingBaseURL string
	embeddingAPIKey  string
	embeddingModel   string
}

func bindLocalFlags(fs *flag.FlagSet, getenv func(string) string, withEmbedding bool) *localFlags {
	lf := &localFlags{
		dataDir: cmp.Or(strings.TrimSpace(getenv("HEARD_DATA_DIR")), config.DefaultDataDir),
	}
	fs.StringVar(&lf.dataDir, "data-dir", lf.dataDir, "Data directory for SQLite DB and archives")
	if withEmbedding {
		lf.embeddingBaseURL = strings.TrimSpace(getenv("HEARD_EMBEDDING_BASE_URL"))
		lf.embeddingAPIKey = strings.TrimSpace(getenv("HEARD_EMBEDDING_API_KEY"))
		lf.embeddingModel = strings.TrimSpace(getenv("HEARD_EMBEDDING_MODEL"))
		fs.StringVar(&lf.embeddingBaseURL, "embedding-base-url", lf.embeddingBaseURL, "Optional cloud embedding base URL")
		fs.StringVar(&lf.embeddingAPIKey, "embedding-api-key", lf.embeddingAPIKey, "Optional cloud embedding API key")
		fs.StringVar(&lf.embeddingModel, "embedding-model", lf.embeddingModel, "Optional cloud embedding model")
	}
	return lf
}

func openLocalService(ctx context.Context, lf *localFlags, needIngest bool) (*service.Service, func(), error) {
	dataDir := strings.TrimSpace(lf.dataDir)
	if dataDir == "" {
		return nil, nil, errors.New("data-dir must not be empty")
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		return nil, nil, fmt.Errorf("open database: %w", err)
	}
	cleanup := func() {
		_ = store.Close()
	}

	var ingestSvc *ingest.Service
	if needIngest {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ingestSvc, err = ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("init ingest service: %w", err)
		}
	}

	var embedder provider.EmbeddingProvider
	if lf.embeddingBaseURL != "" || lf.embeddingAPIKey != "" || lf.embeddingModel != "" {
		embedder, err = provider.NewOpenAICompatEmbedding(provider.OpenAICompatEmbeddingConfig{
			BaseURL: lf.embeddingBaseURL,
			APIKey:  lf.embeddingAPIKey,
			Model:   lf.embeddingModel,
		})
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("init embedding provider: %w", err)
		}
	}

	svc, err := service.New(store, ingestSvc, embedder)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("init service: %w", err)
	}
	return svc, cleanup, nil
}

func Run(ctx context.Context, args []string, stdio IO) error {
	if len(args) == 0 {
		return errors.New(UsageText)
	}
	if stdio.Getenv == nil {
		stdio.Getenv = os.Getenv
	}
	if stdio.Stdout == nil {
		stdio.Stdout = os.Stdout
	}
	if stdio.Stderr == nil {
		stdio.Stderr = os.Stderr
	}

	switch args[0] {
	case "mcp":
		return runMCP(ctx, args[1:], stdio)
	case "search":
		return runSearch(ctx, args[1:], stdio)
	case "sessions":
		return runSessions(ctx, args[1:], stdio)
	case "overview":
		return runOverview(ctx, args[1:], stdio)
	case "transcript":
		return runTranscript(ctx, args[1:], stdio)
	case "stats":
		return runStats(ctx, args[1:], stdio)
	case "ingest":
		return runIngest(ctx, args[1:], stdio)
	case "job":
		return runJob(ctx, args[1:], stdio)
	case "propose-edit":
		return runProposeEdit(ctx, args[1:], stdio)
	case "drafts":
		return runDrafts(ctx, args[1:], stdio)
	case "hotwords":
		return runHotwords(ctx, args[1:], stdio)
	case "plaud":
		return runPlaud(ctx, args[1:], stdio)
	default:
		return fmt.Errorf("unknown subcommand %q (%s)", args[0], UsageText)
	}
}

func runMCP(ctx context.Context, args []string, stdio IO) error {
	if len(args) == 0 || args[0] != "stdio" {
		return errors.New("usage: heard mcp stdio [--data-dir DIR]")
	}
	fs := flag.NewFlagSet("mcp stdio", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, true)
	if err := parseFlagsNoPositionals(fs, args[1:]); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, true)
	if err != nil {
		return err
	}
	defer cleanup()

	if stdio.Stdin == nil || (stdio.Stdin == os.Stdin && stdio.Stdout == os.Stdout) {
		return mcp.RunStdio(ctx, svc)
	}
	wc, ok := stdio.Stdout.(io.WriteCloser)
	if !ok {
		wc = nopWriteCloser{Writer: stdio.Stdout}
	}
	return mcp.RunIO(ctx, svc, stdio.Stdin, wc)
}

func runSearch(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, true)

	var (
		in     service.SearchMemoriesInput
		asJSON bool
	)
	fs.StringVar(&in.Query, "query", "", "Search query text")
	fs.StringVar(&in.From, "from", "", "Optional RFC 3339 start timestamp")
	fs.StringVar(&in.To, "to", "", "Optional RFC 3339 end timestamp")
	fs.StringVar(&in.SourceType, "source-type", "", "Optional source type filter")
	fs.StringVar(&in.SourceApp, "source-app", "", "Optional meeting app filter")
	fs.StringVar(&in.Speaker, "speaker", "", "Optional speaker label or display name filter")
	fs.IntVar(&in.Limit, "limit", 0, "Maximum results (default 10, max 100)")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.SearchMemories(ctx, in)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	for _, h := range out.Results {
		fmt.Fprintf(stdio.Stdout, "%s | %s | %s | %s (%dms-%dms) [%.3f %s]\n  %s\n",
			h.StartedAt, cmp.Or(h.Title, h.SessionID), cmp.Or(h.SourceApp, h.SourceType),
			h.Speaker, h.StartMs, h.EndMs, h.Score, h.MatchType, h.Snippet)
	}
	return nil
}

func runSessions(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		in     service.ListSessionsInput
		asJSON bool
	)
	fs.StringVar(&in.From, "from", "", "Optional RFC 3339 start timestamp")
	fs.StringVar(&in.To, "to", "", "Optional RFC 3339 end timestamp")
	fs.StringVar(&in.SourceType, "source-type", "", "Optional source type filter")
	fs.StringVar(&in.SourceApp, "source-app", "", "Optional meeting app filter")
	fs.StringVar(&in.Tag, "tag", "", "Optional tag filter")
	fs.IntVar(&in.Limit, "limit", 0, "Maximum sessions per page (default 20, max 100)")
	fs.StringVar(&in.Cursor, "cursor", "", "Pagination cursor")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.ListSessions(ctx, in)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	for _, s := range out.Sessions {
		fmt.Fprintf(stdio.Stdout, "%s\t%s\t%s\t%dms\t%s\n",
			s.SessionID, s.StartedAt, cmp.Or(s.Title, "(untitled)"), s.DurationMs, s.Status)
	}
	if out.NextCursor != "" {
		fmt.Fprintf(stdio.Stdout, "next_cursor: %s\n", out.NextCursor)
	}
	return nil
}

func runOverview(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("overview", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		sessionID string
		asJSON    bool
	)
	fs.StringVar(&sessionID, "session-id", "", "Session ID")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.GetSessionOverview(ctx, sessionID)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	fmt.Fprintf(stdio.Stdout, "%s (%s)\nTime: %s -> %s (%dms)\nSummary: %s\nPages: %d | Pending Drafts: %d\n",
		cmp.Or(out.Title, "(untitled)"), out.SessionID, out.StartedAt, out.EndedAt,
		out.DurationMs, out.Summary, out.TranscriptTotalPages, out.PendingDraftsCount)
	return nil
}

func runTranscript(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("transcript", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		sessionID string
		pageVal   int
		fromMsVal int64
		pageSize  int
		asJSON    bool
	)
	fs.StringVar(&sessionID, "session-id", "", "Session ID")
	fs.IntVar(&pageVal, "page", 0, "1-based page number")
	fs.Int64Var(&fromMsVal, "from-ms", 0, "Start offset in milliseconds")
	fs.IntVar(&pageSize, "page-size", 0, "Target runes per page (200..500, default 350)")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	in := service.GetTranscriptPageInput{
		SessionID: sessionID,
		PageSize:  pageSize,
	}
	if setFlags["page"] {
		in.Page = new(pageVal)
	}
	if setFlags["from-ms"] {
		in.FromMs = new(fromMsVal)
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.GetTranscriptPage(ctx, in)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	for _, e := range out.Entries {
		fmt.Fprintf(stdio.Stdout, "[%dms-%dms] %s: %s\n", e.StartMs, e.EndMs, e.Speaker, e.Text)
	}
	return nil
}

func runStats(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		in     service.GetVoiceStatsInput
		asJSON bool
	)
	fs.StringVar(&in.Period, "period", "week", "Aggregation period: day, week, month, custom")
	fs.StringVar(&in.From, "from", "", "Optional RFC 3339 start timestamp")
	fs.StringVar(&in.To, "to", "", "Optional RFC 3339 end timestamp")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.GetVoiceStats(ctx, in)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	fmt.Fprintf(stdio.Stdout, "Period: %s (%s -> %s)\nSessions: %d | Duration: %dms | Self Ratio: %.2f | Turns: %d | Action Items: %d (%d completed)\n",
		out.Period, out.From, out.To, out.SessionCount, out.TotalDurationMs, out.SelfTalkRatio, out.TotalTurns, out.ActionItemsTotal, out.ActionItemsCompleted)
	return nil
}

func runIngest(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		filePath string
		metaArg  string
		asJSON   bool
	)
	fs.StringVar(&filePath, "file", "", "Path to local audio file")
	fs.StringVar(&metaArg, "meta", "", "JSON string or @path/to/meta.json")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	rawMeta, err := readInlineOrFileJSON(metaArg, "meta")
	if err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, true)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.IngestAudioRawMeta(ctx, filePath, rawMeta)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	fmt.Fprintf(stdio.Stdout, "job_id=%s session_id=%s asset_id=%s deduplicated=%v status=%s\n",
		out.JobID, out.SessionID, out.AssetID, out.Deduplicated, out.Status)
	return nil
}

func runJob(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("job", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		jobID  string
		asJSON bool
	)
	fs.StringVar(&jobID, "job-id", "", "Job ID")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.GetJobStatus(ctx, jobID)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	fmt.Fprintf(stdio.Stdout, "job_id=%s session_id=%s status=%s stage=%s\n",
		out.JobID, out.SessionID, out.Status, out.Stage)
	return nil
}

func runProposeEdit(ctx context.Context, args []string, stdio IO) error {
	fs := flag.NewFlagSet("propose-edit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		sessionID  string
		editType   string
		payloadArg string
		reason     string
		asJSON     bool
	)
	fs.StringVar(&sessionID, "session-id", "", "Session ID")
	fs.StringVar(&editType, "edit-type", "", "Edit type: rename_speaker, update_summary, update_title, update_todos")
	fs.StringVar(&payloadArg, "payload", "", "JSON payload string or @path/to/payload.json")
	fs.StringVar(&reason, "reason", "", "Reason for proposed edit")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args); err != nil {
		return err
	}

	rawPayload, err := readInlineOrFileJSON(payloadArg, "payload")
	if err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	out, err := svc.ProposeEditRawPayload(ctx, sessionID, editType, rawPayload, reason)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONOutput(stdio.Stdout, out)
	}
	fmt.Fprintf(stdio.Stdout, "draft_id=%s status=%s diff=%s\n", out.DraftID, out.Status, out.DiffPreview)
	return nil
}

func runDrafts(ctx context.Context, args []string, stdio IO) error {
	if len(args) == 0 {
		return errors.New("usage: heard drafts <list|approve|reject> [flags]")
	}
	action := args[0]
	fs := flag.NewFlagSet("drafts "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		sessionID string
		draftID   string
		status    string
		asJSON    bool
	)
	fs.StringVar(&sessionID, "session-id", "", "Optional session ID filter")
	fs.StringVar(&draftID, "draft-id", "", "Draft ID")
	fs.StringVar(&status, "status", "", "Optional status filter (pending_review, approved, rejected)")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	if err := parseFlagsNoPositionals(fs, args[1:]); err != nil {
		return err
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	switch action {
	case "list":
		items, err := svc.ListDrafts(ctx, service.ListDraftsInput{
			SessionID: sessionID,
			Status:    status,
		})
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, map[string]any{"drafts": items})
		}
		for _, d := range items {
			fmt.Fprintf(stdio.Stdout, "%s\t%s\t%s\t%s\t%s\n",
				d.DraftID, d.SessionID, d.EditType, d.Status, d.DiffPreview)
		}
		return nil

	case "approve":
		item, err := svc.ApproveDraftForSession(ctx, draftID, sessionID)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, item)
		}
		fmt.Fprintf(stdio.Stdout, "approved draft %s (%s)\n", item.DraftID, item.DiffPreview)
		return nil

	case "reject":
		item, err := svc.RejectDraftForSession(ctx, draftID, sessionID)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, item)
		}
		fmt.Fprintf(stdio.Stdout, "rejected draft %s (%s)\n", item.DraftID, item.DiffPreview)
		return nil

	default:
		return fmt.Errorf("unknown drafts action %q (expected list, approve, or reject)", action)
	}
}

func runHotwords(ctx context.Context, args []string, stdio IO) error {
	if len(args) == 0 {
		return errors.New("usage: heard hotwords <list|add|remove> [flags] [terms...]")
	}
	action := args[0]
	fs := flag.NewFlagSet("hotwords "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var asJSON bool
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	var (
		terms []string
		err   error
	)
	switch action {
	case "list":
		if err = parseFlagsNoPositionals(fs, args[1:]); err != nil {
			return err
		}
	case "add", "remove":
		terms, err = parseHotwordsArgs(fs, args[1:])
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown hotwords action %q (expected list, add, or remove)", action)
	}

	svc, cleanup, err := openLocalService(ctx, lf, false)
	if err != nil {
		return err
	}
	defer cleanup()

	switch action {
	case "list":
		items, err := svc.ListHotwords(ctx)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, map[string]any{"hotwords": items})
		}
		for _, hw := range items {
			if _, err := fmt.Fprintf(stdio.Stdout, "%s\t%s\n", hw.Term, hw.CreatedAt); err != nil {
				return fmt.Errorf("write hotwords output: %w", err)
			}
		}
		return nil

	case "add":
		out, err := svc.AddHotwords(ctx, terms)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, out)
		}
		if _, err := fmt.Fprintf(stdio.Stdout, "added=%d total=%d\n", out.Added, out.Total); err != nil {
			return fmt.Errorf("write hotwords output: %w", err)
		}
		return nil

	case "remove":
		out, err := svc.DeleteHotwords(ctx, terms)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, out)
		}
		if _, err := fmt.Fprintf(stdio.Stdout, "deleted=%d total=%d\n", out.Deleted, out.Total); err != nil {
			return fmt.Errorf("write hotwords output: %w", err)
		}
		return nil
	}
	return nil
}

func runPlaud(ctx context.Context, args []string, stdio IO) error {
	if len(args) == 0 {
		return errors.New("usage: heard plaud <import-token|status|sync> [flags]")
	}
	action := args[0]
	fs := flag.NewFlagSet("plaud "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := bindLocalFlags(fs, stdio.Getenv, false)

	var (
		fromPath     string
		tokenFile    string
		apiBase      string
		readAPIBase  string
		refreshURL   string
		clientID     string
		maxFileBytes int64
		asJSON       bool
	)
	envTokenFile := strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_TOKEN_FILE"))
	fs.StringVar(&tokenFile, "token-file", envTokenFile, "Path to managed Plaud token JSON file (default <data-dir>/plaud-tokens.json)")
	fs.StringVar(&clientID, "client-id", strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_CLIENT_ID")), "Optional Plaud OAuth2 client_id")
	fs.BoolVar(&asJSON, "json", false, "Output JSON")

	switch action {
	case "import-token":
		fs.StringVar(&fromPath, "from", "", "Source Plaud token file (default ~/.plaud/tokens-identity.json or ~/.plaud/tokens.json)")
	case "status":
	case "sync":
		defaultMaxBytes := config.DefaultPlaudMaxFileBytes
		if raw := strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_MAX_FILE_BYTES")); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid HEARD_PLAUD_MAX_FILE_BYTES %q: %w", raw, err)
			}
			defaultMaxBytes = n
		}
		fs.StringVar(&apiBase, "api-base", cmp.Or(strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_API_BASE")), config.DefaultPlaudAPIBaseURL), "Plaud Developer API base URL")
		fs.StringVar(&readAPIBase, "read-api-base", strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_READ_API_BASE")), "Optional Plaud V2 read API base URL override")
		fs.StringVar(&refreshURL, "refresh-url", strings.TrimSpace(stdio.Getenv("HEARD_PLAUD_REFRESH_URL")), "Optional Plaud OAuth token refresh URL override")
		fs.Int64Var(&maxFileBytes, "max-file-bytes", defaultMaxBytes, "Maximum Plaud audio file size in bytes")
	default:
		return fmt.Errorf("unknown plaud action %q (expected import-token, status, or sync)", action)
	}

	if err := parseFlagsNoPositionals(fs, args[1:]); err != nil {
		return err
	}

	dataDir := strings.TrimSpace(lf.dataDir)
	if dataDir == "" {
		return errors.New("data-dir must not be empty")
	}
	if strings.TrimSpace(tokenFile) == "" {
		tokenFile = filepath.Join(dataDir, "plaud-tokens.json")
	}

	switch action {
	case "import-token":
		if isHeardDBPath(dataDir, tokenFile) {
			return errors.New("refusing to write plaud tokens to heard database path")
		}
		if strings.TrimSpace(fromPath) == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("resolve home directory for default --from path: %w", err)
			}
			fromPath = pullsync.DefaultPlaudCLITokenPath(home)
		}
		summary, err := pullsync.ImportPlaudTokenFile(fromPath, tokenFile, clientID)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, summary)
		}
		if _, err := fmt.Fprintf(stdio.Stdout, "imported token_file=%s mode=%s permissions=%s refresh=%v expires_at=%s\n",
			summary.TokenFile, cmp.Or(summary.AuthMode, "unknown"), summary.Permissions, summary.HasRefreshToken, cmp.Or(summary.ExpiresAt, "unknown")); err != nil {
			return fmt.Errorf("write plaud import output: %w", err)
		}
		return nil

	case "status":
		tokenSummary, err := pullsync.InspectPlaudTokenFile(tokenFile, time.Now().UTC(), clientID)
		if err != nil {
			return err
		}
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer store.Close()

		cur, hasCursor, err := store.GetPullSyncCursor(ctx, pullsync.PlaudSourceName)
		if err != nil {
			return fmt.Errorf("load plaud sync cursor: %w", err)
		}
		out := struct {
			Token  pullsync.PlaudTokenSummary `json:"token"`
			Cursor *db.PullSyncCursor         `json:"cursor,omitempty"`
		}{
			Token: tokenSummary,
		}
		if hasCursor {
			out.Cursor = &cur
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, out)
		}
		if _, err := fmt.Fprintf(stdio.Stdout, "token_present=%v mode=%s permissions=%s expired=%v refresh=%v\n",
			tokenSummary.Present, cmp.Or(tokenSummary.AuthMode, "none"), cmp.Or(tokenSummary.Permissions, "none"), tokenSummary.Expired, tokenSummary.HasRefreshToken); err != nil {
			return fmt.Errorf("write plaud status output: %w", err)
		}
		if hasCursor {
			if _, err := fmt.Fprintf(stdio.Stdout, "cursor=%s last_synced_at=%s last_error=%s\n",
				cmp.Or(cur.Cursor, "(empty)"), cmp.Or(cur.LastSyncedAt, "(never)"), cmp.Or(cur.LastError, "(none)")); err != nil {
				return fmt.Errorf("write plaud cursor output: %w", err)
			}
		}
		return nil

	case "sync":
		if maxFileBytes <= 0 || maxFileBytes > config.DefaultPlaudMaxFileBytes {
			return fmt.Errorf("max-file-bytes must be between 1 and %d", config.DefaultPlaudMaxFileBytes)
		}
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer store.Close()

		discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
		warnWriter := stdio.Stderr
		if warnWriter == nil {
			warnWriter = io.Discard
		}
		warnLogger := slog.New(slog.NewTextHandler(warnWriter, &slog.HandlerOptions{Level: slog.LevelWarn}))
		ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), discardLogger)
		if err != nil {
			return fmt.Errorf("init ingest service: %w", err)
		}
		runner, err := pullsync.NewRunner(pullsync.RunnerConfig{
			Store:  store,
			Ingest: ingestSvc,
			Logger: discardLogger,
		})
		if err != nil {
			return fmt.Errorf("init pullsync runner: %w", err)
		}
		adapter, err := pullsync.NewPlaudAdapter(pullsync.PlaudAdapterConfig{
			APIBaseURL:     apiBase,
			ReadAPIBaseURL: readAPIBase,
			RefreshURL:     refreshURL,
			TokenFile:      tokenFile,
			ClientID:       clientID,
			MaxFileBytes:   maxFileBytes,
			Logger:         warnLogger,
			IsSynced: func(checkCtx context.Context, externalID string) bool {
				existing, ok, err := store.GetPullSyncItem(checkCtx, pullsync.PlaudSourceName, externalID)
				if err != nil || !ok {
					return false
				}
				intact, checkErr := ingestSvc.IsAssetArchiveIntact(checkCtx, existing.AssetID)
				return checkErr == nil && intact
			},
		})
		if err != nil {
			return err
		}

		stats, err := runner.SyncOnce(ctx, adapter)
		if errors.Is(err, db.ErrPullSyncCursorConflict) {
			stats, err = runner.SyncOnce(ctx, adapter)
		}
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSONOutput(stdio.Stdout, stats)
		}
		if _, err := fmt.Fprintf(stdio.Stdout, "source=%s pages=%d ingested=%d skipped=%d cursor=%s\n",
			stats.SourceName, stats.Pages, stats.Ingested, stats.Skipped, cmp.Or(stats.Cursor, "(empty)")); err != nil {
			return fmt.Errorf("write plaud sync output: %w", err)
		}
		return nil
	}
	return nil
}

func isHeardDBPath(dataDir, candidate string) bool {
	candAbs, err := canonicalPath(candidate)
	if err != nil {
		return false
	}
	for _, name := range []string{"heard.db", "heard.db-wal", "heard.db-shm"} {
		dbTarget := filepath.Join(dataDir, name)
		dbAbs, err := canonicalPath(dbTarget)
		if err == nil && candAbs == dbAbs {
			return true
		}
		if ci, err1 := os.Stat(candidate); err1 == nil {
			if di, err2 := os.Stat(dbTarget); err2 == nil && os.SameFile(ci, di) {
				return true
			}
		}
	}
	return false
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(p))
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(resolved, filepath.Base(abs)), nil
	}
	return filepath.Clean(abs), nil
}

func parseHotwordsArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var (
		flagArgs []string
		terms    []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			terms = append(terms, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagArgs = append(flagArgs, arg)
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") {
				if f := fs.Lookup(name); f != nil {
					type boolFlagger interface{ IsBoolFlag() bool }
					if bf, ok := f.Value.(boolFlagger); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flagArgs = append(flagArgs, args[i])
						}
					}
				}
			}
			continue
		}
		terms = append(terms, arg)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}
	return terms, nil
}

func parseFlagsNoPositionals(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	return nil
}

func readInlineOrFileJSON(arg, fieldName string) ([]byte, error) {
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		return nil, fmt.Errorf("--%s is required", fieldName)
	}
	if path, ok := strings.CutPrefix(trimmed, "@"); ok {
		b, err := os.ReadFile(strings.TrimSpace(path))
		if err != nil {
			return nil, fmt.Errorf("read --%s file: %w", fieldName, err)
		}
		return b, nil
	}
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		if info, err := os.Stat(trimmed); err == nil && info.Mode().IsRegular() {
			b, readErr := os.ReadFile(trimmed)
			if readErr != nil {
				return nil, fmt.Errorf("read --%s file: %w", fieldName, readErr)
			}
			return b, nil
		}
	}
	return []byte(trimmed), nil
}

func writeJSONOutput(w io.Writer, v any) error {
	b, err := json.Marshal(v, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal json output: %w", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("write json output: %w", err)
	}
	return nil
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }
