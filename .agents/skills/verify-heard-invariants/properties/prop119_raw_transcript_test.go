package db

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"
	"uuid"
)

func hashRawTranscriptTable(t *testing.T, store *Store, sessionID string) string {
	t.Helper()
	rows, err := store.Reader().QueryContext(t.Context(), `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at
		FROM raw_transcript_segments
		WHERE session_id = ?
		ORDER BY id ASC
	`, sessionID)
	if err != nil {
		t.Fatalf("query raw_transcript_segments for hash: %v", err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var (
			id, startMs, endMs int64
			seq                int
			conf               float64
			sid, aid, spk, ch  string
			txt, wjson, cat    string
		)
		if err := rows.Scan(&id, &sid, &aid, &seq, &spk, &ch, &startMs, &endMs, &txt, &conf, &wjson, &cat); err != nil {
			t.Fatalf("scan raw row for hash: %v", err)
		}
		fmt.Fprintf(h, "%d|%s|%s|%d|%s|%s|%d|%d|%s|%.6f|%s|%s\n", id, sid, aid, seq, spk, ch, startMs, endMs, txt, conf, wjson, cat)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate raw rows for hash: %v", err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeExpectedSummary(raws, actives []TranscriptSegment) RefinementSummary {
	byRaw := make(map[int64][]TranscriptSegment, len(raws))
	for _, a := range actives {
		if a.SourceRawID > 0 {
			byRaw[a.SourceRawID] = append(byRaw[a.SourceRawID], a)
		}
	}
	var sum RefinementSummary
	for _, r := range raws {
		ch := byRaw[r.ID]
		if len(ch) == 0 {
			sum.Dropped++
			continue
		}
		if len(ch) >= 2 || ch[0].RefinementKind == RefinementKindSplit || ch[0].RefinementKind == RefinementKindManualSplit {
			sum.SplitSources++
			sum.SplitSegments += len(ch)
			for _, c := range ch {
				if c.SpeakerLabel != r.SpeakerLabel {
					sum.SpeakerFixed++
				}
			}
			continue
		}
		if ch[0].EffectiveText() != r.Text {
			sum.Rewritten++
		}
		if ch[0].SpeakerLabel != r.SpeakerLabel {
			sum.SpeakerFixed++
		}
	}
	return sum
}

// Property 119B: raw_transcript_segments immutability, dual-track checkpoint non-freeze,
// atomic active-layer replacement semantics, FTS5 integrity, deterministic refinement summary,
// and lossless RestoreSessionRawTranscript across randomized multi-asset trials.
func TestProp119RawImmutabilityAtomicReplaceAndRestore(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "prop119.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	rng := rand.New(rand.NewPCG(11902, 2026))
	baseTime := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	for trial := range 25 {
		now := baseTime.Add(time.Duration(trial) * time.Minute)
		nowStr := FormatTimestamp(now)

		// Seed a session with 1 or 2 primary assets.
		nAssets := rng.IntN(2) + 1
		sessID := uuid.NewV7().String()
		assetIDs := make([]string, nAssets)
		jobIDs := make([]string, nAssets)
		for i := range nAssets {
			assetIDs[i] = uuid.NewV7().String()
			jobIDs[i] = uuid.NewV7().String()
		}

		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, 'prop119', 'desktop_macos', ?, ?, 60000, ?, 'queued', ?, ?)
		`, sessID, nowStr, nowStr, assetIDs[0], nowStr, nowStr); err != nil {
			t.Fatalf("trial %d insert session: %v", trial, err)
		}
		for i := range nAssets {
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO audio_assets (
					id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
					started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at
				) VALUES (?, ?, ?, 1, 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 30000, ?, 1024, 'archive/p.wav', '{}', ?)
			`, assetIDs[i], sessID, i, nowStr, nowStr, uuid.NewV7().String(), nowStr); err != nil {
				t.Fatalf("trial %d insert asset %d: %v", trial, i, err)
			}
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
				VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
			`, jobIDs[i], sessID, assetIDs[i], nowStr, nowStr); err != nil {
				t.Fatalf("trial %d insert job %d: %v", trial, i, err)
			}
		}

		claimedJobs := make([]Job, nAssets)
		for i := range nAssets {
			j, ok, err := store.ClaimNextJob(ctx, now, 10*time.Minute)
			if err != nil || !ok {
				t.Fatalf("trial %d claim job %d = (%+v, %v, %v)", trial, i, j, ok, err)
			}
			claimedJobs[i] = j
		}

		// Finalize each asset using one of the 3 ASR finalization entry points.
		for i, j := range claimedJobs {
			nSegs := rng.IntN(4) + 2
			leftSegs := make([]TranscriptSegment, 0, nSegs)
			rightSegs := make([]TranscriptSegment, 0, nSegs)
			for si := range nSegs {
				st := int64(i*2000 + si*3000 + rng.IntN(500))
				en := st + int64(1000+rng.IntN(1000))
				txt := fmt.Sprintf("原始词组%d_%d_%d", trial, i, si)
				wJSON := fmt.Sprintf(`[{"text":"%s","start_ms":%d,"end_ms":%d}]`, txt, st, en)
				if si%2 == 0 {
					leftSegs = append(leftSegs, TranscriptSegment{
						Seq: si, SpeakerLabel: SelfSpeakerLabel, Channel: "left",
						StartMs: st, EndMs: en, Text: txt, Confidence: 0.9, WordsJSON: wJSON, CreatedAt: nowStr,
					})
				} else {
					rightSegs = append(rightSegs, TranscriptSegment{
						Seq: si, SpeakerLabel: fmt.Sprintf("spk_%d", si%2), Channel: "right",
						StartMs: st, EndMs: en, Text: txt, Confidence: 0.9, WordsJSON: wJSON, CreatedAt: nowStr,
					})
				}
			}

			switch (trial + i) % 3 {
			case 0:
				all := append(leftSegs, rightSegs...)
				if _, err := store.SaveAssetTranscript(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, all, now); err != nil {
					t.Fatalf("trial %d SaveAssetTranscript: %v", trial, err)
				}
			case 1:
				if _, err := store.SaveAssetTrackTranscript(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, "left", leftSegs, false, now); err != nil {
					t.Fatalf("trial %d SaveAssetTrackTranscript(false): %v", trial, err)
				}
				// Intermediate checkpoint MUST NOT freeze raw_transcript_segments.
				if rawMid, err := store.ListRawAssetTranscriptSegments(ctx, sessID, j.AssetID); err != nil || len(rawMid) != 0 {
					t.Fatalf("trial %d markASRDone=false froze raw: %+v err=%v", trial, rawMid, err)
				}
				if _, err := store.SaveAssetTrackTranscript(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, "right", rightSegs, true, now); err != nil {
					t.Fatalf("trial %d SaveAssetTrackTranscript(true): %v", trial, err)
				}
			case 2:
				if _, err := store.SaveAssetTrackTranscript(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, "left", leftSegs, false, now); err != nil {
					t.Fatalf("trial %d SaveAssetTrackTranscript left false: %v", trial, err)
				}
				if _, err := store.SaveAssetTrackTranscript(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, "right", rightSegs, false, now); err != nil {
					t.Fatalf("trial %d SaveAssetTrackTranscript right false: %v", trial, err)
				}
				if rawMid, err := store.ListRawAssetTranscriptSegments(ctx, sessID, j.AssetID); err != nil || len(rawMid) != 0 {
					t.Fatalf("trial %d dual checkpoints froze raw before finalize: %+v err=%v", trial, rawMid, err)
				}
				if _, err := store.FinalizeAssetTracksDone(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, now); err != nil {
					t.Fatalf("trial %d FinalizeAssetTracksDone: %v", trial, err)
				}
			}
		}

		// Freeze cryptographic digest of immutable raw_transcript_segments.
		rawHashBefore := hashRawTranscriptTable(t, store, sessID)
		allRaws, err := store.ListRawSessionTranscriptSegments(ctx, sessID)
		if err != nil || len(allRaws) == 0 {
			t.Fatalf("trial %d ListRawSessionTranscriptSegments = (%d, %v)", trial, len(allRaws), err)
		}

		// Run 2 rounds of randomized atomic replacements on each asset.
		for round := range 2 {
			for _, j := range claimedJobs {
				assetRaws, err := store.ListRawAssetTranscriptSegments(ctx, sessID, j.AssetID)
				if err != nil {
					t.Fatalf("trial %d list asset raws: %v", trial, err)
				}
				var nextSegs []TranscriptSegment
				for _, r := range assetRaws {
					op := rng.IntN(7)
					switch op {
					case 0: // unchanged
						nextSegs = append(nextSegs, TranscriptSegment{
							Seq: r.Seq, SpeakerLabel: r.SpeakerLabel, Channel: r.Channel,
							StartMs: r.StartMs, EndMs: r.EndMs, Text: r.Text, WordsJSON: r.WordsJSON,
							SourceRawID: r.ID, CreatedAt: r.CreatedAt,
						})
					case 1: // rewrite
						nextSegs = append(nextSegs, TranscriptSegment{
							Seq: r.Seq, SpeakerLabel: r.SpeakerLabel, Channel: r.Channel,
							StartMs: r.StartMs, EndMs: r.EndMs, Text: r.Text,
							CorrectedText: fmt.Sprintf("重写%d_%d_%d", trial, round, r.ID),
							SourceRawID:   r.ID, RefinementKind: RefinementKindRewrite, CreatedAt: r.CreatedAt,
						})
					case 2: // rewrite_speaker
						nextSegs = append(nextSegs, TranscriptSegment{
							Seq: r.Seq, SpeakerLabel: "spk_9", Channel: r.Channel,
							StartMs: r.StartMs, EndMs: r.EndMs, Text: r.Text,
							CorrectedText: fmt.Sprintf("重写换人%d_%d_%d", trial, round, r.ID),
							SourceRawID:   r.ID, RefinementKind: RefinementKindRewriteSpeaker, CreatedAt: r.CreatedAt,
						})
					case 3: // speaker_fixed / manual_speaker
						kind := RefinementKindSpeakerFixed
						if rng.IntN(2) == 0 {
							kind = RefinementKindManualSpeaker
						}
						nextSegs = append(nextSegs, TranscriptSegment{
							Seq: r.Seq, SpeakerLabel: "spk_8", Channel: r.Channel,
							StartMs: r.StartMs, EndMs: r.EndMs, Text: r.Text,
							SourceRawID: r.ID, RefinementKind: kind, CreatedAt: r.CreatedAt,
						})
					case 4: // split / manual_split
						kind := RefinementKindSplit
						if rng.IntN(2) == 0 {
							kind = RefinementKindManualSplit
						}
						mid := r.StartMs + max(int64(1), (r.EndMs-r.StartMs)/2)
						nextSegs = append(nextSegs,
							TranscriptSegment{
								Seq: r.Seq, SpeakerLabel: r.SpeakerLabel, Channel: r.Channel,
								StartMs: r.StartMs, EndMs: mid,
								Text:          fmt.Sprintf("拆前%d_%d", round, r.ID),
								CorrectedText: "must-be-cleared",
								SourceRawID:   r.ID, RefinementKind: kind, CreatedAt: r.CreatedAt,
							},
							TranscriptSegment{
								Seq: r.Seq, SpeakerLabel: "spk_7", Channel: r.Channel,
								StartMs: mid, EndMs: r.EndMs,
								Text:        fmt.Sprintf("拆后%d_%d", round, r.ID),
								SourceRawID: r.ID, RefinementKind: kind, CreatedAt: r.CreatedAt,
							},
						)
					case 5: // drop (omit from nextSegs)
					case 6: // unchanged with manual_edited=true
						nextSegs = append(nextSegs, TranscriptSegment{
							Seq: r.Seq, SpeakerLabel: r.SpeakerLabel, Channel: r.Channel,
							StartMs: r.StartMs, EndMs: r.EndMs, Text: r.Text,
							CorrectedText: fmt.Sprintf("手改%d_%d", round, r.ID),
							SourceRawID:   r.ID, ManualEdited: true, CreatedAt: r.CreatedAt,
						})
					}
				}

				markDone := round == 1
				snap, err := store.ReplaceAssetRefinedSegments(ctx, j.ID, j.LeaseToken, sessID, j.AssetID, nextSegs, markDone, now.Add(time.Second))
				if err != nil {
					t.Fatalf("trial %d round %d ReplaceAssetRefinedSegments: %v", trial, round, err)
				}

				// Invariant A: raw_transcript_segments is byte-for-byte immutable.
				if gotHash := hashRawTranscriptTable(t, store, sessID); gotHash != rawHashBefore {
					t.Fatalf("trial %d round %d: raw_transcript_segments MUTATED!", trial, round)
				}

				// Invariant B: audio_assets.correction_done matches markDone.
				aAfter, err := store.GetAudioAsset(ctx, j.AssetID)
				if err != nil || aAfter.CorrectionDone != markDone {
					t.Fatalf("trial %d round %d: correction_done=%v want %v (err=%v)", trial, round, aAfter.CorrectionDone, markDone, err)
				}

				// Invariant C: contiguous seq 0..N-1, non-zero source_raw_id provenance, & field semantics.
				for si, s := range snap.Segments {
					if s.Seq != si {
						t.Fatalf("trial %d round %d: non-contiguous seq at %d: %+v", trial, round, si, s)
					}
					if s.SourceRawID <= 0 {
						t.Fatalf("trial %d round %d: missing source_raw_id at %d: %+v", trial, round, si, s)
					}
					if (s.RefinementKind == RefinementKindSplit || s.RefinementKind == RefinementKindManualSplit) && s.CorrectedText != "" {
						t.Fatalf("trial %d round %d: split segment has non-empty CorrectedText: %+v", trial, round, s)
					}
					if (s.RefinementKind == RefinementKindManualSpeaker || s.RefinementKind == RefinementKindManualSplit) && !s.ManualEdited {
						t.Fatalf("trial %d round %d: manual refinement kind missing manual_edited=true: %+v", trial, round, s)
					}
				}

				// Invariant D: refinement_summary_json matches exact deterministic formula.
				var gotSum RefinementSummary
				if err := json.Unmarshal([]byte(snap.Session.RefinementSummaryJSON), &gotSum); err != nil {
					t.Fatalf("trial %d round %d: unmarshal refinement_summary_json %q: %v", trial, round, snap.Session.RefinementSummaryJSON, err)
				}
				wantSum := computeExpectedSummary(allRaws, snap.Segments)
				if gotSum != wantSum {
					t.Fatalf("trial %d round %d: refinement summary mismatch got=%+v want=%+v", trial, round, gotSum, wantSum)
				}

				// Invariant E: FTS5 integrity check passes.
				if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts, rank) VALUES('integrity-check', 1)`); err != nil {
					t.Fatalf("trial %d round %d: FTS5 integrity-check failed: %v", trial, round, err)
				}
			}
		}

		// Restore raw transcript and verify 100% lossless round-trip.
		if _, err := store.RestoreSessionRawTranscript(ctx, sessID, nil, now.Add(5*time.Second)); err != nil {
			t.Fatalf("trial %d RestoreSessionRawTranscript: %v", trial, err)
		}
		if gotHash := hashRawTranscriptTable(t, store, sessID); gotHash != rawHashBefore {
			t.Fatalf("trial %d: raw_transcript_segments mutated during restore!", trial)
		}
		restored, err := store.ListTranscriptSegmentsWithWords(ctx, sessID)
		if err != nil {
			t.Fatalf("trial %d list restored: %v", trial, err)
		}
		if len(restored) != len(allRaws) {
			t.Fatalf("trial %d restored len=%d want %d", trial, len(restored), len(allRaws))
		}
		for i, r := range allRaws {
			a := restored[i]
			if a.Seq != i || a.SourceRawID != r.ID || a.Text != r.Text || a.SpeakerLabel != r.SpeakerLabel ||
				a.Channel != r.Channel || a.StartMs != r.StartMs || a.EndMs != r.EndMs || a.WordsJSON != r.WordsJSON ||
				a.CorrectedText != "" || a.RefinementKind != "" || a.ManualEdited {
				t.Fatalf("trial %d restored[%d] mismatch:\n got =%+v\n want=%+v", trial, i, a, r)
			}
		}
		sessAfter, err := store.GetSession(ctx, sessID)
		if err != nil || sessAfter.RefinementSummaryJSON != "" {
			t.Fatalf("trial %d refinement_summary_json after restore = %q err=%v", trial, sessAfter.RefinementSummaryJSON, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts, rank) VALUES('integrity-check', 1)`); err != nil {
			t.Fatalf("trial %d post-restore FTS5 integrity-check failed: %v", trial, err)
		}

		// Settle jobs so next trial claims only its own fresh jobs.
		for _, j := range claimedJobs {
			if err := store.CompleteAssetASROnly(ctx, j.ID, j.LeaseToken, sessID, now.Add(6*time.Second)); err != nil {
				t.Fatalf("trial %d settle job %s: %v", trial, j.ID, err)
			}
		}
	}
}
