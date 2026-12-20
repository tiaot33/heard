package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestUpdateSessionAndRenameSpeakerPreserveRawTranscript(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, tags_json, created_at, updated_at)
		VALUES ('s-edit', '旧标题', 'desktop_macos', 'feishu', ?, ?, 60000, 'done', '旧摘要', '[]', '["旧标签"]', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('s-edit', '[我]', '我', 30000, 1, 0.5, ?), ('s-edit', 'spk_1', '', 30000, 1, 0.5, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-edit', 0, 'spk_1', 'right', 0, 5000, '原始逐字稿绝对不可被修改。', 0.99, ?)
	`, ts); err != nil {
		t.Fatalf("seed segment: %v", err)
	}

	beforeHash := hashTranscriptSegmentsTable(t, store)

	var verBefore int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT meta_version FROM search_index_state WHERE id = 1`).Scan(&verBefore); err != nil {
		t.Fatalf("read meta_version before: %v", err)
	}

	updated, err := svc.UpdateSession(ctx, "s-edit", UpdateSessionInput{
		Title:          new("新会议标题"),
		Tags:           new([]string{"架构", "架构", "  ", "产品"}),
		Summary:        new("更新后的会议纪要。"),
		KeyConclusions: new([]string{"补充单测"}),
	})
	if err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	if updated.Title != "新会议标题" || updated.Summary != "更新后的会议纪要。" {
		t.Fatalf("unexpected updated overview: %+v", updated)
	}
	if !slices.Equal(updated.Tags, []string{"架构", "产品"}) {
		t.Fatalf("updated tags = %v, want [架构 产品]", updated.Tags)
	}
	if !slices.Equal(updated.KeyConclusions, []string{"补充单测"}) {
		t.Fatalf("updated key conclusions = %v, want [补充单测]", updated.KeyConclusions)
	}

	var verAfterEdit int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT meta_version FROM search_index_state WHERE id = 1`).Scan(&verAfterEdit); err != nil {
		t.Fatalf("read meta_version after edit: %v", err)
	}
	if verAfterEdit <= verBefore {
		t.Fatalf("expected meta_version to advance after session update: before=%d after=%d", verBefore, verAfterEdit)
	}

	if _, err := svc.UpdateSession(ctx, "missing", UpdateSessionInput{Title: new("x")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session update err = %v, want ErrNotFound", err)
	}
	if _, err := svc.UpdateSession(ctx, "s-edit", UpdateSessionInput{}); err == nil {
		t.Fatalf("expected validation error for empty UpdateSessionInput")
	}

	renamed, err := svc.RenameSessionSpeaker(ctx, "s-edit", "spk_1", "张三")
	if err != nil {
		t.Fatalf("RenameSessionSpeaker: %v", err)
	}
	if renamed.DisplayName != "张三" || renamed.SpeakerID == "" {
		t.Fatalf("unexpected rename result: %+v", renamed)
	}

	var verAfterRename int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT meta_version FROM search_index_state WHERE id = 1`).Scan(&verAfterRename); err != nil {
		t.Fatalf("read meta_version after rename: %v", err)
	}
	if verAfterRename <= verAfterEdit {
		t.Fatalf("expected meta_version to advance after speaker rename: before=%d after=%d", verAfterEdit, verAfterRename)
	}

	if _, err := svc.RenameSessionSpeaker(ctx, "s-edit", "[我]", "不能改"); err == nil {
		t.Fatalf("expected error renaming self speaker label")
	}
	if _, err := svc.RenameSessionSpeaker(ctx, "s-edit", "spk_999", "不存在"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing speaker rename err = %v, want ErrNotFound", err)
	}

	if afterHash := hashTranscriptSegmentsTable(t, store); beforeHash != afterHash {
		t.Fatalf("raw transcript_segments mutated: before=%s after=%s", beforeHash, afterHash)
	}
}

