package pullsync

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

func writeFakeLarkCLI(t *testing.T, scriptBody string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-lark-cli")
	content := "#!/bin/sh\nset -eu\n" + scriptBody + "\n"
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake lark-cli: %v", err)
	}
	return path
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read %s: %v", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestAnkerLarkIncrementalPullAndIdempotentResync(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	wavBytes := makeTestWAV(2, 16000, 2000, 0x33)
	var getCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/media/obcn1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"; filename*=UTF-8''1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		getCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wavBytes)
	}))
	defer srv.Close()

	logFile := filepath.Join(t.TempDir(), "cli.log")
	bin := writeFakeLarkCLI(t, fmt.Sprintf(`
echo "$*" >> %q
# Strip optional --profile <val>
if [ "${1:-}" = "--profile" ]; then
  shift 2
fi
if [ "${1:-}" = "minutes" ] && [ "${2:-}" = "+search" ]; then
  printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn1"}],"page_token":""}}\n'
  exit 0
fi
if [ "${1:-}" = "minutes" ] && [ "${2:-}" = "minutes" ] && [ "${3:-}" = "get" ]; then
  printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"1434622","owner_id":"ou_test","status":0,"title":"日常闲聊及多事项内容讨论","token":"obcn1"}}}\n'
  exit 0
fi
if [ "${1:-}" = "minutes" ] && [ "${2:-}" = "+download" ]; then
  printf '{"ok":true,"data":{"download_url":"%s/media/obcn1?sig=secret_sig_123","minute_token":"obcn1"}}\n'
  exit 0
fi
echo "unexpected args: $*" >&2
exit 1
`, logFile, srv.URL))

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		Profile:        "work",
		OwnerIDs:       "me",
		FilterMode:     AnkerLarkFilterAnker,
		CommandTimeout: 5 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// Sync #1: pulls and ingests obcn1.
	stats1, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce #1: %v", err)
	}
	if stats1.Ingested != 1 || stats1.Skipped != 0 || stats1.Pages != 1 {
		t.Fatalf("stats1 = %+v, want Ingested=1 Skipped=0 Pages=1", stats1)
	}
	if getCount.Load() != 1 {
		t.Fatalf("HTTP GET count = %d, want 1", getCount.Load())
	}

	calls1 := readLines(t, logFile)
	if len(calls1) != 3 {
		t.Fatalf("Sync #1 CLI calls = %d (%v), want 3 (+search, get, +download)", len(calls1), calls1)
	}
	if !strings.HasPrefix(calls1[0], "--profile work minutes +search --owner-ids me --page-size 30 --json") {
		t.Fatalf("unexpected search args: %q", calls1[0])
	}

	var (
		rawID, sourceType, startedAt, title         string
		durationMs, rawBytes                           int64
		rawExtSource, rawExtID, rawDevice, rawCodec    string
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT id, source_type, started_at, duration_ms, title_hint,
		       external_source, external_id, device_name, codec, byte_size
		FROM raw_recordings
	`).Scan(&rawID, &sourceType, &startedAt, &durationMs, &title, &rawExtSource, &rawExtID, &rawDevice, &rawCodec, &rawBytes); err != nil {
		t.Fatalf("query raw_recordings: %v", err)
	}
	if sourceType != "offline_bean" {
		t.Fatalf("source_type = %q, want offline_bean", sourceType)
	}
	if startedAt != "2026-12-12T12:59:08Z" {
		t.Fatalf("started_at = %q, want 2026-12-12T12:59:08Z (from Anker filename epoch 1797080348)", startedAt)
	}
	if durationMs != 1434622 {
		t.Fatalf("duration_ms = %d, want 1434622", durationMs)
	}
	if title != "日常闲聊及多事项内容讨论" {
		t.Fatalf("title_hint = %q, want 日常闲聊及多事项内容讨论", title)
	}
	if rawExtSource != AnkerLarkSourceName || rawExtID != "obcn1" || rawDevice != "anker_work" || rawCodec != "ogg_opus" || rawBytes <= 28 || rawBytes >= int64(len(wavBytes)) {
		t.Fatalf("unexpected raw_recording row: source=%q id=%q device=%q codec=%q bytes=%d (wav=%d)", rawExtSource, rawExtID, rawDevice, rawCodec, rawBytes, len(wavBytes))
	}

	// Clear log before Sync #2 to verify steady-state empty poll makes ONLY 1 CLI call.
	_ = os.Remove(logFile)

	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce #2: %v", err)
	}
	if stats2.Ingested != 0 || stats2.Skipped != 0 || stats2.Pages != 1 {
		t.Fatalf("stats2 = %+v, want Ingested=0 Skipped=0 Pages=1", stats2)
	}
	if stats2.Cursor != stats1.Cursor {
		t.Fatalf("cursor changed on empty poll: before=%q after=%q", stats1.Cursor, stats2.Cursor)
	}
	calls2 := readLines(t, logFile)
	if len(calls2) != 1 {
		t.Fatalf("Sync #2 CLI calls = %d (%v), want 1 (+search only)", len(calls2), calls2)
	}
	if !strings.Contains(calls2[0], "--start 2026-12-12T13:27:48Z") {
		t.Fatalf("Sync #2 search missing expected --start watermark: %q", calls2[0])
	}

	var rawCount, jobCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_recordings`).Scan(&rawCount); err != nil {
		t.Fatalf("count raw_recordings: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE job_type = 'slice'`).Scan(&jobCount); err != nil {
		t.Fatalf("count slice jobs: %v", err)
	}
	if rawCount != 1 || jobCount != 1 {
		t.Fatalf("counts after Sync #2: raw_recordings=%d slice_jobs=%d, want 1/1", rawCount, jobCount)
	}
}

func TestAnkerLarkSameSecondTieBreakingAndMultiPageSweep(t *testing.T) {
	ctx := t.Context()

	wavBytes := makeTestWAV(1, 16000, 1000, 0x44)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.URL.Path, "/media/")
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`))
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = tok
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wavBytes)
	}))
	defer srv.Close()

	stateFile := filepath.Join(t.TempDir(), "state.txt")
	logFile := filepath.Join(t.TempDir(), "calls.log")
	bin := writeFakeLarkCLI(t, fmt.Sprintf(`
echo "$*" >> %q
mode=$(cat %q)
if [ "$1" = "minutes" ] && [ "$2" = "+search" ]; then
  page_tok=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--page-token" ]; then
      page_tok="$arg"
    fi
    prev="$arg"
  done
  if [ "$mode" = "same_sec_1" ]; then
    printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"m1"}],"page_token":""}}\n'
    exit 0
  fi
  if [ "$mode" = "same_sec_2" ]; then
    printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"m2"},{"token":"m1"}],"page_token":""}}\n'
    exit 0
  fi
  if [ "$mode" = "multipage" ]; then
    if [ -z "$page_tok" ]; then
      printf '{"ok":true,"data":{"has_more":true,"items":[{"token":"m4"},{"token":"m3"}],"page_token":"p2"}}\n'
    else
      printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"m2"},{"token":"m1"}],"page_token":""}}\n'
    fi
    exit 0
  fi
fi
if [ "$1" = "minutes" ] && [ "$2" = "minutes" ] && [ "$3" = "get" ]; then
  tok="$5"
  case "$tok" in
    m1) ct="1797082068100" ;;
    m2) ct="1797082068900" ;;
    m3) ct="1797082069500" ;;
    m4) ct="1797082070200" ;;
    *) echo "unknown token $tok" >&2; exit 1 ;;
  esac
  printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"%%s","duration":"1000","title":"%%s","token":"%%s"}}}\n' "$ct" "$tok" "$tok"
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "+download" ]; then
  tok="$4"
  printf '{"ok":true,"data":{"download_url":"%s/media/%%s","minute_token":"%%s"}}\n' "$tok" "$tok"
  exit 0
