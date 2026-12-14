package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

const (
	ServerName    = "heard"
	ServerVersion = "0.1.0"
)

type getSessionOverviewArgs struct {
	SessionID string `json:"session_id" jsonschema:"Target session ID"`
}

func NewServer(svc *service.Service) *sdkmcp.Server {
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    ServerName,
		Version: ServerVersion,
	}, nil)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "search_memories",
		Description: "Hybrid full-text (FTS5) and semantic (in-memory cosine) search across personal voice memories with date/timezone or time range, kind, source, app, and speaker filters; excludes media_or_noise unless include_noise is true and excludes folded duplicate sessions unless include_duplicates is true (reporting hidden_noise_count and hidden_duplicate_count), returning wall-clock start_at/end_at timestamps.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.SearchMemoriesInput) (*sdkmcp.CallToolResult, service.SearchMemoriesOutput, error) {
		out, err := svc.SearchMemories(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_sessions",
		Description: "List voice memory sessions or fetch a chronological daily timeline (via date + timezone, defaulting to order=asc) with kind, source, app, tag filters, cursor pagination, media_or_noise folding (hidden_noise_count unless include_noise=true), and duplicate session folding (hidden_duplicate_count unless include_duplicates=true).",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ListSessionsInput) (*sdkmcp.CallToolResult, service.ListSessionsOutput, error) {
		out, err := svc.ListSessions(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_session_overview",
		Description: "Read a single session's kind, duplicate_of_session_id/duplicate_sessions folding links, summary, key conclusions, speakers with talk duration/ratio stats, total transcript pages, inline pending_drafts (up to 20 most recent), and pending_drafts_count.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in getSessionOverviewArgs) (*sdkmcp.CallToolResult, service.SessionOverview, error) {
		out, err := svc.GetSessionOverview(ctx, in.SessionID)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_transcript_page",
		Description: "Fetch a paginated slice (200-500 runes per page) of verbatim transcript segments with resolved speaker names, original speaker labels, millisecond offsets, and wall-clock start_at/end_at timestamps.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetTranscriptPageInput) (*sdkmcp.CallToolResult, service.TranscriptPageOutput, error) {
		out, err := svc.GetTranscriptPage(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_voice_stats",
		Description: "Aggregate structured voice memory statistics (total duration, session count, by_kind/by_source_type/by_source_app breakdown, self vs remote talk ratio, turns, top tags) for day/week/month/custom windows; excludes media_or_noise unless include_noise is true and excludes folded duplicate sessions unless include_duplicates is true.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetVoiceStatsInput) (*sdkmcp.CallToolResult, service.VoiceStatsOutput, error) {
		out, err := svc.GetVoiceStats(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "propose_edit",
		Description: "Create a pending_review edit draft with diff preview for rename_speaker, update_summary, or update_title. Rejects duplicate pending drafts with identical payload and never mutates original transcripts.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ProposeEditInput) (*sdkmcp.CallToolResult, service.ProposeEditOutput, error) {
		out, err := svc.ProposeEdit(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "manage_hotwords",
		Description: "View, add, or delete personal ASR hotwords (names, acronyms, domain terms) in one call. Omit both add and delete to list current hotwords; when both are given, deletes apply before adds atomically.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ManageHotwordsInput) (*sdkmcp.CallToolResult, service.ManageHotwordsOutput, error) {
		out, err := svc.ManageHotwords(ctx, in)
		return nil, out, err
	})

	return srv
}

func NewStreamableHTTPHandler(svc *service.Service, logger *slog.Logger) http.Handler {
	srv := NewServer(svc)
	return sdkmcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *sdkmcp.Server { return srv },
		&sdkmcp.StreamableHTTPOptions{
			Logger:                     logger,
			SessionTimeout:             30 * time.Minute,
			DisableLocalhostProtection: true,
		},
	)
}