func TestDeleteSessionConfinedArchiveCleanup(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	archiveDir := filepath.Join(dataDir, "archive")
	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}

	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "must-survive.wav")
	if err := os.WriteFile(outsideTarget, []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatalf("write outsideTarget: %v", err)
	}
	outsideSymlinkTarget := filepath.Join(outsideDir, "symlink-target.wav")
	if err := os.WriteFile(outsideSymlinkTarget, []byte("SYMLINK-TARGET"), 0o600); err != nil {
		t.Fatalf("write outsideSymlinkTarget: %v", err)
	}

	exclusiveFile := filepath.Join(subDir, "exclusive.wav")
	sharedFile := filepath.Join(subDir, "shared.wav")
	if err := os.WriteFile(exclusiveFile, []byte("EXCLUSIVE"), 0o600); err != nil {
		t.Fatalf("write exclusiveFile: %v", err)
	}
	if err := os.WriteFile(sharedFile, []byte("SHARED"), 0o600); err != nil {
		t.Fatalf("write sharedFile: %v", err)
	}
	leafSymlink := filepath.Join(subDir, "leaf-link.wav")
	if err := os.Symlink(outsideSymlinkTarget, leafSymlink); err != nil {
		t.Fatalf("symlink leaf: %v", err)
	}
	dirSymlink := filepath.Join(archiveDir, "2026", "escape-dir")
	if err := os.Symlink(outsideDir, dirSymlink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-del', 'To Delete', 'manual_import', ?, ?, 60000, 'done', ?, ?),
			('s-other', 'Other Session', 'manual_import', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	insertAsset := func(id, sessionID, storagePath string) {
		t.Helper()
		sum := sha256.Sum256([]byte(id))
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, ?, 10, ?, '{}', ?)
		`, id, sessionID, ts, ts, hex.EncodeToString(sum[:]), storagePath, ts); err != nil {
			t.Fatalf("insert asset %s: %v", id, err)
		}
	}

	insertAsset("a-excl", "s-del", "archive/2026/12/exclusive.wav")
	insertAsset("a-shared-del", "s-del", "archive/2026/12/shared.wav")
	insertAsset("a-shared-keep", "s-other", "archive/2026/12/shared.wav")
	insertAsset("a-traversal", "s-del", "archive/2026/../../heard.db")
	insertAsset("a-abs", "s-del", outsideTarget)
	insertAsset("a-leaf-link", "s-del", "archive/2026/12/leaf-link.wav")
	insertAsset("a-dir-link", "s-del", "archive/2026/escape-dir/must-survive.wav")

	out, err := svc.DeleteSession(ctx, "s-del", archiveDir)
	if err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if !out.Deleted || out.FilesDeleted != 1 || out.FilesSkipped != 4 {
		t.Fatalf("unexpected delete output: %+v (want deleted=true files_deleted=1 files_skipped=4)", out)
	}

	if _, err := os.Stat(exclusiveFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected exclusive file to be deleted, stat err = %v", err)
	}
	for _, mustExist := range []string{sharedFile, outsideTarget, outsideSymlinkTarget, leafSymlink, store.Path()} {
		if _, err := os.Lstat(mustExist); err != nil {
			t.Fatalf("expected %s to remain untouched, lstat err = %v", mustExist, err)
		}
	}

	if _, err := svc.DeleteSession(ctx, "s-del", archiveDir); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteSession err = %v, want ErrNotFound", err)
	}
}

func TestDeleteSessionRefusesSymlinkedArchiveDir(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	outsideDir := t.TempDir()
	outsideSub := filepath.Join(outsideDir, "2026", "12")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatalf("mkdir outsideSub: %v", err)
	}
	outsideFile := filepath.Join(outsideSub, "victim.wav")
	if err := os.WriteFile(outsideFile, []byte("MUST-NOT-BE-DELETED"), 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}

	// Replace archiveDir itself with a symlink pointing outside dataDir.
	symlinkArchiveDir := filepath.Join(dataDir, "archive")
	if err := os.Symlink(outsideDir, symlinkArchiveDir); err != nil {
		t.Fatalf("symlink archiveDir: %v", err)
	}

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-sym', 'Symlink Archive Dir', 'manual_import', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	sum := sha256.Sum256([]byte("victim"))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-sym', 's-sym', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, ?, 19, 'archive/2026/12/victim.wav', '{}', ?)
	`, ts, ts, hex.EncodeToString(sum[:]), ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	out, err := svc.DeleteSession(ctx, "s-sym", symlinkArchiveDir)
	if err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if !out.Deleted || out.FilesDeleted != 0 || out.FilesSkipped != 1 {
		t.Fatalf("unexpected delete output: %+v (want deleted=true files_deleted=0 files_skipped=1)", out)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file behind symlinked archiveDir was unexpectedly deleted: %v", err)
	}
}

func makeMinimalTestWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	bitsPerSample := uint16(16)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := max(1, int(uint64(sampleRate)*uint64(durationMs)/1000))
	dataSize := uint32(numSamples) * uint32(blockAlign)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, channels)
	_ = binary.Write(buf, binary.LittleEndian, sampleRate)
	_ = binary.Write(buf, binary.LittleEndian, byteRate)
	_ = binary.Write(buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(buf, binary.LittleEndian, bitsPerSample)
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	payload := bytes.Repeat([]byte{seed, seed ^ 0x55}, int(dataSize)/2+1)
	buf.Write(payload[:dataSize])
	return buf.Bytes()
}

