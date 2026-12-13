package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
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

func TestBuildPullSyncSchedulerDisabledAndEnabled(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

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
	sched, err := buildPullSyncScheduler(disabledCfg, store, ingestSvc, logger)
	if err != nil || sched != nil {
		t.Fatalf("expected (nil, nil) when pullsync disabled, got (%v, %v)", sched, err)
	}

	plaudCfg, err := config.Load([]string{"--plaud-enabled"}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_PLAUD_API_BASE":
			return "https://platform.plaud.ai/developer/api"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load plaud enabled: %v", err)
	}
	sched, err = buildPullSyncScheduler(plaudCfg, store, ingestSvc, logger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(plaud) = (%v, %v), want non-nil scheduler", sched, err)
	}

	ankerCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ANKER_LARK_ENABLED":
			return "true"
		case "HEARD_ANKER_LARK_BIN":
			return "/usr/local/bin/lark-cli"
		case "HEARD_ANKER_LARK_FILTER_MODE":
			return "anker"
		case "HEARD_ANKER_LARK_POLL_INTERVAL":
			return "2m"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load anker enabled: %v", err)
	}
	sched, err = buildPullSyncScheduler(ankerCfg, store, ingestSvc, logger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(anker) = (%v, %v), want non-nil scheduler", sched, err)
	}

	bothCfg, err := config.Load([]string{"--plaud-enabled", "--anker-lark-enabled"}, func(k string) string {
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
		t.Fatalf("Load both enabled: %v", err)
	}
	sched, err = buildPullSyncScheduler(bothCfg, store, ingestSvc, logger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(both) = (%v, %v), want non-nil scheduler", sched, err)
	}

	if _, err := config.Load([]string{"--plaud-enabled"}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_PLAUD_API_BASE":
			return "https://platform.plaud.ai/developer/api?foo=1"
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("expected config.Load to reject HEARD_PLAUD_API_BASE with query parameters")
	}
}
