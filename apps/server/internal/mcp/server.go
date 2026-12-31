package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

const (
	ServerName    = "heard"
	ServerVersion = "0.1.6"
)

type getSessionOverviewArgs struct {
	SessionID string `json:"session_id" jsonschema:"Target session ID"`
}

// mcpTranscriptPageOutput mirrors service.TranscriptPageOutput without
// raw_sources so MCP OutputSchema and tool responses stay compact and never
// expose HTTP-only raw source maps.
type mcpTranscriptPageOutput struct {
	SessionID  string                    `json:"session_id"`
	StartedAt  string                    `json:"started_at,omitempty"`
	Entries    []service.TranscriptEntry `json:"entries"`
	Page       int                       `json:"page"`
	TotalPages int                       `json:"total_pages"`
	HasMore    bool                      `json:"has_more"`
	NextPage   *int                      `json:"next_page,omitempty"`
	NextFromMs *int64                    `json:"next_from_ms,omitempty"`
}

const proposeEditInputSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["session_id", "edit_type", "payload", "reason"],
  "properties": {
    "session_id": {
      "type": "string",
      "minLength": 1,
      "description": "Target session ID"
    },
    "edit_type": {
      "type": "string",
      "enum": ["rename_speaker", "update_title", "update_summary", "update_kind", "update_tags"],
      "description": "Edit action type: rename_speaker, update_title, update_summary, update_kind, or update_tags"
    },
    "payload": {
      "type": "object",
      "description": "Strict typed payload matching edit_type (unknown fields are rejected)"
    },
    "reason": {
      "type": "string",
      "minLength": 1,
      "description": "Reason explaining the proposed edit"
    }
  },
  "allOf": [
    {
      "if": {
        "properties": { "edit_type": { "const": "rename_speaker" } },
        "required": ["edit_type"]
      },
      "then": {
        "properties": {
          "payload": {
            "type": "object",
            "additionalProperties": false,
            "required": ["speaker_label", "display_name"],
            "properties": {
              "speaker_label": { "type": "string", "minLength": 1, "description": "Existing remote speaker label in the session (cannot be [我])" },
              "display_name": { "type": "string", "minLength": 1, "description": "Proposed real display name for the speaker" }
            }
          }
        }
      }
    },
    {
      "if": {
        "properties": { "edit_type": { "const": "update_title" } },
        "required": ["edit_type"]
      },
      "then": {
        "properties": {
          "payload": {
            "type": "object",
            "additionalProperties": false,
            "required": ["title"],
            "properties": {
              "title": { "type": "string", "minLength": 1, "description": "Proposed non-empty session title" }
            }
          }
        }
      }
    },
    {
      "if": {
        "properties": { "edit_type": { "const": "update_summary" } },
        "required": ["edit_type"]
      },
      "then": {
        "properties": {
          "payload": {
            "type": "object",
            "additionalProperties": false,
            "required": ["summary"],
            "properties": {
              "summary": { "type": "string", "minLength": 1, "description": "Proposed non-empty session summary" },
              "key_conclusions": {
                "type": "array",
                "items": { "type": "string" },
                "description": "Optional replacement list of key conclusions and follow-ups"
              }
            }
          }
        }
      }
    },
    {
      "if": {
        "properties": { "edit_type": { "const": "update_kind" } },
        "required": ["edit_type"]
      },
      "then": {
        "properties": {
          "payload": {
            "type": "object",
            "additionalProperties": false,
            "required": ["kind"],
            "properties": {
              "kind": {
                "type": "string",
                "enum": ["meeting", "conversation", "voice_note", "media_or_noise"],
                "description": "Proposed canonical session kind"
              }
            }
          }
        }
      }
    },
    {
      "if": {
        "properties": { "edit_type": { "const": "update_tags" } },
        "required": ["edit_type"]
      },
      "then": {
        "properties": {
          "payload": {
            "type": "object",
            "additionalProperties": false,
            "required": ["tags"],
            "properties": {
              "tags": {
                "type": "array",
                "items": { "type": "string", "minLength": 1 },
                "description": "Replacement array of normalized non-empty session tags (empty array clears tags)"
              }
            }
          }
        }
      }
    }
  ]
}`

const relistenAudioExcerptInputSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["session_id", "start_ms", "end_ms", "question"],
  "properties": {
    "session_id": {
      "type": "string",
      "minLength": 1,
      "description": "Target session ID"
    },
    "start_ms": {
      "type": "integer",
      "minimum": 0,
      "description": "Start offset in milliseconds relative to session start (>= 0)"
    },
    "end_ms": {
      "type": "integer",
      "minimum": 1,
      "description": "End offset in milliseconds relative to session start (> start_ms; max span 60000 ms)"
    },
    "question": {
      "type": "string",
      "minLength": 1,
      "description": "Specific question or ambiguous phrase to verify against the original audio"
    }
  }
}`

func NewServer(svc *service.Service) *sdkmcp.Server {
	return newServer(svc, slog.Default())
}