func TestDeleteSessionConcurrentReingestPreservesLiveArchiveFile(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)
	archiveDir := filepath.Join(dataDir, "archive")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	audioBytes := makeMinimalTestWAV(1, 16000, 100, 0x61)
	sum := sha256.Sum256(audioBytes)
	hashHex := hex.EncodeToString(sum[:])
	startedAt := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	meta := ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     startedAt.Format(time.RFC3339),
		EndedAt:       startedAt.Add(time.Minute).Format(time.RFC3339),
		DurationMs:    new(int64(60000)),
		SHA256:        hashHex,
	}

	for iter := range 12 {
		initial, err := ingestSvc.IngestStream(ctx, meta, "clip.wav", bytes.NewReader(audioBytes))
		if err != nil {
			t.Fatalf("iter %d initial IngestStream: %v", iter, err)
		}

		// Race DeleteSession against an identical re-ingest targeting the same storage_path.
		startCh := make(chan struct{})
		var (
			wg        sync.WaitGroup
			reingestR ingest.Result
			reingestE error
			delErr    error
		)
		wg.Go(func() {
			<-startCh
			_, delErr = svc.DeleteSession(ctx, initial.SessionID, archiveDir)
		})
		wg.Go(func() {
			<-startCh
			reingestR, reingestE = ingestSvc.IngestStream(ctx, meta, "clip.wav", bytes.NewReader(audioBytes))
		})
		close(startCh)
		wg.Wait()

		if delErr != nil {
			t.Fatalf("iter %d DeleteSession: %v", iter, delErr)
		}
		if reingestE != nil {
			t.Fatalf("iter %d concurrent IngestStream: %v", iter, reingestE)
		}

		// Whenever a live audio_assets row exists after the race, its archive file MUST be intact on disk.
		var storagePath string
		qErr := store.Reader().QueryRowContext(ctx, `
			SELECT storage_path FROM audio_assets WHERE id = ?
		`, reingestR.AssetID).Scan(&storagePath)
		if qErr == nil {
			intact, checkErr := ingestSvc.IsAssetArchiveIntact(ctx, reingestR.AssetID)
			if checkErr != nil || !intact {
				t.Fatalf("iter %d live asset %s (%s) lost its archive file during concurrent DeleteSession: intact=%v err=%v",
					iter, reingestR.AssetID, storagePath, intact, checkErr)
			}
			// Clean up for next iteration.
			if _, err := svc.DeleteSession(ctx, reingestR.SessionID, archiveDir); err != nil {
				t.Fatalf("iter %d cleanup DeleteSession: %v", iter, err)
			}
		}
	}
}

func TestUpdateSessionConflictsDuringActivePipelineJob(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
		VALUES ('s-active', '处理中会话', 'manual_import', ?, ?, 60000, 'processing', '原纪要', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-active', 's-active', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-active', 100, 'archive/2026/12/a.wav', '{}', ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('job-active', 's-active', 'a-active', 'transcribe', 'processing', 'summarize', 1, 3, ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	for _, tc := range []struct {
		name string
		in   UpdateSessionInput
	}{
		{name: "summary", in: UpdateSessionInput{Summary: new("人工纪要")}},
		{name: "key_conclusions", in: UpdateSessionInput{KeyConclusions: new([]string{"结论1"})}},
	} {
		if _, err := svc.UpdateSession(ctx, "s-active", tc.in); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s update during active job err = %v, want ErrConflict", tc.name, err)
		}
	}

	// Title and tags updates remain allowed while pipeline is running.
	updated, err := svc.UpdateSession(ctx, "s-active", UpdateSessionInput{
		Title: new("人工重命名标题"),
		Tags:  new([]string{"紧急"}),
	})
	if err != nil {
		t.Fatalf("title/tags update during active job failed: %v", err)
	}
	if updated.Title != "人工重命名标题" {
		t.Fatalf("title = %q, want 人工重命名标题", updated.Title)
	}

	if _, err := store.Writer().ExecContext(ctx, `UPDATE jobs SET status = 'done' WHERE id = 'job-active'`); err != nil {
		t.Fatalf("complete job: %v", err)
	}
	if _, err := svc.UpdateSession(ctx, "s-active", UpdateSessionInput{
		Summary:        new("完成后人工纪要"),
		KeyConclusions: new([]string{"归档"}),
	}); err != nil {
		t.Fatalf("summary/key_conclusions update after job done failed: %v", err)
	}
}

func TestDualTrackSameMillisecondSearchHitJumpsBySegmentSeq(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-dual', '双轨同毫秒测试', 'desktop_macos', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Segment 0 fills page 1 (~340 runes); Segment 1 starts at the EXACT SAME millisecond
	// (5000ms) on the remote channel and spills onto page 2 (page size = 350 runes).
	page1Text := strings.Repeat("这是第一页本地麦克风发言内容，用于撑满第一页字数。", 14)
	page2Text := "这里是远端说话人提到的核心预算审批结论，与第一页同毫秒开始。"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-dual', 0, '[我]', 'left', 5000, 10000, ?, 0.99, ?),
			('s-dual', 1, 'spk_1', 'right', 5000, 11000, ?, 0.98, ?)
	`, page1Text, ts, page2Text, ts); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	searchOut, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "预算审批结论"})
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if len(searchOut.Results) != 1 {
		t.Fatalf("expected 1 search result, got %+v", searchOut.Results)
	}
	hit := searchOut.Results[0]
	if hit.SegmentSeq == nil || *hit.SegmentSeq != 1 {
		t.Fatalf("hit.SegmentSeq = %v, want 1", hit.SegmentSeq)
	}

	// Jumping purely by from_ms=5000 lands on page 1 (seq 0), while from_seq=1 lands directly on page 2 (seq 1).
	byMs, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-dual", FromMs: new(int64(5000))})
	if err != nil {
		t.Fatalf("GetTranscriptPage by from_ms: %v", err)
	}
	if byMs.Page != 1 {
		t.Fatalf("from_ms page = %d, want 1", byMs.Page)
	}

	bySeq, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-dual", FromSeq: hit.SegmentSeq})
	if err != nil {
		t.Fatalf("GetTranscriptPage by from_seq: %v", err)
	}
	if bySeq.Page != 2 || len(bySeq.Entries) != 1 || bySeq.Entries[0].Seq != 1 {
		t.Fatalf("from_seq page output = %+v, want page=2 with seq=1", bySeq)
	}
}

func TestUpdateSessionAndDeleteSessionDispatchVoiceprintJobs(t *testing.T) {
	ctx := t.Context()
	_, store, dataDir := setupServiceTest(t)
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		ModelID:              "m1",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "m1"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("New voiceprint svc: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Seed:
	// 1. s-media: kind='media_or_noise', status='done' -> rescuing to 'meeting' must enqueue voiceprint job!
	// 2. s-dual-primary + s-ext-folded (duplicate_of='s-dual-primary') -> deleting s-dual-primary unfolds s-ext-folded and must enqueue voiceprint job!
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, duplicate_of_session_id, created_at, updated_at)
		VALUES
			('s-media', '误判播客', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'done', '', ?, ?),
			('s-dual-primary', '双轨主会话', 'meeting', 'desktop_macos', ?, ?, 60000, 'done', '', ?, ?),
			('s-ext-folded', '被折叠外置录音', 'meeting', 'offline_bean', ?, ?, 60000, 'done', 's-dual-primary', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-media', 's-media', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-m', 100, 'archive/m.wav', '{}', ?),
			('a-dual', 's-dual-primary', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 60000, 'sha-d', 100, 'archive/d.wav', '{}', ?),
			('a-ext', 's-ext-folded', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-e', 100, 'archive/e.wav', '{}', ?)
	`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	// 1. Rescue media_or_noise -> meeting.
	if _, err := svc.UpdateSession(ctx, "s-media", UpdateSessionInput{Kind: new("meeting")}); err != nil {
		t.Fatalf("UpdateSession rescue media_or_noise: %v", err)
	}
	var mediaVPJobs int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-media' AND job_type = 'voiceprint' AND status = 'queued'`).Scan(&mediaVPJobs); err != nil {
		t.Fatalf("count media vp jobs: %v", err)
	}
	if mediaVPJobs != 1 {
		t.Fatalf("rescuing media_or_noise expected 1 queued voiceprint job, got %d", mediaVPJobs)
	}

	// 2. Delete dual-track primary -> unfolds s-ext-folded AND enqueues voiceprint job!
	if _, err := svc.DeleteSession(ctx, "s-dual-primary", filepath.Join(dataDir, "archive")); err != nil {
		t.Fatalf("DeleteSession s-dual-primary: %v", err)
	}
	var unfoldedDupOf string
	if err := store.Reader().QueryRowContext(ctx, `SELECT duplicate_of_session_id FROM sessions WHERE id = 's-ext-folded'`).Scan(&unfoldedDupOf); err != nil {
		t.Fatalf("query unfolded session: %v", err)
	}
	if unfoldedDupOf != "" {
		t.Fatalf("expected s-ext-folded duplicate_of='', got %q", unfoldedDupOf)
	}
	var extVPJobs int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-ext-folded' AND job_type = 'voiceprint' AND status = 'queued'`).Scan(&extVPJobs); err != nil {
		t.Fatalf("count unfolded vp jobs: %v", err)
	}
	if extVPJobs != 1 {
		t.Fatalf("deleting dual-track primary expected 1 queued voiceprint job for unfolded child, got %d", extVPJobs)
	}
}

