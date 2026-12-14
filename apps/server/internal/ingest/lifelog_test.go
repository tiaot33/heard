package ingest

import (
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestContinuousLongMonoRoutesToRawRecordingAndDeduplicates(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(1, 16000, 1000, 0x77)
	hash := sha256Hex(wav)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-13T09:00:00Z",
		EndedAt:       "2026-12-13T18:00:00Z",
		DurationMs:    new(int64(9 * 3600 * 1000)),
		SHA256:        hash,
		TitleHint:     "全天录音",
	}

	staged1, err := svc.StageStream(bytes.NewReader(wav), "bean-day.wav")
	if err != nil {
		t.Fatalf("StageStream: %v", err)
	}
	defer staged1.Cleanup()

	res1, err := svc.IngestStagedWithOptions(ctx, meta, staged1, IngestOptions{
		PullSyncSource:     "plaud",
		PullSyncExternalID: "plaud-day-1",
	})
	if err != nil {
		t.Fatalf("IngestStagedWithOptions: %v", err)
	}
	if res1.Role != "raw" || res1.RawRecordingID == "" || res1.AssetID != "" || res1.SessionID != "" || res1.Deduplicated || res1.JobID == "" {
		t.Fatalf("unexpected raw ingest result: %+v", res1)
	}

	psItem, found, err := store.GetPullSyncItem(ctx, "plaud", "plaud-day-1")
	if err != nil || !found || psItem.RawRecordingID != res1.RawRecordingID || psItem.AssetID != "" {
		t.Fatalf("GetPullSyncItem = (%+v, %v, %v), want raw_recording_id=%s asset_id=''", psItem, found, err, res1.RawRecordingID)
	}

	intact, err := svc.IsRawRecordingArchiveIntact(ctx, res1.RawRecordingID)
	if err != nil || !intact {
		t.Fatalf("IsRawRecordingArchiveIntact = (%v, %v), want (true, nil)", intact, err)
	}
	intactItem, err := svc.IsPullSyncItemArchiveIntact(ctx, psItem)
	if err != nil || !intactItem {
		t.Fatalf("IsPullSyncItemArchiveIntact = (%v, %v), want (true, nil)", intactItem, err)
	}

	job, err := store.GetJob(ctx, res1.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.JobType != "slice" || job.RawRecordingID != res1.RawRecordingID || job.SessionID != "" {
		t.Fatalf("unexpected slice job: %+v", job)
	}

	archivePath := filepath.Join(dataDir, "archive", "2026", "12", hash+".wav")
	if err := os.Remove(archivePath); err != nil {
		t.Fatalf("remove archive: %v", err)
	}
	res2, err := svc.IngestStream(ctx, meta, "bean-day.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("re-ingest heal: %v", err)
	}
	if !res2.Deduplicated || res2.RawRecordingID != res1.RawRecordingID || res2.AssetID != "" || res2.JobID != res1.JobID {
		t.Fatalf("unexpected dedup result: %+v", res2)
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("expected archive healed: %v", err)
	}
}

func TestNonSlicedLongMonoDoesNotAbsorbDistinctDualTrackMeetings(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := NewService(
		store,
		filepath.Join(dataDir, "archive"),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithContinuousAudio(ContinuousAudioConfig{Enabled: false, MinDuration: 20 * time.Minute}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	d1WAV := makeTestWAV(2, 16000, 1000, 0x11)
	d2WAV := makeTestWAV(2, 16000, 1000, 0x12)
	dayWAV := makeTestWAV(1, 16000, 1000, 0x13)

	d1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", SourceApp: "feishu",
		ChannelLayout: "dual_me_remote", Codec: "wav",
		StartedAt: "2026-12-13T10:00:00Z", EndedAt: "2026-12-13T11:00:00Z", DurationMs: new(int64(3600000)),
		SHA256: sha256Hex(d1WAV),
	}, "d1.wav", bytes.NewReader(d1WAV))
	if err != nil {
		t.Fatalf("ingest d1: %v", err)
	}
	d2, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", SourceApp: "zoom",
		ChannelLayout: "dual_me_remote", Codec: "wav",
		StartedAt: "2026-12-13T14:00:00Z", EndedAt: "2026-12-13T15:00:00Z", DurationMs: new(int64(3600000)),
		SHA256: sha256Hex(d2WAV),
	}, "d2.wav", bytes.NewReader(d2WAV))
	if err != nil {
		t.Fatalf("ingest d2: %v", err)
	}

	dayRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "offline_bean",
		ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-13T09:00:00Z", EndedAt: "2026-12-13T18:00:00Z", DurationMs: new(int64(9 * 3600 * 1000)),
		SHA256: sha256Hex(dayWAV),
	}, "day.wav", bytes.NewReader(dayWAV))
	if err != nil {
		t.Fatalf("ingest day: %v", err)
	}

	if dayRes.SessionID == d1.SessionID || dayRes.SessionID == d2.SessionID {
		t.Fatalf("long mono absorbed dual session! day=%s d1=%s d2=%s", dayRes.SessionID, d1.SessionID, d2.SessionID)
	}
	var sessionCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 3 {
		t.Fatalf("sessionCount = %d, want 3 (2 untouched dual + 1 mono)", sessionCount)
	}

	s1, _ := store.GetSession(ctx, d1.SessionID)
	s2, _ := store.GetSession(ctx, d2.SessionID)
	sDay, _ := store.GetSession(ctx, dayRes.SessionID)
	if s1.Kind != db.SessionKindMeeting || s2.Kind != db.SessionKindMeeting || sDay.Kind != db.SessionKindConversation {
		t.Fatalf("unexpected initial kinds: d1=%q d2=%q day=%q", s1.Kind, s2.Kind, sDay.Kind)
	}
}

