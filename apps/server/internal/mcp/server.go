package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

const (
	ServerName    = "heard"
	ServerVersion = "0.1.0"
)

type emptyArgs struct{}

type getSessionOverviewArgs struct {
	SessionID string `json:"session_id" jsonschema:"Target session ID"`
}

type getJobStatusArgs struct {
	JobID string `json:"job_id" jsonschema:"Target transcription job ID"`
}

type listDraftsArgs struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"Optional session ID filter"`
	Status    string `json:"status,omitempty" jsonschema:"Optional draft status filter: pending_review (default), approved, rejected, or all"`
	Limit     int    `json:"limit,omitzero" jsonschema:"Maximum drafts to return (default 20, max 100)"`
}

type listDraftsOutput struct {
	Drafts []service.EditDraftItem `json:"drafts"`
	Total  int                     `json:"total"`
}

type listHotwordsOutput struct {
	Hotwords []service.HotwordItem `json:"hotwords"`
	Total    int                   `json:"total"`
}

type hotwordsArgs struct {
	Words []string `json:"words" jsonschema:"Non-empty list of personal ASR hotwords (names, acronyms, domain terms)"`
}

func NewServer(svc *service.Service) *sdkmcp.Server {
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    ServerName,
		Version: ServerVersion,
	}, nil)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "search_memories",
		Description: "Hybrid full-text (FTS5) and semantic (in-memory cosine) search across personal voice memories with time, source, app, and speaker filters.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.SearchMemoriesInput) (*sdkmcp.CallToolResult, service.SearchMemoriesOutput, error) {
		out, err := svc.SearchMemories(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_sessions",
		Description: "List historical voice sessions filtered by time range, source type, meeting app, or tag with cursor pagination (returns lightweight summaries without full transcripts).",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ListSessionsInput) (*sdkmcp.CallToolResult, service.ListSessionsOutput, error) {
		out, err := svc.ListSessions(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_session_overview",
		Description: "Read a single session's summary, key conclusions, action items, speakers with talk duration/ratio stats, total transcript pages, and pending drafts count.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in getSessionOverviewArgs) (*sdkmcp.CallToolResult, service.SessionOverview, error) {
		out, err := svc.GetSessionOverview(ctx, in.SessionID)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_transcript_page",
		Description: "Fetch a paginated slice (200-500 runes per page) of verbatim transcript segments with resolved speaker names, original speaker labels, and millisecond timestamps.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetTranscriptPageInput) (*sdkmcp.CallToolResult, service.TranscriptPageOutput, error) {
		out, err := svc.GetTranscriptPage(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_voice_stats",
		Description: "Aggregate structured voice memory statistics (total duration, session count, source/app breakdown, self vs remote talk ratio, turns, top tags, action items) for day/week/month/custom windows.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetVoiceStatsInput) (*sdkmcp.CallToolResult, service.VoiceStatsOutput, error) {
		out, err := svc.GetVoiceStats(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_job_status",
		Description: "Poll the processing status and stage of an audio transcription job.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in getJobStatusArgs) (*sdkmcp.CallToolResult, service.JobStatusOutput, error) {
		out, err := svc.GetJobStatus(ctx, in.JobID)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "propose_edit",
		Description: "Create a pending_review edit draft with diff preview for rename_speaker, update_summary, update_title, or update_todos. Never mutates original transcripts.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ProposeEditInput) (*sdkmcp.CallToolResult, service.ProposeEditOutput, error) {
		out, err := svc.ProposeEdit(ctx, in)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_drafts",
		Description: "List edit drafts filtered by optional session_id, status (default pending_review; supports pending_review, approved, rejected, or all), and limit. Check before calling propose_edit to avoid duplicate proposals.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in listDraftsArgs) (*sdkmcp.CallToolResult, listDraftsOutput, error) {
		status := strings.TrimSpace(in.Status)
		switch status {
		case "":
			status = "pending_review"
		case "all":
			status = ""
		}
		limit := in.Limit
		if limit == 0 {
			limit = service.DefaultDraftsLimit
		}
		items, err := svc.ListDrafts(ctx, service.ListDraftsInput{
			SessionID: in.SessionID,
			Status:    status,
			Limit:     limit,
		})
		if err != nil {
			return nil, listDraftsOutput{}, err
		}
		return nil, listDraftsOutput{
			Drafts: items,
			Total:  len(items),
		}, nil
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_hotwords",
		Description: "List personal ASR hotwords (names, acronyms, domain terms) injected into cloud transcription requests.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ emptyArgs) (*sdkmcp.CallToolResult, listHotwordsOutput, error) {
		items, err := svc.ListHotwords(ctx)
		if err != nil {
			return nil, listHotwordsOutput{}, err
		}
		return nil, listHotwordsOutput{
			Hotwords: items,
			Total:    len(items),
		}, nil
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "add_hotwords",
		Description: "Add one or more personal ASR hotwords (names, acronyms, domain terms); trimmed and deduplicated.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in hotwordsArgs) (*sdkmcp.CallToolResult, service.AddHotwordsOutput, error) {
		out, err := svc.AddHotwords(ctx, in.Words)
		return nil, out, err
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "delete_hotwords",
		Description: "Delete one or more terms from the personal ASR hotword list.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in hotwordsArgs) (*sdkmcp.CallToolResult, service.DeleteHotwordsOutput, error) {
		out, err := svc.DeleteHotwords(ctx, in.Words)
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
