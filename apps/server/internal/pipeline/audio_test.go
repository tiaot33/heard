package pipeline

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

func decodeAudioToMonoPCM16WAV(t *testing.T, srcPath string) string {
	t.Helper()
	dstPath := srcPath + ".decoded.wav"
	cmd := exec.CommandContext(t.Context(), "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-i", srcPath,
		"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le",
		dstPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("decode %s to wav failed: %v (%s)", srcPath, err, bytes.TrimSpace(out))
	}
	return dstPath
}

func TestSplitDualTrackOpusRealFFmpeg(t *testing.T) {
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

	splitRes, err := SplitDualTrackOpus(ctx, "ffmpeg", stereoPath, outDir)
	if err != nil {
		t.Fatalf("SplitDualTrackOpus: %v", err)
	}
	if splitRes.LeftSilent {
		t.Fatal("expected LeftSilent=false when left channel has 440Hz tone")
	}
	if filepath.Ext(splitRes.LeftPath) != ".ogg" || filepath.Ext(splitRes.RightPath) != ".ogg" {
		t.Fatalf("expected .ogg split outputs, got left=%q right=%q", splitRes.LeftPath, splitRes.RightPath)
	}

	leftProbe, err := ingest.ProbeAudio(ctx, splitRes.LeftPath)
	if err != nil {
		t.Fatalf("probe left: %v", err)
	}
	rightProbe, err := ingest.ProbeAudio(ctx, splitRes.RightPath)
	if err != nil {
		t.Fatalf("probe right: %v", err)
	}

	for name, p := range map[string]ingest.AudioProbe{"left": leftProbe, "right": rightProbe} {
		if p.Channels != 1 {
			t.Errorf("%s probe = %+v, want 1ch", name, p)
		}
		if p.DurationMs < 1350 || p.DurationMs > 1650 {
			t.Errorf("%s duration = %dms, want ~1500ms", name, p.DurationMs)
		}
	}

	leftRaw, _ := os.ReadFile(decodeAudioToMonoPCM16WAV(t, splitRes.LeftPath))
	rightRaw, _ := os.ReadFile(decodeAudioToMonoPCM16WAV(t, splitRes.RightPath))
	if bytes.Equal(leftRaw[44:], rightRaw[44:]) {
		t.Fatal("expected distinct PCM payloads for left tone vs right silence")
	}

	// Verify pure-silence left track with active right channel marks LeftSilent=true.
	silentLeftPath := filepath.Join(tmpDir, "silent-left.wav")
	synthesizeStereoToneWAV(t, silentLeftPath, 48000, 1.5, 0, 440)
	silentOutDir := filepath.Join(tmpDir, "split-silent-left")
	if err := os.MkdirAll(silentOutDir, 0o755); err != nil {
		t.Fatalf("mkdir silentOutDir: %v", err)
	}
	silentSplit, err := SplitDualTrackOpus(ctx, "ffmpeg", silentLeftPath, silentOutDir)
	if err != nil {
		t.Fatalf("SplitDualTrackOpus(silent left): %v", err)
	}
	if !silentSplit.LeftSilent {
		t.Fatal("expected LeftSilent=true when left channel is pure silence")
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
	splitRes, err := SplitDualTrackOpus(ctx, "ffmpeg", oggPath, outDir)
	if err != nil {
		t.Fatalf("SplitDualTrackOpus(ogg): %v", err)
	}
	if splitRes.LeftSilent {
		t.Fatal("expected LeftSilent=false on left 440Hz tone Ogg Opus")
	}

	rms := func(oggFile string) float64 {
		wavFile := decodeAudioToMonoPCM16WAV(t, oggFile)
		raw, readErr := os.ReadFile(wavFile)
		if readErr != nil {
			t.Fatalf("read %s: %v", wavFile, readErr)
		}
		dataIdx := bytes.Index(raw, []byte("data"))
		if dataIdx < 0 || dataIdx+8 > len(raw) {
			t.Fatalf("wav %s missing data chunk", wavFile)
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

	leftRMS := rms(splitRes.LeftPath)
	rightRMS := rms(splitRes.RightPath)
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

func firstToneOnsetMs(t *testing.T, wavPath string, threshold int16) float64 {
	t.Helper()
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav %s: %v", wavPath, err)
	}
	if len(raw) < 44 {
		t.Fatalf("wav %s too short: %d bytes", wavPath, len(raw))
	}
	sampleRate := int(binary.LittleEndian.Uint32(raw[24:28]))
	dataIdx := bytes.Index(raw, []byte("data"))
	if dataIdx < 0 || dataIdx+8 > len(raw) {
		t.Fatalf("wav %s missing data chunk", wavPath)
	}
	dataLen := int(binary.LittleEndian.Uint32(raw[dataIdx+4 : dataIdx+8]))
	pcm := raw[dataIdx+8 : min(dataIdx+8+dataLen, len(raw))]
	n := len(pcm) / 2
	for i := range n {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
		if s >= threshold || s <= -threshold {
			return float64(i) * 1000.0 / float64(sampleRate)
		}
	}
	t.Fatalf("no tone above threshold %d found in %s", threshold, wavPath)
	return -1
}

func TestBuildExtractSpeechClipArgs(t *testing.T) {
	opusTail := []string{
		"-ac", "1", "-ar", "24000", "-c:a", "libopus", "-b:a", "40k",
		"-vbr", "on", "-application", "audio", "out.ogg",
	}
	tests := []struct {
		name     string
		offsetMs int64
		endMs    int64
		want     []string
	}{
		{
			name:     "zero_no_end",
			offsetMs: 0,
			endMs:    0,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-i", "in.ogg", "-vn",
			}, opusTail...),
		},
		{
			name:     "negative_offset_clamped",
			offsetMs: -250,
			endMs:    3_000,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-i", "in.ogg", "-vn",
				"-t", "3.000",
			}, opusTail...),
		},
		{
			name:     "small_offset_output_seek_only",
			offsetMs: 2_500,
			endMs:    7_000,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-i", "in.ogg", "-vn",
				"-ss", "2.500", "-t", "4.500",
			}, opusTail...),
		},
		{
			name:     "exact_5s_boundary_output_seek_only",
			offsetMs: 5_000,
			endMs:    12_000,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-i", "in.ogg", "-vn",
				"-ss", "5.000", "-t", "7.000",
			}, opusTail...),
		},
		{
			name:     "just_above_5s_hybrid_seek",
			offsetMs: 5_001,
			endMs:    12_000,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-ss", "0.001", "-i", "in.ogg", "-vn",
				"-ss", "5.000", "-t", "6.999",
			}, opusTail...),
		},
		{
			name:     "large_25m_offset_hybrid_seek",
			offsetMs: 1_497_500,
			endMs:    1_504_500,
			want: append([]string{
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-ss", "1492.500", "-i", "in.ogg", "-vn",
				"-ss", "5.000", "-t", "7.000",
			}, opusTail...),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildExtractSpeechClipArgs("in.ogg", "out.ogg", tc.offsetMs, tc.endMs)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("buildExtractSpeechClipArgs(%d, %d)\n got: %v\nwant: %v", tc.offsetMs, tc.endMs, got, tc.want)
			}
			if slices.Contains(got, "-compression_level") {
				t.Fatalf("buildExtractSpeechClipArgs must not force -compression_level 0: %v", got)
			}
			// Strict #64 red line: never use atrim+concat silence splicing filter graphs.
			for _, arg := range got {
				if arg == "-filter_complex" || arg == "-af" {
					t.Fatalf("Ogg Opus clip extraction must not use filter graphs: %v", got)
				}
			}
		})
	}
}

