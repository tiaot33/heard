package voiceprint

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultExtractTimeout    = 2 * time.Minute
	defaultHealthTimeout     = 5 * time.Second
	defaultCLIWaitDelay      = 2 * time.Second
	maxVoiceprintStdoutBytes = 16 << 20
	maxVoiceprintStderrBytes = 8 << 10
)

type rawExtractManifest struct {
	Slices []SliceInput `json:"slices"`
}

type rawEmbedResult struct {
	SpeakerLabel    string    `json:"speaker_label"`
	Status          string    `json:"status"`
	VectorF32B64    string    `json:"vector_f32_b64"`
	Vector          []float32 `json:"vector"`
	SpeechMs        int64     `json:"speech_ms"`
	WindowCount     int       `json:"window_count"`
	DroppedOutliers int       `json:"dropped_outliers"`
	QualityScore    float64   `json:"quality_score"`
}

type rawExtractResponse struct {
	ModelID string           `json:"model_id"`
	Dim     int              `json:"dim"`
	Results []rawEmbedResult `json:"results"`
}

type CLIExtractorConfig struct {
	Bin          string
	ModelID      string
	ModelPath    string
	VADModelPath string
	Timeout      time.Duration
}

type CLIExtractor struct {
	bin          string
	modelID      string
	modelPath    string
	vadModelPath string
	timeout      time.Duration
}

func NewCLIExtractor(cfg CLIExtractorConfig) (*CLIExtractor, error) {
	bin := strings.TrimSpace(cfg.Bin)
	if bin == "" {
		return nil, errors.New("voiceprint CLI binary is required")
	}
	modelPath := strings.TrimSpace(cfg.ModelPath)
	if modelPath == "" {
		return nil, errors.New("voiceprint model_path is required for CLI mode")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultExtractTimeout
	}
	return &CLIExtractor{
		bin:          bin,
		modelID:      strings.TrimSpace(cfg.ModelID),
		modelPath:    modelPath,
		vadModelPath: strings.TrimSpace(cfg.VADModelPath),
		timeout:      timeout,
	}, nil
}

func (e *CLIExtractor) Extract(ctx context.Context, slices []SliceInput) (ExtractResponse, error) {
	if len(slices) == 0 {
		return ExtractResponse{ModelID: e.modelID}, nil
	}

	manifestBytes, err := json.Marshal(rawExtractManifest{Slices: slices})
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("marshal voiceprint manifest: %w", err)
	}
	tmpFile, err := os.CreateTemp("", "heard-vp-manifest-*.json")
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("create voiceprint manifest temp file: %w", err)
	}
	manifestPath := tmpFile.Name()
	defer os.Remove(manifestPath)

	if _, err := tmpFile.Write(manifestBytes); err != nil {
		_ = tmpFile.Close()
		return ExtractResponse{}, fmt.Errorf("write voiceprint manifest: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return ExtractResponse{}, fmt.Errorf("close voiceprint manifest: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && e.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, e.timeout)
		defer cancel()
	}

	args := []string{
		"embed",
		"--manifest", manifestPath,
		"--model", e.modelPath,
	}
	if e.modelID != "" {
		args = append(args, "--model-id", e.modelID)
	}
	if e.vadModelPath != "" {
		args = append(args, "--vad-model", e.vadModelPath)
	}
	args = append(args, "--threads", "1")

	cmd := exec.CommandContext(runCtx, e.bin, args...)
	cmd.WaitDelay = defaultCLIWaitDelay
	cmd.Env = append(os.Environ(),
		"OMP_NUM_THREADS=1",
		"ORT_INTRA_OP_NUM_THREADS=1",
		"ORT_INTER_OP_NUM_THREADS=1",
	)

	var stderr limitedBuffer
	stderr.limit = maxVoiceprintStderrBytes
	cmd.Stderr = &stderr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("voiceprint helper stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return ExtractResponse{}, fmt.Errorf("start voiceprint helper %q: %w", e.bin, err)
	}
	stopPipeClose := context.AfterFunc(runCtx, func() {
		_ = stdoutPipe.Close()
	})
	defer stopPipeClose()

	rawOut, readErr := io.ReadAll(io.LimitReader(stdoutPipe, maxVoiceprintStdoutBytes+1))
	if len(rawOut) > maxVoiceprintStdoutBytes {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = stdoutPipe.Close()
		_ = cmd.Wait()
		return ExtractResponse{}, fmt.Errorf("voiceprint helper output exceeds %d bytes limit", maxVoiceprintStdoutBytes)
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return ExtractResponse{}, fmt.Errorf("voiceprint helper canceled: %w", runCtx.Err())
	}
	if readErr != nil {
		return ExtractResponse{}, fmt.Errorf("read voiceprint helper output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return ExtractResponse{}, fmt.Errorf("voiceprint helper failed: %w: %s", waitErr, msg)
		}
		return ExtractResponse{}, fmt.Errorf("voiceprint helper failed: %w", waitErr)
	}

	return decodeExtractResponse(rawOut, e.modelID, requestedLabelSet(slices))
}

