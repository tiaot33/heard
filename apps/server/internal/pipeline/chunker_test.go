package pipeline

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestBuildSemanticChunksBoundsAndUTF8Safety(t *testing.T) {
	sentence := "我们计划在低配单核云服务器上部署纯云端语音记忆服务端，并通过单文件数据库和内存余弦检索实现毫秒级语义查询。"
	// ~52 runes per segment; 16 segments -> ~900+ runes total.
	var segs []db.TranscriptSegment
	for i := range 16 {
		spk := "[我]"
		if i%2 == 1 {
			spk = "spk_0"
		}
		segs = append(segs, db.TranscriptSegment{
			Seq:          i,
			SpeakerLabel: spk,
			StartMs:      int64(i * 4000),
			EndMs:        int64((i + 1) * 4000),
			Text:         sentence,
		})
	}
	// Add a short trailing turn that must never be dropped.
	segs = append(segs, db.TranscriptSegment{
		Seq:          16,
		SpeakerLabel: "spk_1",
		StartMs:      64000,
		EndMs:        65500,
		Text:         "散会。",
	})

	chunks := BuildSemanticChunks("sess-chunk", segs, DefaultMinChunkRunes, DefaultMaxChunkRunes, "2026-12-12T10:00:00.000Z")
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}

	for i, ch := range chunks {
		if ch.ChunkIndex != i {
			t.Errorf("chunk[%d].ChunkIndex = %d", i, ch.ChunkIndex)
		}
		if !utf8.ValidString(ch.Text) {
			t.Errorf("chunk[%d] produced invalid UTF-8", i)
		}
		rc := utf8.RuneCountInString(ch.Text)
		if rc > DefaultMaxChunkRunes {
			t.Errorf("chunk[%d] rune count %d exceeds max %d", i, rc, DefaultMaxChunkRunes)
		}
		// Non-final chunks should stay within [minRunes, maxRunes] for normal segment lengths.
		if i < len(chunks)-1 && rc < DefaultMinChunkRunes {
			t.Errorf("non-final chunk[%d] rune count %d < min %d", i, rc, DefaultMinChunkRunes)
		}
		if ch.EndMs < ch.StartMs {
			t.Errorf("chunk[%d] invalid time range %d..%d", i, ch.StartMs, ch.EndMs)
		}
	}

	lastText := chunks[len(chunks)-1].Text
	if !strings.Contains(lastText, "散会。") {
		t.Fatalf("trailing short turn was dropped; last chunk = %q", lastText)
	}
}

func TestBuildSemanticChunksSplitsOversizedSingleSegment(t *testing.T) {
	// Single Chinese segment > 1200 runes with sentence punctuation.
	unit := "今天我们重点复盘了双轨音频采集在蓝牙耳机切通话模式下的断流恢复策略以及采样率漂移防护细节。"
	bigText := strings.Repeat(unit, 28) // ~1288 runes

	chunks := BuildSemanticChunks("sess-big", []db.TranscriptSegment{{
		Seq:          0,
		SpeakerLabel: "spk_0",
		StartMs:      1000,
		EndMs:        61000,
		Text:         bigText,
	}}, DefaultMinChunkRunes, DefaultMaxChunkRunes, "2026-12-12T10:00:00.000Z")

	if len(chunks) < 3 {
		t.Fatalf("expected >= 3 chunks for oversized segment, got %d", len(chunks))
	}
	for i, ch := range chunks {
		if !utf8.ValidString(ch.Text) {
			t.Fatalf("chunk[%d] invalid UTF-8", i)
		}
		rc := utf8.RuneCountInString(ch.Text)
		if rc > DefaultMaxChunkRunes {
			t.Errorf("chunk[%d] rune count %d > %d", i, rc, DefaultMaxChunkRunes)
		}
		if !strings.HasPrefix(ch.Text, "spk_0: ") {
			t.Errorf("chunk[%d] missing speaker prefix: %q", i, ch.Text[:min(20, len(ch.Text))])
		}
	}
}

func TestFloat32BlobRoundtrip(t *testing.T) {
	in := []float32{0.0, -1.5, 0.1234567, 3.1415927, -42.25, float32(math.Sqrt2)}
	blob := EncodeFloat32Blob(in)
	if len(blob) != len(in)*4 {
		t.Fatalf("len(blob) = %d, want %d", len(blob), len(in)*4)
	}
	out, err := DecodeFloat32Blob(blob)
	if err != nil {
		t.Fatalf("DecodeFloat32Blob: %v", err)
	}
	if len(out) != len(in) {
		t.Fatalf("len(out) = %d, want %d", len(out), len(in))
	}
	for i := range in {
		if out[i] != in[i] {
			t.Errorf("out[%d] = %v, want %v", i, out[i], in[i])
		}
	}

	if _, err := DecodeFloat32Blob([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for non-multiple-of-4 blob")
	}
}

func TestBuildSemanticChunksEnforcesMinRunesOnNonFinalChunks(t *testing.T) {
	// Case A: short 10-rune turn followed by 494-rune turn (combined > 500).
	caseASegs := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", StartMs: 0, EndMs: 1000, Text: "嗯，好的。"},
		{Seq: 1, SpeakerLabel: "spk_0", StartMs: 1000, EndMs: 20000, Text: strings.Repeat("测", 487)},
	}
	chunksA := BuildSemanticChunks("sess-a", caseASegs, DefaultMinChunkRunes, DefaultMaxChunkRunes, "2026-12-12T10:00:00Z")
	if len(chunksA) < 2 {
		t.Fatalf("Case A expected >= 2 chunks, got %d", len(chunksA))
	}
	for i := range len(chunksA) - 1 {
		rc := utf8.RuneCountInString(chunksA[i].Text)
		if rc < DefaultMinChunkRunes || rc > DefaultMaxChunkRunes {
			t.Fatalf("Case A non-final chunk[%d] rune count = %d, want [%d, %d]", i, rc, DefaultMinChunkRunes, DefaultMaxChunkRunes)
		}
	}

	// Case B: 800-rune single segment with early period at rune index 1.
	textB := "好。" + strings.Repeat("中", 797) + "尾"
	chunksB := BuildSemanticChunks("sess-b", []db.TranscriptSegment{{
		Seq:          0,
		SpeakerLabel: "spk_0",
		StartMs:      0,
		EndMs:        30000,
		Text:         textB,
	}}, DefaultMinChunkRunes, DefaultMaxChunkRunes, "2026-12-12T10:00:00Z")
	if len(chunksB) != 2 {
		t.Fatalf("Case B expected 2 chunks, got %d", len(chunksB))
	}
	for i, ch := range chunksB {
		rc := utf8.RuneCountInString(ch.Text)
		if rc < DefaultMinChunkRunes || rc > DefaultMaxChunkRunes {
			t.Fatalf("Case B chunk[%d] rune count = %d, want [%d, %d]", i, rc, DefaultMinChunkRunes, DefaultMaxChunkRunes)
		}
	}
	if !strings.HasSuffix(chunksB[len(chunksB)-1].Text, "尾") {
		t.Fatalf("Case B tail rune lost: %q", chunksB[len(chunksB)-1].Text)
	}
}
