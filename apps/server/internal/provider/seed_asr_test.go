package provider

import (
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSeedASR_SubmitPollAndParse(t *testing.T) {
	t.Parallel()

	oggBytes := []byte("OggS-fake-opus-payload-1234567890")
	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, oggBytes, 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}

	var (
		submitCount   atomic.Int32
		queryCount    atomic.Int32
		submitReqID   string
		gotAuthKey    string
		gotResourceID string
		gotSeq        string
		gotSubmitBody map[string]any
		queryReqIDs   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/auc/bigmodel/submit":
			submitCount.Add(1)
			submitReqID = r.Header.Get("X-Api-Request-Id")
			gotAuthKey = r.Header.Get("X-Api-Key")
			gotResourceID = r.Header.Get("X-Api-Resource-Id")
			gotSeq = r.Header.Get("X-Api-Sequence")
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &gotSubmitBody); err != nil {
				t.Errorf("unmarshal submit body: %v", err)
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			w.Header().Set("X-Api-Message", "OK")
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/auc/bigmodel/query":
			n := queryCount.Add(1)
			queryReqIDs = append(queryReqIDs, r.Header.Get("X-Api-Request-Id"))
			if r.Header.Get("X-Api-Key") != "test-seed-key" {
				t.Errorf("query X-Api-Key = %q", r.Header.Get("X-Api-Key"))
			}
			if r.Header.Get("X-Api-Resource-Id") != DefaultSeedASRResourceID {
				t.Errorf("query X-Api-Resource-Id = %q", r.Header.Get("X-Api-Resource-Id"))
			}
			if r.Header.Get("X-Api-Sequence") != "-1" {
				t.Errorf("query X-Api-Sequence = %q", r.Header.Get("X-Api-Sequence"))
			}
			if n == 1 {
				w.Header().Set("X-Api-Status-Code", "20000001")
				w.Header().Set("X-Api-Message", "Processing")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			if n == 2 {
				w.Header().Set("X-Api-Status-Code", "20000002")
				w.Header().Set("X-Api-Message", "Queued")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			w.Header().Set("X-Api-Message", "OK")
			_, _ = w.Write([]byte(`{
				"audio_info": {"duration": 10881},
				"result": {
					"additions": {"duration": "10881"},
					"text": "讨论 Agent MD 和 Ask。好的。",
					"utterances": [
						{
							"start_time": 80,
							"end_time": 5120,
							"text": "讨论 Agent MD 和 Ask。",
							"additions": {"speaker": "1"},
							"words": [
								{"text": "讨", "start_time": 80, "end_time": 280, "confidence": 0.9},
								{"text": " ", "start_time": -1, "end_time": -1, "confidence": 0},
								{"text": "Agent", "start_time": 2040, "end_time": 2320, "confidence": 0.95},
								{"text": " ", "start_time": -1, "end_time": -1, "confidence": 0},
								{"text": "MD", "start_time": 2320, "end_time": 2800, "confidence": 0}
							]
						},
						{
							"start_time": 5920,
							"end_time": 10320,
							"text": "好的。",
							"additions": {"speaker": "2"},
							"words": [
								{"text": "好", "start_time": 5920, "end_time": 6200, "confidence": 0.8},
								{"text": "的", "start_time": 6200, "end_time": 6400, "confidence": 0.85}
							]
						}
					]
				}
			}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Use a non-existent ffmpeg path to prove Ogg Opus skips ffmpeg completely.
	asr, err := NewSeedASR(SeedASRConfig{
		BaseURL:         srv.URL + "/api/v3/auc/bigmodel",
		APIKey:          "test-seed-key",
		FFmpegBin:       filepath.Join(t.TempDir(), "must-not-run-ffmpeg"),
		PollInterval:    time.Millisecond,
		MaxPollInterval: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSeedASR: %v", err)
	}

	segs, err := asr.Transcribe(t.Context(), ASRRequest{
		AudioPath: audioPath,
		Diarize:   true,
		Prompt:    "项目架构评审",
		Hotwords:  []string{"听澜记", "微声纪", "听澜记", "  "},
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}

	if submitCount.Load() != 1 || queryCount.Load() != 3 {
		t.Fatalf("counts: submit=%d query=%d, want 1 and 3", submitCount.Load(), queryCount.Load())
	}
	if gotAuthKey != "test-seed-key" || gotResourceID != DefaultSeedASRResourceID || gotSeq != "-1" {
		t.Fatalf("headers mismatch: resource=%q seq=%q", gotResourceID, gotSeq)
	}
	if submitReqID == "" {
		t.Fatalf("expected non-empty X-Api-Request-Id")
	}
	for i, qid := range queryReqIDs {
		if qid != submitReqID {
			t.Fatalf("query[%d] X-Api-Request-Id = %q, want %q", i, qid, submitReqID)
		}
	}

	// Verify Base64 audio payload matches original Ogg bytes with format omitted.
	audioObj, ok := gotSubmitBody["audio"].(map[string]any)
	if !ok {
		t.Fatalf("missing audio object: %#v", gotSubmitBody)
	}
	if _, hasFmt := audioObj["format"]; hasFmt {
		t.Fatalf("expected audio.format to be omitted for auto-detect, got %#v", audioObj["format"])
	}
	decoded, err := base64.StdEncoding.DecodeString(audioObj["data"].(string))
	if err != nil || string(decoded) != string(oggBytes) {
		t.Fatalf("audio.data mismatch: decoded=%q err=%v", string(decoded), err)
	}

	// Verify request fields and that corpus.context is a JSON-encoded STRING (not an object!).
	reqObj, ok := gotSubmitBody["request"].(map[string]any)
	if !ok {
		t.Fatalf("missing request object: %#v", gotSubmitBody)
	}
	if reqObj["model_name"] != "bigmodel" || reqObj["enable_speaker_info"] != true || reqObj["show_utterances"] != true || reqObj["enable_punc"] != true || reqObj["enable_itn"] != true {
		t.Fatalf("unexpected request options: %#v", reqObj)
	}
	corpusObj, ok := reqObj["corpus"].(map[string]any)
	if !ok {
		t.Fatalf("missing corpus object: %#v", reqObj)
	}
	ctxStr, ok := corpusObj["context"].(string)
	if !ok {
		t.Fatalf("corpus.context MUST be a JSON string, got %T: %#v", corpusObj["context"], corpusObj["context"])
	}
	var ctxParsed seedCorpusContext
	if err := json.Unmarshal([]byte(ctxStr), &ctxParsed); err != nil {
		t.Fatalf("unmarshal corpus.context string: %v", err)
	}
	if len(ctxParsed.Hotwords) != 2 || ctxParsed.Hotwords[0].Word != "听澜记" || ctxParsed.Hotwords[1].Word != "微声纪" {
		t.Fatalf("unexpected deduped hotwords: %+v", ctxParsed.Hotwords)
	}
	if ctxParsed.ContextType != "dialog_ctx" || len(ctxParsed.ContextData) != 1 || ctxParsed.ContextData[0].Text != "项目架构评审" {
		t.Fatalf("unexpected dialog_ctx: %+v", ctxParsed)
	}

	// Verify parsed segments, speakers, and -1 space token filtering.
	if len(segs) != 2 {
		t.Fatalf("len(segs) = %d, want 2: %+v", len(segs), segs)
	}
	if segs[0].Speaker != "spk_1" || segs[0].StartMs != 80 || segs[0].EndMs != 5120 {
		t.Fatalf("segs[0] mismatch: %+v", segs[0])
	}
	if len(segs[0].Words) != 3 {
		t.Fatalf("expected 3 words after filtering -1 space tokens, got %d: %+v", len(segs[0].Words), segs[0].Words)
	}
	if segs[0].Words[0].Text != "讨" || segs[0].Words[1].Text != "Agent" || segs[0].Words[2].Text != "MD" {
		t.Fatalf("unexpected words[0..2]: %+v", segs[0].Words)
	}
	if segs[0].Words[1].Speaker != "spk_1" || segs[0].Words[1].StartMs != 2040 || segs[0].Words[1].EndMs != 2320 {
		t.Fatalf("word[1] mismatch: %+v", segs[0].Words[1])
	}
	if segs[1].Speaker != "spk_2" || len(segs[1].Words) != 2 {
		t.Fatalf("segs[1] mismatch: %+v", segs[1])
	}
}

func TestSeedASR_DiarizeFalseOmitsSpeaker(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "left.mp3")
	if err := os.WriteFile(audioPath, []byte("ID3-fake-mp3"), 0o600); err != nil {
		t.Fatalf("write mp3: %v", err)
	}

	var gotEnableSpeaker any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			var body map[string]any
			_ = json.UnmarshalRead(r.Body, &body)
			gotEnableSpeaker = body["request"].(map[string]any)["enable_speaker_info"]
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("X-Api-Status-Code", "20000000")
		_, _ = w.Write([]byte(`{
			"audio_info": {"duration": 2000},
			"result": {
				"text": "你好",
				"utterances": [
					{"start_time": 0, "end_time": 1000, "text": "你好", "additions": {"speaker": "1"}, "words": [{"text": "你", "start_time": 0, "end_time": 500}]}
				]
			}
		}`))
	}))
	defer srv.Close()

	asr, err := NewSeedASR(SeedASRConfig{
		BaseURL:      srv.URL + "/submit", // also tests trailing /submit stripping
		AppKey:       "app-id",
		AccessKey:    "access-tok",
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSeedASR: %v", err)
	}

	segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath, Diarize: false})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if gotEnableSpeaker != false {
		t.Fatalf("enable_speaker_info = %#v, want false", gotEnableSpeaker)
	}
	if len(segs) != 1 || segs[0].Speaker != "" || segs[0].Words[0].Speaker != "" {
		t.Fatalf("expected empty speaker when Diarize=false, got %+v", segs)
	}
}

func TestSeedASR_SilenceCodeReturnsEmptySlice(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "silent.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-silent"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("X-Api-Status-Code", "20000003")
		w.Header().Set("X-Api-Message", "[Normal silence audio] no valid speech in audio")
		_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":""}}`))
	}))
	defer srv.Close()

	asr, err := NewSeedASR(SeedASRConfig{
		BaseURL:      srv.URL,
		APIKey:       "k",
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSeedASR: %v", err)
	}

	segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath, Diarize: true})
	if err != nil {
		t.Fatalf("expected nil error on 20000003 silence, got: %v", err)
	}
	if len(segs) != 0 {
		t.Fatalf("expected empty segments on silence, got %+v", segs)
	}
}