func (e *CLIExtractor) Health(_ context.Context) HealthStatus {
	st := HealthStatus{
		Mode:    "cli",
		ModelID: e.modelID,
	}
	if _, err := exec.LookPath(e.bin); err != nil {
		st.OK = false
		st.Message = fmt.Sprintf("helper binary %q not found: %v", e.bin, err)
		return st
	}
	info, err := os.Stat(e.modelPath)
	if err != nil {
		st.OK = false
		st.Message = fmt.Sprintf("model_path %q inaccessible: %v", e.modelPath, err)
		return st
	}
	if info.IsDir() || info.Size() == 0 {
		st.OK = false
		st.Message = fmt.Sprintf("model_path %q must be a non-empty file", e.modelPath)
		return st
	}
	if e.vadModelPath != "" {
		vInfo, vErr := os.Stat(e.vadModelPath)
		if vErr != nil || vInfo.IsDir() || vInfo.Size() == 0 {
			st.OK = false
			st.Message = fmt.Sprintf("vad_model_path %q inaccessible or empty", e.vadModelPath)
			return st
		}
	}
	st.OK = true
	st.Message = "cli helper ready"
	return st
}

type HTTPExtractorConfig struct {
	Endpoint string
	ModelID  string
	Timeout  time.Duration
	Client   *http.Client
}

type HTTPExtractor struct {
	endpoint string
	modelID  string
	timeout  time.Duration
	client   *http.Client
}

func NewHTTPExtractor(cfg HTTPExtractorConfig) (*HTTPExtractor, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("voiceprint HTTP endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid voiceprint HTTP endpoint %q: %w", endpoint, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("voiceprint HTTP endpoint %q must be an http or https URL with host", endpoint)
	}
	if u.User != nil {
		return nil, errors.New("voiceprint HTTP endpoint must not contain user info")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("voiceprint HTTP endpoint must not contain query or fragment")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultExtractTimeout
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return errors.New("voiceprint HTTP redirects are not allowed")
	}
	var client *http.Client
	if cfg.Client == nil {
		client = &http.Client{
			Timeout:       timeout,
			CheckRedirect: noRedirect,
		}
	} else {
		cloned := *cfg.Client
		cloned.CheckRedirect = noRedirect
		client = &cloned
	}
	return &HTTPExtractor{
		endpoint: endpoint,
		modelID:  strings.TrimSpace(cfg.ModelID),
		timeout:  timeout,
		client:   client,
	}, nil
}

