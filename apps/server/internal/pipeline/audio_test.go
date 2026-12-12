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

	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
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

func TestSplitDualTrackOggOpusRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	wavPath := filepath.Join(tmpDir, "dual.wav")
	oggPath := filepath.Join(tmpDir, "dual.ogg")
	synthesizeStereoToneWAV(t, wavPath, 48000, 1.5, 440, 0)

	encCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-i", wavPath,
		"-c:a", "libopus", "-b:a", "48k", "-application", "audio", "-mapping_family", "255",
		oggPath,
	)
	if out, err := encCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus encoder unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}

	// Patch OpusHead mapping_family from 255 to 1 (Vorbis stereo layout with
	// streams=2, coupled=0, mapping=[0,1]) and recompute Ogg page 0 CRC-32 so
	// this test matches apps/recorder's exact uncoupled dual-mono Ogg Opus header.
	oggBytes, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read generated ogg: %v", err)
	}
	if len(oggBytes) < 51 || string(oggBytes[0:4]) != "OggS" || oggBytes[26] != 1 || oggBytes[27] != 23 || string(oggBytes[28:36]) != "OpusHead" {
		t.Fatalf("unexpected Ogg OpusHead page structure (len=%d)", len(oggBytes))
	}
	if oggBytes[28+19] != 2 || oggBytes[28+20] != 0 || oggBytes[28+21] != 0 || oggBytes[28+22] != 1 {
		t.Fatalf("expected uncoupled dual-mono mapping (streams=2, coupled=0, map=[0,1]), got streams=%d coupled=%d map=[%d,%d]",
			oggBytes[28+19], oggBytes[28+20], oggBytes[28+21], oggBytes[28+22])
	}
	oggBytes[28+18] = 1
	clear(oggBytes[22:26])
	var crc uint32
	for _, b := range oggBytes[:51] {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x8000_0000 != 0 {
				crc = (crc << 1) ^ 0x04c1_1db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(oggBytes[22:26], crc)
	if err := os.WriteFile(oggPath, oggBytes, 0o644); err != nil {
		t.Fatalf("write mapping_family=1 ogg: %v", err)
	}

	probe, err := ingest.ProbeAudio(ctx, oggPath)
	if err != nil {
		t.Fatalf("ProbeAudio ogg: %v", err)
	}
	if probe.Channels != 2 {
		t.Fatalf("ogg probe channels = %d, want 2", probe.Channels)
	}

	outDir := filepath.Join(tmpDir, "split-ogg")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outDir: %v", err)
	}
	leftPath, rightPath, err := SplitDualTrackWAV(ctx, "ffmpeg", oggPath, outDir)
	if err != nil {
		t.Fatalf("SplitDualTrackWAV(ogg): %v", err)
	}

	rms := func(path string) float64 {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		dataIdx := bytes.Index(raw, []byte("data"))
		if dataIdx < 0 || dataIdx+8 > len(raw) {
			t.Fatalf("wav %s missing data chunk", path)
		}
		dataLen := int(binary.LittleEndian.Uint32(raw[dataIdx+4 : dataIdx+8]))
		pcm := raw[dataIdx+8 : min(dataIdx+8+dataLen, len(raw))]
		n := len(pcm) / 2
		var sumSq float64
		for i := range n {
			s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			sumSq += float64(s) * float64(s)
		}
		return math.Sqrt(sumSq / float64(max(n, 1)))
	}

	leftRMS := rms(leftPath)
	rightRMS := rms(rightPath)
	if leftRMS < 4000 {
		t.Fatalf("expected strong left channel tone, got RMS %.2f", leftRMS)
	}
	if rightRMS > 0 {
		crosstalkDB := 20 * math.Log10(rightRMS/leftRMS)
		if crosstalkDB > -50.0 {
			t.Fatalf("expected Ogg Opus crosstalk <= -50 dB, got %.2f dB (L=%.2f, R=%.2f)", crosstalkDB, leftRMS, rightRMS)
		}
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

	if merged[3].Channel != ChannelLeft || merged[4].Channel != ChannelRight {
		t.Fatalf("expected left before right on exact timestamp tie: [3]=%+v [4]=%+v", merged[3], merged[4])
	}
	if merged[2].SpeakerLabel != "spk_0" || merged[4].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected remote labels: [2]=%q [4]=%q", merged[2].SpeakerLabel, merged[4].SpeakerLabel)
	}
}
