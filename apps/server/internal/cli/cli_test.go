package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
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

	statsOut := runCLIJSON[service.VoiceStatsOutput](t, dataDir, "stats", "--period", "week", "--json")
	if statsOut.SessionCount != 1 || statsOut.TotalDurationMs != 3600000 {
		t.Fatalf("unexpected stats output: %+v", statsOut)
	}

	sessOut := runCLIJSON[service.ListSessionsOutput](t, dataDir, "sessions", "--tag", "报价", "--json")
	if len(sessOut.Sessions) != 1 || sessOut.Sessions[0].SessionID != "sess-cli-1" {
		t.Fatalf("unexpected sessions output: %+v", sessOut)
	}

	searchOut := runCLIJSON[service.SearchMemoriesOutput](t, dataDir, "search", "--query", "报价", "--limit", "5", "--json")
	if searchOut.Total != 2 {
		t.Fatalf("unexpected search output: %+v", searchOut)
	}

	ovOut := runCLIJSON[service.SessionOverview](t, dataDir, "overview", "--session-id", "sess-cli-1", "--json")
	if ovOut.Title != "产品周会" || ovOut.TranscriptTotalPages != 1 {
		t.Fatalf("unexpected overview output: %+v", ovOut)
	}

	trOut := runCLIJSON[service.TranscriptPageOutput](t, dataDir, "transcript", "--session-id", "sess-cli-1", "--from-ms", "0", "--page-size", "250", "--json")
	if len(trOut.Entries) != 2 || trOut.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected transcript output: %+v", trOut)
	}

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

	prop := runCLIJSON[service.ProposeEditOutput](t, dataDir,
		"propose-edit",
		"--session-id", "sess-cli-1",
		"--edit-type", "update_title",
		"--payload", `{"title":"新标题"}`,
		"--reason", "补充会议主题",
		"--json",
	)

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

	listed := runCLIJSON[struct {
		Drafts []service.EditDraftItem `json:"drafts"`
	}](t, dataDir, "drafts", "list", "--session-id", "sess-cli-1", "--status", "pending_review", "--json")
	if len(listed.Drafts) != 1 || listed.Drafts[0].DraftID != prop.DraftID {
		t.Fatalf("expected draft to remain pending_review after mismatched session-id attempts, got %+v", listed.Drafts)
	}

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