func TestGetVoiceStatsOnlyCountsDoneSessions(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	ts := "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-done', '已完成', 'meeting', 'desktop_macos', ?, ?, 60000, 'done', ?, ?),
			('s-queued', '排队中', 'meeting', 'desktop_macos', ?, ?, 600000, 'queued', ?, ?),
			('s-proc', '处理中', 'meeting', 'desktop_macos', ?, ?, 600000, 'processing', ?, ?),
			('s-failed', '失败了', 'meeting', 'desktop_macos', ?, ?, 600000, 'failed', ?, ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed stats sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('s-done', '[我]', '我', 30000, 3, 0.5, ?),
			('s-done', 'spk_0', '张三', 30000, 3, 0.5, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed stats speakers: %v", err)
	}

	out, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period: "custom",
		From:   "2026-12-12T00:00:00Z",
		To:     "2026-12-13T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats: %v", err)
	}
	if out.SessionCount != 1 || out.TotalDurationMs != 60000 {
		t.Fatalf("GetVoiceStats included non-done sessions: session_count=%d total_duration_ms=%d", out.SessionCount, out.TotalDurationMs)
	}
	if out.SelfTalkDurationMs != 30000 || out.SelfTalkRatio < 0.49 || out.SelfTalkRatio > 0.51 {
		t.Fatalf("GetVoiceStats talk ratio distorted by non-done sessions: my_ms=%d ratio=%.4f", out.SelfTalkDurationMs, out.SelfTalkRatio)
	}
}

