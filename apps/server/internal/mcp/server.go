package mcp

import (
	"context"
	"errors"
	"io"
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

type getJobStatusArgs struct {
	JobID string `json:"job_id" jsonschema:"Target transcription job ID"`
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
		Name:        "ingest_audio",
		Description: "Submit a local audio file with ingest-meta.schema.json metadata into the idempotent processing queue.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.IngestAudioInput) (*sdkmcp.CallToolResult, service.IngestAudioOutput, error) {
		out, err := svc.IngestAudio(ctx, in)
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

	return srv
}

func RunStdio(ctx context.Context, svc *service.Service) error {
	if svc == nil {
		return errors.New("service is required")
	}
	return NewServer(svc).Run(ctx, &sdkmcp.StdioTransport{})
}

func RunIO(ctx context.Context, svc *service.Service, r io.ReadCloser, w io.WriteCloser) error {
	if svc == nil {
		return errors.New("service is required")
	}
	return NewServer(svc).Run(ctx, &sdkmcp.IOTransport{Reader: r, Writer: w})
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
