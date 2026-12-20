package voiceprint

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	StatusOK                 = "ok"
	StatusInsufficientSpeech = "insufficient_speech"
	StatusLowConsistency     = "low_consistency"

	MinUsableSpeechMs   int64 = 1500
	MinEnrollableMs     int64 = 3000
	TargetSliceMinMs    int64 = 15000
	TargetSliceMaxMs    int64 = 30000
	DefaultHighThresh         = 0.72
	DefaultLowThresh          = 0.55
	DefaultMinMargin          = 0.08
	DefaultTopK               = 3
	DefaultMaxPerSpk          = 20
)

type SliceInput struct {
	SpeakerLabel string `json:"speaker_label"`
	AudioPath    string `json:"audio_path"`
	SourceType   string `json:"source_type"`
}

type EmbedResult struct {
	SpeakerLabel    string    `json:"speaker_label"`
	Status          string    `json:"status"`
	Vector          []float32 `json:"-"`
	SpeechMs        int64     `json:"speech_ms"`
	WindowCount     int       `json:"window_count"`
	DroppedOutliers int       `json:"dropped_outliers"`
	QualityScore    float64   `json:"quality_score"`
}

type ExtractResponse struct {
	ModelID string        `json:"model_id"`
	Dim     int           `json:"dim"`
	Results []EmbedResult `json:"results"`
}

type HealthStatus struct {
	OK      bool   `json:"ok"`
	Mode    string `json:"mode"`
	ModelID string `json:"model_id,omitempty"`
	Message string `json:"message,omitempty"`
}

type RenameSpeakerDraftPayload struct {
	SpeakerLabel   string           `json:"speaker_label"`
	DisplayName    string           `json:"display_name"`
	SpeakerID      string           `json:"speaker_id,omitempty"`
	Confidence     float64          `json:"confidence,omitzero"`
	Margin         float64          `json:"margin,omitzero"`
	SpeechMs       int64            `json:"speech_ms,omitzero"`
	Attribution    string           `json:"attribution,omitempty"`
	Conflict       bool             `json:"conflict,omitzero"`
	ConflictReason string           `json:"conflict_reason,omitempty"`
	LLMHint        string           `json:"llm_hint,omitempty"`
	Candidates     []MatchCandidate `json:"candidates,omitempty"`
	SampleStartMs  int64            `json:"sample_start_ms"`
	SampleEndMs    int64            `json:"sample_end_ms,omitzero"`
}

type Extractor interface {
	Extract(ctx context.Context, slices []SliceInput) (ExtractResponse, error)
	Health(ctx context.Context) HealthStatus
}

func NormalizeL2(vec []float32) ([]float32, error) {
	if len(vec) == 0 {
		return nil, errors.New("voiceprint vector is empty")
	}
	var sumSq float64
	for i, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("voiceprint vector[%d] is non-finite", i)
		}
		sumSq += f * f
	}
	if sumSq == 0 || math.IsNaN(sumSq) || math.IsInf(sumSq, 0) {
		return nil, errors.New("voiceprint vector has zero norm")
	}
	inv := 1.0 / math.Sqrt(sumSq)
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = float32(float64(v) * inv)
	}
	return out, nil
}

func EncodeVectorBlob(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	norm, err := NormalizeL2(vec)
	if err != nil {
		return nil
	}
	buf := make([]byte, len(norm)*4)
	for i, v := range norm {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func DecodeVectorBlob(blob []byte, expectedDim int) ([]float32, error) {
	if len(blob) == 0 || len(blob)%4 != 0 {
		return nil, fmt.Errorf("invalid voiceprint vector blob length %d", len(blob))
	}
	dim := len(blob) / 4
	if expectedDim > 0 && dim != expectedDim {
		return nil, fmt.Errorf("voiceprint vector dimension %d does not match expected %d", dim, expectedDim)
	}
	raw := make([]float32, dim)
	for i := range dim {
		raw[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return NormalizeL2(raw)
}

func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	sim := dot / math.Sqrt(normA*normB)
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return max(-1.0, min(1.0, sim))
}