func TestRerunSessionStageRejectsUnconfiguredProvider(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "rerun-cap.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := New(store, nil, WithRuntimeStatus(func() PipelineRuntimeStatus {
		return PipelineRuntimeStatus{
			LLMConfigured:       true,
			CorrectionEnabled:   false,
			EmbeddingConfigured: false,
		}
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	ts := "2026-12-15T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-cap', '已完成', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
		VALUES ('a-cap', 's-cap', 'primary', 'offline_bean', 'mono_mixed', 'sha-cap', 1024, 'archive/cap.ogg', '{}', ?, ?, 60000, ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	if _, err := svc.RerunSessionStage(ctx, "s-cap", "embed"); !errors.Is(err, ErrConflict) {
		t.Fatalf("RerunSessionStage(embed) without embedding provider = %v, want ErrConflict", err)
	}
	if _, err := svc.RerunSessionStage(ctx, "s-cap", "correct"); !errors.Is(err, ErrConflict) {
		t.Fatalf("RerunSessionStage(correct) without correction provider = %v, want ErrConflict", err)
	}
	if job, err := svc.RerunSessionStage(ctx, "s-cap", "summarize"); err != nil || job.JobType != "rerun_summarize" {
		t.Fatalf("RerunSessionStage(summarize) with LLM configured = (%+v, %v)", job, err)
	}
}

func TestStorageBreakdownPruneAndScheduledRetention(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	archiveDir := filepath.Join(t.TempDir(), "archive")
	writeArchive := func(rel string, size int) string {
		t.Helper()
		sub := strings.TrimPrefix(rel, "archive/")
		full := filepath.Join(archiveDir, filepath.FromSlash(sub))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir archive subdir: %v", err)
		}
		if err := os.WriteFile(full, bytes.Repeat([]byte("O"), size), 0o644); err != nil {
			t.Fatalf("write archive file %s: %v", rel, err)
		}
		return full
	}

	normalFile := writeArchive("archive/2026/12/normal.ogg", 4000)
	noiseOldFile := writeArchive("archive/2026/12/noise-old.ogg", 2500)
	noiseRecentFile := writeArchive("archive/2026/12/noise-recent.ogg", 1500)
	dupFile := writeArchive("archive/2026/12/dup.ogg", 3000)
	sharedFile := writeArchive("archive/2026/12/shared.ogg", 5000)

	seed := func(sid, aid, kind, dupOf, storagePath string, byteSize int, endedAt time.Time) {
		t.Helper()
		ts := db.FormatTimestamp(endedAt)
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, summary, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'offline_bean', ?, ?, 60000, ?, 'done', '保留的AI摘要', ?, ?)
		`, sid, sid, kind, dupOf, ts, ts, aid, ts, ts); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at)
			VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, ?, ?, ?, '{}', 1, 1, ?)
		`, aid, sid, ts, ts, "sha-"+aid, byteSize, storagePath, ts); err != nil {
			t.Fatalf("seed asset %s: %v", aid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 5000, '逐字稿在清理音频后必须完整保留。', 0.95, ?)
		`, sid, aid, ts); err != nil {
			t.Fatalf("seed segment %s: %v", sid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, created_at)
			VALUES (?, ?, 0, 0, 5000, '["spk_0"]', '逐字稿在清理音频后必须完整保留。', ?)
		`, "ch-"+sid, sid, ts); err != nil {
			t.Fatalf("seed chunk %s: %v", sid, err)
		}
	}

	seed("s-normal", "a-normal", db.SessionKindMeeting, "", "archive/2026/12/normal.ogg", 4000, now.Add(-60*24*time.Hour))
	seed("s-noise-old", "a-noise-old", db.SessionKindMediaOrNoise, "", "archive/2026/12/noise-old.ogg", 2500, now.Add(-45*24*time.Hour))
	seed("s-noise-recent", "a-noise-recent", db.SessionKindMediaOrNoise, "", "archive/2026/12/noise-recent.ogg", 1500, now.Add(-2*24*time.Hour))
	seed("s-dup", "a-dup", db.SessionKindConversation, "s-normal", "archive/2026/12/dup.ogg", 3000, now.Add(-20*24*time.Hour))
	// Shared raw file referenced by both a normal episode and a noise episode -> physical file must stay protected!
	seed("s-shared-normal", "a-shared-normal", db.SessionKindMeeting, "", "archive/2026/12/shared.ogg", 5000, now.Add(-45*24*time.Hour))
	seed("s-shared-noise", "a-shared-noise", db.SessionKindMediaOrNoise, "", "archive/2026/12/shared.ogg", 5000, now.Add(-45*24*time.Hour))

	bd, err := svc.GetStorageBreakdown(ctx, archiveDir)
	if err != nil {
		t.Fatalf("GetStorageBreakdown: %v", err)
	}
	if bd.TotalFiles != 5 || bd.TotalBytes != 16000 || bd.PrunedSessions != 0 {
		t.Fatalf("unexpected breakdown totals: %+v", bd)
	}
	if bd.Categories[db.StorageCategoryNormal].Bytes != 9000 || bd.Categories[db.StorageCategoryNormal].Files != 2 {
		t.Fatalf("normal category = %+v, want files=2 bytes=9000", bd.Categories[db.StorageCategoryNormal])
	}
	if bd.Categories[db.StorageCategoryMediaOrNoise].Bytes != 4000 || bd.Categories[db.StorageCategoryMediaOrNoise].Files != 2 {
		t.Fatalf("noise category = %+v, want files=2 bytes=4000", bd.Categories[db.StorageCategoryMediaOrNoise])
	}
	if bd.Categories[db.StorageCategoryFoldedDuplicate].Bytes != 3000 || bd.Categories[db.StorageCategoryFoldedDuplicate].Files != 1 {
		t.Fatalf("dup category = %+v, want files=1 bytes=3000", bd.Categories[db.StorageCategoryFoldedDuplicate])
	}

	// Reject pruning normal category.
	if _, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{Categories: []string{db.StorageCategoryNormal}}); err == nil {
		t.Fatal("expected PruneStorage to reject normal category")
	}

	// Scheduled prune: noise older than 30 days -> prunes s-noise-old (deletes file) & s-shared-noise (keeps shared.ogg!).
	schedRes, err := svc.RunScheduledPruneOnce(ctx, archiveDir, 30, 0)
	if err != nil {
		t.Fatalf("RunScheduledPruneOnce: %v", err)
	}
	if schedRes.SessionsPruned != 2 || schedRes.FilesDeleted != 1 || schedRes.BytesFreed != 2500 {
		t.Fatalf("unexpected scheduled prune result: %+v", schedRes)
	}
	if _, err := os.Stat(noiseOldFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected noise-old.ogg deleted, stat err=%v", err)
	}
	if _, err := os.Stat(noiseRecentFile); err != nil {
		t.Fatalf("expected noise-recent.ogg preserved (newer than 30d): %v", err)
	}
	if _, err := os.Stat(sharedFile); err != nil {
		t.Fatalf("expected shared.ogg preserved (still referenced by s-shared-normal): %v", err)
	}
	if _, err := os.Stat(normalFile); err != nil {
		t.Fatalf("expected normal.ogg preserved: %v", err)
	}

	// Verify pruned session retains overview, transcript, semantic_chunks, and ResolveSessionAudioAsset returns ErrGone.
	ov, err := svc.GetSessionOverview(ctx, "s-noise-old")
	if err != nil || !ov.AudioPruned || ov.Summary != "保留的AI摘要" {
		t.Fatalf("GetSessionOverview after prune = (%+v, %v)", ov, err)
	}
	page, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-noise-old"})
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("GetTranscriptPage after prune = (%+v, %v)", page, err)
	}
	chunks, err := store.ListSemanticChunks(ctx, "s-noise-old")
	if err != nil || len(chunks) != 1 {
		t.Fatalf("ListSemanticChunks after prune = (%d, %v)", len(chunks), err)
	}
	if _, err := svc.ResolveSessionAudioAsset(ctx, "s-noise-old", ""); !errors.Is(err, ErrGone) {
		t.Fatalf("ResolveSessionAudioAsset on pruned session err = %v, want ErrGone", err)
	}

	// Manual prune of folded_duplicate -> deletes dup.ogg.
	dupRes, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{Categories: []string{db.StorageCategoryFoldedDuplicate}})
	if err != nil {
		t.Fatalf("PruneStorage folded_duplicate: %v", err)
	}
	if dupRes.SessionsPruned != 1 || dupRes.FilesDeleted != 1 || dupRes.BytesFreed != 3000 {
		t.Fatalf("unexpected dup prune result: %+v", dupRes)
	}
	if _, err := os.Stat(dupFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected dup.ogg deleted, stat err=%v", err)
	}
}