fi
exit 1
`, logFile, stateFile, srv.URL))

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		CommandTimeout: 5 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	// Step 1: m1 at 1797082068100.
	_ = os.WriteFile(stateFile, []byte("same_sec_1"), 0o644)
	p1, err := adapter.Poll(ctx, "")
	if err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if len(p1.Items) != 1 || p1.Items[0].ExternalID != "m1" || p1.HasMore {
		t.Fatalf("unexpected p1: %+v", p1)
	}
	cur1, err := decodeAnkerLarkCursor(p1.NextCursor)
	if err != nil || cur1.SinceMs != 1797082068100 || len(cur1.AtSecTokens) != 1 || cur1.AtSecTokens[0] != "m1" {
		t.Fatalf("unexpected cur1: %+v (err=%v)", cur1, err)
	}

	// Step 2: m2 arrives in the SAME second (1797082068900); m1 must NOT trigger minutes get.
	_ = os.Remove(logFile)
	_ = os.WriteFile(stateFile, []byte("same_sec_2"), 0o644)
	p2, err := adapter.Poll(ctx, p1.NextCursor)
	if err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].ExternalID != "m2" {
		t.Fatalf("unexpected p2 items: %+v", p2.Items)
	}
	for _, line := range readLines(t, logFile) {
		if strings.Contains(line, "--minute-token m1") {
			t.Fatalf("m1 should have been skipped before minutes get, saw call: %q", line)
		}
	}
	cur2, err := decodeAnkerLarkCursor(p2.NextCursor)
	if err != nil || cur2.SinceMs != 1797082068900 || strings.Join(cur2.AtSecTokens, ",") != "m1,m2" {
		t.Fatalf("unexpected cur2: %+v (err=%v)", cur2, err)
	}

	// Step 3: Multi-page create_time_desc sweep: Page 1 returns m4 (sec 2070), m3 (sec 2069) with has_more=true.
	_ = os.WriteFile(stateFile, []byte("multipage"), 0o644)
	mp1, err := adapter.Poll(ctx, p2.NextCursor)
	if err != nil {
		t.Fatalf("Multi-page Poll 1: %v", err)
	}
	if !mp1.HasMore || len(mp1.Items) != 2 {
		t.Fatalf("unexpected mp1: hasMore=%v items=%d", mp1.HasMore, len(mp1.Items))
	}
	// Committed since_ms must NOT advance while mid-sweep!
	midCur, err := decodeAnkerLarkCursor(mp1.NextCursor)
	if err != nil {
		t.Fatalf("decode midCur: %v", err)
	}
	if midCur.SinceMs != 1797082068900 || midCur.PageToken != "p2" || midCur.PendingMaxMs != 1797082070200 {
		t.Fatalf("mid-sweep cursor must preserve committed since_ms and hold pending_max_ms: %+v", midCur)
	}

	// Page 2 completes the sweep (has_more=false) and promotes pending_max_ms to since_ms.
	mp2, err := adapter.Poll(ctx, mp1.NextCursor)
	if err != nil {
		t.Fatalf("Multi-page Poll 2: %v", err)
	}
	if mp2.HasMore || len(mp2.Items) != 0 {
		t.Fatalf("unexpected mp2: hasMore=%v items=%d (m1,m2 already in at_sec_tokens)", mp2.HasMore, len(mp2.Items))
	}
	finalCur, err := decodeAnkerLarkCursor(mp2.NextCursor)
	if err != nil {
		t.Fatalf("decode finalCur: %v", err)
	}
	if finalCur.SinceMs != 1797082070200 || finalCur.PageToken != "" || finalCur.PendingMaxMs != 0 || strings.Join(finalCur.AtSecTokens, ",") != "m4" {
		t.Fatalf("unexpected finalCur after sweep: %+v", finalCur)
	}
}

func TestAnkerLarkFilterModesAndWatermarkAdvancement(t *testing.T) {
	ctx := t.Context()

	wavBytes := makeTestWAV(1, 16000, 500, 0x55)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/anker_audio":
			w.Header().Set("Content-Type", "audio/ogg")
			w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg"`)
		case "/media/plain_audio":
			w.Header().Set("Content-Type", "audio/mp4")
			w.Header().Set("Content-Disposition", `attachment; filename="voice-memo.m4a"`)
		case "/media/cover_audio":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="podcast.mp3"`)
		case "/media/cover_video", "/media/nocover_video":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Disposition", `attachment; filename="meeting.mp4"`)
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(wavBytes)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		mode                AnkerLarkFilterMode
		wantIDs             []string
		wantDownloadSkipped bool
	}{
		{
			mode:                AnkerLarkFilterAnker,
			wantIDs:             []string{"anker_audio"},
			wantDownloadSkipped: true,
		},
		{
			mode:                AnkerLarkFilterAudioOnly,
			wantIDs:             []string{"anker_audio", "plain_audio"},
			wantDownloadSkipped: true,
		},
		{
			mode:                AnkerLarkFilterAll,
			wantIDs:             []string{"anker_audio", "plain_audio", "cover_audio"},
			wantDownloadSkipped: false,
		},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			logFile := filepath.Join(t.TempDir(), "calls.log")
			bin := writeFakeLarkCLI(t, fmt.Sprintf(`
echo "$*" >> %q
if [ "$1" = "minutes" ] && [ "$2" = "+search" ]; then
  printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"cover_video"},{"token":"nocover_video"},{"token":"cover_audio"},{"token":"plain_audio"},{"token":"anker_audio"}],"page_token":""}}\n'
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "minutes" ] && [ "$3" = "get" ]; then
  tok="$5"
  case "$tok" in
    cover_video)   ct="1797082099000"; cov="https://img.example/cover.png" ;;
    nocover_video) ct="1797082098000"; cov="" ;;
    cover_audio)   ct="1797082097000"; cov="https://img.example/audio.png" ;;
    plain_audio)   ct="1797082096000"; cov="" ;;
    anker_audio)   ct="1797082095000"; cov="" ;;
  esac
  printf '{"ok":true,"data":{"minute":{"cover":"%%s","create_time":"%%s","duration":"5000","title":"%%s","token":"%%s"}}}\n' "$cov" "$ct" "$tok" "$tok"
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "+download" ]; then
  tok="$4"
  printf '{"ok":true,"data":{"download_url":"%s/media/%%s","minute_token":"%%s"}}\n' "$tok" "$tok"
  exit 0
fi
exit 1
`, logFile, srv.URL))

			adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
				Bin:            bin,
				FilterMode:     tc.mode,
				CommandTimeout: 5 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatalf("NewAnkerLarkAdapter: %v", err)
			}

			res, err := adapter.Poll(ctx, "")
			if err != nil {
				t.Fatalf("Poll: %v", err)
			}

			gotIDs := make([]string, 0, len(res.Items))
			for _, it := range res.Items {
				gotIDs = append(gotIDs, it.ExternalID)
			}
			// Items preserve search order (newest first).
			if len(gotIDs) != len(tc.wantIDs) {
				t.Fatalf("got IDs %v, want %v", gotIDs, tc.wantIDs)
			}
			for _, want := range tc.wantIDs {
				found := false
				for _, g := range gotIDs {
					if g == want {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("missing expected ID %q in %v", want, gotIDs)
				}
			}

			// Even though cover_video is filtered out, watermark must advance to 1797082099000!
			cur, err := decodeAnkerLarkCursor(res.NextCursor)
			if err != nil {
				t.Fatalf("decode cursor: %v", err)
			}
			if cur.SinceMs != 1797082099000 || strings.Join(cur.AtSecTokens, ",") != "cover_video" {
				t.Fatalf("filtered-out minute did not advance watermark: %+v", cur)
			}

			if tc.wantDownloadSkipped {
				for _, line := range readLines(t, logFile) {
					if strings.Contains(line, "+download") && strings.Contains(line, "--minute-tokens cover_video") {
						t.Fatalf("cover_video should have been pre-filtered before +download: %q", line)
					}
				}
			}
		})
	}
}

func TestAnkerLarkStartedAtResolution(t *testing.T) {
	createMs := int64(1797082068124) // 2026-12-12T13:27:48.124Z
	createTime := time.UnixMilli(createMs).UTC()

	// Valid Anker filename 28m40s before create_time -> uses filename epoch.
	got := resolveAnkerStartedAt("1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg", createMs)
	want := time.Unix(1797080348, 0).UTC()
	if !got.Equal(want) {
		t.Fatalf("valid Anker filename StartedAt = %v, want %v", got, want)
	}

	// Epoch > 30 days before create_time -> falls back to create_time.
	tooOldEpoch := createTime.Add(-31 * 24 * time.Hour).Unix()
	got = resolveAnkerStartedAt(fmt.Sprintf("%d_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg", tooOldEpoch), createMs)
	if !got.Equal(createTime) {
		t.Fatalf("too-old epoch StartedAt = %v, want fallback %v", got, createTime)
	}

	// Epoch > 5 min after create_time -> falls back to create_time.
	tooFutureEpoch := createTime.Add(10 * time.Minute).Unix()
	got = resolveAnkerStartedAt(fmt.Sprintf("%d_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg", tooFutureEpoch), createMs)
	if !got.Equal(createTime) {
		t.Fatalf("future epoch StartedAt = %v, want fallback %v", got, createTime)
	}

	// Non-Anker filename -> falls back to create_time.
	got = resolveAnkerStartedAt("meeting-recording.m4a", createMs)
	if !got.Equal(createTime) {
		t.Fatalf("non-Anker filename StartedAt = %v, want fallback %v", got, createTime)
	}
}

func TestAnkerLarkCommandTimeoutTerminatesHungSubprocess(t *testing.T) {
	bin := writeFakeLarkCLI(t, `sleep 10`)

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		CommandTimeout: 150 * time.Millisecond,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	start := time.Now()
	_, err = adapter.Poll(t.Context(), "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from hung lark-cli")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timed out error, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("hung subprocess took too long to terminate: %v", elapsed)
	}
}

func TestAnkerLarkTransient2091003AndHTTPErrorsPreserveCursorAndRedactURLs(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	const secretToken = "TOP_SECRET_SIGNED_TOKEN_XYZ987"
	var mode atomic.Int32 // 0 = 2091003, 1 = HTTP 500 on GET, 2 = 401 refresh then 200 OK
	wavBytes := makeTestWAV(1, 16000, 1000, 0x77)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if mode.Load() == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if mode.Load() == 2 && r.URL.Query().Get("attempt") == "1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wavBytes)
	}))
	defer srv.Close()

	dlCallsFile := filepath.Join(t.TempDir(), "dl_calls.txt")
	cliModeFile := filepath.Join(t.TempDir(), "cli_mode.txt")
	bin := writeFakeLarkCLI(t, fmt.Sprintf(`