func TestReverseArrivalBeanThenDesktopChunkedPartialStraddleAndDistinctMeetings(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	dayStart := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	beanWAV := makeTestWAV(1, 16000, 1000, 0x55)
	beanRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "offline_bean",
		SourceApp:     "plaud",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     dayStart.Format(time.RFC3339),
		EndedAt:       dayStart.Add(9 * time.Hour).Format(time.RFC3339),
		DurationMs:    new(int64(9 * 3600 * 1000)),
		SHA256:        sha256Hex(beanWAV),
	}, "bean-day.wav", bytes.NewReader(beanWAV))
	if err != nil {
		t.Fatalf("ingest bean: %v", err)
	}

	sliceJob, ok, err := store.ClaimNextSliceJob(ctx, dayStart.Add(time.Second), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextSliceJob = (%v, %v)", ok, err)
	}

	makeEp := func(startMin, endMin int64) db.SlicedEpisodeInsert {
		offS := startMin * 60_000
		offE := endMin * 60_000
		dur := offE - offS
		sm, _ := json.Marshal([]db.SpeechSpanMap{{OrigStartMs: 0, OrigEndMs: dur, ClipStartMs: 0, ClipEndMs: dur}})
		as, _ := json.Marshal([]db.SpeechSegment{{StartMs: offS, EndMs: offE}})
		return db.SlicedEpisodeInsert{
			Kind:            db.SessionKindConversation,
			StartedAt:       dayStart.Add(time.Duration(offS) * time.Millisecond).Format(time.RFC3339Nano),
			EndedAt:         dayStart.Add(time.Duration(offE) * time.Millisecond).Format(time.RFC3339Nano),
			DurationMs:      dur,
			SourceOffsetMs:  offS,
			SourceEndMs:     offE,
			SpeechMapJSON:   string(sm),
			ActiveSpansJSON: string(as),
		}
	}

	if err := store.CompleteSliceJob(ctx, db.SliceCompletion{
		JobID:          sliceJob.ID,
		LeaseToken:     sliceJob.LeaseToken,
		RawRecordingID: beanRes.RawRecordingID,
		Episodes: []db.SlicedEpisodeInsert{
			makeEp(65, 105),
			makeEp(110, 145),
			makeEp(285, 375),
		},
		Now: dayStart.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob: %v", err)
	}

	var desk1SessionID string
	for chunk := range 60 {
		chStart := dayStart.Add(time.Duration(60+chunk) * time.Minute)
		chEnd := chStart.Add(time.Minute)
		wav := makeTestWAV(2, 16000, 200, byte(0x10+chunk))
		r, err := svc.IngestStream(ctx, Meta{
			SchemaVersion:   SchemaVersion,
			SessionClientID: "desk-morning",
			ChunkIndex:      new(chunk),
			IsFinalChunk:    new(chunk == 59),
			SourceType:      "desktop_macos",
			SourceApp:       "feishu",
			ChannelLayout:   "dual_me_remote",
			Codec:           "wav",
			StartedAt:       chStart.Format(time.RFC3339),
			EndedAt:         chEnd.Format(time.RFC3339),
			DurationMs:      new(int64(60_000)),
			SHA256:          sha256Hex(wav),
		}, fmt.Sprintf("m-%02d.wav", chunk), bytes.NewReader(wav))
		if err != nil {
			t.Fatalf("ingest morning chunk %d: %v", chunk, err)
		}
		if desk1SessionID == "" {
			desk1SessionID = r.SessionID
		} else if r.SessionID != desk1SessionID {
			t.Fatalf("chunk %d session=%s want %s", chunk, r.SessionID, desk1SessionID)
		}
	}

	desk1, err := store.GetSession(ctx, desk1SessionID)
	if err != nil {
		t.Fatalf("GetSession desk1: %v", err)
	}
	if desk1.StartedAt != dayStart.Add(60*time.Minute).Format(time.RFC3339Nano) ||
		desk1.EndedAt != dayStart.Add(120*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("desk1 window shifted: [%s, %s]", desk1.StartedAt, desk1.EndedAt)
	}

	desk2WAV := makeTestWAV(2, 16000, 200, 0xee)
	desk2Res, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "desk-afternoon",
		SourceType:      "desktop_macos",
		SourceApp:       "zoom",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       dayStart.Add(300 * time.Minute).Format(time.RFC3339),
		EndedAt:         dayStart.Add(360 * time.Minute).Format(time.RFC3339),
		DurationMs:      new(int64(3600_000)),
		SHA256:          sha256Hex(desk2WAV),
	}, "afternoon.wav", bytes.NewReader(desk2WAV))
	if err != nil {
		t.Fatalf("ingest afternoon desktop: %v", err)
	}
	if desk2Res.SessionID == desk1SessionID {
		t.Fatalf("distinct desktop sessions were bridged into %s", desk1SessionID)
	}

	rows, err := store.Reader().QueryContext(ctx, `
		SELECT a.source_offset_ms, a.source_end_ms
		FROM audio_assets a
		WHERE a.raw_recording_id = ? AND a.role = 'primary'
		ORDER BY a.source_offset_ms ASC
	`, beanRes.RawRecordingID)
	if err != nil {
		t.Fatalf("query remaining sliced assets: %v", err)
	}
	var remWindows [][2]int64
	for rows.Next() {
		var s, e int64
		_ = rows.Scan(&s, &e)
		remWindows = append(remWindows, [2]int64{s, e})
	}
	_ = rows.Close()

	wantRem := [][2]int64{
		{120 * 60_000, 145 * 60_000},
		{285 * 60_000, 300 * 60_000},
		{360 * 60_000, 375 * 60_000},
	}
	if len(remWindows) != len(wantRem) {
		t.Fatalf("remaining sliced episodes = %v, want %v", remWindows, wantRem)
	}
	for i := range wantRem {
		if remWindows[i] != wantRem[i] {
			t.Fatalf("remaining[%d] = %v, want %v", i, remWindows[i], wantRem[i])
		}
	}

	desk1Assets, err := store.ListSessionAudioAssets(ctx, desk1SessionID)
	if err != nil {
		t.Fatalf("ListSessionAudioAssets desk1: %v", err)
	}
	var desk1Backups [][2]int64
	for _, a := range desk1Assets {
		if a.Role == "backup" && a.RawRecordingID == beanRes.RawRecordingID {
			desk1Backups = append(desk1Backups, [2]int64{a.SourceOffsetMs, a.SourceEndMs})
		}
	}
	wantDesk1Backups := [][2]int64{
		{65 * 60_000, 105 * 60_000},
		{110 * 60_000, 120 * 60_000},
	}
	if len(desk1Backups) != len(wantDesk1Backups) || desk1Backups[0] != wantDesk1Backups[0] || desk1Backups[1] != wantDesk1Backups[1] {
		t.Fatalf("desk1 backups = %v, want %v", desk1Backups, wantDesk1Backups)
	}

	desk2Assets, err := store.ListSessionAudioAssets(ctx, desk2Res.SessionID)
	if err != nil {
		t.Fatalf("ListSessionAudioAssets desk2: %v", err)
	}
	var desk2Backups [][2]int64
	for _, a := range desk2Assets {
		if a.Role == "backup" && a.RawRecordingID == beanRes.RawRecordingID {
			desk2Backups = append(desk2Backups, [2]int64{a.SourceOffsetMs, a.SourceEndMs})
		}
	}
	if len(desk2Backups) != 1 || desk2Backups[0] != [2]int64{300 * 60_000, 360 * 60_000} {
		t.Fatalf("desk2 backups = %v, want [[18000000 21600000]]", desk2Backups)
	}
}