func TestBuildSplitDualTrackArgsOpusQuality(t *testing.T) {
	args := buildSplitDualTrackArgs("dual.wav", "left.ogg", "right.ogg")
	if slices.Contains(args, "-compression_level") {
		t.Fatalf("buildSplitDualTrackArgs must not force -compression_level 0: %v", args)
	}
	if slices.Contains(args, "24k") {
		t.Fatalf("buildSplitDualTrackArgs must not use 24k bitrate: %v", args)
	}
	bitrateCount := 0
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-b:a" && args[i+1] == "40k" {
			bitrateCount++
		}
	}
	if bitrateCount != 2 {
		t.Fatalf("expected 40k bitrate for both left and right outputs, got count=%d in %v", bitrateCount, args)
	}
	rateCount := 0
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-ar" && args[i+1] == "24000" {
			rateCount++
		}
		if args[i] == "-filter_complex" && !bytes.Contains([]byte(args[i+1]), []byte("aresample=24000")) {
			t.Fatalf("expected aresample=24000 in filter_complex, got %q", args[i+1])
		}
	}
	if rateCount != 2 {
		t.Fatalf("expected -ar 24000 for both left and right outputs, got count=%d in %v", rateCount, args)
	}
}

func TestExtractSpeechClipOpusCompressedOggSeekAccuracy(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	oggPath := filepath.Join(tmpDir, "long30m.ogg")

	// Build a 30-minute compressed Ogg Opus recording containing markers at:
	// - 2.500s (exercises <= 5s output-side seek)
	// - 1498.000s (exercises > 5s hybrid input+output seek at ~25m)
	encCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=2.5",
		"-f", "lavfi", "-i", "sine=f=440:r=16000:d=2",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=1493.5",
		"-f", "lavfi", "-i", "sine=f=880:r=16000:d=2",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=2",
		"-f", "lavfi", "-i", "sine=f=1000:r=16000:d=2",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=296",
		"-filter_complex", "[0:a][1:a][2:a][3:a][4:a][5:a][6:a]concat=n=7:v=0:a=1[a]",
		"-map", "[a]", "-c:a", "libopus", "-b:a", "24k", "-compression_level", "0", "-frame_duration", "60",
		oggPath,
	)
	if out, err := encCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus encoder unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}

	eps := BuildEpisodes([]SpeechSegment{
		{StartMs: 2_500, EndMs: 4_500},
		{StartMs: 1_498_000, EndMs: 1_500_000},
		{StartMs: 1_502_000, EndMs: 1_504_000},
	}, 1_800_000, VADConfig{
		MinGap:             3 * time.Minute,
		MaxEpisodeDuration: 45 * time.Minute,
		MinSpeechDuration:  1 * time.Second,
		Padding:            500 * time.Millisecond,
	})
	if len(eps) != 2 {
		t.Fatalf("len(eps) = %d, want 2: %+v", len(eps), eps)
	}
	if eps[0].StartMs != 2_000 || eps[0].EndMs != 5_000 {
		t.Fatalf("eps[0] = [%d, %d], want [2000, 5000]", eps[0].StartMs, eps[0].EndMs)
	}
	if eps[1].StartMs != 1_497_500 || eps[1].EndMs != 1_504_500 {
		t.Fatalf("eps[1] = [%d, %d], want [1497500, 1504500]", eps[1].StartMs, eps[1].EndMs)
	}

	ep1Clip := filepath.Join(tmpDir, "ep1.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", oggPath, ep1Clip, eps[0].StartMs, eps[0].EndMs); err != nil {
		t.Fatalf("ExtractSpeechClipOpus ep1: %v", err)
	}
	ep1Onset := firstToneOnsetMs(t, decodeAudioToMonoPCM16WAV(t, ep1Clip), 2000)
	if drift := math.Abs(ep1Onset - 500.0); drift >= 50.0 {
		t.Fatalf("ep1 tone onset = %.2f ms (drift %.2f ms >= 50 ms)", ep1Onset, drift)
	}

	ep2Clip := filepath.Join(tmpDir, "ep2.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", oggPath, ep2Clip, eps[1].StartMs, eps[1].EndMs); err != nil {
		t.Fatalf("ExtractSpeechClipOpus ep2: %v", err)
	}
	ep2Onset := firstToneOnsetMs(t, decodeAudioToMonoPCM16WAV(t, ep2Clip), 2000)
	if drift := math.Abs(ep2Onset - 500.0); drift >= 50.0 {
		t.Fatalf("ep2 tone onset at 25m = %.2f ms (drift %.2f ms >= 50 ms)", ep2Onset, drift)
	}
	ep2Probe, err := ingest.ProbeAudio(ctx, ep2Clip)
	if err != nil {
		t.Fatalf("ProbeAudio ep2: %v", err)
	}
	if math.Abs(float64(ep2Probe.DurationMs-7000)) > 150 {
		t.Fatalf("ep2 duration = %d ms, want ~7000 ms (continuous interval without silence excision)", ep2Probe.DurationMs)
	}
}

func TestExtractSpeechClipOpusRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	wavPath := filepath.Join(tmpDir, "stereo-12s.wav")
	// 12-second stereo WAV to exercise both direct seek (<5s) and hybrid seek (>5s).
	synthesizeStereoToneWAV(t, wavPath, 48000, 12.0, 440, 880)

	out1 := filepath.Join(tmpDir, "win1.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", wavPath, out1, 1_000, 5_000); err != nil {
		t.Fatalf("ExtractSpeechClipOpus(1s..5s): %v", err)
	}
	if err := verifyOggOpusFile(out1); err != nil {
		t.Fatalf("verifyOggOpusFile(win1): %v", err)
	}
	p1, err := ingest.ProbeAudio(ctx, out1)
	if err != nil {
		t.Fatalf("ProbeAudio(win1): %v", err)
	}
	if p1.Channels != 1 {
		t.Fatalf("win1 probe = %+v, want 1ch", p1)
	}
	if math.Abs(float64(p1.DurationMs-4000)) > 200 {
		t.Fatalf("win1 duration = %d ms, want ~4000 ms", p1.DurationMs)
	}
	// 4s @ 40kbps VBR Opus should stay compact (well under 40 KB).
	fi1, err := os.Stat(out1)
	if err != nil {
		t.Fatalf("stat win1: %v", err)
	}
	if fi1.Size() < 2_000 || fi1.Size() > 40_000 {
		t.Fatalf("win1 Ogg Opus size = %d bytes, want compact 4s@40kbps VBR clip", fi1.Size())
	}

	out2 := filepath.Join(tmpDir, "win2.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", wavPath, out2, 6_500, 10_500); err != nil {
		t.Fatalf("ExtractSpeechClipOpus(6.5s..10.5s hybrid seek): %v", err)
	}
	if err := verifyOggOpusFile(out2); err != nil {
		t.Fatalf("verifyOggOpusFile(win2): %v", err)
	}
	p2, err := ingest.ProbeAudio(ctx, out2)
	if err != nil {
		t.Fatalf("ProbeAudio(win2): %v", err)
	}
	if p2.Channels != 1 {
		t.Fatalf("win2 probe = %+v, want 1ch", p2)
	}
	if math.Abs(float64(p2.DurationMs-4000)) > 200 {
		t.Fatalf("win2 duration = %d ms, want ~4000 ms", p2.DurationMs)
	}
}