cm=$(cat %q)
if [ "$1" = "minutes" ] && [ "$2" = "+search" ]; then
  printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_retry"}],"page_token":""}}\n'
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "minutes" ] && [ "$3" = "get" ]; then
  printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"1000","title":"RetryTest","token":"obcn_retry"}}}\n'
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "+download" ]; then
  if [ "$cm" = "2091003" ]; then
    printf '{"ok":false,"error":{"code":2091003,"message":"minute is still transcribing"}}\n'
    exit 1
  fi
  n=0
  if [ -f %q ]; then n=$(cat %q); fi
  n=$((n + 1))
  echo "$n" > %q
  printf '{"ok":true,"data":{"download_url":"%s/media/obcn_retry?attempt=%%d&token=%s","minute_token":"obcn_retry"}}\n' "$n"
  exit 0
fi
exit 1
`, cliModeFile, dlCallsFile, dlCallsFile, dlCallsFile, srv.URL, secretToken))

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		CommandTimeout: 5 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// Seed an initial cursor so we can verify it is preserved on failure.
	initialCursor := `v1:{"since_ms":1700000000000,"at_sec_tokens":["prev"]}`
	if err := store.SavePullSyncCursorSuccess(ctx, AnkerLarkSourceName, initialCursor, time.Now().UTC()); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	// Case 1: Feishu 2091003 (not ready yet) must fail and preserve cursor.
	_ = os.WriteFile(cliModeFile, []byte("2091003"), 0o644)
	if _, err := runner.SyncOnce(ctx, adapter); err == nil || !strings.Contains(err.Error(), "2091003") {
		t.Fatalf("expected 2091003 error, got: %v", err)
	}
	saved, ok, err := store.GetPullSyncCursor(ctx, AnkerLarkSourceName)
	if err != nil || !ok || saved.Cursor != initialCursor {
		t.Fatalf("cursor not preserved after 2091003: saved=%+v ok=%v err=%v", saved, ok, err)
	}

	// Case 2: HTTP 500 during GET must preserve cursor AND never leak signed URL / token.
	_ = os.WriteFile(cliModeFile, []byte("ok"), 0o644)
	mode.Store(1)
	_, err = runner.SyncOnce(ctx, adapter)
	if err == nil {
		t.Fatal("expected HTTP 500 ingest error")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("signed download URL leaked into error: %v", err)
	}
	saved, _, _ = store.GetPullSyncCursor(ctx, AnkerLarkSourceName)
	if saved.Cursor != initialCursor {
		t.Fatalf("cursor advanced after HTTP 500: got %q, want %q", saved.Cursor, initialCursor)
	}
	if strings.Contains(saved.LastError, secretToken) || strings.Contains(saved.LastError, srv.URL) {
		t.Fatalf("signed download URL leaked into last_error: %q", saved.LastError)
	}

	// Case 3: HTTP 401 on GET triggers one URL refresh via +download --url-only and succeeds!
	_ = os.Remove(dlCallsFile)
	mode.Store(2)
	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("expected 401 refresh to succeed, got: %v", err)
	}
	if stats.Ingested != 1 {
		t.Fatalf("Ingested = %d, want 1", stats.Ingested)
	}
}

func TestAnkerLarkNetworkErrorRedactsDownloadURLAndEnforcesMaxFileBytes(t *testing.T) {
	const secretToken = "SUPER_SECRET_QUERY_VALUE_999"

	// Closed server triggers transport *url.Error containing full request URL.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL + "/stream/file?sig=" + secretToken
	closedSrv.Close()

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            "lark-cli",
		CommandTimeout: 2 * time.Second,
		MaxFileBytes:   16,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	_, err = adapter.headMedia(t.Context(), "obcn_neterr", closedURL)
	if err == nil {
		t.Fatal("expected HEAD error against closed server")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "stream/file") {
		t.Fatalf("HEAD error leaked signed URL: %v", err)
	}

	_, _, err = adapter.doMediaGet(t.Context(), "obcn_neterr", closedURL, -1)
	if err == nil {
		t.Fatal("expected GET error against closed server")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "stream/file") {
		t.Fatalf("GET error leaked signed URL: %v", err)
	}
	if strings.Contains(err.Error(), "obcn_neterr") {
		t.Fatalf("GET error leaked raw minute token: %v", err)
	}

	// Test MaxFileBytes enforcement on chunked stream (unknown Content-Length).
	chunkedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "audio/ogg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("a"), 32))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer chunkedSrv.Close()

	rc, _, err := adapter.doMediaGet(t.Context(), "obcn_big", chunkedSrv.URL+"/big", -1)
	if err != nil {
		t.Fatalf("doMediaGet chunked: %v", err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); err == nil || !strings.Contains(err.Error(), "exceeded max file size") {
		t.Fatalf("expected max file size error on chunked stream, got: %v", err)
	}
}

func makeMinimalOggPages(t *testing.T, payloadChunks ...[]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	for i, chunk := range payloadChunks {
		var hdrType byte
		if i == 0 {
			hdrType |= 0x02 // BOS
		}
		if i == len(payloadChunks)-1 {
			hdrType |= 0x04 // EOS
		}
		if len(chunk) > 255 {
			t.Fatalf("synthetic ogg chunk too large: %d", len(chunk))
		}
		var hdr [27]byte
		copy(hdr[0:4], "OggS")
		hdr[4] = 0
		hdr[5] = hdrType
		binary.LittleEndian.PutUint32(hdr[14:18], 1)
		binary.LittleEndian.PutUint32(hdr[18:22], uint32(i))
		hdr[26] = 1
		buf.Write(hdr[:])
		buf.WriteByte(byte(len(chunk)))
		buf.Write(chunk)
	}
	return buf.Bytes()
}

func TestAnkerLarkRedirectSecurity(t *testing.T) {
	ctx := t.Context()
	const secretSig = "SECRET_SIGNED_URL_TOKEN_987654"
	const wavName = "1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"
	wavBytes := makeTestWAV(1, 16000, 500, 0x22)

	writeWav := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="`+wavName+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(wavBytes)
		}
	}

	t.Run("strips_sensitive_headers_on_https_and_http_redirects", func(t *testing.T) {
		for _, useTLS := range []bool{false, true} {
			var headRef, getRef, gotAuth, gotCookie atomic.Value
			dst := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					headRef.Store(r.Header.Get("Referer"))
				} else {
					getRef.Store(r.Header.Get("Referer"))
				}
				gotAuth.Store(r.Header.Get("Authorization"))
				gotCookie.Store(r.Header.Get("Cookie"))
				writeWav(w, r)
			}))
			src := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, dst.URL+"/bucket/object.wav", http.StatusFound)
			}))
			if useTLS {
				dst.StartTLS()
				src.StartTLS()
			} else {
				dst.Start()
				src.Start()
			}
			defer dst.Close()
			defer src.Close()

			signedURL := src.URL + "/minutes/export/obcn_ref?X-Tos-Signature=" + secretSig
			bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_ref"}],"page_token":""}}';;
