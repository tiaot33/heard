package main

import (
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestBuildPipelineWorkerDisabledAndEnabled(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	disabledCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load disabled: %v", err)
	}
	w, err := buildPipelineWorker(disabledCfg, store, nil, nil)
	if err != nil || w != nil {
		t.Fatalf("expected (nil, nil) when pipeline disabled, got (%v, %v)", w, err)
	}

	for _, prov := range []string{"openai_compat", "deepgram"} {
		cfg, err := config.Load(nil, func(k string) string {
			switch k {
			case "HEARD_AUTH_TOKEN":
				return "tok"
			case "HEARD_DATA_DIR":
				return dataDir
			case "HEARD_ASR_PROVIDER":
				return prov
			case "HEARD_ASR_BASE_URL":
				return "https://asr.example.com/v1"
			case "HEARD_ASR_API_KEY":
				return "asr-key"
			case "HEARD_ASR_MODEL":
				return "whisper-1"
			case "HEARD_EMBEDDING_BASE_URL":
				return "https://emb.example.com/v1"
			case "HEARD_EMBEDDING_API_KEY":
				return "emb-key"
			case "HEARD_EMBEDDING_MODEL":
				return "text-embedding-3-small"
			case "HEARD_LLM_BASE_URL":
				return "https://llm.example.com/v1"
			case "HEARD_LLM_API_KEY":
				return "llm-key"
			case "HEARD_LLM_MODEL":
				return "gpt-4o-mini"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("Load %s: %v", prov, err)
		}
		worker, err := buildPipelineWorker(cfg, store, nil, nil)
		if err != nil || worker == nil {
			t.Fatalf("buildPipelineWorker(%s) = (%v, %v), want non-nil worker", prov, worker, err)
		}
	}
}
