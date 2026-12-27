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
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	defaultExtractTimeout    = 2 * time.Minute
	defaultHealthTimeout     = 5 * time.Second
	defaultCLIWaitDelay      = 2 * time.Second
	maxVoiceprintStdoutBytes = 16 << 20
	maxVoiceprintStderrBytes = 8 << 10
	maxHTTPBatchSlices       = 64
	speakerEmbeddingsPath    = "/v1/audio/speaker-embeddings"
)

var errorBodyReadTimeout = 2 * time.Second

// PermanentError marks a non-retryable voiceprint extraction failure
// (such as HTTP 400/415/422 or model_id mismatch).
type PermanentError struct {
	StatusCode int
	Err        error
}

func (e *PermanentError) Error() string {
	if e == nil || e.Err == nil {
		return "permanent voiceprint error"
	}
	return e.Err.Error()
}

func (e *PermanentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *PermanentError) IsRetryable() bool { return false }

// RetryableHTTPError marks a transient HTTP error (408, 429, 5xx) from a
// voiceprint sidecar and preserves any parsed Retry-After duration.
type RetryableHTTPError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *RetryableHTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("voiceprint HTTP sidecar returned %d", e.StatusCode)
	}
	return fmt.Sprintf("voiceprint HTTP sidecar returned %d: %s", e.StatusCode, e.Body)
}

func (e *RetryableHTTPError) IsRetryable() bool { return true }

type rawExtractManifest struct {
	Slices []SliceInput `json:"slices"`
}

type multipartSliceMeta struct {
	SpeakerLabel string `json:"speaker_label"`
	Field        string `json:"field"`
	SourceType   string `json:"source_type,omitempty"`
}

type multipartExtractMeta struct {
	Slices []multipartSliceMeta `json:"slices"`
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
	Threads      int
	Timeout      time.Duration
}

type CLIExtractor struct {
	bin          string
	modelID      string
	modelPath    string
	vadModelPath string
	threads      int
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
	vadModelPath := strings.TrimSpace(cfg.VADModelPath)
	if vadModelPath == "" {
		return nil, errors.New("voiceprint vad_model_path is required for CLI mode")
	}
	threads := max(1, cfg.Threads)
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultExtractTimeout
	}
	return &CLIExtractor{
		bin:          bin,
		modelID:      strings.TrimSpace(cfg.ModelID),
		modelPath:    modelPath,
		vadModelPath: vadModelPath,
		threads:      threads,
		timeout:      timeout,
	}, nil
}

