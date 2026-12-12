package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func seedCLIDataDir(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC()
	st := now.Add(-2 * time.Hour).Format(time.RFC3339)
	et := now.Add(-1 * time.Hour).Format(time.RFC3339)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES ('sess-cli-1', '产品周会', 'desktop_macos', 'tencent_meeting', ?, ?, 3600000, 'done', '讨论下月发布计划与预算报价。', '["周会","报价"]', ?, ?)
	`, st, et, et, et); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-cli-1', '[我]', '我', 600000, 3, 0.5, ?),
			('sess-cli-1', 'spk_1', '', 600000, 3, 0.5, ?)
	`, et, et); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-cli-1', 0, '[我]', 'left', 0, 4000, '今天先核对一下下月发布预算和报价。', 0.96, ?),
			('sess-cli-1', 1, 'spk_1', 'right', 5000, 9000, '你好，我是王敏，预算报价已经确认无误。', 0.95, ?)
	`, et, et); err != nil {
		t.Fatalf("seed segments: %v", err)
	}
	return dataDir
}

func runCLIJSON[T any](t *testing.T, dataDir string, args ...string) T {
	t.Helper()
	var stdout, stderr bytes.Buffer
	// Intentionally pass an env func with NO HEARD_AUTH_TOKEN to prove local CLI commands never require it.
	env := func(k string) string {
		if k == "HEARD_DATA_DIR" {
			return dataDir
		}
		return ""
	}
	if err := Run(t.Context(), args, IO{Getenv: env, Stdout: &stdout, Stderr: &stderr}); err != nil {
		t.Fatalf("Run(%v) failed: %v (stderr=%s)", args, err, stderr.String())
	}
	var out T
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal stdout for %v failed: %v\nstdout=%s", args, err, stdout.String())
	}
	return out
}

func TestCLISubcommandsEndToEndJSONWithoutAuthToken(t *testing.T) {
	dataDir := seedCLIDataDir(t)

	// 1. stats
	statsOut := runCLIJSON[service.VoiceStatsOutput](t, dataDir, "stats", "--period", "week", "--json")
	if statsOut.SessionCount != 1 || statsOut.TotalDurationMs != 3600000 {
		t.Fatalf("unexpected stats output: %+v", statsOut)
	}

	// 2. sessions
	sessOut := runCLIJSON[service.ListSessionsOutput](t, dataDir, "sessions", "--tag", "报价", "--json")
	if len(sessOut.Sessions) != 1 || sessOut.Sessions[0].SessionID != "sess-cli-1" {
		t.Fatalf("unexpected sessions output: %+v", sessOut)
	}

	// 3. search (2-rune Chinese LIKE fallback)
	searchOut := runCLIJSON[service.SearchMemoriesOutput](t, dataDir, "search", "--query", "报价", "--limit", "5", "--json")
	if searchOut.Total != 2 {
		t.Fatalf("unexpected search output: %+v", searchOut)
	}

	// 4. overview
	ovOut := runCLIJSON[service.SessionOverview](t, dataDir, "overview", "--session-id", "sess-cli-1", "--json")
	if ovOut.Title != "产品周会" || ovOut.TranscriptTotalPages != 1 {
		t.Fatalf("unexpected overview output: %+v", ovOut)
	}

	// 5. transcript (with --from-ms=0 and --page-size=250)
	trOut := runCLIJSON[service.TranscriptPageOutput](t, dataDir, "transcript", "--session-id", "sess-cli-1", "--from-ms", "0", "--page-size", "250", "--json")
	if len(trOut.Entries) != 2 || trOut.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected transcript output: %+v", trOut)
	}

	// 6. propose-edit -> drafts list -> drafts approve -> verify projected transcript
	propOut := runCLIJSON[service.ProposeEditOutput](t, dataDir,
		"propose-edit",
		"--session-id", "sess-cli-1",
		"--edit-type", "rename_speaker",
		"--payload", `{"speaker_label":"spk_1","display_name":"王敏"}`,
		"--reason", "自我介绍",
		"--json",
	)
	if propOut.Status != "pending_review" || propOut.DraftID == "" {
		t.Fatalf("unexpected propose-edit output: %+v", propOut)
	}

	var listDrafts struct {
		Drafts []service.EditDraftItem `json:"drafts"`
	}
	listDrafts = runCLIJSON[struct {
		Drafts []service.EditDraftItem `json:"drafts"`
	}](t, dataDir, "drafts", "list", "--session-id", "sess-cli-1", "--status", "pending_review", "--json")
	if len(listDrafts.Drafts) != 1 || listDrafts.Drafts[0].DraftID != propOut.DraftID {
		t.Fatalf("unexpected drafts list: %+v", listDrafts)
	}

	approved := runCLIJSON[service.EditDraftItem](t, dataDir, "drafts", "approve", "--draft-id", propOut.DraftID, "--json")
	if approved.Status != "approved" {
		t.Fatalf("unexpected approve output: %+v", approved)
	}

	trAfter := runCLIJSON[service.TranscriptPageOutput](t, dataDir, "transcript", "--session-id", "sess-cli-1", "--page", "1", "--json")
	if trAfter.Entries[1].Speaker != "王敏" || trAfter.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("expected speaker 王敏 after approve, got %+v", trAfter.Entries[1])
	}

	// 7. propose-edit title -> drafts reject
	titleProp := runCLIJSON[service.ProposeEditOutput](t, dataDir,
		"propose-edit",
		"--session-id", "sess-cli-1",
		"--edit-type", "update_title",
		"--payload", `{"title":"不采用的标题"}`,
		"--reason", "测试拒绝",
		"--json",
	)
	rejected := runCLIJSON[service.EditDraftItem](t, dataDir, "drafts", "reject", "--draft-id", titleProp.DraftID, "--json")
	if rejected.Status != "rejected" {
		t.Fatalf("unexpected reject output: %+v", rejected)
	}

	// 8. ingest -> job
	audioPath := filepath.Join(dataDir, "cli-test.wav")
	audioBytes := []byte("RIFF-cli-test-audio-payload")
	if err := os.WriteFile(audioPath, audioBytes, 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	sum := sha256.Sum256(audioBytes)
	metaJSON := `{"schema_version":"1.0","source_type":"manual_import","channel_layout":"mono_mixed","codec":"wav","started_at":"2026-12-02T09:00:00Z","duration_ms":3000,"sha256":"` + hex.EncodeToString(sum[:]) + `"}`

	ingestOut := runCLIJSON[service.IngestAudioOutput](t, dataDir, "ingest", "--file", audioPath, "--meta", metaJSON, "--json")
	if ingestOut.JobID == "" || ingestOut.Status != "queued" {
		t.Fatalf("unexpected ingest output: %+v", ingestOut)
	}
	jobOut := runCLIJSON[service.JobStatusOutput](t, dataDir, "job", "--job-id", ingestOut.JobID, "--json")
	if jobOut.JobID != ingestOut.JobID || jobOut.Status != "queued" {
		t.Fatalf("unexpected job output: %+v", jobOut)
	}
}

func TestCLIMCPStdioWorksWithoutAuthToken(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dataDir := seedCLIDataDir(t)

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, []string{"mcp", "stdio", "--data-dir", dataDir}, IO{
			Getenv: func(string) string { return "" },
			Stdin:  c2sR,
			Stdout: s2cW,
			Stderr: io.Discard,
		})
	}()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "cli-mcp-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.IOTransport{Reader: s2cR, Writer: c2sW}, nil)
	if err != nil {
		t.Fatalf("Connect to heard mcp stdio: %v", err)
	}

	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "search_memories",
		Arguments: map[string]any{"query": "预算报价"},
	})
	if err != nil || res.IsError {
		t.Fatalf("CallTool search_memories over CLI mcp stdio: res=%+v err=%v", res, err)
	}

	_ = session.Close()
	cancel()
	select {
	case <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("heard mcp stdio did not exit")
	}
}

func TestCLIDraftsSessionIDVerificationAndRequiredReason(t *testing.T) {
	dataDir := seedCLIDataDir(t)
	env := func(k string) string {
		if k == "HEARD_DATA_DIR" {
			return dataDir
		}
		return ""
	}

	// 1. propose-edit without --reason must fail.
	var stdout, stderr bytes.Buffer
	err := Run(t.Context(), []string{
		"propose-edit",
		"--session-id", "sess-cli-1",
		"--edit-type", "update_title",
		"--payload", `{"title":"无理由标题"}`,
		"--json",
	}, IO{Getenv: env, Stdout: &stdout, Stderr: &stderr})
	if err == nil {
		t.Fatal("expected error when --reason is omitted on propose-edit")
	}

	// 2. Create a valid draft on sess-cli-1.
	prop := runCLIJSON[service.ProposeEditOutput](t, dataDir,
		"propose-edit",
		"--session-id", "sess-cli-1",
		"--edit-type", "update_title",
		"--payload", `{"title":"新标题"}`,
		"--reason", "补充会议主题",
		"--json",
	)

	// 3. Approving or rejecting with a mismatched --session-id must fail without mutating the draft.
	for _, action := range []string{"approve", "reject"} {
		stdout.Reset()
		stderr.Reset()
		err = Run(t.Context(), []string{
			"drafts", action,
			"--draft-id", prop.DraftID,
			"--session-id", "unrelated-session",
			"--json",
		}, IO{Getenv: env, Stdout: &stdout, Stderr: &stderr})
		if err == nil {
			t.Fatalf("expected error on drafts %s with mismatched --session-id", action)
		}
	}

	// Verify draft is still pending_review.
	listed := runCLIJSON[struct {
		Drafts []service.EditDraftItem `json:"drafts"`
	}](t, dataDir, "drafts", "list", "--session-id", "sess-cli-1", "--status", "pending_review", "--json")
	if len(listed.Drafts) != 1 || listed.Drafts[0].DraftID != prop.DraftID {
		t.Fatalf("expected draft to remain pending_review after mismatched session-id attempts, got %+v", listed.Drafts)
	}

	// 4. Approving with matching --session-id succeeds.
	approved := runCLIJSON[service.EditDraftItem](t, dataDir,
		"drafts", "approve",
		"--draft-id", prop.DraftID,
		"--session-id", "sess-cli-1",
		"--json",
	)
	if approved.Status != "approved" {
		t.Fatalf("expected approved status with matching --session-id, got %+v", approved)
	}
}
