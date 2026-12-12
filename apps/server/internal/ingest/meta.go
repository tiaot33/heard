package ingest

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	SchemaVersion = "1.0"
	// maxDurationMs is the largest millisecond count representable as time.Duration without int64 overflow.
	maxDurationMs = math.MaxInt64 / int64(time.Millisecond)
)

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

	codecPresent   bool
	endedAtPresent bool
}

type rawMeta struct {
	SchemaVersion   string       `json:"schema_version"`
	SessionClientID string       `json:"session_client_id,omitempty"`
	ChunkIndex      *schemaInt   `json:"chunk_index,omitempty"`
	IsFinalChunk    *bool        `json:"is_final_chunk,omitempty"`
	SourceType      string       `json:"source_type"`
	SourceApp       string       `json:"source_app,omitempty"`
	DeviceName      string       `json:"device_name,omitempty"`
	ChannelLayout   string       `json:"channel_layout"`
	SampleRateHz    *schemaInt   `json:"sample_rate_hz,omitempty"`
	Codec           *string      `json:"codec,omitempty"`
	StartedAt       string       `json:"started_at"`
	EndedAt         *string      `json:"ended_at,omitempty"`
	DurationMs      *schemaInt64 `json:"duration_ms,omitempty"`
	SHA256          string       `json:"sha256"`
	TitleHint       string       `json:"title_hint,omitempty"`
	Tags            []string     `json:"tags,omitempty"`
}

// schemaInt and schemaInt64 implement JSON Schema Draft 2020-12 integer parsing,
// accepting mathematically integral JSON numbers (e.g. 8000, 8000.0, 8e3) while
// rejecting fractional numbers, non-number tokens, and overflow.
type schemaInt int
type schemaInt64 int64

func (n *schemaInt64) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '0' {
		return fmt.Errorf("expected JSON integer, got %v", tok.Kind())
	}
	v, err := parseSchemaInt64(tok.String())
	if err != nil {
		return err
	}
	*n = schemaInt64(v)
	return nil
}

func (n *schemaInt) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var v64 schemaInt64
	if err := v64.UnmarshalJSONFrom(dec); err != nil {
		return err
	}
	v := int64(v64)
	if v < math.MinInt || v > math.MaxInt {
		return fmt.Errorf("integer %d out of range", v)
	}
	*n = schemaInt(v)
	return nil
}

func parseSchemaInt64(raw string) (int64, error) {
	if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return v, nil
	}

	mantissa := raw
	var exp int64
	if idx := strings.IndexAny(raw, "eE"); idx >= 0 {
		mantissa = raw[:idx]
		expStr := raw[idx+1:]
		parsedExp, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil {
			if isAllZeroMantissa(mantissa) {
				return 0, nil
			}
			return 0, fmt.Errorf("JSON integer %q out of range", raw)
		}
		exp = parsedExp
	}

	neg := false
	if strings.HasPrefix(mantissa, "-") {
		neg = true
		mantissa = mantissa[1:]
	}

	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := intPart + fracPart

	// Check for zero before computing scale so huge exponents on 0 (e.g. 0e999) succeed.
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return 0, nil
	}

	// Guard against int64 underflow on exp - len(fracPart).
	fracLen := int64(len(fracPart))
	if exp < math.MinInt64+fracLen {
		return 0, fmt.Errorf("JSON number %q is not an integer", raw)
	}
	scale := exp - fracLen

	trimmed := strings.TrimRight(digits, "0")
	trailingZeros := int64(len(digits) - len(trimmed))
	digits = trimmed
	if scale > math.MaxInt64-trailingZeros {
		return 0, fmt.Errorf("JSON integer %q out of range", raw)
	}
	scale += trailingZeros

	if scale < 0 {
		return 0, fmt.Errorf("JSON number %q is not an integer", raw)
	}
	// int64 has at most 19 decimal digits.
	if scale > 19 || int64(len(digits))+scale > 19 {
		return 0, fmt.Errorf("JSON integer %q out of range", raw)
	}

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(digits)
	for range scale {
		b.WriteByte('0')
	}
	v, err := strconv.ParseInt(b.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("JSON integer %q out of range", raw)
	}
	return v, nil
}