minutes) echo '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"500","title":"Ref","token":"obcn_ref"}}}';;
+download) printf '{"ok":true,"data":{"download_url":%q,"minute_token":"obcn_ref"}}\n';;
*) exit 1;;
esac`, signedURL))

			callerClient := &http.Client{}
			if useTLS {
				pool := x509.NewCertPool()
				pool.AddCert(dst.Certificate())
				pool.AddCert(src.Certificate())
				tr := src.Client().Transport.(*http.Transport).Clone()
				tr.TLSClientConfig.RootCAs = pool
				callerClient.Transport = tr
			}

			store, ingestSvc := newTestEnv(t)
			adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
				Bin:            bin,
				CommandTimeout: 5 * time.Second,
				HTTPClient:     callerClient,
				Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatalf("NewAnkerLarkAdapter: %v", err)
			}
			if callerClient.CheckRedirect != nil {
				t.Fatal("NewAnkerLarkAdapter mutated caller's HTTPClient.CheckRedirect")
			}

			runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatalf("NewRunner: %v", err)
			}
			st, err := runner.SyncOnce(ctx, adapter)
			if err != nil || st.Ingested != 1 {
				t.Fatalf("SyncOnce(tls=%v) = (%+v, %v), want Ingested=1 nil err", useTLS, st, err)
			}
			if ref, _ := headRef.Load().(string); ref != "" {
				t.Fatalf("HEAD leaked Referer %q", ref)
			}
			if ref, _ := getRef.Load().(string); ref != "" {
				t.Fatalf("GET leaked Referer %q", ref)
			}
			if auth, _ := gotAuth.Load().(string); auth != "" {
				t.Fatalf("redirect leaked Authorization %q", auth)
			}
			if cookie, _ := gotCookie.Load().(string); cookie != "" {
				t.Fatalf("redirect leaked Cookie %q", cookie)
			}
		}
	})

	t.Run("rejects_https_to_http_downgrade_non_http_scheme_and_excess_hops", func(t *testing.T) {
		var cleartextHits atomic.Int32
		cleartext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cleartextHits.Add(1)
			writeWav(w, r)
		}))
		defer cleartext.Close()

		downgrade := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, cleartext.URL+"/downgrade.wav", http.StatusFound)
		}))
		defer downgrade.Close()

		bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_down"}],"page_token":""}}';;
minutes) echo '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"500","title":"Down","token":"obcn_down"}}}';;
+download) printf '{"ok":true,"data":{"download_url":%q,"minute_token":"obcn_down"}}\n';;
*) exit 1;;
esac`, downgrade.URL+"/raw?sig="+secretSig))

		store, ingestSvc := newTestEnv(t)
		adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
			Bin:            bin,
			CommandTimeout: 5 * time.Second,
			HTTPClient:     downgrade.Client(),
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatalf("NewAnkerLarkAdapter: %v", err)
		}
		runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		st, err := runner.SyncOnce(ctx, adapter)
		if err == nil || !strings.Contains(err.Error(), "downgrade") {
			t.Fatalf("expected downgrade error on HTTPS->HTTP redirect, got: %v", err)
		}
		if cleartextHits.Load() != 0 {
			t.Fatalf("cleartextHits = %d, want 0", cleartextHits.Load())
		}
		if st.Ingested != 0 || st.Cursor != "" {
			t.Fatalf("unexpected stats on downgrade: %+v", st)
		}
		if strings.Contains(err.Error(), secretSig) {
			t.Fatalf("downgrade error leaked secret: %v", err)
		}

		// Disallowed redirect scheme (ftp) and >5 hops.
		var hopCount atomic.Int32
		loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ftp" {
				http.Redirect(w, r, "ftp://evil.example/audio.wav", http.StatusFound)
				return
			}
			n := hopCount.Add(1)
			http.Redirect(w, r, fmt.Sprintf("/hop/%d", n), http.StatusFound)
		}))
		defer loopSrv.Close()

		plainAdapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: "lark-cli", CommandTimeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("NewAnkerLarkAdapter: %v", err)
		}
		if _, err := plainAdapter.headMedia(ctx, "obcn_ftp", loopSrv.URL+"/ftp"); err == nil || !strings.Contains(err.Error(), "disallowed redirect scheme") {
			t.Fatalf("expected disallowed redirect scheme error, got: %v", err)
		}
		if _, err := plainAdapter.headMedia(ctx, "obcn_loop", loopSrv.URL+"/hop/0"); err == nil || !strings.Contains(err.Error(), "stopped after 5 redirects") {
			t.Fatalf("expected max redirect error, got: %v", err)
		}
	})
}

func TestAnkerLarkTruncated200AndGzipFraming(t *testing.T) {
	ctx := t.Context()
	const oggName = "1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg"
	const wavName = "1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"

	fullOgg := makeMinimalOggPages(t, bytes.Repeat([]byte("A"), 120), bytes.Repeat([]byte("B"), 120), bytes.Repeat([]byte("C"), 120))
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		oggPath := filepath.Join(t.TempDir(), "audio.ogg")
		if cmdErr := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=6", "-c:a", "libopus", "-b:a", "48k", "-vbr", "off", oggPath).Run(); cmdErr == nil {
			if raw, readErr := os.ReadFile(oggPath); readErr == nil && len(raw) > 16000 {
				fullOgg = raw
			}
		}
	}
	partOgg := fullOgg[:len(fullOgg)/2]

	for _, kind := range []string{"range", "plain", "unframed"} {
		t.Run("partial_200_"+kind, func(t *testing.T) {
			var gets atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/ogg")
				w.Header().Set("Content-Disposition", `attachment; filename="`+oggName+`"`)
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				if gets.Add(1) == 1 {
					switch kind {
					case "range":
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(partOgg)-1, len(fullOgg)))
						w.Header().Set("Content-Length", strconv.Itoa(len(partOgg)))
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(partOgg)
					case "plain":
						w.Header().Set("Content-Length", strconv.Itoa(len(partOgg)))
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(partOgg)
					case "unframed":
						hj, ok := w.(http.Hijacker)
						if !ok {
							t.Fatal("ResponseWriter does not support Hijacker")
						}
						conn, rw, err := hj.Hijack()
						if err != nil {
							t.Fatalf("Hijack: %v", err)
						}
						_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: audio/ogg\r\nConnection: close\r\n\r\n")
						_, _ = rw.Write(partOgg)
						_ = rw.Flush()
						_ = conn.Close()
					}
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(fullOgg)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(fullOgg)
			}))
			defer srv.Close()

			bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_part"}],"page_token":""}}';;
minutes) echo '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"6000","title":"Part","token":"obcn_part"}}}';;
+download) printf '{"ok":true,"data":{"download_url":%q,"minute_token":"obcn_part"}}\n';;
*) exit 1;;
esac`, srv.URL))

			store, ingestSvc := newTestEnv(t)
			adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatalf("NewAnkerLarkAdapter: %v", err)
			}
			runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatalf("NewRunner: %v", err)
			}

			st1, err1 := runner.SyncOnce(ctx, adapter)
			if err1 == nil || st1.Ingested != 0 || st1.Cursor != "" {
				t.Fatalf("kind=%s first sync should fail and preserve cursor: st=%+v err=%v", kind, st1, err1)
			}
			wantSubstr := map[string]string{
				"range":    "Content-Range",
				"plain":    "Ogg",
				"unframed": "unframed",
			}[kind]
			if !strings.Contains(err1.Error(), wantSubstr) {
				t.Fatalf("kind=%s unexpected first error (want %q): %v", kind, wantSubstr, err1)
			}
			st2, err2 := runner.SyncOnce(ctx, adapter)
			if err2 != nil || st2.Ingested != 1 || st2.Cursor == "" {
				t.Fatalf("kind=%s retry sync should ingest full audio: st=%+v err=%v", kind, st2, err2)
			}
			var stored int64
			if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size FROM audio_assets`).Scan(&stored); err != nil {
				t.Fatalf("query byte_size: %v", err)
			}
			if stored != int64(len(fullOgg)) || gets.Load() != 2 {
				t.Fatalf("kind=%s stored=%d (want %d), gets=%d (want 2)", kind, stored, len(fullOgg), gets.Load())
			}
		})
	}

	t.Run("head_zero_and_head_get_length_mismatch_and_gzip", func(t *testing.T) {
		rawWAV := makeTestWAV(1, 16000, 1000, 0x45)
		var gzBuf bytes.Buffer
		gzw := gzip.NewWriter(&gzBuf)
		_, _ = gzw.Write(rawWAV)
		_ = gzw.Close()
		gzWAV := gzBuf.Bytes()

		var zeroGets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/zero":
				w.Header().Set("Content-Type", "audio/ogg")
				w.Header().Set("Content-Disposition", `attachment; filename="`+oggName+`"`)
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", "0")
					w.WriteHeader(http.StatusOK)
					return
				}
				zeroGets.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(partOgg)
			case "/mismatch":
				w.Header().Set("Content-Type", "audio/ogg")
				w.Header().Set("Content-Disposition", `attachment; filename="`+oggName+`"`)
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", strconv.Itoa(len(fullOgg)))
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(partOgg)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(partOgg)
			case "/gzip":
				w.Header().Set("Content-Type", "audio/wav")
				w.Header().Set("Content-Disposition", `attachment; filename="`+wavName+`"`)
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(gzWAV)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(gzWAV)
				}
			}
		}))
		defer srv.Close()

		// HEAD Content-Length == 0 fails before GET.
		binZero := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_zero"}],"page_token":""}}';;
