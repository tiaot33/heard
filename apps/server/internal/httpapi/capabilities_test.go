package httpapi

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

func TestCapabilitiesEndpointRequiresAuthAndReportsLiveState(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	var localInferOnline atomic.Bool
	h := NewHandler(
		ingSvc,
		"cap-secret",
		512<<20,
		nil,
		WithCapabilities(func() Capabilities {
			online := localInferOnline.Load()
			backend := ""
			if online {
				backend = "local_infer"
			}
			return Capabilities{
				Version:             "0.1.0-test",
				MaxUploadBytes:      512 << 20,
				Timezone:            "Asia/Shanghai",
				ASRConfigured:       online,
				ASRBackend:          backend,
				LocalInferActive:    online,
				LocalInferOnline:    online,
				LLMConfigured:       true,
				CorrectionEnabled:   true,
				EmbeddingConfigured: true,
				VoiceprintEnabled:   online,
			}
		}),
	)

	// Unauthenticated -> 401
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", recUnauth.Code)
	}

	// Authenticated before local-infer comes online
	req1 := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	req1.Header.Set("Authorization", "Bearer cap-secret")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("auth status = %d, want 200; body=%s", rec1.Code, rec1.Body.String())
	}
	var caps1 Capabilities
	if err := json.Unmarshal(rec1.Body.Bytes(), &caps1); err != nil {
		t.Fatalf("decode caps1: %v", err)
	}
	if caps1.Timezone != "Asia/Shanghai" || caps1.ASRConfigured || caps1.LocalInferActive || !caps1.LLMConfigured || !caps1.CorrectionEnabled || !caps1.EmbeddingConfigured {
		t.Fatalf("unexpected caps1: %+v", caps1)
	}

	// Flip local-infer online -> reflected live
	localInferOnline.Store(true)
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	req2.Header.Set("Authorization", "Bearer cap-secret")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("auth status 2 = %d, want 200", rec2.Code)
	}
	var caps2 Capabilities
	if err := json.Unmarshal(rec2.Body.Bytes(), &caps2); err != nil {
		t.Fatalf("decode caps2: %v", err)
	}
	if !caps2.ASRConfigured || caps2.ASRBackend != "local_infer" || !caps2.LocalInferActive || !caps2.LocalInferOnline || !caps2.VoiceprintEnabled {
		t.Fatalf("unexpected caps2: %+v", caps2)
	}
}