func isAllZeroMantissa(m string) bool {
	m = strings.TrimPrefix(m, "-")
	for i := range len(m) {
		if m[i] != '0' && m[i] != '.' {
			return false
		}
	}
	return true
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

	var rm rawMeta
	if err := json.Unmarshal(trimmed, &rm, json.RejectUnknownMembers(true)); err != nil {
		return Meta{}, validationErrorf("invalid meta JSON: %v", err)
	}

	m := Meta{
		SchemaVersion:   rm.SchemaVersion,
		SessionClientID: rm.SessionClientID,
		IsFinalChunk:    rm.IsFinalChunk,
		SourceType:      rm.SourceType,
		SourceApp:       rm.SourceApp,
		DeviceName:      rm.DeviceName,
		ChannelLayout:   rm.ChannelLayout,
		StartedAt:       rm.StartedAt,
		SHA256:          rm.SHA256,
		TitleHint:       rm.TitleHint,
		Tags:            rm.Tags,
		codecPresent:    rm.Codec != nil,
		endedAtPresent:  rm.EndedAt != nil,
	}
	if rm.ChunkIndex != nil {
		m.ChunkIndex = new(int(*rm.ChunkIndex))
	}
	if rm.SampleRateHz != nil {
		m.SampleRateHz = new(int(*rm.SampleRateHz))
	}
	if rm.DurationMs != nil {
		m.DurationMs = new(int64(*rm.DurationMs))
	}
	if rm.Codec != nil {
		m.Codec = *rm.Codec
	}
	if rm.EndedAt != nil {
		m.EndedAt = *rm.EndedAt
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
	if (m.codecPresent || m.Codec != "") && !slices.Contains(validCodecs, m.Codec) {
		return validationErrorf("invalid codec %q", m.Codec)
	}
	if m.ChunkIndex != nil && *m.ChunkIndex < 0 {
		return validationErrorf("chunk_index must be >= 0, got %d", *m.ChunkIndex)
	}
	if m.SampleRateHz != nil && *m.SampleRateHz < 8000 {
		return validationErrorf("sample_rate_hz must be >= 8000, got %d", *m.SampleRateHz)
	}
	if m.DurationMs != nil {
		if *m.DurationMs < 0 {
			return validationErrorf("duration_ms must be >= 0, got %d", *m.DurationMs)
		}
		if *m.DurationMs > maxDurationMs {
			return validationErrorf("duration_ms exceeds maximum supported value %d, got %d", maxDurationMs, *m.DurationMs)
		}
	}

	if m.StartedAt == "" {
		return validationErrorf("started_at is required")
	}
	start, err := parseStrictRFC3339(m.StartedAt)
	if err != nil {
		return validationErrorf("invalid started_at (expected RFC 3339): %v", err)
	}

	if m.endedAtPresent || m.EndedAt != "" {
		end, err := parseStrictRFC3339(m.EndedAt)
		if err != nil {
			return validationErrorf("invalid ended_at (expected RFC 3339): %v", err)
		}
		if end.Before(start) {
			return validationErrorf("ended_at (%s) must be >= started_at (%s)", m.EndedAt, m.StartedAt)
		}
	} else if m.DurationMs != nil && *m.DurationMs > 0 {
		end := start.UTC().Add(time.Duration(*m.DurationMs) * time.Millisecond)
		if !end.After(start.UTC()) || end.Year() > 9999 {
			return validationErrorf("duration_ms overflows valid timestamp range")
		}
	}

	if !isValidSHA256Hex(m.SHA256) {
		return validationErrorf("sha256 must be 64 lowercase hex characters")
	}

	return nil
}

// parseStrictRFC3339 enforces RFC 3339 section 5.6 date-time syntax strictly,
// rejecting non-RFC forms that Go's time.Parse accepts (e.g. comma decimals,
// out-of-range timezone offsets like +24:00 or +01:60, or single-digit fields).
func parseStrictRFC3339(s string) (time.Time, error) {
	if len(s) < 20 {
		return time.Time{}, errors.New("timestamp too short")
	}
	if !isDigits(s[0:4]) || s[4] != '-' ||
		!isDigits(s[5:7]) || s[7] != '-' ||
		!isDigits(s[8:10]) ||
		(s[10] != 'T' && s[10] != 't') ||
		!isDigits(s[11:13]) || s[13] != ':' ||
		!isDigits(s[14:16]) || s[16] != ':' ||
		!isDigits(s[17:19]) {
		return time.Time{}, errors.New("malformed RFC 3339 date-time")
	}

	hh := twoDigits(s[11], s[12])
	mm := twoDigits(s[14], s[15])
	ss := twoDigits(s[17], s[18])
	if hh > 23 || mm > 59 || ss > 59 {
		return time.Time{}, errors.New("time component out of range")
	}

	pos := 19
	if pos < len(s) && s[pos] == '.' {
		pos++
		fracStart := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == fracStart {
			return time.Time{}, errors.New("empty fractional seconds")
		}
	}

	offset := s[pos:]
	switch len(offset) {
	case 1:
		if offset[0] != 'Z' && offset[0] != 'z' {
			return time.Time{}, errors.New("invalid timezone designator")
		}
	case 6:
		if (offset[0] != '+' && offset[0] != '-') ||
			!isDigits(offset[1:3]) || offset[3] != ':' || !isDigits(offset[4:6]) {
			return time.Time{}, errors.New("invalid timezone offset")
		}
		offHH := twoDigits(offset[1], offset[2])
		offMM := twoDigits(offset[4], offset[5])
		if offHH > 23 || offMM > 59 {
			return time.Time{}, errors.New("timezone offset out of range")
		}
	default:
		return time.Time{}, errors.New("invalid timezone offset")
	}

	normalized := s
	if s[10] == 't' || s[len(s)-1] == 'z' {
		buf := []byte(s)
		if buf[10] == 't' {
			buf[10] = 'T'
		}
		if buf[len(buf)-1] == 'z' {
			buf[len(buf)-1] = 'Z'
		}
		normalized = string(buf)
	}

	return time.Parse(time.RFC3339Nano, normalized)
}

func isDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func twoDigits(hi, lo byte) int {
	return int(hi-'0')*10 + int(lo-'0')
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