minutes) echo '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"6000","title":"Zero","token":"obcn_zero"}}}';;
+download) printf '{"ok":true,"data":{"download_url":%q,"minute_token":"obcn_zero"}}\n';;
*) exit 1;;
esac`, srv.URL+"/zero"))
		storeZero, ingestZero := newTestEnv(t)
		adapterZero, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: binZero, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		runnerZero, _ := NewRunner(RunnerConfig{Store: storeZero, Ingest: ingestZero, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if st, err := runnerZero.SyncOnce(ctx, adapterZero); err == nil || !strings.Contains(err.Error(), "empty content length") || st.Ingested != 0 || st.Cursor != "" || zeroGets.Load() != 0 {
			t.Fatalf("HEADzero should fail before GET: st=%+v err=%v gets=%d", st, err, zeroGets.Load())
		}

		// OpenAudio directly rejects HEAD vs GET Content-Length mismatch.
		head, err := adapterZero.headMedia(ctx, "obcn_mismatch", srv.URL+"/mismatch")
		if err != nil {
			t.Fatalf("headMedia: %v", err)
		}
		if _, err := adapterZero.openMediaStream(ctx, "obcn_mismatch", srv.URL+"/mismatch", head.contentLength); err == nil {
			t.Fatal("expected openMediaStream to reject HEAD vs GET Content-Length mismatch")
		}

		// DisableCompression: true prevents false size mismatch on Content-Encoding: gzip.
		binGz := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_gzip"}],"page_token":""}}';;
minutes) echo '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"1000","title":"Gz","token":"obcn_gzip"}}}';;
+download) printf '{"ok":true,"data":{"download_url":%q,"minute_token":"obcn_gzip"}}\n';;
*) exit 1;;
esac`, srv.URL+"/gzip"))
		storeGz, ingestGz := newTestEnv(t)
		adapterGz, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: binGz, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		runnerGz, _ := NewRunner(RunnerConfig{Store: storeGz, Ingest: ingestGz, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if st, err := runnerGz.SyncOnce(ctx, adapterGz); err != nil || st.Ingested != 1 {
			t.Fatalf("gzip media should succeed without size mismatch: st=%+v err=%v", st, err)
		}
		var gzStoredBytes int64
		var gzCodec, gzSHA string
		if err := storeGz.Reader().QueryRowContext(ctx, `SELECT byte_size, codec, sha256 FROM audio_assets`).Scan(&gzStoredBytes, &gzCodec, &gzSHA); err != nil {
			t.Fatalf("query gzip asset byte_size: %v", err)
		}
		if gzCodec != "ogg_opus" || gzSHA != sha256HexBytes(rawWAV) || gzStoredBytes <= 28 || gzStoredBytes >= int64(len(rawWAV)) {
			t.Fatalf("gzip asset stored codec=%q sha=%q bytes=%d, want transcoded ogg_opus from uncompressed raw WAV %d bytes", gzCodec, gzSHA, gzStoredBytes, len(rawWAV))
		}
	})
}

func TestAnkerLarkTimeoutKillsChildProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}
	done := filepath.Join(t.TempDir(), "done")
	bin := writeFakeLarkCLI(t, fmt.Sprintf(`(echo started > %[1]q.started; sleep 2; echo child-finished > %[1]q) >/dev/null 2>&1 &
wait`, done))

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		CommandTimeout: 900 * time.Millisecond,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	start := time.Now()
	_, pollErr := adapter.Poll(t.Context(), "")
	elapsed := time.Since(start)
	if pollErr == nil || !strings.Contains(pollErr.Error(), "timed out") {
		t.Fatalf("expected timeout error, got: %v", pollErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("process-group kill stalled for WaitDelay: elapsed=%v", elapsed)
	}
	if startBytes, err := os.ReadFile(done + ".started"); err != nil || len(startBytes) == 0 {
		t.Fatalf("expected child to have started before timeout: err=%v", err)
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(done); err == nil {
		t.Fatal("child subprocess survived CommandTimeout and wrote completion marker")
	}
}

func TestAnkerLarkFilterModesUnsupportedAudioAndApplicationOgg(t *testing.T) {
	ctx := t.Context()
	wavBytes := makeTestWAV(1, 16000, 500, 0x66)
	oggAppBytes := makeSyntheticOggOpus(1, 16000, 500, 0x11111111)
	oggOctetBytes := makeSyntheticOggOpus(1, 16000, 500, 0x22222222)

	var amrGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := wavBytes
		switch r.URL.Path {
		case "/media/obcn_amr":
			w.Header().Set("Content-Type", "audio/amr")
			w.Header().Set("Content-Disposition", `attachment; filename="memo.amr"`)
			if r.Method == http.MethodGet {
				amrGets.Add(1)
			}
		case "/media/obcn_valid":
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		case "/media/obcn_app_ogg":
			payload = oggAppBytes
			w.Header().Set("Content-Type", "application/ogg")
			w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg"`)
		case "/media/obcn_octet_ogg":
			payload = oggOctetBytes
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="1797080349_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg"`)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(payload)
		}
	}))
	defer srv.Close()

	// audio_only & all skip audio/amr cleanly and advance watermark past it.
	for _, mode := range []AnkerLarkFilterMode{AnkerLarkFilterAudioOnly, AnkerLarkFilterAll} {
		t.Run("skip_unsupported_"+string(mode), func(t *testing.T) {
			bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_amr"},{"token":"obcn_valid"}],"page_token":""}}';;
minutes)
  if [ "$5" = "obcn_amr" ]; then ct="1797082099000"; else ct="1797082068124"; fi
  printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"%%s","duration":"500","title":"%%s","token":"%%s"}}}\n' "$ct" "$5" "$5";;
+download) printf '{"ok":true,"data":{"download_url":"%s/media/%%s","minute_token":"%%s"}}\n' "$4" "$4";;
*) exit 1;;
esac`, srv.URL))
			store, ingestSvc := newTestEnv(t)
			adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, FilterMode: mode, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			st, err := runner.SyncOnce(ctx, adapter)
			if err != nil || st.Ingested != 1 {
				t.Fatalf("mode=%s SyncOnce = (%+v, %v), want Ingested=1 nil err", mode, st, err)
			}
			cur, err := decodeAnkerLarkCursor(st.Cursor)
			if err != nil || cur.SinceMs != 1797082099000 {
				t.Fatalf("mode=%s cursor did not advance past audio/amr: %+v (err=%v)", mode, cur, err)
			}
			if amrGets.Load() != 0 {
				t.Fatalf("audio/amr should not be downloaded via GET, got %d GETs", amrGets.Load())
			}
		})
	}

	// anker mode accepts application/ogg and application/octet-stream with valid Anker filename.
	t.Run("anker_accepts_application_ogg_and_octet_stream", func(t *testing.T) {
		bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) echo '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn_app_ogg"},{"token":"obcn_octet_ogg"}],"page_token":""}}';;
minutes) printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"500","title":"%%s","token":"%%s"}}}\n' "$5" "$5";;
+download) printf '{"ok":true,"data":{"download_url":"%s/media/%%s","minute_token":"%%s"}}\n' "$4" "$4";;
*) exit 1;;
esac`, srv.URL))
		store, ingestSvc := newTestEnv(t)
		adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, FilterMode: AnkerLarkFilterAnker, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		st, err := runner.SyncOnce(ctx, adapter)
		if err != nil || st.Ingested != 2 {
			t.Fatalf("anker SyncOnce = (%+v, %v), want Ingested=2 nil err", st, err)
		}
	})
}

func TestAnkerLarkMalformedSearchPagePreservesCursor(t *testing.T) {
	ctx := t.Context()
	wavBytes := makeTestWAV(1, 16000, 500, 0x33)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(wavBytes)
		}
	}))
	defer srv.Close()

	good := `{"ok":true,"data":{"items":[{"token":"old"}],"has_more":false}}`
	for _, badPage := range []string{`{"ok":true,"data":null}`, `{"ok":true,"data":{"has_more":false,"items":[{}]}}`} {
		t.Run(badPage, func(t *testing.T) {
			flag := filepath.Join(t.TempDir(), "served")
			bin := writeFakeLarkCLI(t, fmt.Sprintf(`
case "$2" in
+search) case "$*" in
 *--start*) echo '{"ok":true,"data":{"items":[{"token":"new"}],"has_more":false}}';;
 *--page-token*) if [ -f %[1]q ]; then echo '%[2]s'; else touch %[1]q; echo '%[3]s'; fi;;
 *) echo '{"ok":true,"data":{"has_more":true,"page_token":"p2","items":[{"token":"new"}]}}';;
 esac;;
minutes) if [ "$5" = new ]; then
 echo '{"ok":true,"data":{"minute":{"token":"new","create_time":"1797082068124","cover":"video"}}}'
 else echo '{"ok":true,"data":{"minute":{"token":"old","create_time":"1797081000124","cover":""}}}'; fi;;