func (e *HTTPExtractor) Extract(ctx context.Context, slices []SliceInput) (ExtractResponse, error) {
	if len(slices) == 0 {
		return ExtractResponse{ModelID: e.modelID}, nil
	}

	reqBody, err := json.Marshal(rawExtractManifest{Slices: slices})
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("marshal voiceprint HTTP request: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && e.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, e.timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(runCtx, http.MethodPost, e.endpoint+"/embed", bytes.NewReader(reqBody))
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("create voiceprint HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("call voiceprint HTTP sidecar: %w", err)
	}
	defer resp.Body.Close()

	rawOut, err := io.ReadAll(io.LimitReader(resp.Body, maxVoiceprintStdoutBytes+1))
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("read voiceprint HTTP response: %w", err)
	}
	if len(rawOut) > maxVoiceprintStdoutBytes {
		return ExtractResponse{}, fmt.Errorf("voiceprint HTTP response exceeds %d bytes limit", maxVoiceprintStdoutBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return ExtractResponse{}, fmt.Errorf("voiceprint HTTP sidecar returned %d: %s", resp.StatusCode, strings.TrimSpace(string(rawOut)))
	}
	return decodeExtractResponse(rawOut, e.modelID, requestedLabelSet(slices))
}

func (e *HTTPExtractor) Health(ctx context.Context) HealthStatus {
	st := HealthStatus{
		Mode:    "http",
		ModelID: e.modelID,
	}
	hCtx, cancel := context.WithTimeout(ctx, defaultHealthTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(hCtx, http.MethodGet, e.endpoint+"/healthz", nil)
	if err != nil {
		st.Message = fmt.Sprintf("invalid healthz request: %v", err)
		return st
	}
	resp, err := e.client.Do(req)
	if err != nil {
		st.Message = fmt.Sprintf("sidecar unreachable: %v", err)
		return st
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxVoiceprintStderrBytes))
	if resp.StatusCode != http.StatusOK {
		st.Message = fmt.Sprintf("sidecar healthz returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		return st
	}
	var payload struct {
		Status            string `json:"status"`
		ModelID           string `json:"model_id"`
		VoiceprintModelID string `json:"voiceprint_model_id"`
		Message           string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		st.Message = fmt.Sprintf("invalid sidecar healthz JSON: %v", err)
		return st
	}
	if !strings.EqualFold(strings.TrimSpace(payload.Status), "ok") {
		st.Message = fmt.Sprintf("sidecar healthz status %q is not ok", strings.TrimSpace(payload.Status))
		return st
	}
	retModelID := cmp.Or(strings.TrimSpace(payload.ModelID), strings.TrimSpace(payload.VoiceprintModelID))
	if e.modelID != "" && retModelID != "" && retModelID != e.modelID {
		st.ModelID = retModelID
		st.Message = fmt.Sprintf("sidecar model_id %q does not match configured %q", retModelID, e.modelID)
		return st
	}
	st.ModelID = cmp.Or(retModelID, st.ModelID)
	st.Message = cmp.Or(strings.TrimSpace(payload.Message), strings.TrimSpace(payload.Status), "ok")
	st.OK = true
	return st
}

func requestedLabelSet(slices []SliceInput) map[string]bool {
	out := make(map[string]bool, len(slices))
	for _, sl := range slices {
		if lbl := strings.TrimSpace(sl.SpeakerLabel); lbl != "" {
			out[lbl] = true
		}
	}
	return out
}

func decodeExtractResponse(raw []byte, expectedModelID string, requestedLabels map[string]bool) (ExtractResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ExtractResponse{}, errors.New("voiceprint extractor returned empty response")
	}

	var wire rawExtractResponse
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return ExtractResponse{}, fmt.Errorf("decode voiceprint response JSON: %w", err)
	}

	expectedModelID = strings.TrimSpace(expectedModelID)
	wireModelID := strings.TrimSpace(wire.ModelID)
	if expectedModelID != "" && wireModelID != "" && wireModelID != expectedModelID {
		return ExtractResponse{}, fmt.Errorf("voiceprint response model_id %q does not match configured %q", wireModelID, expectedModelID)
	}
	modelID := cmp.Or(wireModelID, expectedModelID)
	dim := wire.Dim
	results := make([]EmbedResult, 0, len(wire.Results))
	seenLabels := make(map[string]bool, len(wire.Results))

	for i, item := range wire.Results {
		label := strings.TrimSpace(item.SpeakerLabel)
		if label == "" {
			return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] missing speaker_label", i)
		}
		if len(requestedLabels) > 0 && !requestedLabels[label] {
			return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] returned unexpected speaker_label %q", i, label)
		}
		if seenLabels[label] {
			return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] returned duplicate speaker_label %q", i, label)
		}
		seenLabels[label] = true
		status := strings.TrimSpace(item.Status)
		if status == "" {
			status = StatusOK
		}
		quality := item.QualityScore
		if math.IsNaN(quality) || math.IsInf(quality, 0) {
			return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] (%s) has non-finite quality_score", i, label)
		}
		quality = max(0.0, min(1.0, quality))

		res := EmbedResult{
			SpeakerLabel:    label,
			Status:          status,
			SpeechMs:        max(int64(0), item.SpeechMs),
			WindowCount:     max(0, item.WindowCount),
			DroppedOutliers: max(0, item.DroppedOutliers),
			QualityScore:    quality,
		}

		if status == StatusOK {
			vec, err := decodeWireVector(item.VectorF32B64, item.Vector, dim)
			if err != nil {
				return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] (%s): %w", i, label, err)
			}
			if dim <= 0 {
				dim = len(vec)
			}
			if len(vec) != dim {
				return ExtractResponse{}, fmt.Errorf("voiceprint result[%d] (%s) vector len %d != dim %d", i, label, len(vec), dim)
			}
			res.Vector = vec
		}
		results = append(results, res)
	}

	return ExtractResponse{
		ModelID: modelID,
		Dim:     dim,
		Results: results,
	}, nil
}

func decodeWireVector(b64 string, plain []float32, expectedDim int) ([]float32, error) {
	b64 = strings.TrimSpace(b64)
	if b64 != "" {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("decode vector_f32_b64: %w", err)
		}
		return DecodeVectorBlob(raw, expectedDim)
	}
	if len(plain) > 0 {
		if expectedDim > 0 && len(plain) != expectedDim {
			return nil, fmt.Errorf("vector length %d does not match expected dim %d", len(plain), expectedDim)
		}
		return NormalizeL2(plain)
	}
	return nil, errors.New("status ok requires vector_f32_b64 or vector")
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		_, _ = b.buf.Write(p[:min(len(p), remain)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	raw := b.buf.Bytes()
	for i := len(raw) - 1; i >= 0 && len(raw)-i <= utf8.UTFMax; i-- {
		if utf8.RuneStart(raw[i]) {
			if !utf8.FullRune(raw[i:]) {
				raw = raw[:i]
			}
			break
		}
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}
