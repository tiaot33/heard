package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestUpdateSessionAndRenameSpeakerPreserveRawTranscript(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, action_items_json, tags_json, created_at, updated_at)
		VALUES ('s-edit', '旧标题', 'desktop_macos', 'feishu', ?, ?, 60000, 'done', '旧摘要', '[]', '[]', '["旧标签"]', ?, ?)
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
		Title:   new("新会议标题"),
		Tags:    new([]string{"架构", "架构", "  ", "产品"}),
		Summary: new("更新后的会议纪要。"),
		ActionItems: new([]provider.ActionItem{
			{Task: "补充单测", Owner: "张三", Completed: false},
		}),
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
	if len(updated.ActionItems) != 1 || updated.ActionItems[0].Task != "补充单测" {
		t.Fatalf("updated action items = %+v", updated.ActionItems)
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
			VALUES (?, ?, 'backup', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, ?, 10, ?, '{}', ?)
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