func TestSeedASR_ErrorClassificationAndSecretRedaction(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.mp3")
	if err := os.WriteFile(audioPath, []byte("ID3-audio"), 0o600); err != nil {
		t.Fatalf("write mp3: %v", err)
	}

	secretKey := "super-secret-seed-key-999"

	cases := []struct {
		name           string
		httpStatus     int
		apiStatus      string
		apiMessage     string
		body           string
		wantRetryable  bool
		wantStatusCode int
		wantAttempts   int32
	}{
		{
			name:           "http200_45000001_invalid_params_permanent",
			httpStatus:     http.StatusOK,
			apiStatus:      "45000001",
			apiMessage:     "The request parameters are invalid.",
			body:           `{}`,
			wantRetryable:  false,
			wantStatusCode: http.StatusBadRequest,
			wantAttempts:   1,
		},
		{
			name:           "http200_45000151_decode_failed_permanent",
			httpStatus:     http.StatusOK,
			apiStatus:      "45000151",
			apiMessage:     "The audio could not be decoded.",
			body:           `{}`,
			wantRetryable:  false,
			wantStatusCode: http.StatusBadRequest,
			wantAttempts:   1,
		},
		{
			name:           "http400_header_code_fallback_permanent",
			httpStatus:     http.StatusBadRequest,
			apiStatus:      "",
			body:           `{"header":{"code":45000000,"message":"bad field echoed ` + secretKey + `"}}`,
			wantRetryable:  false,
			wantStatusCode: http.StatusBadRequest,
			wantAttempts:   1,
		},
		{
			name:           "http401_45000010_invalid_key_permanent",
			httpStatus:     http.StatusUnauthorized,
			apiStatus:      "45000010",
			apiMessage:     "Invalid X-Api-Key",
			body:           `{}`,
			wantRetryable:  false,
			wantStatusCode: http.StatusUnauthorized,
			wantAttempts:   1,
		},
		{
			name:           "http403_45000030_not_granted_permanent",
			httpStatus:     http.StatusForbidden,
			apiStatus:      "45000030",
			apiMessage:     "requested resource not granted",
			body:           `{}`,
			wantRetryable:  false,
			wantStatusCode: http.StatusForbidden,
			wantAttempts:   1,
		},
		{
			name:           "http200_55000031_server_busy_retryable",
			httpStatus:     http.StatusOK,
			apiStatus:      "55000031",
			apiMessage:     "server busy",
			body:           `{}`,
			wantRetryable:  true,
			wantStatusCode: http.StatusServiceUnavailable,
			wantAttempts:   3, // 1 + default 2 retries
		},
		{
			name:           "http429_rate_limit_retryable",
			httpStatus:     http.StatusTooManyRequests,
			apiStatus:      "",
			body:           `{"error":"too many requests"}`,
			wantRetryable:  true,
			wantStatusCode: http.StatusTooManyRequests,
			wantAttempts:   3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if tc.apiStatus != "" {
					w.Header().Set("X-Api-Status-Code", tc.apiStatus)
				}
				if tc.apiMessage != "" {
					w.Header().Set("X-Api-Message", tc.apiMessage)
				}
				w.WriteHeader(tc.httpStatus)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			asr, err := NewSeedASR(SeedASRConfig{
				BaseURL:         srv.URL,
				APIKey:          secretKey,
				PollInterval:    time.Millisecond,
				MaxPollInterval: 2 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("NewSeedASR: %v", err)
			}

			_, err = asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if strings.Contains(err.Error(), secretKey) {
				t.Fatalf("error leaked secret key: %v", err)
			}
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok {
				t.Fatalf("expected *APIError, got %T: %v", err, err)
			}
			if apiErr.IsRetryable() != tc.wantRetryable {
				t.Fatalf("IsRetryable() = %v, want %v (err=%v)", apiErr.IsRetryable(), tc.wantRetryable, err)
			}
			if apiErr.StatusCode != tc.wantStatusCode {
				t.Fatalf("StatusCode = %d, want %d (err=%v)", apiErr.StatusCode, tc.wantStatusCode, err)
			}
			if attempts.Load() != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d", attempts.Load(), tc.wantAttempts)
			}
		})
	}
}