func TestCreateBackupAndNCopyRotation(t *testing.T) {
	ctx := t.Context()
	svc, _, _ := setupServiceTest(t)
	backupDir := filepath.Join(t.TempDir(), "backups")
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	var createdNames []string
	for i := range 5 {
		step := i
		svc.now = func() time.Time { return base.Add(time.Duration(step) * time.Minute) }
		res, err := svc.CreateBackup(ctx, backupDir, 3)
		if err != nil {
			t.Fatalf("CreateBackup #%d: %v", i+1, err)
		}
		if !res.IntegrityOK || res.Backup.ByteSize <= 0 {
			t.Fatalf("unexpected backup #%d result: %+v", i+1, res)
		}
		createdNames = append(createdNames, res.Backup.Filename)
		if i >= 3 && res.PrunedOldBackups != 1 {
			t.Fatalf("backup #%d expected PrunedOldBackups=1, got %d", i+1, res.PrunedOldBackups)
		}
	}

	listed, err := svc.ListBackups(ctx, backupDir)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(listed) = %d, want 3 (%+v)", len(listed), listed)
	}
	// Newest 3 should remain in descending order.
	wantOrder := []string{createdNames[4], createdNames[3], createdNames[2]}
	for i, want := range wantOrder {
		if listed[i].Filename != want {
			t.Fatalf("listed[%d] = %q, want %q (all=%+v)", i, listed[i].Filename, want, listed)
		}
	}
}

