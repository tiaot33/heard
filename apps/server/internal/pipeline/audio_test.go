package pipeline

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func synthesizeStereoToneWAV(t *testing.T, dstPath string, sampleRate int, durationSec float64, leftHz, rightHz float64) {
	t.Helper()
	numSamples := int(float64(sampleRate) * durationSec)
	const (
		channels      = 2
		bitsPerSample = 16
	)
	dataSize := numSamples * channels * (bitsPerSample / 8)
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))

	// RIFF/WAVE header
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*channels*(bitsPerSample/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels*(bitsPerSample/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))

	for i := range numSamples {
		ts := float64(i) / float64(sampleRate)
		l := int16(12000 * math.Sin(2*math.Pi*leftHz*ts))
		r := int16(12000 * math.Sin(2*math.Pi*rightHz*ts))
		_ = binary.Write(buf, binary.LittleEndian, l)
		_ = binary.Write(buf, binary.LittleEndian, r)
	}

	if err := os.WriteFile(dstPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write synthesized wav: %v", err)
	}
}

func TestSplitDualTrackWAVRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	stereoPath := filepath.Join(tmpDir, "dual.wav")
	// Left = 440Hz tone, Right = silence (0Hz) so we can verify channel separation cleanly.
	synthesizeStereoToneWAV(t, stereoPath, 48000, 1.5, 440, 0)

	outDir := filepath.Join(tmpDir, "split")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outDir: %v", err)
	}

	leftPath, rightPath, err := SplitDualTrackWAV(ctx, "ffmpeg", stereoPath, outDir)
	if err != nil {
		t.Fatalf("SplitDualTrackWAV: %v", err)
	}

	leftProbe, err := ingest.ProbeAudio(ctx, leftPath)
	if err != nil {
		t.Fatalf("probe left: %v", err)
	}
	rightProbe, err := ingest.ProbeAudio(ctx, rightPath)
	if err != nil {
		t.Fatalf("probe right: %v", err)
	}

	for name, p := range map[string]ingest.AudioProbe{"left": leftProbe, "right": rightProbe} {
		if p.Channels != 1 || p.SampleRateHz != 16000 {
			t.Errorf("%s probe = %+v, want 1ch 16000Hz", name, p)
		}
		if p.DurationMs < 1400 || p.DurationMs > 1600 {
			t.Errorf("%s duration = %dms, want ~1500ms", name, p.DurationMs)
		}
	}

	leftRaw, _ := os.ReadFile(leftPath)
	rightRaw, _ := os.ReadFile(rightPath)
	if bytes.Equal(leftRaw[44:], rightRaw[44:]) {
		t.Fatal("expected distinct PCM payloads for left tone vs right silence")
	}
}

func TestResolveArchivedAudioPathPreventsTraversal(t *testing.T) {
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	archiveFile := filepath.Join(dataDir, "archive", "2026", "12", "sample.wav")
	if err := os.MkdirAll(filepath.Dir(archiveFile), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if err := os.WriteFile(archiveFile, []byte("RIFFdata"), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	outsideFile := filepath.Join(rootDir, "secret.wav")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	dbFile := filepath.Join(dataDir, "heard.db")
	if err := os.WriteFile(dbFile, []byte("SQLite format 3"), 0o644); err != nil {
		t.Fatalf("write dbFile: %v", err)
	}
	inboxFile := filepath.Join(dataDir, "inbox", "fixture.wav")
	if err := os.MkdirAll(filepath.Dir(inboxFile), 0o755); err != nil {
		t.Fatalf("mkdir inbox: %v", err)
	}
	if err := os.WriteFile(inboxFile, []byte("RIFFinbox"), 0o644); err != nil {
		t.Fatalf("write inboxFile: %v", err)
	}
	escapeLink := filepath.Join(dataDir, "archive", "escape.wav")
	_ = os.Symlink(outsideFile, escapeLink)
	dbLink := filepath.Join(dataDir, "archive", "dblink.wav")
	_ = os.Symlink(dbFile, dbLink)

	got, err := ResolveArchivedAudioPath(dataDir, "archive/2026/12/sample.wav")
	if err != nil {
		t.Fatalf("valid storage path failed: %v", err)
	}
	if got != archiveFile {
		t.Fatalf("resolved = %q, want %q", got, archiveFile)
	}

	for _, bad := range []string{
		"",
		"../secret.wav",
		"archive/../../../secret.wav",
		"archive/../heard.db",
		"heard.db",
		"inbox/fixture.wav",
		"archive/dblink.wav",
		"archive/",
		"/etc/passwd",
		`archive\2026\sample.wav`,
		"archive/escape.wav",
		"archive/2026/12/missing.wav",
	} {
		if _, err := ResolveArchivedAudioPath(dataDir, bad); err == nil {
			t.Errorf("expected error for invalid storage path %q", bad)
		}
	}
}

func TestMergeDualTrackSegmentsChronologicalAndNonColliding(t *testing.T) {
	left := []provider.ASRSegment{
		{StartMs: 5000, EndMs: 7000, Speaker: "ignored", Text: "我这边补充一点。", Confidence: 0.96},
		{StartMs: 0, EndMs: 2000, Text: "大家好，今天开会。", Confidence: 0.98},
		{StartMs: 2500, EndMs: 3000, Text: "   "},
	}
	right := []provider.ASRSegment{
		{StartMs: 2000, EndMs: 4500, Speaker: "[我]", Text: "好的，先看架构图。", Confidence: 0.91},
		{StartMs: 5000, EndMs: 7000, Speaker: "SPEAKER_B", Text: "同意这个方向。", Confidence: 0.92},
		{StartMs: -100, EndMs: -50, Speaker: "[我]", Text: "开场测试。"},
	}

	merged := MergeDualTrackSegments("sess-1", left, right, "2026-12-12T10:00:00.000Z")
	if len(merged) != 5 {
		t.Fatalf("len(merged) = %d, want 5", len(merged))
	}

	// Verify dense seq, non-negative clamped timestamps, chronological order, and non-colliding remote labels.
	for i, seg := range merged {
		if seg.Seq != i {
			t.Errorf("seg[%d].Seq = %d, want %d", i, seg.Seq, i)
		}
		if seg.StartMs < 0 || seg.EndMs < seg.StartMs {
			t.Errorf("seg[%d] invalid timestamps: %d..%d", i, seg.StartMs, seg.EndMs)
		}
		if seg.Channel == ChannelRight && seg.SpeakerLabel == "[我]" {
			t.Errorf("right channel segment collided with [我]: %+v", seg)
		}
		if seg.Channel == ChannelLeft && seg.SpeakerLabel != "[我]" {
			t.Errorf("left channel segment should be [我], got %q", seg.SpeakerLabel)
		}
	}

	// Tie at (5000, 7000): "left" sorts before "right".
	if merged[3].Channel != ChannelLeft || merged[4].Channel != ChannelRight {
		t.Fatalf("expected left before right on exact timestamp tie: [3]=%+v [4]=%+v", merged[3], merged[4])
	}
	if merged[2].SpeakerLabel != "spk_0" || merged[4].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected remote labels: [2]=%q [4]=%q", merged[2].SpeakerLabel, merged[4].SpeakerLabel)
	}
}