func withONNXThreadEnv(base []string, threads int) []string {
	t := strconv.Itoa(max(1, threads))
	overrides := map[string]string{
		"OMP_NUM_THREADS":          t,
		"OPENBLAS_NUM_THREADS":     t,
		"MKL_NUM_THREADS":          t,
		"NUMEXPR_NUM_THREADS":      t,
		"VECLIB_MAXIMUM_THREADS":   t,
		"ORT_INTRA_OP_NUM_THREADS": t,
		"ORT_INTER_OP_NUM_THREADS": "1",
		"HEARD_ONNX_THREADS":       t,
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, drop := overrides[k]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	for _, k := range []string{
		"OMP_NUM_THREADS",
		"OPENBLAS_NUM_THREADS",
		"MKL_NUM_THREADS",
		"NUMEXPR_NUM_THREADS",
		"VECLIB_MAXIMUM_THREADS",
		"ORT_INTRA_OP_NUM_THREADS",
		"ORT_INTER_OP_NUM_THREADS",
		"HEARD_ONNX_THREADS",
	} {
		out = append(out, k+"="+overrides[k])
	}
	return out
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

	if strings.TrimSpace(e.vadModelPath) == "" {
		return ExtractResponse{}, errors.New("voiceprint vad_model_path is required for CLI mode")
	}

	threads := max(1, e.threads)
	args := []string{
		"embed",
		"--manifest", manifestPath,
		"--model", e.modelPath,
		"--vad-model", e.vadModelPath,
	}
	if e.modelID != "" {
		args = append(args, "--model-id", e.modelID)
	}
	args = append(args, "--threads", strconv.Itoa(threads))

	cmd := exec.CommandContext(runCtx, e.bin, args...)
	cmd.WaitDelay = defaultCLIWaitDelay
	cmd.Env = withONNXThreadEnv(os.Environ(), threads)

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
	if strings.TrimSpace(e.vadModelPath) == "" {
		st.OK = false
		st.Message = "vad_model_path is required for CLI mode"
		return st
	}
	vInfo, vErr := os.Stat(e.vadModelPath)
	if vErr != nil {
		st.OK = false
		st.Message = fmt.Sprintf("vad_model_path %q inaccessible: %v", e.vadModelPath, vErr)
		return st
	}
	if vInfo.IsDir() || vInfo.Size() == 0 {
		st.OK = false
		st.Message = fmt.Sprintf("vad_model_path %q must be a non-empty file", e.vadModelPath)
		return st
	}
	st.OK = true
	st.Message = "cli helper ready"
	return st
}

type HTTPExtractorConfig struct {
	Endpoint  string
	APIKey    string
	ModelID   string
	FFmpegBin string
	Timeout   time.Duration
	Client    *http.Client
}

type HTTPExtractor struct {
	baseEndpoint   string
	extractURL     string
	apiKey         string
	modelID        string
	ffmpegBin      string
	adoptedModelID atomic.Pointer[string]
	timeout        time.Duration
	client         *http.Client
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

	baseEndpoint := strings.TrimRight(strings.TrimSuffix(endpoint, speakerEmbeddingsPath), "/")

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
	ffmpegBin := cmp.Or(strings.TrimSpace(cfg.FFmpegBin), "ffmpeg")
	return &HTTPExtractor{
		baseEndpoint: baseEndpoint,
		extractURL:   baseEndpoint + speakerEmbeddingsPath,
		apiKey:       strings.TrimSpace(cfg.APIKey),
		modelID:      strings.TrimSpace(cfg.ModelID),
		ffmpegBin:    ffmpegBin,
		timeout:      timeout,
		client:       client,
	}, nil
}

// ModelID returns the configured model_id, or the most recently adopted
// model_id reported by the remote extractor when config did not hardcode one.
func (e *HTTPExtractor) ModelID() string {
	if e.modelID != "" {
		return e.modelID
	}
	if p := e.adoptedModelID.Load(); p != nil {
		return *p
	}
	return ""
}

func (e *HTTPExtractor) recordAdoptedModelID(id string) {
	id = strings.TrimSpace(id)
	if e.modelID == "" && id != "" {
		e.adoptedModelID.Store(new(id))
	}
}

func (e *HTTPExtractor) Extract(ctx context.Context, slices []SliceInput) (ExtractResponse, error) {
	if len(slices) == 0 {
		return ExtractResponse{ModelID: e.ModelID()}, nil
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && e.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, e.timeout)
		defer cancel()
	}

	merged := ExtractResponse{
		ModelID: e.modelID,
		Results: make([]EmbedResult, 0, len(slices)),
	}
	expectedModelID := e.modelID

	for start := 0; start < len(slices); start += maxHTTPBatchSlices {
		end := min(start+maxHTTPBatchSlices, len(slices))
		batchResp, err := e.extractBatch(runCtx, slices[start:end], expectedModelID)
		if err != nil {
			return ExtractResponse{}, err
		}
		if expectedModelID == "" && batchResp.ModelID != "" {
			expectedModelID = batchResp.ModelID
		}
		if merged.ModelID == "" {
			merged.ModelID = batchResp.ModelID
		}
		if merged.Dim <= 0 && batchResp.Dim > 0 {
			merged.Dim = batchResp.Dim
		} else if merged.Dim > 0 && batchResp.Dim > 0 && merged.Dim != batchResp.Dim {
			return ExtractResponse{}, &PermanentError{
				Err: fmt.Errorf("voiceprint batch dim %d does not match previous batch dim %d", batchResp.Dim, merged.Dim),
			}
		}
		merged.Results = append(merged.Results, batchResp.Results...)
	}

	e.recordAdoptedModelID(merged.ModelID)
	return merged, nil
}

type preparedUploadSlice struct {
	speakerLabel string
	fieldName    string
	uploadPath   string
	uploadName   string
}