func readOggOpusInputSampleRate(t *testing.T, oggPath string) uint32 {
	t.Helper()
	raw, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read ogg %s: %v", oggPath, err)
	}
	idx := bytes.Index(raw, []byte("OpusHead"))
	if idx < 0 || idx+16 > len(raw) {
		t.Fatalf("ogg %s missing OpusHead header", oggPath)
	}
	return binary.LittleEndian.Uint32(raw[idx+12 : idx+16])
}

func TestOpusClips24kHzRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()

	// Synthesize a 48 kHz stereo WAV with a 10 kHz tone (above 16 kHz Nyquist = 8 kHz)
	// so only a 24 kHz+ Opus pipeline preserves the signal.
	wavPath := filepath.Join(tmpDir, "stereo-48k.wav")
	synthesizeStereoToneWAV(t, wavPath, 48000, 1.5, 10000, 10000)

	clipPath := filepath.Join(tmpDir, "clip24k.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", wavPath, clipPath, 0, 1500); err != nil {
		t.Fatalf("ExtractSpeechClipOpus: %v", err)
	}
	if sr := readOggOpusInputSampleRate(t, clipPath); sr != 24000 {
		t.Fatalf("ExtractSpeechClipOpus OpusHead input_sample_rate = %d, want 24000", sr)
	}
	if p, err := ingest.ProbeAudio(ctx, clipPath); err != nil || p.Channels != 1 {
		t.Fatalf("ProbeAudio(clip24k) = (%+v, %v), want 1ch decodable Opus", p, err)
	}

	splitDir := filepath.Join(tmpDir, "split24k")
	if err := os.MkdirAll(splitDir, 0o755); err != nil {
		t.Fatalf("mkdir split24k: %v", err)
	}
	splitRes, err := SplitDualTrackOpus(ctx, "ffmpeg", wavPath, splitDir)
	if err != nil {
		t.Fatalf("SplitDualTrackOpus: %v", err)
	}
	for name, p := range map[string]string{"left": splitRes.LeftPath, "right": splitRes.RightPath} {
		if sr := readOggOpusInputSampleRate(t, p); sr != 24000 {
			t.Fatalf("SplitDualTrackOpus(%s) OpusHead input_sample_rate = %d, want 24000", name, sr)
		}
		if probe, err := ingest.ProbeAudio(ctx, p); err != nil || probe.Channels != 1 {
			t.Fatalf("ProbeAudio(%s) = (%+v, %v), want 1ch decodable Opus", name, probe, err)
		}
	}
}