func TestCLIHotwordsSubcommands(t *testing.T) {
	if !strings.Contains(UsageText, "hotwords") {
		t.Fatalf("UsageText %q missing hotwords", UsageText)
	}

	dataDir := t.TempDir()
	addOut := runCLIJSON[service.AddHotwordsOutput](t, dataDir,
		"hotwords", "add", "--data-dir", dataDir, "--json", "TiDB", "OceanBase", "飞书文档",
	)
	if addOut.Added != 3 || addOut.Total != 3 {
		t.Fatalf("unexpected add output: %+v", addOut)
	}

	addAfter := runCLIJSON[service.AddHotwordsOutput](t, dataDir,
		"hotwords", "add", "Anker", "TiDB", "--data-dir", dataDir, "--json",
	)
	if addAfter.Added != 1 || addAfter.Total != 4 {
		t.Fatalf("unexpected second add (flags after terms): %+v", addAfter)
	}

	listed := runCLIJSON[struct {
		Hotwords []service.HotwordItem `json:"hotwords"`
	}](t, dataDir, "hotwords", "list", "--data-dir", dataDir, "--json")
	if len(listed.Hotwords) != 4 {
		t.Fatalf("listed hotwords count = %d, want 4 (%+v)", len(listed.Hotwords), listed.Hotwords)
	}

	remOut := runCLIJSON[service.DeleteHotwordsOutput](t, dataDir,
		"hotwords", "remove", "--data-dir", dataDir, "--json", "OceanBase", "NonExistent",
	)
	if remOut.Deleted != 1 || remOut.Total != 3 {
		t.Fatalf("unexpected remove output: %+v", remOut)
	}

	var stdout, stderr bytes.Buffer
	if err := Run(t.Context(), []string{"hotwords", "list", "--data-dir", dataDir}, IO{
		Getenv: func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("plain text hotwords list failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "TiDB\t") || strings.Contains(stdout.String(), "OceanBase\t") {
		t.Fatalf("unexpected plain text list output: %q", stdout.String())
	}

	if err := Run(t.Context(), []string{"hotwords", "unknown"}, IO{
		Getenv: func(string) string { return "" },
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil {
		t.Fatal("expected error for unknown hotwords action")
	}

	if err := Run(t.Context(), []string{"hotwords", "add", "--data-dir", dataDir}, IO{
		Getenv: func(string) string { return "" },
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil {
		t.Fatal("expected error when hotwords add has no terms")
	}

	failW := errWriter{err: errors.New("broken pipe")}
	for _, args := range [][]string{
		{"hotwords", "list", "--data-dir", dataDir},
		{"hotwords", "add", "--data-dir", dataDir, "PipeTerm"},
		{"hotwords", "remove", "--data-dir", dataDir, "PipeTerm"},
	} {
		if err := Run(t.Context(), args, IO{
			Getenv: func(string) string { return "" },
			Stdout: failW,
			Stderr: io.Discard,
		}); err == nil {
			t.Fatalf("expected stdout write error for %v", args)
		}
	}
}

type errWriter struct {
	err error
}

func (w errWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func makeSmallCLITestWAV() []byte {
	const dataSize = uint32(1600)
	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint32(8000))
	_ = binary.Write(buf, binary.LittleEndian, uint32(16000))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func TestCLIPlaudSubcommands(t *testing.T) {
	if !strings.Contains(UsageText, "plaud") {
		t.Fatalf("UsageText %q missing plaud", UsageText)
	}

	dataDir := t.TempDir()
	srcDir := t.TempDir()
	srcTok := filepath.Join(srcDir, "tokens-identity.json")
	if err := os.WriteFile(srcTok, []byte(fmt.Sprintf(`{
		"access_token": "cli-secret-access",
		"refresh_token": "cli-secret-refresh",
		"expires_at": %d,
		"scope": "files-all file-audio"
	}`, time.Now().UTC().Add(time.Hour).UnixMilli())), 0o644); err != nil {
		t.Fatalf("write src token: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "oauth-client-cli.json"), []byte(`{"client_id":"cli-dcr-id"}`), 0o600); err != nil {
		t.Fatalf("write companion client: %v", err)
	}

	var importOut bytes.Buffer
	if err := Run(t.Context(), []string{"plaud", "import-token", "--data-dir", dataDir, "--from", srcTok, "--json"}, IO{
		Getenv: func(string) string { return "" },
		Stdout: &importOut,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("plaud import-token failed: %v", err)
	}
	if strings.Contains(importOut.String(), "cli-secret-access") || strings.Contains(importOut.String(), "cli-secret-refresh") {
		t.Fatalf("import-token output leaked raw tokens: %s", importOut.String())
	}
	var tokSummary pullsync.PlaudTokenSummary
	if err := json.Unmarshal(importOut.Bytes(), &tokSummary); err != nil {
		t.Fatalf("unmarshal import summary: %v", err)
	}
	if !tokSummary.Present || !tokSummary.HasClientID || tokSummary.Permissions != "0600" {
		t.Fatalf("unexpected import summary: %+v", tokSummary)
	}

	wav := makeSmallCLITestWAV()
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cursor string `json:"cursor"`
		}
		_ = json.UnmarshalRead(r.Body, &req)
		w.Header().Set("Content-Type", "application/json")
		if req.Cursor == "cli-ckpt-1" {
			_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"cli-ckpt-1"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{
			"nodes": [{"node_id":"n1","name":"CLI Plaud Test"}],
			"files": [{"meta":{"file_id":"cli-rec-1","node_id":"n1","file_type":"REC","start_time":1765500000000},"objects":[{"object_id":"o1","object_type":"AUDIO","mime_type":"audio/wav","object_size":%d}]}],
			"has_more": false,
			"checkpoint": "cli-ckpt-1"
		}`, len(wav))
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","mime_type":"audio/wav","object_size":%d,"download_available":true,"download_url":"%s/dl"}]}`, len(wav), srvURL)
	})
	mux.HandleFunc("GET /dl", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(wav)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	stats1 := runCLIJSON[pullsync.SyncStats](t, dataDir, "plaud", "sync", "--api-base", srv.URL, "--json")
	if stats1.Ingested != 1 || !strings.HasPrefix(stats1.Cursor, "v2chg:") || !strings.Contains(stats1.Cursor, "cli-ckpt-1") {
		t.Fatalf("unexpected first sync stats: %+v", stats1)
	}
	stats2 := runCLIJSON[pullsync.SyncStats](t, dataDir, "plaud", "sync", "--api-base", srv.URL, "--json")
	if stats2.Ingested != 0 || stats2.Cursor != stats1.Cursor {
		t.Fatalf("unexpected second sync stats: %+v", stats2)
	}

	statusOut := runCLIJSON[struct {
		Token  pullsync.PlaudTokenSummary `json:"token"`
		Cursor *db.PullSyncCursor         `json:"cursor"`
	}](t, dataDir, "plaud", "status", "--json")
	if !statusOut.Token.Present || statusOut.Cursor == nil || statusOut.Cursor.Cursor != stats1.Cursor {
		t.Fatalf("unexpected status output: %+v", statusOut)
	}

	if err := Run(t.Context(), []string{"plaud", "unknown"}, IO{Getenv: func(string) string { return "" }, Stdout: io.Discard, Stderr: io.Discard}); err == nil {
		t.Fatal("expected error for unknown plaud action")
	}
}

func TestCLIPlaudSecurityAndFlagConsistency(t *testing.T) {
	dataDir := t.TempDir()
	tokPath := filepath.Join(dataDir, "plaud-tokens.json")
	if err := os.WriteFile(tokPath, []byte(`{"access_token":"opaque-tok","refresh_token":"rt-1"}`), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	// heard plaud status honors --client-id / HEARD_PLAUD_CLIENT_ID.
	var statusBuf bytes.Buffer
	if err := Run(t.Context(), []string{"plaud", "status", "--data-dir", dataDir, "--client-id", "my-cid", "--json"}, IO{
		Getenv: func(k string) string {
			if k == "HEARD_PLAUD_CLIENT_ID" {
				return "my-cid"
			}
			return ""
		},
		Stdout: &statusBuf,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("plaud status: %v", err)
	}
	var status struct {
		Token pullsync.PlaudTokenSummary `json:"token"`
	}
	if err := json.Unmarshal(statusBuf.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !status.Token.HasClientID || status.Token.AuthMode != "oauth2" {
		t.Fatalf("status ignored --client-id: %+v", status.Token)
	}

	// import-token refuses to overwrite heard.db and leaves SQLite intact.
	dbPath := filepath.Join(dataDir, "heard.db")
	dbBefore, err := os.ReadFile(dbPath)
	if err != nil || !strings.HasPrefix(string(dbBefore), "SQLite format 3\x00") {
		t.Fatalf("expected SQLite heard.db after status (err=%v)", err)
	}
	if err := Run(t.Context(), []string{"plaud", "import-token", "--data-dir", dataDir, "--from", tokPath, "--token-file", dbPath}, IO{
		Getenv: func(string) string { return "" },
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil {
		t.Fatal("expected import-token to refuse overwriting heard.db")
	}
	dbAfter, err := os.ReadFile(dbPath)
	if err != nil || !bytes.Equal(dbBefore[:16], dbAfter[:16]) {
		t.Fatalf("heard.db header modified after rejected import-token (err=%v)", err)
	}

	// sync rejects --max-file-bytes <= 0 consistently with config.Validate.
	for _, val := range []string{"-5", "0"} {
		if err := Run(t.Context(), []string{"plaud", "sync", "--data-dir", dataDir, "--max-file-bytes", val}, IO{
			Getenv: func(string) string { return "" },
			Stdout: io.Discard,
			Stderr: io.Discard,
		}); err == nil {
			t.Fatalf("expected plaud sync --max-file-bytes %s to fail", val)
		}
	}
}
