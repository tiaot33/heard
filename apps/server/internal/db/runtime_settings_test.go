package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimePipelineSettingsPersistenceAndSessionMetadata(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Empty initially.
	got, updatedAt, ok, err := store.GetRuntimePipelineSettings(ctx)
	if err != nil {
		t.Fatalf("GetRuntimePipelineSettings empty: %v", err)
	}
	if ok || updatedAt != "" || got.ASRMode != "" {
		t.Fatalf("expected empty runtime settings, got ok=%v updatedAt=%q val=%+v", ok, updatedAt, got)
	}

	now1 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	in := RuntimePipelineSettings{
		ASRMode: "seed_asr",
		SeedASR: RuntimeSeedASRSettings{
			APIKey:     "seed-secret-1234",
			ResourceID: "volc.seedasr.auc",
		},
		LLM: RuntimeLLMSettings{
			BaseURL: "https://api.example.com/v1",
			APIKey:  "llm-secret-5678",
			Model:   "gemini-2.5-flash",
		},
		Correction: RuntimeCorrectionSettings{
			Enabled:       new(true),
			AudioGrounded: new(true),
			AudioMode:     "manual",
		},
		ExplicitSet: map[string]bool{
			"asr_mode":                  true,
			"seed_asr.api_key":          true,
			"llm.base_url":              true,
			"llm.api_key":               true,
			"llm.model":                 true,
			"correction.enabled":        true,
			"correction.audio_grounded": true,
			"correction.audio_mode":     true,
		},
	}

	ts1, err := store.SaveRuntimePipelineSettings(ctx, in, now1)
	if err != nil {
		t.Fatalf("SaveRuntimePipelineSettings 1: %v", err)
	}
	if ts1 == "" {
		t.Fatalf("expected non-empty updated_at")
	}

	loaded, tsLoaded, ok, err := store.GetRuntimePipelineSettings(ctx)
	if err != nil {
		t.Fatalf("GetRuntimePipelineSettings 1: %v", err)
	}
	if !ok || tsLoaded != ts1 {
		t.Fatalf("ok=%v tsLoaded=%q want (true, %q)", ok, tsLoaded, ts1)
	}
	if loaded.ASRMode != "seed_asr" || loaded.SeedASR.APIKey != "seed-secret-1234" ||
		loaded.LLM.Model != "gemini-2.5-flash" ||
		loaded.Correction.AudioGrounded == nil || !*loaded.Correction.AudioGrounded ||
		loaded.Correction.AudioMode != "manual" || !loaded.HasExplicit("asr_mode") {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	// Upsert updates existing row atomically.
	in.ASRMode = "local_infer"
	in.LocalInfer.URL = "http://127.0.0.1:8090"
	in.ExplicitSet["local_infer.url"] = true
	now2 := now1.Add(5 * time.Minute)
	ts2, err := store.SaveRuntimePipelineSettings(ctx, in, now2)
	if err != nil {
		t.Fatalf("SaveRuntimePipelineSettings 2: %v", err)
	}
	if ts2 == ts1 {
		t.Fatalf("expected updated_at to advance: ts1=%q ts2=%q", ts1, ts2)
	}
	loaded2, _, ok, err := store.GetRuntimePipelineSettings(ctx)
	if err != nil || !ok || loaded2.ASRMode != "local_infer" || loaded2.LocalInfer.URL != "http://127.0.0.1:8090" {
		t.Fatalf("loaded2 mismatch: ok=%v err=%v val=%+v", ok, err, loaded2)
	}

	// Session processing metadata round-trip.
	const sessTime = "2026-12-27T01:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-meta-1', '测试会话', 'manual_import', ?, ?, 10000, 'done', ?, ?)
	`, sessTime, sessTime, sessTime, sessTime); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if err := store.UpdateSessionProcessingMetadata(ctx, "sess-meta-1", "seed_asr", "", now1); err != nil {
		t.Fatalf("UpdateSessionProcessingMetadata asr: %v", err)
	}
	if err := store.UpdateSessionProcessingMetadata(ctx, "sess-meta-1", "", "audio_grounded", now2); err != nil {
		t.Fatalf("UpdateSessionProcessingMetadata corr: %v", err)
	}
	sess, err := store.GetSession(ctx, "sess-meta-1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.ASRProvider != "seed_asr" || sess.CorrectionMode != "audio_grounded" {
		t.Fatalf("session processing metadata = (%q, %q), want (seed_asr, audio_grounded)", sess.ASRProvider, sess.CorrectionMode)
	}

	// LocalInfer pause state round-trip & clear.
	pauseSt, pauseOK, err := store.GetRuntimeLocalInferPauseState(ctx)
	if err != nil || pauseOK || pauseSt.Paused {
		t.Fatalf("initial GetRuntimeLocalInferPauseState = (%+v, %v, %v), want empty", pauseSt, pauseOK, err)
	}
	pauseAtStr := now1.UTC().Format(time.RFC3339)
	if err := store.SaveRuntimeLocalInferPauseState(ctx, RuntimeLocalInferPauseState{
		Paused:   true,
		PausedAt: pauseAtStr,
		Reason:   "释放 Mac GPU",
	}, now1); err != nil {
		t.Fatalf("SaveRuntimeLocalInferPauseState(paused=true): %v", err)
	}
	pauseSt, pauseOK, err = store.GetRuntimeLocalInferPauseState(ctx)
	if err != nil || !pauseOK || !pauseSt.Paused || pauseSt.PausedAt != pauseAtStr || pauseSt.Reason != "释放 Mac GPU" {
		t.Fatalf("loaded GetRuntimeLocalInferPauseState = (%+v, %v, %v)", pauseSt, pauseOK, err)
	}
	if err := store.SaveRuntimeLocalInferPauseState(ctx, RuntimeLocalInferPauseState{Paused: false, PausedAt: "stale", Reason: "stale"}, now2); err != nil {
		t.Fatalf("SaveRuntimeLocalInferPauseState(paused=false): %v", err)
	}
	pauseSt, pauseOK, err = store.GetRuntimeLocalInferPauseState(ctx)
	if err != nil || !pauseOK || pauseSt.Paused || pauseSt.PausedAt != "" || pauseSt.Reason != "" {
		t.Fatalf("cleared GetRuntimeLocalInferPauseState = (%+v, %v, %v)", pauseSt, pauseOK, err)
	}
}
