package ingest

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

const SchemaVersion = "1.0"

var (
	validSourceTypes = []string{
		"desktop_macos",
		"desktop_windows",
		"offline_bean",
		"phone_memo",
		"phone_call",
		"manual_import",
	}
	validChannelLayouts = []string{
		"dual_me_remote",
		"mono_mixed",
		"stereo_mixed",
	}
	validCodecs = []string{
		"wav",
		"opus",
		"ogg_opus",
		"m4a",
		"mp3",
		"flac",
	}
)

// ValidationError signals client/input errors (HTTP 400 or inbox .failed/).
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string {
	return e.Msg
}

func validationErrorf(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// Meta mirrors contracts/ingest-meta.schema.json.
type Meta struct {
	SchemaVersion   string   `json:"schema_version"`
	SessionClientID string   `json:"session_client_id,omitempty"`
	ChunkIndex      *int     `json:"chunk_index,omitempty"`
	IsFinalChunk    *bool    `json:"is_final_chunk,omitempty"`
	SourceType      string   `json:"source_type"`
	SourceApp       string   `json:"source_app,omitempty"`
	DeviceName      string   `json:"device_name,omitempty"`
	ChannelLayout   string   `json:"channel_layout"`
	SampleRateHz    *int     `json:"sample_rate_hz,omitempty"`
	Codec           string   `json:"codec,omitempty"`
	StartedAt       string   `json:"started_at"`
	EndedAt         string   `json:"ended_at,omitempty"`
	DurationMs      *int64   `json:"duration_ms,omitempty"`
	SHA256          string   `json:"sha256"`
	TitleHint       string   `json:"title_hint,omitempty"`
	Tags            []string `json:"tags,omitempty"`
}

func (m Meta) EffectiveChunkIndex() int {
	if m.ChunkIndex == nil {
		return 0
	}
	return *m.ChunkIndex
}

func (m Meta) EffectiveIsFinalChunk() bool {
	if m.IsFinalChunk == nil {
		return true
	}
	return *m.IsFinalChunk
}

func (m Meta) EffectiveSampleRateHz() int {
	if m.SampleRateHz == nil {
		return 0
	}
	return *m.SampleRateHz
}

func (m Meta) EffectiveDurationMs() int64 {
	if m.DurationMs == nil {
		return 0
	}
	return *m.DurationMs
}

// ParseAndValidateMeta strictly decodes and validates meta JSON against
// contracts/ingest-meta.schema.json (including additionalProperties: false and no nulls).
func ParseAndValidateMeta(raw []byte) (Meta, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Meta{}, validationErrorf("meta JSON is empty")
	}

	if err := rejectNonObjectOrNulls(trimmed); err != nil {
		return Meta{}, err
	}

	var m Meta
	if err := json.Unmarshal(trimmed, &m, json.RejectUnknownMembers(true)); err != nil {
		return Meta{}, validationErrorf("invalid meta JSON: %v", err)
	}

	if err := m.Validate(); err != nil {
		return Meta{}, err
	}
	return m, nil
}

// rejectNonObjectOrNulls ensures the payload is a single JSON object containing
// no JSON null values (since none of the schema properties permit null).
func rejectNonObjectOrNulls(raw []byte) error {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.ReadToken()
	if err != nil {
		return validationErrorf("invalid meta JSON: %v", err)
	}
	if tok.Kind() != '{' {
		return validationErrorf("meta JSON must be an object")
	}
	depth := 1
	for depth > 0 {
		tok, err := dec.ReadToken()
		if err != nil {
			return validationErrorf("invalid meta JSON: %v", err)
		}
		switch tok.Kind() {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case 'n':
			return validationErrorf("meta JSON must not contain null values")
		}
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return validationErrorf("meta JSON contains trailing data")
	}
	return nil
}

func (m Meta) Validate() error {
	if m.SchemaVersion != SchemaVersion {
		return validationErrorf("schema_version must be %q, got %q", SchemaVersion, m.SchemaVersion)
	}
	if !slices.Contains(validSourceTypes, m.SourceType) {
		return validationErrorf("invalid source_type %q", m.SourceType)
	}
	if !slices.Contains(validChannelLayouts, m.ChannelLayout) {
		return validationErrorf("invalid channel_layout %q", m.ChannelLayout)
	}
	if m.Codec != "" && !slices.Contains(validCodecs, m.Codec) {
		return validationErrorf("invalid codec %q", m.Codec)
	}
	if m.ChunkIndex != nil && *m.ChunkIndex < 0 {
		return validationErrorf("chunk_index must be >= 0, got %d", *m.ChunkIndex)
	}
	if m.SampleRateHz != nil && *m.SampleRateHz < 8000 {
		return validationErrorf("sample_rate_hz must be >= 8000, got %d", *m.SampleRateHz)
	}
	if m.DurationMs != nil && *m.DurationMs < 0 {
		return validationErrorf("duration_ms must be >= 0, got %d", *m.DurationMs)
	}

	if m.StartedAt == "" {
		return validationErrorf("started_at is required")
	}
	start, err := time.Parse(time.RFC3339Nano, m.StartedAt)
	if err != nil {
		return validationErrorf("invalid started_at (expected RFC 3339): %v", err)
	}

	if m.EndedAt != "" {
		end, err := time.Parse(time.RFC3339Nano, m.EndedAt)
		if err != nil {
			return validationErrorf("invalid ended_at (expected RFC 3339): %v", err)
		}
		if end.Before(start) {
			return validationErrorf("ended_at (%s) must be >= started_at (%s)", m.EndedAt, m.StartedAt)
		}
	}

	if !isValidSHA256Hex(m.SHA256) {
		return validationErrorf("sha256 must be 64 lowercase hex characters")
	}

	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