+download) echo '{"ok":true,"data":{"minute_token":"old","download_url":"%[4]s"}}';;
*) exit 1;;
esac`, flag, good, badPage, srv.URL))

			store, ingestSvc := newTestEnv(t)
			adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

			if _, err := runner.SyncOnce(ctx, adapter); err == nil {
				t.Fatalf("expected malformed page 2 (%s) to fail", badPage)
			}
			saved, ok, err := store.GetPullSyncCursor(ctx, adapter.Name())
			if err != nil || !ok {
				t.Fatalf("GetPullSyncCursor: ok=%v err=%v", ok, err)
			}
			midCur, err := decodeAnkerLarkCursor(saved.Cursor)
			if err != nil || midCur.PageToken != "p2" || midCur.SinceMs != 0 || midCur.PendingMaxMs != 1797082068124 {
				t.Fatalf("expected preserved mid-sweep cursor with page_token=p2, got: %+v (err=%v)", midCur, err)
			}

			st2, err2 := runner.SyncOnce(ctx, adapter)
			if err2 != nil || st2.Ingested != 1 {
				t.Fatalf("retry SyncOnce = (%+v, %v), want Ingested=1 nil err", st2, err2)
			}
			if _, ok, _ := store.GetPullSyncItem(ctx, adapter.Name(), "old"); !ok {
				t.Fatal("expected older recording 'old' to be ingested on retry")
			}
		})
	}
}

func TestAnkerLarkCursorScopeIsolation(t *testing.T) {
	ctx := t.Context()
	wavBytes := makeTestWAV(1, 16000, 500, 0x33)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(wavBytes)
		}
	}))
	defer srv.Close()

	calls := filepath.Join(t.TempDir(), "calls")
	bin := writeFakeLarkCLI(t, fmt.Sprintf(`
profile="$2"; shift 2
case "$2" in
+search)
 echo "$profile $*" >> %q
 if [ "$profile" = A ]; then
   echo '{"ok":true,"data":{"items":[{"token":"A-video"}],"has_more":false}}'
 elif echo "$*" | grep -q -- '--start 2026-12-12T13:27:48Z'; then
   echo '{"ok":true,"data":{"items":[],"has_more":false}}'
 else
   echo '{"ok":true,"data":{"items":[{"token":"B-bean"}],"has_more":false}}'
 fi;;
minutes)
 if [ "$profile" = A ]; then
   echo '{"ok":true,"data":{"minute":{"token":"A-video","create_time":"1797082068124","cover":"video"}}}'
 else
   echo '{"ok":true,"data":{"minute":{"token":"B-bean","create_time":"1797081000124","cover":""}}}'
 fi;;
+download) echo '{"ok":true,"data":{"minute_token":"B-bean","download_url":"%s"}}';;
esac`, calls, srv.URL))

	store, ingestSvc := newTestEnv(t)
	runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	runProfile := func(p string) int {
		a, err := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, Profile: p, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatalf("NewAnkerLarkAdapter(%s): %v", p, err)
		}
		st, err := runner.SyncOnce(ctx, a)
		if err != nil {
			t.Fatalf("SyncOnce(%s): %v", p, err)
		}
		return st.Ingested
	}

	if n := runProfile("A"); n != 0 {
		t.Fatalf("profile A ingested = %d, want 0", n)
	}
	if n := runProfile("B"); n != 1 {
		t.Fatalf("profile B first sync ingested = %d, want 1 (must not inherit A's --start watermark)", n)
	}
	if n := runProfile("B"); n != 0 {
		t.Fatalf("profile B retry ingested = %d, want 0", n)
	}
	logged := readLines(t, calls)
	if len(logged) < 2 || strings.Contains(logged[1], "--start") {
		t.Fatalf("profile B first search unexpectedly carried --start: %v", logged)
	}
}

func TestAnkerLarkCLIErrorSanitizationAndTokenMasking(t *testing.T) {
	ctx := t.Context()
	const rawToken = "obcnSyntheticMinute12345"
	const secretVal = "MOCK_SIGNED_VALUE"

	for _, cmdSnippet := range []string{
		`printf '%s\n' '{"ok":false,"error":{"code":2091003,"message":"failed GET https:\/\/cdn.test\/audio?x=` + secretVal + `"}}'; exit 1`,
		`printf '%s\n' 'response={"download_url":"https:\/\/cdn.test\/audio?x=` + secretVal + `"}' >&2; exit 1`,
		`printf '%s\n' '{"ok":false,"error":{"code":2091003,"message":"failed GET https%3A%2F%2Fcdn.test%2Faudio%3Fx%3D` + secretVal + `"}}'; exit 1`,
		`echo 'lark-cli: --access-token ` + secretVal + ` invalid' >&2; exit 1`,
		`echo 'lark-cli: --minute-token ` + secretVal + ` invalid' >&2; exit 1`,
		`echo 'lark-cli: --minute-tokens ` + rawToken + ` failed' >&2; exit 1`,
	} {
		bin := writeFakeLarkCLI(t, `case "$2" in
+search) echo '{"ok":true,"data":{"items":[{"token":"`+rawToken+`"}],"has_more":false}}';;
minutes) echo '{"ok":true,"data":{"minute":{"token":"`+rawToken+`","create_time":"1797082068124","duration":"6000","cover":""}}}';;
+download) `+cmdSnippet+`;;
esac`)
		var logs bytes.Buffer
		store, ingestSvc := newTestEnv(t)
		runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		_, err := runner.SyncOnce(ctx, adapter)
		if err == nil {
			t.Fatalf("expected error for snippet %q", cmdSnippet)
		}
		cur, _, dbErr := store.GetPullSyncCursor(ctx, adapter.Name())
		if dbErr != nil {
			t.Fatalf("GetPullSyncCursor: %v", dbErr)
		}
		for _, hay := range []string{err.Error(), logs.String(), cur.LastError} {
			if strings.Contains(hay, secretVal) {
				t.Fatalf("secret leaked for snippet %q in %q", cmdSnippet, hay)
			}
			if strings.Contains(hay, rawToken) {
				t.Fatalf("raw minute token leaked for snippet %q in %q", cmdSnippet, hay)
			}
		}
		if strings.Contains(cmdSnippet, "2091003") && !strings.Contains(err.Error(), "2091003") {
			t.Fatalf("expected Feishu code 2091003 preserved, got: %v", err)
		}
	}

	// Ordinary HEAD 500 hides raw minute_token while preserving HTTP 500.
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()
	bin500 := writeFakeLarkCLI(t, fmt.Sprintf(`case "$2" in