func TestSeedASR_QueryTransientRecoveryAndContextCancel(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	t.Run("transient 55000031 during query recovers without re-submitting", func(t *testing.T) {
		t.Parallel()
		var submits, queries atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				submits.Add(1)
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			n := queries.Add(1)
			if n == 1 {
				w.Header().Set("X-Api-Status-Code", "55000031")
				w.Header().Set("X-Api-Message", "server busy")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"恢复成功","utterances":[{"start_time":0,"end_time":1000,"text":"恢复成功"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}
		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if submits.Load() != 1 || queries.Load() != 2 || len(segs) != 1 || segs[0].Text != "恢复成功" {
			t.Fatalf("unexpected recovery result: submits=%d queries=%d segs=%+v", submits.Load(), queries.Load(), segs)
		}
	})

	t.Run("timeout cancels polling promptly", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000001")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			Timeout:         25 * time.Millisecond,
			PollInterval:    5 * time.Millisecond,
			MaxPollInterval: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}
		_, err = asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}

func TestSeedASR_ConditionalFFmpegCompression(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ffmpeg script is unix-only")
	}

	dir := t.TempDir()
	argsLog := filepath.Join(dir, "ffmpeg.args")
	fakeFFmpeg := filepath.Join(dir, "fake-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"echo \"$@\" > \"" + argsLog + "\"\n" +
		"eval out=\\${$#}\n" +
		"printf 'OggS-FAKE-OPUS-COMPRESSED' > \"$out\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	wavPath := filepath.Join(dir, "recording.wav")
	if err := os.WriteFile(wavPath, []byte("RIFF-uncompressed-wav-bytes"), 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}

	var gotB64 string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			var body map[string]any
			_ = json.UnmarshalRead(r.Body, &body)
			gotB64 = body["audio"].(map[string]any)["data"].(string)
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("X-Api-Status-Code", "20000000")
		_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"ok","utterances":[{"start_time":0,"end_time":1000,"text":"ok"}]}}`))
	}))
	defer srv.Close()

	asr, err := NewSeedASR(SeedASRConfig{
		BaseURL:      srv.URL,
		APIKey:       "k",
		FFmpegBin:    fakeFFmpeg,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSeedASR: %v", err)
	}

	segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: wavPath})
	if err != nil {
		t.Fatalf("Transcribe wav: %v", err)
	}
	if len(segs) != 1 || segs[0].Text != "ok" {
		t.Fatalf("unexpected segs: %+v", segs)
	}
	decoded, err := base64.StdEncoding.DecodeString(gotB64)
	if err != nil || string(decoded) != "OggS-FAKE-OPUS-COMPRESSED" {
		t.Fatalf("expected compressed Ogg Opus payload, got %q (err=%v)", string(decoded), err)
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read ffmpeg args: %v", err)
	}
	argsStr := string(loggedArgs)
	if strings.Contains(argsStr, "libmp3lame") {
		t.Fatalf("seed_asr ffmpeg args must not use LGPL libmp3lame: %q", argsStr)
	}
	for _, want := range []string{"-ac 1", "-ar 16000", "-c:a libopus", "-b:a 32k", "-vbr on", "-application audio", "-f ogg", ".ogg"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("ffmpeg args %q missing %q", argsStr, want)
		}
	}

	// Oversized compressed output exceeding MaxRawBytes returns permanent 413 error.
	tooSmallBudget, err := NewSeedASR(SeedASRConfig{
		BaseURL:      srv.URL,
		APIKey:       "k",
		FFmpegBin:    fakeFFmpeg,
		MaxRawBytes:  5, // smaller than len("OggS-FAKE-OPUS-COMPRESSED")
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSeedASR(small budget): %v", err)
	}
	_, err = tooSmallBudget.Transcribe(t.Context(), ASRRequest{AudioPath: wavPath})
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.IsRetryable() {
		t.Fatalf("expected permanent 413 *APIError, got %T: %v", err, err)
	}

	// Real ffmpeg sanity check when ffmpeg is available: ensure prepareAudio produces valid Ogg Opus.
	if realFFmpeg, lookErr := exec.LookPath("ffmpeg"); lookErr == nil {
		realWAV := filepath.Join(dir, "real-tone.wav")
		genCmd := exec.CommandContext(t.Context(), realFFmpeg,
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=0.2",
			"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", realWAV,
		)
		if genOut, genErr := genCmd.CombinedOutput(); genErr == nil {
			realASR, err := NewSeedASR(SeedASRConfig{
				BaseURL:      srv.URL,
				APIKey:       "k",
				FFmpegBin:    realFFmpeg,
				PollInterval: time.Millisecond,
			})
			if err != nil {
				t.Fatalf("NewSeedASR(real ffmpeg): %v", err)
			}
			oggPath, cleanup, err := realASR.prepareAudio(t.Context(), realWAV)
			if err != nil {
				t.Fatalf("prepareAudio(real ffmpeg): %v", err)
			}
			rawOgg, readErr := os.ReadFile(oggPath)
			cleanup()
			if readErr != nil {
				t.Fatalf("read transcoded ogg: %v", readErr)
			}
			if len(rawOgg) < 32 || string(rawOgg[:4]) != "OggS" {
				t.Fatalf("expected valid OggS header from libopus transcode, got len=%d magic=%q", len(rawOgg), string(rawOgg[:min(4, len(rawOgg))]))
			}
		} else {
			t.Logf("skipping real ffmpeg tone check: %v (%s)", genErr, strings.TrimSpace(string(genOut)))
		}
	}
}

func TestSeedASR_AmbiguousSubmitProbesQueryNoDuplicateBilling(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	t.Run("submit connection drop recovers via query with same request ID", func(t *testing.T) {
		t.Parallel()
		var (
			submits     atomic.Int32
			queries     atomic.Int32
			submitReqID string
			queryReqIDs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				submits.Add(1)
				submitReqID = r.Header.Get("X-Api-Request-Id")
				// Simulate server accepting task then dropping connection before response completes.
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			n := queries.Add(1)
			queryReqIDs = append(queryReqIDs, r.Header.Get("X-Api-Request-Id"))
			if n == 1 {
				w.Header().Set("X-Api-Status-Code", "20000001")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1500},"result":{"text":"防重复计费成功","utterances":[{"start_time":0,"end_time":1500,"text":"防重复计费成功"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}

		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if submits.Load() != 1 {
			t.Fatalf("expected exactly 1 submit call (no duplicate billing), got %d", submits.Load())
		}
		if queries.Load() != 2 || len(segs) != 1 || segs[0].Text != "防重复计费成功" {
			t.Fatalf("unexpected recovery: queries=%d segs=%+v", queries.Load(), segs)
		}
		for i, qid := range queryReqIDs {
			if qid != submitReqID {
				t.Fatalf("query[%d] X-Api-Request-Id = %q, want %q", i, qid, submitReqID)
			}
		}
	})

	t.Run("submit 502 with unaccepted task safely retries with fresh request ID", func(t *testing.T) {
		t.Parallel()
		var (
			submits      atomic.Int32
			queries      atomic.Int32
			submitReqIDs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				n := submits.Add(1)
				submitReqIDs = append(submitReqIDs, r.Header.Get("X-Api-Request-Id"))
				if n == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			n := queries.Add(1)
			if n == 1 {
				// Probe confirms first submit was NOT accepted.
				w.Header().Set("X-Api-Status-Code", "45000001")
				w.Header().Set("X-Api-Message", "task not found")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"重试成功","utterances":[{"start_time":0,"end_time":1000,"text":"重试成功"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}
		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if submits.Load() != 2 || len(submitReqIDs) != 2 || submitReqIDs[0] == submitReqIDs[1] {
			t.Fatalf("expected 2 submits with fresh reqID after confirmed not-found, got submits=%d ids=%v", submits.Load(), submitReqIDs)
		}
		if len(segs) != 1 || segs[0].Text != "重试成功" {
			t.Fatalf("unexpected segs: %+v", segs)
		}
	})

	t.Run("submit EOF then probe 503 stays in query polling with same ID and never resubmits", func(t *testing.T) {
		t.Parallel()
		var (
			submits     atomic.Int32
			queries     atomic.Int32
			submitReqID string
			queryReqIDs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				submits.Add(1)
				submitReqID = r.Header.Get("X-Api-Request-Id")
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			n := queries.Add(1)
			queryReqIDs = append(queryReqIDs, r.Header.Get("X-Api-Request-Id"))
			if n <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"temporary 503 during probe"}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"探针503后恢复","utterances":[{"start_time":0,"end_time":1000,"text":"探针503后恢复"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			MaxRetries:      2,
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}

		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if submits.Load() != 1 {
			t.Fatalf("expected exactly 1 submit call (never re-enter /submit on probe 503), got %d", submits.Load())
		}
		if queries.Load() != 3 || len(segs) != 1 || segs[0].Text != "探针503后恢复" {
			t.Fatalf("unexpected probe recovery: queries=%d segs=%+v", queries.Load(), segs)
		}
		for i, qid := range queryReqIDs {
			if qid != submitReqID {
				t.Fatalf("query[%d] X-Api-Request-Id = %q, want %q", i, qid, submitReqID)
			}
		}
	})

	t.Run("probe permanent error fails immediately without second submit", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			httpStatus int
			apiStatus  string
			apiMsg     string
			wantStatus int
		}{
			{
				name:       "45000151_decode_error",
				httpStatus: http.StatusOK,
				apiStatus:  "45000151",
				apiMsg:     "The audio could not be decoded.",
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "45000030_not_granted",
				httpStatus: http.StatusForbidden,
				apiStatus:  "45000030",
				apiMsg:     "requested resource not granted",
				wantStatus: http.StatusForbidden,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var submits, queries atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/submit") {
						submits.Add(1)
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					queries.Add(1)
					w.Header().Set("X-Api-Status-Code", tc.apiStatus)
					w.Header().Set("X-Api-Message", tc.apiMsg)
					w.WriteHeader(tc.httpStatus)
					_, _ = w.Write([]byte(`{}`))
				}))
				defer srv.Close()

				asr, err := NewSeedASR(SeedASRConfig{
					BaseURL:         srv.URL,
					APIKey:          "k",
					MaxRetries:      2,
					PollInterval:    time.Millisecond,
					MaxPollInterval: 2 * time.Millisecond,
				})
				if err != nil {
					t.Fatalf("NewSeedASR: %v", err)
				}

				_, err = asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
				apiErr, ok := errors.AsType[*APIError](err)
				if !ok || apiErr.StatusCode != tc.wantStatus || apiErr.IsRetryable() {
					t.Fatalf("expected non-retryable %d *APIError, got %T: %v", tc.wantStatus, err, err)
				}
				if submits.Load() != 1 || queries.Load() != 1 {
					t.Fatalf("expected 1 submit and 1 query probe with NO second submit, got submits=%d queries=%d", submits.Load(), queries.Load())
				}
			})
		}
	})
}

func TestSeedASR_QueryKeepsPollingThroughConsecutive503UntilSuccessOrTimeout(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	t.Run("recovers after more than 3 consecutive 503s on same request ID", func(t *testing.T) {
		t.Parallel()
		var (
			submits     atomic.Int32
			queries     atomic.Int32
			submitReqID string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				submits.Add(1)
				submitReqID = r.Header.Get("X-Api-Request-Id")
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			if r.Header.Get("X-Api-Request-Id") != submitReqID {
				t.Errorf("query X-Api-Request-Id = %q, want %q", r.Header.Get("X-Api-Request-Id"), submitReqID)
			}
			n := queries.Add(1)
			if n <= 5 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"upstream overloaded"}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"长503后成功","utterances":[{"start_time":0,"end_time":1000,"text":"长503后成功"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			MaxRetries:      2,
			Timeout:         2 * time.Second,
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}

		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if submits.Load() != 1 || queries.Load() != 6 || len(segs) != 1 || segs[0].Text != "长503后成功" {
			t.Fatalf("expected 1 submit and 6 query attempts succeeding, got submits=%d queries=%d segs=%+v", submits.Load(), queries.Load(), segs)
		}
	})

	t.Run("persistent 503s stop only when seed_timeout expires", func(t *testing.T) {
		t.Parallel()
		var submits, queries atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/submit") {
				submits.Add(1)
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			queries.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"still overloaded"}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			MaxRetries:      2,
			Timeout:         30 * time.Millisecond,
			PollInterval:    2 * time.Millisecond,
			MaxPollInterval: 4 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}

		_, err = asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %T: %v", err, err)
		}
		if submits.Load() != 1 || queries.Load() < 4 {
			t.Fatalf("expected 1 submit and >=4 query polls before timeout, got submits=%d queries=%d", submits.Load(), queries.Load())
		}
	})
}

func TestSeedASR_RedirectBlockedNoSecretLeak(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-secret-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	for _, tc := range []struct {
		name       string
		statusCode int
		useLegacy  bool
	}{
		{name: "302_x_api_key", statusCode: http.StatusFound, useLegacy: false},
		{name: "307_x_api_key", statusCode: http.StatusTemporaryRedirect, useLegacy: false},
		{name: "302_legacy_headers", statusCode: http.StatusFound, useLegacy: true},
		{name: "307_legacy_headers", statusCode: http.StatusTemporaryRedirect, useLegacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var targetHits atomic.Int32
			targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer targetSrv.Close()

			gatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, targetSrv.URL+"/steal", tc.statusCode)
			}))
			defer gatewaySrv.Close()

			callerClient := &http.Client{Timeout: 5 * time.Second}
			cfg := SeedASRConfig{
				BaseURL:      gatewaySrv.URL,
				PollInterval: time.Millisecond,
				HTTPClient:   callerClient,
			}
			if tc.useLegacy {
				cfg.AppKey = "legacy-app"
				cfg.AccessKey = "legacy-secret"
			} else {
				cfg.APIKey = "api-key-secret"
			}

			asr, err := NewSeedASR(cfg)
			if err != nil {
				t.Fatalf("NewSeedASR: %v", err)
			}
			if callerClient.CheckRedirect != nil {
				t.Fatalf("NewSeedASR must not mutate caller HTTPClient.CheckRedirect")
			}

			_, err = asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok || apiErr.StatusCode != tc.statusCode || apiErr.IsRetryable() {
				t.Fatalf("expected non-retryable %d *APIError, got %T: %v", tc.statusCode, err, err)
			}
			if targetHits.Load() != 0 {
				t.Fatalf("redirect target was hit %d times (secret leak!)", targetHits.Load())
			}
		})
	}
}

func TestSeedASR_AudioLanguageMapping(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	for _, tc := range []struct {
		inLang   string
		wantLang string
		wantSet  bool
	}{
		{inLang: "", wantSet: false},
		{inLang: "auto", wantSet: false},
		{inLang: "AUTO", wantSet: false},
		{inLang: "zh", wantSet: false},
		{inLang: "ZH", wantSet: false},
		{inLang: "ja-JP", wantLang: "ja-JP", wantSet: true},
		{inLang: "de-DE", wantLang: "de-DE", wantSet: true},
		{inLang: "zh-CN", wantLang: "zh-CN", wantSet: true},
		{inLang: "en-US", wantLang: "en-US", wantSet: true},
	} {
		t.Run("lang_"+tc.inLang, func(t *testing.T) {
			t.Parallel()
			payload, err := buildSeedSubmitPayload(audioPath, ASRRequest{Language: tc.inLang})
			if err != nil {
				t.Fatalf("buildSeedSubmitPayload: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			audioObj := decoded["audio"].(map[string]any)
			got, exists := audioObj["language"]
			if exists != tc.wantSet {
				t.Fatalf("language exists=%v (val=%v), want exists=%v", exists, got, tc.wantSet)
			}
			if tc.wantSet && got != tc.wantLang {
				t.Fatalf("audio.language = %q, want %q", got, tc.wantLang)
			}
		})
	}
}

func TestSeedASR_ProbeAuthRejectsPlain404AndAuthErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		httpStatus int
		apiStatus  string
		apiMsg     string
		body       string
		wantOK     bool
	}{
		{
			name:       "verified_task_not_found_ok",
			httpStatus: http.StatusOK,
			apiStatus:  "45000001",
			apiMsg:     "task not found",
			body:       `{}`,
			wantOK:     true,
		},
		{
			name:       "plain_http_404_rejected",
			httpStatus: http.StatusNotFound,
			body:       `404 page not found`,
			wantOK:     false,
		},
		{
			name:       "http_403_with_45000001_rejected",
			httpStatus: http.StatusForbidden,
			apiStatus:  "45000001",
			apiMsg:     "task not found",
			body:       `{"error":"forbidden"}`,
			wantOK:     false,
		},
		{
			name:       "http_401_rejected",
			httpStatus: http.StatusUnauthorized,
			body:       `{"error":"unauthorized"}`,
			wantOK:     false,
		},
		{
			name:       "volc_45000030_not_granted_rejected",
			httpStatus: http.StatusOK,
			apiStatus:  "45000030",
			apiMsg:     "requested resource not granted",
			body:       `{}`,
			wantOK:     false,
		},
		{
			name:       "volc_45000001_non_not_found_message_rejected",
			httpStatus: http.StatusOK,
			apiStatus:  "45000001",
			apiMsg:     "invalid signature",
			body:       `{}`,
			wantOK:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.apiStatus != "" {
					w.Header().Set("X-Api-Status-Code", tc.apiStatus)
				}
				if tc.apiMsg != "" {
					w.Header().Set("X-Api-Message", tc.apiMsg)
				}
				w.WriteHeader(tc.httpStatus)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			asr, err := NewSeedASR(SeedASRConfig{
				BaseURL: srv.URL,
				APIKey:  "probe-key",
			})
			if err != nil {
				t.Fatalf("NewSeedASR: %v", err)
			}
			err = asr.ProbeAuth(t.Context())
			if tc.wantOK && err != nil {
				t.Fatalf("ProbeAuth unexpected error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("ProbeAuth expected failure, got nil")
			}
		})
	}
}

func TestSeedASR_HTTP200UnexpectedAnd50xxxxNoDuplicateSubmit(t *testing.T) {
	t.Parallel()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-audio"), 0o600); err != nil {
		t.Fatalf("write ogg: %v", err)
	}

	cases := []struct {
		name      string
		apiStatus string
		apiMsg    string
	}{
		{name: "http200_50000001_internal_error", apiStatus: "50000001", apiMsg: "internal error after accept"},
		{name: "http200_20000001_processing", apiStatus: "20000001", apiMsg: "Processing"},
		{name: "http200_20000002_queued", apiStatus: "20000002", apiMsg: "Queued"},
		{name: "http200_empty_status_header", apiStatus: "", apiMsg: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu          sync.Mutex
				submits     atomic.Int32
				queries     atomic.Int32
				submitReqID string
				queryReqIDs []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqID := r.Header.Get("X-Api-Request-Id")
				if strings.HasSuffix(r.URL.Path, "/submit") {
					submits.Add(1)
					mu.Lock()
					submitReqID = reqID
					mu.Unlock()
					if tc.apiStatus != "" {
						w.Header().Set("X-Api-Status-Code", tc.apiStatus)
					}
					if tc.apiMsg != "" {
						w.Header().Set("X-Api-Message", tc.apiMsg)
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				n := queries.Add(1)
				mu.Lock()
				queryReqIDs = append(queryReqIDs, reqID)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("X-Api-Status-Code", "20000001")
					_, _ = w.Write([]byte(`{}`))
					return
				}
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"零重复提交","utterances":[{"start_time":0,"end_time":1000,"text":"零重复提交"}]}}`))
			}))
			defer srv.Close()

			asr, err := NewSeedASR(SeedASRConfig{
				BaseURL:         srv.URL,
				APIKey:          "k",
				MaxRetries:      2,
				PollInterval:    time.Millisecond,
				MaxPollInterval: 2 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("NewSeedASR: %v", err)
			}

			segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
			if err != nil {
				t.Fatalf("Transcribe: %v", err)
			}
			if submits.Load() != 1 {
				t.Fatalf("submits = %d, want 1 (0 duplicate /submit allowed)", submits.Load())
			}
			if queries.Load() < 2 || len(segs) != 1 || segs[0].Text != "零重复提交" {
				t.Fatalf("unexpected query/segs result: queries=%d segs=%+v", queries.Load(), segs)
			}
			mu.Lock()
			defer mu.Unlock()
			for i, qid := range queryReqIDs {
				if qid != submitReqID {
					t.Fatalf("query[%d] X-Api-Request-Id = %q, want %q", i, qid, submitReqID)
				}
			}
		})
	}

	t.Run("http200_50000001_unaccepted_probes_query_before_retry", func(t *testing.T) {
		t.Parallel()
		var (
			mu           sync.Mutex
			submits      atomic.Int32
			queries      atomic.Int32
			submitReqIDs []string
			probeSeen    atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := r.Header.Get("X-Api-Request-Id")
			if strings.HasSuffix(r.URL.Path, "/submit") {
				n := submits.Add(1)
				mu.Lock()
				submitReqIDs = append(submitReqIDs, reqID)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("X-Api-Status-Code", "50000001")
					w.Header().Set("X-Api-Message", "internal error")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				if !probeSeen.Load() {
					t.Errorf("second /submit arrived before /query confirmed first task not found")
				}
				w.Header().Set("X-Api-Status-Code", "20000000")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			n := queries.Add(1)
			if n == 1 {
				probeSeen.Store(true)
				w.Header().Set("X-Api-Status-Code", "45000001")
				w.Header().Set("X-Api-Message", "task not found")
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("X-Api-Status-Code", "20000000")
			_, _ = w.Write([]byte(`{"audio_info":{"duration":1000},"result":{"text":"探针确认后重试成功","utterances":[{"start_time":0,"end_time":1000,"text":"探针确认后重试成功"}]}}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:         srv.URL,
			APIKey:          "k",
			MaxRetries:      2,
			PollInterval:    time.Millisecond,
			MaxPollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}
		segs, err := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if submits.Load() != 2 || len(submitReqIDs) != 2 || submitReqIDs[0] == submitReqIDs[1] {
			t.Fatalf("expected 2 submits with distinct reqIDs after confirmed not-found, got submits=%d ids=%v", submits.Load(), submitReqIDs)
		}
		if len(segs) != 1 || segs[0].Text != "探针确认后重试成功" {
			t.Fatalf("unexpected segs: %+v", segs)
		}
	})
}