func TestNonSlicedLongMonoDoesNotAbsorbShortPhoneMemo(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := NewService(
		store,
		filepath.Join(dataDir, "archive"),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithContinuousAudio(ContinuousAudioConfig{Enabled: false, MinDuration: 20 * time.Minute}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	memoWAV := makeTestWAV(1, 16000, 1000, 0x31)
	dayWAV := makeTestWAV(1, 16000, 1000, 0x32)
	memo2WAV := makeTestWAV(1, 16000, 1000, 0x33)

	m1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "phone_memo",
		ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-13T10:00:00Z", EndedAt: "2026-12-13T10:02:00Z", DurationMs: new(int64(120_000)),
		SHA256: sha256Hex(memoWAV),
	}, "m1.wav", bytes.NewReader(memoWAV))
	if err != nil {
		t.Fatalf("ingest m1: %v", err)
	}

	dayRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "offline_bean", SourceApp: "plaud",
		ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-13T09:00:00Z", EndedAt: "2026-12-13T18:00:00Z", DurationMs: new(int64(9 * 3600_000)),
		SHA256: sha256Hex(dayWAV),
	}, "day.wav", bytes.NewReader(dayWAV))
	if err != nil {
		t.Fatalf("ingest day: %v", err)
	}

	m2, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "phone_memo",
		ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-13T15:00:00Z", EndedAt: "2026-12-13T15:02:00Z", DurationMs: new(int64(120_000)),
		SHA256: sha256Hex(memo2WAV),
	}, "m2.wav", bytes.NewReader(memo2WAV))
	if err != nil {
		t.Fatalf("ingest m2: %v", err)
	}

	if dayRes.SessionID == m1.SessionID || m2.SessionID == dayRes.SessionID || m2.Role != "primary" || dayRes.Role != "primary" {
		t.Fatalf("unexpected merge between 9h mono and 2m phone memos: m1=%+v day=%+v m2=%+v", m1, dayRes, m2)
	}
	daySess, _ := store.GetSession(ctx, dayRes.SessionID)
	if daySess.Kind != db.SessionKindConversation {
		t.Fatalf("plaud offline_bean kind = %q, want conversation", daySess.Kind)
	}
}