+search) echo '{"ok":true,"data":{"items":[{"token":"%s"}],"has_more":false}}';;
minutes) echo '{"ok":true,"data":{"minute":{"token":"%s","create_time":"1797082068124","duration":"6000","cover":""}}}';;
+download) echo '{"ok":true,"data":{"minute_token":"%s","download_url":"%s?sig=%s"}}';;
esac`, rawToken, rawToken, rawToken, srv500.URL, secretVal))
	var logs500 bytes.Buffer
	store500, ingest500 := newTestEnv(t)
	runner500, _ := NewRunner(RunnerConfig{Store: store500, Ingest: ingest500, Logger: slog.New(slog.NewTextHandler(&logs500, nil))})
	adapter500, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin500, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(&logs500, nil))})
	_, err := runner500.SyncOnce(ctx, adapter500)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 error, got: %v", err)
	}
	cur500, _, _ := store500.GetPullSyncCursor(ctx, adapter500.Name())
	for _, hay := range []string{err.Error(), logs500.String(), cur500.LastError} {
		if strings.Contains(hay, rawToken) || strings.Contains(hay, secretVal) {
			t.Fatalf("HEAD 500 leaked token or secret in %q", hay)
		}
	}
}

func TestAnkerLarkGetContentTypeConflictTokenIdentityAndMissingCreateTime(t *testing.T) {
	ctx := t.Context()
	const tok = "obcnSyntheticMinute12345"
	wavBytes := makeTestWAV(1, 16000, 500, 0x33)

	// 1. HEAD says audio/ogg, GET returns video/mp4 -> rejected before archiving.
	t.Run("get_content_type_video_conflict", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "audio/ogg")
				w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Disposition", `attachment; filename="screen.mp4"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(wavBytes)
		}))
		defer srv.Close()

		bin := writeFakeLarkCLI(t, fmt.Sprintf(`case "$2" in
+search) echo '{"ok":true,"data":{"items":[{"token":"%s"}],"has_more":false}}';;
minutes) echo '{"ok":true,"data":{"minute":{"token":"%s","create_time":"1797082068124","duration":"500","cover":""}}}';;
+download) echo '{"ok":true,"data":{"minute_token":"%s","download_url":"%s"}}';;
esac`, tok, tok, tok, srv.URL))
		store, ingestSvc := newTestEnv(t)
		runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		st, err := runner.SyncOnce(ctx, adapter)
		if err == nil || st.Ingested != 0 || st.Cursor != "" {
			t.Fatalf("expected GET video/mp4 conflict error, got st=%+v err=%v", st, err)
		}
		var cnt int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("expected 0 archived assets, got %d", cnt)
		}
	})

	// 2. Mismatched minute.token in get or download.minute_token.
	srvWav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(wavBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(wavBytes)
		}
	}))
	defer srvWav.Close()

	for _, stage := range []string{"get", "download"} {
		t.Run("token_mismatch_"+stage, func(t *testing.T) {
			metaTok, dlTok := tok, tok
			if stage == "get" {
				metaTok = "OTHER"
			} else {
				dlTok = "OTHER"
			}
			bin := writeFakeLarkCLI(t, fmt.Sprintf(`case "$2" in
+search) echo '{"ok":true,"data":{"items":[{"token":"%s"}],"has_more":false}}';;
minutes) echo '{"ok":true,"data":{"minute":{"token":"%s","create_time":"1797082068124","duration":"500","cover":""}}}';;
+download) echo '{"ok":true,"data":{"minute_token":"%s","download_url":"%s"}}';;
esac`, tok, metaTok, dlTok, srvWav.URL))
			store, ingestSvc := newTestEnv(t)
			runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			st, err := runner.SyncOnce(ctx, adapter)
			if err == nil || st.Ingested != 0 || st.Cursor != "" {
				t.Fatalf("stage=%s expected token mismatch error, got st=%+v err=%v", stage, st, err)
			}
		})
	}

	// 3. Missing/null create_time fails instead of emitting an empty cursor.
	t.Run("missing_create_time", func(t *testing.T) {
		bin := writeFakeLarkCLI(t, fmt.Sprintf(`case "$2" in
+search) echo '{"ok":true,"data":{"items":[{"token":"%s"}],"has_more":false}}';;
minutes) echo '{"ok":true,"data":{"minute":{"token":"%s","create_time":null,"duration":"500","cover":""}}}';;
+download) echo '{"ok":true,"data":{"minute_token":"%s","download_url":"%s"}}';;
esac`, tok, tok, tok, srvWav.URL))
		store, ingestSvc := newTestEnv(t)
		runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		adapter, _ := NewAnkerLarkAdapter(AnkerLarkConfig{Bin: bin, CommandTimeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		st, err := runner.SyncOnce(ctx, adapter)
		if err == nil || st.Ingested != 0 || st.Cursor != "" {
			t.Fatalf("expected error on null create_time, got st=%+v err=%v", st, err)
		}
	})
}

func TestAnkerLarkConfigValidationAndHelpers(t *testing.T) {
	if _, err := NewAnkerLarkAdapter(AnkerLarkConfig{FilterMode: "bogus"}); err == nil {
		t.Fatal("expected error for invalid filter mode")
	}
	if _, err := NewAnkerLarkAdapter(AnkerLarkConfig{PageSize: 31}); err == nil {
		t.Fatal("expected error for page size > 30")
	}
	if _, err := NewAnkerLarkAdapter(AnkerLarkConfig{CommandTimeout: -time.Second}); err == nil {
		t.Fatal("expected error for negative command timeout")
	}
	if _, err := NewAnkerLarkAdapter(AnkerLarkConfig{MaxFileBytes: MaxAnkerLarkFileBytes + 1}); err == nil {
		t.Fatal("expected error for max file bytes > 512 MiB")
	}

	// Verify RFC 5987 filename* & path traversal sanitization.
	if got := parseContentDispositionFilename(`attachment; filename="../../evil.ogg"; filename*=UTF-8''1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg`); got != "1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.ogg" {
		t.Fatalf("parseContentDispositionFilename = %q", got)
	}
	if got := parseContentDispositionFilename(`attachment; filename="..\\..\\safe.m4a"`); got != "safe.m4a" {
		t.Fatalf("path traversal not stripped: %q", got)
	}

	// Verify flexInt64 handles string, integer, empty string, null.
	var payload struct {
		A flexInt64 `json:"a"`
		B flexInt64 `json:"b"`
		C flexInt64 `json:"c"`
		D flexInt64 `json:"d"`
	}
	if err := json.Unmarshal([]byte(`{"a":"1797082068124","b":1434622,"c":"","d":null}`), &payload); err != nil {
		t.Fatalf("unmarshal flexInt64: %v", err)
	}
	if payload.A != 1797082068124 || payload.B != 1434622 || payload.C != 0 || payload.D != 0 {
		t.Fatalf("unexpected flexInt64 payload: %+v", payload)
	}

	// Verify formatEnvelopeError handles string error and object error.
	if got := formatEnvelopeError(0, "", jsontext.Value(`{"code":2091003,"message":"not ready"}`)); got != "lark error 2091003: not ready" {
		t.Fatalf("formatEnvelopeError object = %q", got)
	}
	if got := formatEnvelopeError(0, "", jsontext.Value(`"auth expired"`)); got != "auth expired" {
		t.Fatalf("formatEnvelopeError string = %q", got)
	}
}

func TestAnkerLarkLiveEndToEndAndEmptyPollPerf(t *testing.T) {
	if os.Getenv("HEARD_LIVE_ANKER_LARK") != "1" {
		t.Skip("set HEARD_LIVE_ANKER_LARK=1 to run live verification against authenticated lark-cli")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            DefaultAnkerLarkBin,
		OwnerIDs:       DefaultAnkerLarkOwnerIDs,
		FilterMode:     AnkerLarkFilterAnker,
		CommandTimeout: 30 * time.Second,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:       store,
		Ingest:      ingestSvc,
		Logger:      logger,
		ItemTimeout: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// Sync #1
	sync1Start := time.Now()
	stats1, err := runner.SyncOnce(ctx, adapter)
	sync1Dur := time.Since(sync1Start)
	if err != nil {
		t.Fatalf("Live SyncOnce #1: %v", err)
	}
	if stats1.Ingested < 1 || stats1.Skipped != 0 {
		t.Fatalf("Live Sync #1 stats = %+v, want Ingested>=1 Skipped=0", stats1)
	}

	const expectedToken = "obcnrtxba28b7263t1q4iy83"
	var (
		sessionID, sourceType, startedAt, title                                                          string
		durationMs                                                                                       int64
		assetID, storagePath, assetSHA, assetCodec, assetDevice, assetSourceApp, assetExtSrc, assetExtID string
		assetBytes                                                                                       int64
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT s.id, s.source_type, s.started_at, s.duration_ms, s.title,
		       a.id, a.storage_path, a.byte_size, a.sha256, a.codec, a.device_name, a.source_app, a.external_source, a.external_id
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.external_source = ? AND a.external_id = ?
	`, AnkerLarkSourceName, expectedToken).Scan(
		&sessionID, &sourceType, &startedAt, &durationMs, &title,
		&assetID, &storagePath, &assetBytes, &assetSHA, &assetCodec, &assetDevice, &assetSourceApp, &assetExtSrc, &assetExtID,
	); err != nil {
		t.Fatalf("query known Anker minute %s: %v", expectedToken, err)
	}
	if sourceType != "offline_bean" {
		t.Fatalf("source_type = %q, want offline_bean", sourceType)
	}
	if startedAt != "2026-12-12T12:59:08Z" {
		t.Fatalf("started_at = %q, want 2026-12-12T12:59:08Z", startedAt)
	}
	if title != "日常闲聊及多事项内容讨论" {
		t.Fatalf("title = %q, want 日常闲聊及多事项内容讨论", title)
	}
	if assetBytes != 11623433 {
		t.Fatalf("asset byte_size = %d, want 11623433", assetBytes)
	}

	archivedPath := storagePath
	if !filepath.IsAbs(archivedPath) {
		archivedPath = filepath.Join(dataDir, storagePath)
	}
	f, err := os.Open(archivedPath)
	if err != nil {
		t.Fatalf("open archived audio %s: %v", archivedPath, err)
	}
	h := sha256.New()
	diskBytes, copyErr := io.Copy(h, f)
	_ = f.Close()
	if copyErr != nil {
		t.Fatalf("hash archived audio: %v", copyErr)
	}
	diskSHA := hex.EncodeToString(h.Sum(nil))
	if diskBytes != assetBytes || diskSHA != assetSHA {
		t.Fatalf("archived file mismatch: disk=(%d, %s) db=(%d, %s)", diskBytes, diskSHA, assetBytes, assetSHA)
	}

	cursorRow, hasCursor, err := store.GetPullSyncCursor(ctx, AnkerLarkSourceName)
	if err != nil || !hasCursor {
		t.Fatalf("GetPullSyncCursor: has=%v err=%v", hasCursor, err)
	}
	itemRow, hasItem, err := store.GetPullSyncItem(ctx, AnkerLarkSourceName, assetExtID)
	if err != nil || !hasItem {
		t.Fatalf("GetPullSyncItem: has=%v err=%v", hasItem, err)
	}

	t.Logf("LIVE SYNC #1 (%v, total_ingested=%d): target session_id=%s source_type=%s started_at=%s duration_ms=%d title=%q asset_id=%s codec=%s bytes=%d sha256=%s ext_id=%s cursor=%s item_asset=%s",
		sync1Dur.Round(time.Millisecond), stats1.Ingested, sessionID, sourceType, startedAt, durationMs, title, assetID, assetCodec, assetBytes, assetSHA, assetExtID, cursorRow.Cursor, itemRow.AssetID)

	// Log all ingested rows for full observability.
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT s.id, s.source_type, s.started_at, s.duration_ms, s.title, a.external_id, a.byte_size, a.codec, a.sha256
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		ORDER BY s.started_at ASC
	`)
	if err != nil {
		t.Fatalf("list ingested rows: %v", err)
	}
	for rows.Next() {
		var rSID, rSrc, rStart, rTitle, rExtID, rCodec, rSHA string
		var rDur, rBytes int64
		if scanErr := rows.Scan(&rSID, &rSrc, &rStart, &rDur, &rTitle, &rExtID, &rBytes, &rCodec, &rSHA); scanErr != nil {
			_ = rows.Close()
			t.Fatalf("scan ingested row: %v", scanErr)
		}
		t.Logf("LIVE ROW: session=%s ext_id=%s source_type=%s started_at=%s duration_ms=%d bytes=%d codec=%s title=%q sha256=%s",
			rSID, rExtID, rSrc, rStart, rDur, rBytes, rCodec, rTitle, rSHA)
	}
	_ = rows.Close()

	// Sync #2 (idempotency check)
	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("Live SyncOnce #2: %v", err)
	}
	if stats2.Ingested != 0 {
		t.Fatalf("Live Sync #2 Ingested = %d, want 0", stats2.Ingested)
	}

	var sessionCount, assetCount, jobCount, pullItemCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assetCount); err != nil {
		t.Fatalf("count audio_assets: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobCount); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pull_sync_items`).Scan(&pullItemCount); err != nil {
		t.Fatalf("count pull_sync_items: %v", err)
	}
	if sessionCount != stats1.Ingested || assetCount != stats1.Ingested || jobCount != stats1.Ingested || pullItemCount != stats1.Ingested {
		t.Fatalf("Live Sync #2 counts: sessions=%d assets=%d jobs=%d pull_items=%d, want all %d", sessionCount, assetCount, jobCount, pullItemCount, stats1.Ingested)
	}
	t.Logf("LIVE SYNC #2: ingested=%d skipped=%d sessions=%d assets=%d jobs=%d pull_items=%d cursor=%s",
		stats2.Ingested, stats2.Skipped, sessionCount, assetCount, jobCount, pullItemCount, stats2.Cursor)

	if os.Getenv("HEARD_LIVE_SKIP_EMPTY_POLLS") == "1" {
		return
	}

	// 5x consecutive live empty poll latency
	var totalDur, maxDur time.Duration
	durs := make([]string, 0, 5)
	for i := range 5 {
		start := time.Now()
		st, err := runner.SyncOnce(ctx, adapter)
		d := time.Since(start)
		if err != nil {
			t.Fatalf("Empty poll #%d failed: %v", i+1, err)
		}
		if st.Ingested != 0 {
			t.Fatalf("Empty poll #%d ingested=%d, want 0", i+1, st.Ingested)
		}
		if d >= 10*time.Second {
			t.Fatalf("Empty poll #%d took %v (>= 10s limit)", i+1, d)
		}
		totalDur += d
		maxDur = max(maxDur, d)
		durs = append(durs, d.Round(time.Millisecond).String())
	}
	t.Logf("LIVE 5x EMPTY POLLS: runs=[%s] avg=%v max=%v",
		strings.Join(durs, ", "), (totalDur / 5).Round(time.Millisecond), maxDur.Round(time.Millisecond))
}

func TestAnkerLarkPerf30MinStreamingPull(t *testing.T) {
	if os.Getenv("HEARD_PERF_ANKER_LARK") != "1" {
		t.Skip("set HEARD_PERF_ANKER_LARK=1 to run 30-minute streaming pull perf test")
	}

	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	// 30-minute 48 kHz 16-bit stereo WAV = 345,600,044 bytes (~329.6 MiB), streamed with O(1) memory.
	const (
		channels      = uint16(2)
		sampleRate    = uint32(48000)
		bitsPerSample = uint16(16)
		durationSecs  = 30 * 60
	)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	dataSize := uint32(durationSecs) * byteRate
	totalBytes := int64(44) + int64(dataSize)

	var wavHeader bytes.Buffer
	wavHeader.WriteString("RIFF")
	_ = binary.Write(&wavHeader, binary.LittleEndian, uint32(36)+dataSize)
	wavHeader.WriteString("WAVE")
	wavHeader.WriteString("fmt ")
	_ = binary.Write(&wavHeader, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wavHeader, binary.LittleEndian, uint16(1))
	_ = binary.Write(&wavHeader, binary.LittleEndian, channels)
	_ = binary.Write(&wavHeader, binary.LittleEndian, sampleRate)
	_ = binary.Write(&wavHeader, binary.LittleEndian, byteRate)
	_ = binary.Write(&wavHeader, binary.LittleEndian, blockAlign)
	_ = binary.Write(&wavHeader, binary.LittleEndian, bitsPerSample)
	wavHeader.WriteString("data")
	_ = binary.Write(&wavHeader, binary.LittleEndian, dataSize)
	hdrBytes := wavHeader.Bytes()

	chunkBuf := bytes.Repeat([]byte{0x12, 0x34}, 16*1024) // 32 KiB reusable buffer

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Disposition", `attachment; filename="1797080348_BB23E22D-5E3E-49C0-A3FD-1EE82F128677.wav"`)
		w.Header().Set("Content-Length", strconv.FormatInt(totalBytes, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(hdrBytes)
		remaining := int64(dataSize)
		for remaining > 0 {
			n := min(int64(len(chunkBuf)), remaining)
			if _, err := w.Write(chunkBuf[:n]); err != nil {
				return
			}
			remaining -= n
		}
	}))
	defer srv.Close()

	bin := writeFakeLarkCLI(t, fmt.Sprintf(`
if [ "$1" = "minutes" ] && [ "$2" = "+search" ]; then
  printf '{"ok":true,"data":{"has_more":false,"items":[{"token":"obcn30min"}],"page_token":""}}\n'
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "minutes" ] && [ "$3" = "get" ]; then
  printf '{"ok":true,"data":{"minute":{"cover":"","create_time":"1797082068124","duration":"1800000","title":"30min-perf","token":"obcn30min"}}}\n'
  exit 0
fi
if [ "$1" = "minutes" ] && [ "$2" = "+download" ]; then
  printf '{"ok":true,"data":{"download_url":"%s/media/obcn30min","minute_token":"obcn30min"}}\n'
  exit 0
fi
exit 1
`, srv.URL))

	adapter, err := NewAnkerLarkAdapter(AnkerLarkConfig{
		Bin:            bin,
		CommandTimeout: 10 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewAnkerLarkAdapter: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	start := time.Now()
	stats, err := runner.SyncOnce(ctx, adapter)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("30min SyncOnce: %v", err)
	}
	if stats.Ingested != 1 {
		t.Fatalf("30min Ingested = %d, want 1", stats.Ingested)
	}

	var storedBytes int64
	var storedCodec string
	if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size, codec FROM audio_assets`).Scan(&storedBytes, &storedCodec); err != nil {
		t.Fatalf("query byte_size: %v", err)
	}
	if storedCodec != "ogg_opus" || storedBytes <= 28 || storedBytes >= totalBytes {
		t.Fatalf("stored codec=%q byte_size = %d, want transcoded ogg_opus < %d", storedCodec, storedBytes, totalBytes)
	}
	t.Logf("PERF 30-MIN STREAMING PULL: bytes=%d (%.1f MiB) elapsed=%v", storedBytes, float64(storedBytes)/(1024*1024), elapsed.Round(time.Millisecond))
}

func TestCheckAnkerLarkBinary(t *testing.T) {
	dir := t.TempDir()

	execPath := filepath.Join(dir, "lark-cli")
	if err := os.WriteFile(execPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake executable: %v", err)
	}
	okStatus := CheckAnkerLarkBinary(execPath)
	if !okStatus.Available || okStatus.ResolvedPath == "" || okStatus.Error != "" || okStatus.ConfiguredBin != execPath {
		t.Fatalf("expected available executable status, got %+v", okStatus)
	}

	nonExecPath := filepath.Join(dir, "lark-cli-noexec")
	if err := os.WriteFile(nonExecPath, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write non-exec file: %v", err)
	}
	if runtime.GOOS != "windows" {
		noExecStatus := CheckAnkerLarkBinary(nonExecPath)
		if noExecStatus.Available || noExecStatus.Error == "" {
			t.Fatalf("expected non-executable file to fail check, got %+v", noExecStatus)
		}
	}

	dirStatus := CheckAnkerLarkBinary(dir)
	if dirStatus.Available || dirStatus.Error == "" {
		t.Fatalf("expected directory path to fail check, got %+v", dirStatus)
	}

	missingPath := filepath.Join(dir, "does-not-exist-lark-cli")
	missingStatus := CheckAnkerLarkBinary(missingPath)
	if missingStatus.Available || missingStatus.Error == "" || missingStatus.ConfiguredBin != missingPath {
		t.Fatalf("expected missing binary to fail check, got %+v", missingStatus)
	}
}