func newServer(svc *service.Service, logger *slog.Logger) *sdkmcp.Server {
	if logger == nil {
		logger = slog.Default()
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    ServerName,
		Version: ServerVersion,
	}, nil)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "search_memories",
		Description: "Hybrid full-text (FTS5 over transcript segments plus session title, summary, and key conclusions) and semantic (in-memory cosine) search across personal voice memories with date/timezone or time range, kind, source, app, and speaker filters; still returns self_participated=false sessions (exposing self_participated on each hit), excludes media_or_noise unless include_noise is true and excludes folded duplicate sessions unless include_duplicates is true (reporting hidden_noise_count and hidden_duplicate_count), returning wall-clock start_at/end_at timestamps.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.SearchMemoriesInput) (*sdkmcp.CallToolResult, service.SearchMemoriesOutput, error) {
		out, err := svc.SearchMemories(ctx, in)
		return nil, out, sanitizeToolError(logger, "search_memories", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_sessions",
		Description: "List voice memory sessions or fetch a chronological daily timeline (via date + timezone, defaulting to order=asc) with kind, source, app, tag filters, cursor pagination, media_or_noise folding (hidden_noise_count unless include_noise=true), duplicate session folding (hidden_duplicate_count unless include_duplicates=true), and self_participated=false folding (hidden_not_participated_count unless include_not_participated=true or self_participated filter is set).",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ListSessionsInput) (*sdkmcp.CallToolResult, service.ListSessionsOutput, error) {
		out, err := svc.ListSessions(ctx, in)
		return nil, out, sanitizeToolError(logger, "list_sessions", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_session_overview",
		Description: "Read a single session's kind, self_participated flag, duplicate_of_session_id/duplicate_sessions folding links, summary, key conclusions, speakers with talk duration/ratio stats, total transcript pages, inline pending_drafts (up to 20 most recent), and pending_drafts_count.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in getSessionOverviewArgs) (*sdkmcp.CallToolResult, service.SessionOverview, error) {
		out, err := svc.GetSessionOverview(ctx, in.SessionID)
		return nil, out, sanitizeToolError(logger, "get_session_overview", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_transcript_page",
		Description: "Fetch a paginated slice (200-500 runes per page) of verbatim transcript segments with resolved speaker names, original speaker labels, millisecond offsets, and wall-clock start_at/end_at timestamps.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetTranscriptPageInput) (*sdkmcp.CallToolResult, mcpTranscriptPageOutput, error) {
		in.IncludeRawSources = false
		out, err := svc.GetTranscriptPage(ctx, in)
		return nil, mcpTranscriptPageOutput{
			SessionID:  out.SessionID,
			StartedAt:  out.StartedAt,
			Entries:    out.Entries,
			Page:       out.Page,
			TotalPages: out.TotalPages,
			HasMore:    out.HasMore,
			NextPage:   out.NextPage,
			NextFromMs: out.NextFromMs,
		}, sanitizeToolError(logger, "get_transcript_page", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "list_speakers",
		Description: "List known speakers from the personal speaker directory (speaker_id, display_name, is_self, notes, session_count, verified_embedding_count, embeddings_by_source_type) with optional substring query and limit/offset pagination.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ListSpeakersInput) (*sdkmcp.CallToolResult, service.ListSpeakersOutput, error) {
		out, err := svc.ListSpeakersDirectory(ctx, in)
		return nil, out, sanitizeToolError(logger, "list_speakers", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_pipeline_status",
		Description: "Inspect live pipeline and job queue health (queued/processing/failed/done counts, active job stages, recent sanitized failures, and ASR/local-infer/LLM/embedding/voiceprint runtime readiness when available).",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetPipelineStatusInput) (*sdkmcp.CallToolResult, service.PipelineStatusOutput, error) {
		out, err := svc.GetPipelineStatus(ctx, in)
		return nil, out, sanitizeToolError(logger, "get_pipeline_status", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "get_voice_stats",
		Description: "Aggregate structured voice memory statistics across completed (status=done) sessions (total duration, session count, by_kind/by_source_type/by_source_app breakdown, self vs remote talk ratio, turns, top tags) for calendar day/week/month or custom windows in the requested IANA timezone (defaulting to server timezone); excludes media_or_noise unless include_noise is true and excludes folded duplicate sessions unless include_duplicates is true.",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.GetVoiceStatsInput) (*sdkmcp.CallToolResult, service.VoiceStatsOutput, error) {
		out, err := svc.GetVoiceStats(ctx, in)
		return nil, out, sanitizeToolError(logger, "get_voice_stats", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "propose_edit",
		Description: "Create a pending_review edit draft with diff preview for rename_speaker, update_title, update_summary, update_kind, or update_tags. Enforces a strict typed payload schema per edit_type, rejects duplicate pending drafts with identical payload, and never mutates original transcripts.",
		InputSchema: json.RawMessage(proposeEditInputSchemaJSON),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ProposeEditInput) (*sdkmcp.CallToolResult, service.ProposeEditOutput, error) {
		out, err := svc.ProposeEdit(ctx, in)
		return nil, out, sanitizeToolError(logger, "propose_edit", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "manage_hotwords",
		Description: "View, add, or delete personal ASR hotwords (names, acronyms, domain terms) in one call. Omit both add and delete to list current hotwords; when both are given, deletes apply before adds atomically.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.ManageHotwordsInput) (*sdkmcp.CallToolResult, service.ManageHotwordsOutput, error) {
		out, err := svc.ManageHotwords(ctx, in)
		return nil, out, sanitizeToolError(logger, "manage_hotwords", err)
	})

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "relisten_audio_excerpt",
		Description: "On-demand read-only multimodal relistening of an archived Ogg Opus audio excerpt (hard cap 60000 ms / 60s) with +/-3 surrounding transcript sentences to verify unclear speech, numbers, names, or exact wording. Use sparingly only when transcript text is ambiguous or the user asks to verify original wording; returns structured audio_pruned error if the archived audio has been pruned or is missing on disk, and never mutates transcripts.",
		InputSchema: json.RawMessage(relistenAudioExcerptInputSchemaJSON),
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in service.RelistenAudioExcerptInput) (*sdkmcp.CallToolResult, service.RelistenAudioExcerptOutput, error) {
		out, err := svc.RelistenAudioExcerpt(ctx, in)
		return nil, out, sanitizeToolError(logger, "relisten_audio_excerpt", err)
	})

	return srv
}

func NewStreamableHTTPHandler(svc *service.Service, logger *slog.Logger) http.Handler {
	srv := newServer(svc, logger)
	return sdkmcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *sdkmcp.Server { return srv },
		&sdkmcp.StreamableHTTPOptions{
			Logger:                     logger,
			SessionTimeout:             30 * time.Minute,
			DisableLocalhostProtection: true,
		},
	)
}

func sanitizeToolError(logger *slog.Logger, tool string, err error) error {
	if err == nil {
		return nil
	}
	if valErr, ok := errors.AsType[*service.ValidationError](err); ok {
		msg := strings.TrimSpace(valErr.Error())
		if msg != "" && !containsInternalDetails(msg) {
			return errors.New(msg)
		}
		if logger != nil {
			logger.Warn("sanitized mcp validation error", "tool", tool, "err", err)
		}
		return errors.New("invalid request parameters")
	}
	if codedErr, ok := errors.AsType[*service.CodedError](err); ok {
		code := strings.TrimSpace(codedErr.Code)
		msg := strings.TrimSpace(codedErr.Message)
		if msg == "" || containsInternalDetails(msg) {
			if logger != nil {
				logger.Warn("sanitized mcp coded error", "tool", tool, "code", code, "err", err)
			}
			msg = code
		}
		encoded, mErr := json.Marshal(struct {
			ErrorCode string `json:"error_code"`
			Message   string `json:"message"`
		}{
			ErrorCode: code,
			Message:   msg,
		})
		if mErr == nil {
			return errors.New(string(encoded))
		}
		return errors.New(code + ": " + msg)
	}
	if errors.Is(err, service.ErrNotFound) {
		msg := strings.TrimSpace(strings.TrimSuffix(err.Error(), ": "+service.ErrNotFound.Error()))
		if msg != "" && !containsInternalDetails(msg) {
			return errors.New(msg + ": not found")
		}
		if logger != nil {
			logger.Warn("sanitized mcp not-found error", "tool", tool, "err", err)
		}
		return errors.New("requested resource was not found")
	}
	if errors.Is(err, service.ErrConflict) {
		msg := strings.TrimSpace(strings.TrimSuffix(err.Error(), ": "+service.ErrConflict.Error()))
		if msg != "" && !containsInternalDetails(msg) {
			return errors.New(msg + ": conflict")
		}
		if logger != nil {
			logger.Warn("sanitized mcp conflict error", "tool", tool, "err", err)
		}
		return errors.New("request conflicted with current state")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.New("request timed out or was canceled")
	}
	if logger != nil {
		logger.Error("mcp tool internal error", "tool", tool, "err", err)
	}
	return errors.New("internal server error while processing request")
}

func containsInternalDetails(msg string) bool {
	lower := strings.ToLower(msg)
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
		"syntax error",
		"foreign key",
		"select ",
		"insert into ",
		"delete from ",
		"goroutine ",
		"panic:",
		"runtime error:",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	for _, tok := range strings.Fields(msg) {
		clean := strings.Trim(tok, `"'(),:;[]`)
		for _, prefix := range []string{"/users/", "/var/", "/tmp/", "/etc/", "/home/", "/opt/", "/data/", "/private/"} {
			if strings.HasPrefix(strings.ToLower(clean), prefix) {
				return true
			}
		}
		if len(clean) >= 3 && ((clean[0] >= 'A' && clean[0] <= 'Z') || (clean[0] >= 'a' && clean[0] <= 'z')) && clean[1] == ':' && (clean[2] == '\\' || clean[2] == '/') {
			return true
		}
	}
	return false
}