func (e *HTTPExtractor) extractBatch(ctx context.Context, batch []SliceInput, expectedModelID string) (ExtractResponse, error) {
	meta := multipartExtractMeta{
		Slices: make([]multipartSliceMeta, 0, len(batch)),
	}
	uploadSlices := make([]preparedUploadSlice, 0, len(batch))
	var cleanupPaths []string
	defer func() {
		for _, p := range cleanupPaths {
			_ = os.Remove(p)
		}
	}()

	for i, sl := range batch {
		label := strings.TrimSpace(sl.SpeakerLabel)
		audioPath := strings.TrimSpace(sl.AudioPath)
		if label == "" || audioPath == "" {
			return ExtractResponse{}, &PermanentError{
				Err: fmt.Errorf("voiceprint slice[%d] requires non-empty speaker_label and audio_path", i),
			}
		}
		fieldName := fmt.Sprintf("file_%d", i)
		isWAV, err := isWAVFile(audioPath)
		if err != nil {
			return ExtractResponse{}, fmt.Errorf("inspect voiceprint audio slice %q (%s): %w", label, audioPath, err)
		}

		uploadPath := audioPath
		baseName := filepath.Base(audioPath)
		if baseName == "" || baseName == "." || baseName == string(filepath.Separator) {
			baseName = fieldName + ".ogg"
		}
		uploadName := baseName
		if isWAV {
			tmpOgg, err := transcodeWAVSliceToOpus(ctx, e.ffmpegBin, audioPath)
			if err != nil {
				return ExtractResponse{}, err
			}
			cleanupPaths = append(cleanupPaths, tmpOgg)
			uploadPath = tmpOgg
			stem := strings.TrimSuffix(baseName, filepath.Ext(baseName))
			uploadName = cmp.Or(stem, fieldName) + ".ogg"
		}

		meta.Slices = append(meta.Slices, multipartSliceMeta{
			SpeakerLabel: label,
			Field:        fieldName,
			SourceType:   strings.TrimSpace(sl.SourceType),
		})
		uploadSlices = append(uploadSlices, preparedUploadSlice{
			speakerLabel: label,
			fieldName:    fieldName,
			uploadPath:   uploadPath,
			uploadName:   uploadName,
		})
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return ExtractResponse{}, fmt.Errorf("marshal voiceprint multipart meta: %w", err)
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	var (
		writeErr error
		wg       sync.WaitGroup
	)
	wg.Go(func() {
		err := writeMultipartBatch(mw, metaBytes, uploadSlices)
		if closeErr := mw.Close(); err == nil {
			err = closeErr
		}
		writeErr = err
		_ = pw.CloseWithError(err)
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.extractURL, pr)
	if err != nil {
		_ = pr.Close()
		wg.Wait()
		return ExtractResponse{}, fmt.Errorf("create voiceprint HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		_ = pr.Close()
		wg.Wait()
		if writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) && ctx.Err() == nil {
			return ExtractResponse{}, writeErr
		}
		return ExtractResponse{}, fmt.Errorf("call voiceprint HTTP sidecar: %w", err)
	}
	defer resp.Body.Close()
	_ = pr.Close()
	wg.Wait()

	if resp.StatusCode != http.StatusOK {
		statusCode := resp.StatusCode
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		bodyStr := readErrorBodySnippet(ctx, resp.Body, maxVoiceprintStderrBytes, errorBodyReadTimeout)
		switch {
		case statusCode == http.StatusBadRequest ||
			statusCode == http.StatusUnauthorized ||
			statusCode == http.StatusForbidden ||
			statusCode == http.StatusNotFound ||
			statusCode == http.StatusRequestEntityTooLarge ||
			statusCode == http.StatusUnsupportedMediaType ||
			statusCode == http.StatusUnprocessableEntity:
			return ExtractResponse{}, &PermanentError{
				StatusCode: statusCode,
				Err:        fmt.Errorf("voiceprint HTTP sidecar returned %d: %s", statusCode, bodyStr),
			}
		case statusCode == http.StatusRequestTimeout ||
			statusCode == http.StatusTooManyRequests ||
			statusCode >= 500:
			return ExtractResponse{}, &RetryableHTTPError{
				StatusCode: statusCode,
				Body:       bodyStr,
				RetryAfter: retryAfter,
			}
		default:
			return ExtractResponse{}, fmt.Errorf("voiceprint HTTP sidecar returned %d: %s", statusCode, bodyStr)
		}
	}

	rawOut, readErr := io.ReadAll(io.LimitReader(resp.Body, maxVoiceprintStdoutBytes+1))
	if readErr != nil {
		return ExtractResponse{}, fmt.Errorf("read voiceprint HTTP response: %w", readErr)
	}
	if len(rawOut) > maxVoiceprintStdoutBytes {
		return ExtractResponse{}, fmt.Errorf("voiceprint HTTP response exceeds %d bytes limit", maxVoiceprintStdoutBytes)
	}

	return decodeExtractResponse(rawOut, expectedModelID, requestedLabelSet(batch))
}

func readErrorBodySnippet(ctx context.Context, body io.ReadCloser, limit int64, timeout time.Duration) string {
	if body == nil || limit <= 0 {
		return ""
	}
	readCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		readCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	stop := context.AfterFunc(readCtx, func() {
		_ = body.Close()
	})
	defer stop()
	snippet, _ := io.ReadAll(io.LimitReader(body, limit))
	return strings.TrimSpace(string(snippet))
}

func isWAVFile(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	var hdr [12]byte
	n, readErr := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return false, readErr
	}
	if strings.EqualFold(filepath.Ext(path), ".wav") {
		return true, nil
	}
	if n >= 4 && (bytes.Equal(hdr[:4], []byte("RIFF")) || bytes.Equal(hdr[:4], []byte("RF64"))) {
		return true, nil
	}
	return false, nil
}

func transcodeWAVSliceToOpus(ctx context.Context, ffmpegBin, srcPath string) (string, error) {
	tmpFile, err := os.CreateTemp("", "heard-vp-upload-*.ogg")
	if err != nil {
		return "", fmt.Errorf("create temp opus slice: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp opus slice: %w", err)
	}

	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-y",
		"-i", srcPath,
		"-vn",
		"-ac", "1",
		"-c:a", "libopus",
		"-b:a", "24k",
		"-vbr", "on",
		"-application", "voip",
		tmpPath,
	)
	cmd.WaitDelay = defaultCLIWaitDelay
	var stderr limitedBuffer
	stderr.limit = maxVoiceprintStderrBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpPath)
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("transcode WAV slice %q to ogg opus: %w: %s", srcPath, err, msg)
		}
		return "", fmt.Errorf("transcode WAV slice %q to ogg opus: %w", srcPath, err)
	}
	info, err := os.Stat(tmpPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("transcoded ogg opus slice for %q is empty", srcPath)
	}
	return tmpPath, nil
}