func TestShouldRouteContinuousRawPolicy(t *testing.T) {
	_, svc, _ := newTestEnv(t)
	longDur := (30 * time.Minute).Milliseconds()

	cases := []struct {
		name string
		meta Meta
		dur  int64
		want bool
	}{
		{name: "offline_bean mono", meta: Meta{SourceType: "offline_bean", ChannelLayout: "mono_mixed"}, dur: longDur, want: true},
		{name: "phone_memo stereo", meta: Meta{SourceType: "phone_memo", ChannelLayout: "stereo_mixed"}, dur: longDur, want: true},
		{name: "manual_import mono", meta: Meta{SourceType: "manual_import", ChannelLayout: "mono_mixed"}, dur: longDur, want: true},
		{name: "desktop_macos mono excluded", meta: Meta{SourceType: "desktop_macos", ChannelLayout: "mono_mixed"}, dur: longDur, want: false},
		{name: "desktop_windows mono excluded", meta: Meta{SourceType: "desktop_windows", ChannelLayout: "mono_mixed"}, dur: longDur, want: false},
		{name: "phone_call mono excluded", meta: Meta{SourceType: "phone_call", ChannelLayout: "mono_mixed"}, dur: longDur, want: false},
		{name: "dual_me_remote guard", meta: Meta{SourceType: "offline_bean", ChannelLayout: "dual_me_remote"}, dur: longDur, want: false},
		{name: "session_client_id guard", meta: Meta{SourceType: "offline_bean", ChannelLayout: "mono_mixed", SessionClientID: "cli-1"}, dur: longDur, want: false},
		{name: "below min duration", meta: Meta{SourceType: "offline_bean", ChannelLayout: "mono_mixed"}, dur: (10 * time.Minute).Milliseconds(), want: false},
	}

	for _, tc := range cases {
		if got := svc.shouldRouteContinuousRaw(tc.meta, tc.dur); got != tc.want {
			t.Errorf("%s: shouldRouteContinuousRaw = %v, want %v", tc.name, got, tc.want)
		}
	}
}