func TestBackupRotationPreservesCustomNamedFiles(t *testing.T) {
	ctx := t.Context()
	svc, _, _ := setupServiceTest(t)
	backupDir := filepath.Join(t.TempDir(), "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("mkdir backups: %v", err)
	}

	customNames := []string{
		"heard-backup-important-manual.db",
		"heard-backup-20261220T100000.000Z-abc.db",
		"heard-backup-20261220T100000.000Z-0.db",
		"heard-backup-20261220T100000.000Z-01.db",
	}
	for _, name := range customNames {
		p := filepath.Join(backupDir, name)
		if err := os.WriteFile(p, []byte("manual-keep"), 0o600); err != nil {
			t.Fatalf("write custom file %s: %v", name, err)
		}
	}

	base := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return base }
	res1, err := svc.CreateBackup(ctx, backupDir, 1)
	if err != nil {
		t.Fatalf("CreateBackup #1: %v", err)
	}
	if res1.PrunedOldBackups != 0 || res1.TotalBackups != 1 {
		t.Fatalf("CreateBackup #1 pruned=%d total=%d, want (0, 1)", res1.PrunedOldBackups, res1.TotalBackups)
	}

	svc.now = func() time.Time { return base.Add(time.Minute) }
	res2, err := svc.CreateBackup(ctx, backupDir, 1)
	if err != nil {
		t.Fatalf("CreateBackup #2: %v", err)
	}
	if res2.PrunedOldBackups != 1 || res2.TotalBackups != 1 {
		t.Fatalf("CreateBackup #2 pruned=%d total=%d, want (1, 1)", res2.PrunedOldBackups, res2.TotalBackups)
	}

	// All custom-named files MUST survive untouched and MUST NOT appear in ListBackups.
	for _, name := range customNames {
		if _, err := os.Stat(filepath.Join(backupDir, name)); err != nil {
			t.Fatalf("custom file %q was unexpectedly deleted: %v", name, err)
		}
	}
	listed, err := svc.ListBackups(ctx, backupDir)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(listed) != 1 || listed[0].Filename != res2.Backup.Filename {
		t.Fatalf("ListBackups = %+v, want only %q", listed, res2.Backup.Filename)
	}
}

func TestCreateBackupInaccessibleDirFailsFastAndHonorsCancel(t *testing.T) {
	ctx := t.Context()
	svc, _, _ := setupServiceTest(t)

	// Cancelled context returns immediately.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.CreateBackup(cancelCtx, filepath.Join(t.TempDir(), "backups"), 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled CreateBackup err = %v, want context.Canceled", err)
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX non-root directory execute permission required")
	}

	backupDir := filepath.Join(t.TempDir(), "no-exec-backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(backupDir, 0o600); err != nil {
		t.Fatalf("chmod 0600: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(backupDir, 0o700) })

	timedCtx, timedCancel := context.WithTimeout(ctx, 2*time.Second)
	defer timedCancel()
	start := time.Now()
	_, err := svc.CreateBackup(timedCtx, backupDir, 3)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected CreateBackup to fail on non-searchable 0600 directory")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("CreateBackup took %v on inaccessible directory; expected immediate failure without spinning", elapsed)
	}
}

func TestFailedPrunePreservesStatsAndAllowsRetry(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX non-root directory write permission required")
	}
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	archiveDir := filepath.Join(t.TempDir(), "archive")
	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	noisePath := filepath.Join(subDir, "retry-noise.ogg")
	if err := os.WriteFile(noisePath, bytes.Repeat([]byte("N"), 2048), 0o644); err != nil {
		t.Fatalf("write noise file: %v", err)
	}

	ts := db.FormatTimestamp(now.Add(-48 * time.Hour))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, summary, created_at, updated_at)
		VALUES ('s-retry-noise', '重试噪声', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'a-retry-noise', 'done', '摘要', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at)
		VALUES ('a-retry-noise', 's-retry-noise', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-retry', 2048, 'archive/2026/12/retry-noise.ogg', '{}', 1, 1, ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	// Make parent directory read-only (0500) so unlink fails with EACCES.
	if err := os.Chmod(subDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(subDir, 0o755) })

	first, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{Categories: []string{db.StorageCategoryMediaOrNoise}})
	if err != nil {
		t.Fatalf("first PruneStorage: %v", err)
	}
	if first.SessionsPruned != 0 || first.FilesDeleted != 0 || first.FilesSkipped != 1 {
		t.Fatalf("first PruneStorage = %+v, want SessionsPruned=0 FilesDeleted=0 FilesSkipped=1", first)
	}

	// File is still on disk -> MUST still appear in storage stats and NOT be marked audio_pruned=1.
	bdBefore, err := svc.GetStorageBreakdown(ctx, archiveDir)
	if err != nil {
		t.Fatalf("GetStorageBreakdown after failed prune: %v", err)
	}
	if bdBefore.TotalFiles != 1 || bdBefore.TotalBytes != 2048 || bdBefore.PrunedSessions != 0 {
		t.Fatalf("storage stats hid undeleted file: %+v", bdBefore)
	}
	if _, err := svc.ResolveSessionAudioAsset(ctx, "s-retry-noise", ""); err != nil {
		t.Fatalf("expected undeleted audio to remain resolvable, got err=%v", err)
	}

	// Restore permissions and retry prune -> MUST now delete the file and mark audio_pruned=1.
	if err := os.Chmod(subDir, 0o755); err != nil {
		t.Fatalf("chmod 0755: %v", err)
	}
	second, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{Categories: []string{db.StorageCategoryMediaOrNoise}})
	if err != nil {
		t.Fatalf("second PruneStorage: %v", err)
	}
	if second.SessionsPruned != 1 || second.FilesDeleted != 1 || second.BytesFreed != 2048 || second.FilesSkipped != 0 {
		t.Fatalf("second PruneStorage = %+v, want SessionsPruned=1 FilesDeleted=1 BytesFreed=2048 FilesSkipped=0", second)
	}
	if _, err := os.Stat(noisePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file removed after retry, stat err=%v", err)
	}
	bdAfter, err := svc.GetStorageBreakdown(ctx, archiveDir)
	if err != nil {
		t.Fatalf("GetStorageBreakdown after retry: %v", err)
	}
	if bdAfter.TotalFiles != 0 || bdAfter.TotalBytes != 0 || bdAfter.PrunedSessions != 1 {
		t.Fatalf("unexpected breakdown after successful retry: %+v", bdAfter)
	}
}