func writeMultipartBatch(mw *multipart.Writer, metaBytes []byte, batch []preparedUploadSlice) error {
	metaWriter, err := mw.CreateFormField("meta")
	if err != nil {
		return fmt.Errorf("create multipart meta field: %w", err)
	}
	if _, err := metaWriter.Write(metaBytes); err != nil {
		return fmt.Errorf("write multipart meta field: %w", err)
	}

	for _, sl := range batch {
		f, err := os.Open(sl.uploadPath)
		if err != nil {
			return fmt.Errorf("open voiceprint audio slice %q (%s): %w", sl.speakerLabel, sl.uploadPath, err)
		}
		part, err := mw.CreateFormFile(sl.fieldName, sl.uploadName)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("create multipart file part %s: %w", sl.fieldName, err)
		}
		_, copyErr := io.Copy(part, f)
		closeErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("stream voiceprint audio slice %q: %w", sl.speakerLabel, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close voiceprint audio slice %q: %w", sl.speakerLabel, closeErr)
		}
	}
	return nil
}

func parseRetryAfter(raw string) time.Duration {
	return provider.ParseRetryAfter(raw)
}

func (e *HTTPExtractor) Health(ctx context.Context) HealthStatus {
	st := HealthStatus{
		Mode:    "http",
		ModelID: e.ModelID(),
	}
	hCtx, cancel := context.WithTimeout(ctx, defaultHealthTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(hCtx, http.MethodGet, e.baseEndpoint+"/healthz", nil)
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
	e.recordAdoptedModelID(retModelID)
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
		return ExtractResponse{}, &PermanentError{
			Err: fmt.Errorf("voiceprint response model_id %q does not match configured %q", wireModelID, expectedModelID),
		}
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