func TestStorageBreakdownCountsPendingAndFailedRawRecordings(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ts := db.FormatTimestamp(now)

	archiveDir := filepath.Join(t.TempDir(), "archive")
	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "raw-queued.ogg"), bytes.Repeat([]byte("Q"), 4096), 0o644); err != nil {
		t.Fatalf("write raw-queued: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "raw-failed.ogg"), bytes.Repeat([]byte("F"), 2048), 0o644); err != nil {
		t.Fatalf("write raw-failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "raw-sliced.ogg"), bytes.Repeat([]byte("S"), 3000), 0o644); err != nil {
		t.Fatalf("write raw-sliced: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec, started_at, ended_at, duration_ms, meta_json, status, episode_count, created_at, updated_at)
		VALUES
			('raw-q', 'sha-rq', 'archive/2026/12/raw-queued.ogg', 4096, 'q.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 600000, '{}', 'queued', 0, ?, ?),
			('raw-f', 'sha-rf', 'archive/2026/12/raw-failed.ogg', 2048, 'f.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 300000, '{}', 'failed', 0, ?, ?),
			('raw-s', 'sha-rs', 'archive/2026/12/raw-sliced.ogg', 3000, 's.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 300000, '{}', 'done', 1, ?, ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed raw_recordings: %v", err)
	}
	// Seed a noise episode pointing to raw-sliced.ogg to verify deduplication (not double-counted and stays prunable).
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('s-from-raw', 'Sliced Noise', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'a-from-raw', 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, raw_recording_id, meta_json, asr_done, correction_done, created_at)
		VALUES ('a-from-raw', 's-from-raw', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-af', 3000, 'archive/2026/12/raw-sliced.ogg', 'raw-s', '{}', 1, 1, ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	bd, err := svc.GetStorageBreakdown(ctx, archiveDir)
	if err != nil {
		t.Fatalf("GetStorageBreakdown: %v", err)
	}
	if bd.TotalFiles != 3 || bd.TotalBytes != 4096+2048+3000 {
		t.Fatalf("unexpected totals: %+v", bd)
	}
	if bd.Categories[db.StorageCategoryNormal].Files != 2 || bd.Categories[db.StorageCategoryNormal].Bytes != 4096+2048 {
		t.Fatalf("normal category should include pending/failed raw_recordings: %+v", bd.Categories[db.StorageCategoryNormal])
	}
	if bd.Categories[db.StorageCategoryMediaOrNoise].Files != 1 || bd.Categories[db.StorageCategoryMediaOrNoise].Bytes != 3000 {
		t.Fatalf("noise category should deduplicate done raw_recording path: %+v", bd.Categories[db.StorageCategoryMediaOrNoise])
	}
}

func TestPruneStorageRejectsOverflowRetentionDays(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	archiveDir := filepath.Join(t.TempDir(), "archive")
	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	recentPath := filepath.Join(subDir, "recent.ogg")
	if err := os.WriteFile(recentPath, bytes.Repeat([]byte("R"), 1024), 0o644); err != nil {
		t.Fatalf("write recent: %v", err)
	}
	ts := db.FormatTimestamp(now.Add(-2 * time.Hour))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('s-recent', 'Recent Noise', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'a-recent', 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at)
		VALUES ('a-recent', 's-recent', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-rec', 1024, 'archive/2026/12/recent.ogg', '{}', 1, 1, ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	// 106752 days would overflow int64 time.Duration nanoseconds into the future; MUST be rejected.
	if _, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{
		Categories:    []string{db.StorageCategoryMediaOrNoise},
		OlderThanDays: 106752,
	}); err == nil {
		t.Fatal("expected PruneStorage to reject older_than_days=106752")
	}
	if _, err := os.Stat(recentPath); err != nil {
		t.Fatalf("recent audio must remain untouched after rejected overflow prune: %v", err)
	}

	// MaxPruneOlderThanDays (36500 = ~100 years) uses AddDate safely and must NOT delete recent 2026 audio.
	res, err := svc.PruneStorage(ctx, archiveDir, PruneStorageInput{
		Categories:    []string{db.StorageCategoryMediaOrNoise},
		OlderThanDays: MaxPruneOlderThanDays,
	})
	if err != nil {
		t.Fatalf("PruneStorage(MaxPruneOlderThanDays): %v", err)
	}
	if res.SessionsPruned != 0 || res.FilesDeleted != 0 {
		t.Fatalf("expected 0 pruned for 100-year retention on recent session, got %+v", res)
	}
	if _, err := os.Stat(recentPath); err != nil {
		t.Fatalf("recent audio was unexpectedly deleted: %v", err)
	}
}
