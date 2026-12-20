package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	wavUnknownChunkSize   uint32 = 0xFFFFFFFF
	wavUnknownChunkSize64 uint64 = 0xFFFFFFFFFFFFFFFF
	minRecordingYear             = 2000
	maxRecordingYear             = 2100
)

type AudioProbe struct {
	Channels     int
	SampleRateHz int
	DurationMs   int64
	CreationTime *time.Time
	Incomplete   bool
}

type wavProbeResult struct {
	AudioProbe
	Incomplete bool
}

func ProbeAudio(ctx context.Context, path string) (AudioProbe, error) {
	return ProbeAudioInLocation(ctx, path, nil)
}

func ProbeAudioInLocation(ctx context.Context, path string, loc *time.Location) (AudioProbe, error) {
	res, err := probeWAV(path)
	if err == nil {
		res.AudioProbe.Incomplete = res.Incomplete
		return res.AudioProbe, nil
	}
	if res.Incomplete {
		return AudioProbe{Incomplete: true}, err
	}
	return probeWithFFprobe(ctx, path, loc)
}

func probeWAV(path string) (wavProbeResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return wavProbeResult{}, err
	}
	defer f.Close()
	return probeWAVFile(f)
}

func isIncompleteWAVFile(f *os.File) bool {
	res, _ := probeWAVFile(f)
	return res.Incomplete
}

func probeWAVFile(f *os.File) (wavProbeResult, error) {
	info, err := f.Stat()
	if err != nil {
		return wavProbeResult{}, err
	}
	fileSize := info.Size()

	var header [12]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil {
		if (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) && n > 0 && isWAVHeaderPrefix(header[:n]) {
			return wavProbeResult{Incomplete: true}, err
		}
		return wavProbeResult{}, err
	}
	if len(header) < 12 {
		return wavProbeResult{}, errors.New("not a RIFF/WAVE file")
	}
	magic := string(header[0:4])
	isRF64 := magic == "RF64"
	if (magic != "RIFF" && !isRF64) || string(header[8:12]) != "WAVE" {
		return wavProbeResult{}, errors.New("not a RIFF/WAVE file")
	}
	riffSize32 := binary.LittleEndian.Uint32(header[4:8])

	var (
		riffSize64         uint64
		hasRiffSize64      bool
		hasDS64            bool
		ds64DataSize       uint64
		ds64ChunkSizes     map[string]uint64
		hasFmt             bool
		hasData            bool
		incomplete         bool
		channels           int
		sampleRateHz       int
		byteRate           uint32
		effectiveDataBytes int64
	)
	if !isRF64 && riffSize32 != wavUnknownChunkSize {
		riffSize64 = uint64(riffSize32)
		hasRiffSize64 = true
	}

	containerIncomplete := func() bool {
		return hasRiffSize64 && (riffSize64 > uint64(fileSize) || riffSize64+8 > uint64(fileSize))
	}

	const maxDS64TableEntries = 4096

	var (
		chunkHdr   [8]byte
		firstChunk = true
	)
	for {
		nChunk, err := io.ReadFull(f, chunkHdr[:])
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				if errors.Is(err, io.ErrUnexpectedEOF) && nChunk > 0 && (containerIncomplete() || (isRF64 && !hasDS64)) {
					incomplete = true
				}
				break
			}
			return wavProbeResult{}, err
		}
		chunkID := string(chunkHdr[0:4])
		chunkSize := binary.LittleEndian.Uint32(chunkHdr[4:8])

		if isRF64 && firstChunk && chunkID != "ds64" {
			return wavProbeResult{}, errors.New("rf64 wav missing leading ds64 chunk")
		}
		firstChunk = false

		switch chunkID {
		case "ds64":
			if chunkSize < 28 {
				return wavProbeResult{}, errors.New("rf64 ds64 chunk too short")
			}
			var ds64Buf [28]byte
			if _, err := io.ReadFull(f, ds64Buf[:]); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return wavProbeResult{Incomplete: true}, err
				}
				return wavProbeResult{}, err
			}
			riff64 := binary.LittleEndian.Uint64(ds64Buf[0:8])
			data64 := binary.LittleEndian.Uint64(ds64Buf[8:16])
			tableLen := binary.LittleEndian.Uint32(ds64Buf[24:28])
			tableBytes := uint64(tableLen) * 12
			if uint64(chunkSize) < 28+tableBytes {
				return wavProbeResult{}, errors.New("rf64 ds64 chunk size table exceeds chunk size")
			}

			var consumed int64 = 28
			if tableLen > 0 {
				entriesToRead := min(uint64(tableLen), maxDS64TableEntries)
				ds64ChunkSizes = make(map[string]uint64, entriesToRead)
				var entryBuf [12]byte
				for range entriesToRead {
					if _, err := io.ReadFull(f, entryBuf[:]); err != nil {
						if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
							return wavProbeResult{Incomplete: true}, err
						}
						return wavProbeResult{}, err
					}
					consumed += 12
					ds64ChunkSizes[string(entryBuf[0:4])] = binary.LittleEndian.Uint64(entryBuf[4:12])
				}
			}

			remaining := int64(chunkSize) - consumed
			if chunkSize%2 == 1 {
				remaining++
			}
			if remaining > 0 {
				curPos, posErr := f.Seek(0, io.SeekCurrent)
				if posErr != nil {
					return wavProbeResult{}, posErr
				}
				if curPos+remaining > fileSize {
					return wavProbeResult{Incomplete: true}, io.ErrUnexpectedEOF
				}
				if _, err := f.Seek(remaining, io.SeekCurrent); err != nil {
					return wavProbeResult{}, err
				}
			}

			hasDS64 = true
			ds64DataSize = data64
			if riff64 != wavUnknownChunkSize64 {
				riffSize64 = riff64
				hasRiffSize64 = true
			} else if riffSize32 != wavUnknownChunkSize {
				riffSize64 = uint64(riffSize32)
				hasRiffSize64 = true
			}

		case "fmt ":
			if chunkSize < 16 || chunkSize == wavUnknownChunkSize {
				return wavProbeResult{}, errors.New("wav fmt chunk too short or invalid")
			}
			var fmtBuf [16]byte
			if _, err := io.ReadFull(f, fmtBuf[:]); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					incomplete = containerIncomplete()
					return wavProbeResult{Incomplete: incomplete}, err
				}
				return wavProbeResult{}, err
			}
			channels = int(binary.LittleEndian.Uint16(fmtBuf[2:4]))
			sampleRateHz = int(binary.LittleEndian.Uint32(fmtBuf[4:8]))
			byteRate = binary.LittleEndian.Uint32(fmtBuf[8:12])
			hasFmt = true

			remaining := int64(chunkSize) - 16
			if chunkSize%2 == 1 {
				remaining++
			}
			if remaining > 0 {
				if _, err := f.Seek(remaining, io.SeekCurrent); err != nil {
					return wavProbeResult{}, err
				}
			}

		case "data":
			dataOffset, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return wavProbeResult{}, err
			}
			availableBytes := max(int64(0), fileSize-dataOffset)
			hasData = true

			var (
				declaredDataSize uint64
				knownDataSize    bool
			)
			if chunkSize == wavUnknownChunkSize {
				if isRF64 && hasDS64 && ds64DataSize != wavUnknownChunkSize64 {
					declaredDataSize = ds64DataSize
					knownDataSize = true
				}
			} else {
				declaredDataSize = uint64(chunkSize)
				knownDataSize = true
			}

			switch {
			case !knownDataSize:
				effectiveDataBytes = availableBytes
			case declaredDataSize > uint64(availableBytes):
				effectiveDataBytes = availableBytes
				incomplete = true
			default:
				effectiveDataBytes = int64(declaredDataSize)
			}

			if hasFmt || !knownDataSize {
				goto done
			}
			if declaredDataSize > math.MaxInt64-1 {
				incomplete = true
				goto done
			}
			skip := int64(declaredDataSize)
			if skip%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return wavProbeResult{}, err
			}

		default:
			var skip int64
			if chunkSize == wavUnknownChunkSize {
				if sz, ok := ds64ChunkSizes[chunkID]; ok && sz != wavUnknownChunkSize64 && sz <= math.MaxInt64-1 {
					skip = int64(sz)
				} else {
					goto done
				}
			} else {
				skip = int64(chunkSize)
			}
			if skip%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return wavProbeResult{}, err
			}
		}
	}

done:
	if isRF64 && !hasDS64 {
		if fileSize <= 12 {
			incomplete = true
		}
		return wavProbeResult{Incomplete: incomplete}, errors.New("rf64 wav missing ds64 chunk")
	}
	if !hasData && containerIncomplete() {
		incomplete = true
	}
	if !hasFmt {
		return wavProbeResult{Incomplete: incomplete}, errors.New("wav missing fmt chunk")
	}
	if !hasData {
		return wavProbeResult{Incomplete: incomplete}, errors.New("wav missing data chunk")
	}

	var durationMs int64
	if hasData && byteRate > 0 {
		durationMs = int64(math.Round(float64(effectiveDataBytes) * 1000.0 / float64(byteRate)))
	}
	return wavProbeResult{
		AudioProbe: AudioProbe{
			Channels:     channels,
			SampleRateHz: sampleRateHz,
			DurationMs:   durationMs,
		},
		Incomplete: incomplete,
	}, nil
}

type ffprobeOutput struct {
	Streams []struct {
		Channels   int               `json:"channels"`
		SampleRate string            `json:"sample_rate"`
		Duration   string            `json:"duration"`
		Tags       map[string]string `json:"tags"`
	} `json:"streams"`
	Format struct {
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
}

func probeWithFFprobe(ctx context.Context, path string, defaultLoc *time.Location) (AudioProbe, error) {
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		return AudioProbe{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		probeCtx,
		bin,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=channels,sample_rate,duration:stream_tags=creation_time:format=duration:format_tags=creation_time",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return AudioProbe{}, err
	}

	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		return AudioProbe{}, err
	}

	var p AudioProbe
	var durStr string
	if len(parsed.Streams) > 0 {
		p.Channels = parsed.Streams[0].Channels
		if sr, err := strconv.Atoi(parsed.Streams[0].SampleRate); err == nil {
			p.SampleRateHz = sr
		}
		durStr = parsed.Streams[0].Duration
	}
	if durStr == "" {
		durStr = parsed.Format.Duration
	}
	if durStr != "" {
		if sec, err := strconv.ParseFloat(durStr, 64); err == nil && sec > 0 {
			p.DurationMs = int64(math.Round(sec * 1000))
		}
	}
	if raw := extractTagCaseInsensitive(parsed.Format.Tags, "creation_time"); raw != "" {
		if ts, ok := parseContainerCreationTimeInLocation(raw, defaultLoc); ok {
			p.CreationTime = new(ts)
		}
	}
	if p.CreationTime == nil {
		if raw := extractTagCaseInsensitive(parsed.Format.Tags, "com.apple.quicktime.creationdate"); raw != "" {
			if ts, ok := parseContainerCreationTimeInLocation(raw, defaultLoc); ok {
				p.CreationTime = new(ts)
			}
		}
	}
	if p.CreationTime == nil && len(parsed.Streams) > 0 {
		if raw := extractTagCaseInsensitive(parsed.Streams[0].Tags, "creation_time"); raw != "" {
			if ts, ok := parseContainerCreationTimeInLocation(raw, defaultLoc); ok {
				p.CreationTime = new(ts)
			}
		}
	}
	return p, nil
}

// AudioContainerInfo holds lightweight verified container facts extracted before ingesting.
type AudioContainerInfo struct {
	Codec        string // canonical detected codec: wav, ogg_opus, flac, m4a, mp3
	Channels     int
	SampleRateHz int
	DurationMs   int64
	CreationTime *time.Time
}

// ValidateAudioContainer performs lightweight magic-byte, container header, codec consistency,
// and channel legality checks before accepting an audio payload into DB/archive.
func ValidateAudioContainer(ctx context.Context, filePath, declaredCodec, channelLayout string, loc *time.Location, needProbeMeta bool) (AudioContainerInfo, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return AudioContainerInfo{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return AudioContainerInfo{}, err
	}
	fileSize := info.Size()
	if fileSize <= 0 {
		return AudioContainerInfo{}, audioValidationErrorf("audio file is empty")
	}

	var head [4096]byte
	n, readErr := io.ReadFull(f, head[:min(int64(len(head)), fileSize)])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return AudioContainerInfo{}, readErr
	}
	hdr := head[:n]

	var detected AudioContainerInfo
	switch {
	case len(hdr) >= 12 && (string(hdr[0:4]) == "RIFF" || string(hdr[0:4]) == "RF64") && string(hdr[8:12]) == "WAVE":
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return AudioContainerInfo{}, err
		}
		wavRes, wavErr := probeWAVFile(f)
		if wavRes.Incomplete {
			return AudioContainerInfo{}, &AudioValidationError{Msg: "incomplete or truncated WAV container", Incomplete: true}
		}
		if wavErr != nil {
			return AudioContainerInfo{}, audioValidationErrorf("invalid WAV container: %v", wavErr)
		}
		if wavRes.Channels < 1 || wavRes.Channels > 8 {
			return AudioContainerInfo{}, audioValidationErrorf("invalid WAV channel count %d", wavRes.Channels)
		}
		if wavRes.SampleRateHz < 8000 {
			return AudioContainerInfo{}, audioValidationErrorf("invalid WAV sample rate %d Hz", wavRes.SampleRateHz)
		}
		detected = AudioContainerInfo{
			Codec:        "wav",
			Channels:     wavRes.Channels,
			SampleRateHz: wavRes.SampleRateHz,
			DurationMs:   wavRes.DurationMs,
		}

	case len(hdr) >= 4 && string(hdr[0:4]) == "OggS":
		channels, sampleRate, oggErr := inspectOggOpusHeader(hdr, fileSize)
		if oggErr != nil {
			return AudioContainerInfo{}, audioValidationErrorf("invalid Ogg Opus container: %v", oggErr)
		}
		detected = AudioContainerInfo{
			Codec:        "ogg_opus",
			Channels:     channels,
			SampleRateHz: sampleRate,
		}

	case len(hdr) >= 4 && string(hdr[0:4]) == "fLaC":
		channels, sampleRate, flacErr := inspectFLACHeader(hdr)
		if flacErr != nil {
			return AudioContainerInfo{}, audioValidationErrorf("invalid FLAC container: %v", flacErr)
		}
		detected = AudioContainerInfo{
			Codec:        "flac",
			Channels:     channels,
			SampleRateHz: sampleRate,
		}

	case isISOBMFFHeader(hdr, fileSize):
		detected = AudioContainerInfo{
			Codec: "m4a",
		}

	case isMP3Header(hdr, fileSize):
		channels, sampleRate, mp3Err := inspectMP3Header(f, hdr, fileSize)
		if mp3Err != nil {
			return AudioContainerInfo{}, audioValidationErrorf("invalid MP3 audio container: %v", mp3Err)
		}
		detected = AudioContainerInfo{
			Codec:        "mp3",
			Channels:     channels,
			SampleRateHz: sampleRate,
		}

	default:
		if isWAVHeaderPrefix(hdr) {
			return AudioContainerInfo{}, &AudioValidationError{Msg: "incomplete WAV header", Incomplete: true}
		}
		return AudioContainerInfo{}, audioValidationErrorf("unrecognized or corrupt audio file header")
	}

	// Never blindly trust declared codec: verify declared codec matches actual container bytes.
	// Valid RIFF/WAVE payloads are always accepted as detected "wav" so ingest forces transcoding to Ogg Opus.
	if declaredCodec != "" && detected.Codec != "wav" && !codecMatchesDetected(declaredCodec, detected.Codec) {
		return AudioContainerInfo{}, audioValidationErrorf("declared codec %q does not match actual audio container %q", declaredCodec, detected.Codec)
	}

	// Probe with ffprobe when needed for metadata or when pure-Go header lacks channel info (e.g. M4A).
	needFFprobe := detected.Codec != "wav" && (needProbeMeta || detected.Channels == 0)
	if needFFprobe {
		if probe, probeErr := probeWithFFprobe(ctx, filePath, loc); probeErr == nil {
			if probe.Channels > 0 {
				detected.Channels = probe.Channels
			}
			if probe.SampleRateHz >= 8000 {
				detected.SampleRateHz = probe.SampleRateHz
			}
			if probe.DurationMs > 0 {
				detected.DurationMs = probe.DurationMs
			}
			if probe.CreationTime != nil {
				detected.CreationTime = probe.CreationTime
			}
		} else if !errors.Is(probeErr, exec.ErrNotFound) {
			if ctx.Err() != nil {
				return AudioContainerInfo{}, ctx.Err()
			}
			if detected.Codec == "m4a" {
				// M4A with valid ftyp prefix that fails ffprobe is often truncated (missing moov) or corrupt.
				return AudioContainerInfo{}, &AudioValidationError{Msg: "corrupt or incomplete M4A/MP4 audio container", Incomplete: true}
			}
			return AudioContainerInfo{}, audioValidationErrorf("unreadable %s audio container: %v", detected.Codec, probeErr)
		}
	}

	// Channel legality validation.
	// Note: 1-channel audio labeled dual_me_remote is allowed so pipeline can fall back
	// gracefully to single-track mixed ASR; >2 channels for dual_me_remote or out-of-range
	// channel counts are rejected immediately at ingest time (HTTP 422).
	if detected.Channels > 0 {
		if detected.Channels > 8 {
			return AudioContainerInfo{}, audioValidationErrorf("unsupported audio channel count %d (expected 1..8)", detected.Channels)
		}
		if channelLayout == layoutDualMeRemote && detected.Channels > 2 {
			return AudioContainerInfo{}, audioValidationErrorf("channel_layout %q supports at most 2 channels, got %d", layoutDualMeRemote, detected.Channels)
		}
	} else if detected.Codec == "m4a" {
		if _, lookErr := exec.LookPath("ffprobe"); lookErr == nil {
			return AudioContainerInfo{}, audioValidationErrorf("M4A/MP4 container has no valid audio stream")
		}
	}

	return detected, nil
}

func codecMatchesDetected(declared, detected string) bool {
	if declared == detected {
		return true
	}
	if (declared == "opus" || declared == "ogg_opus") && detected == "ogg_opus" {
		return true
	}
	return false
}

func inspectOggOpusHeader(hdr []byte, fileSize int64) (channels int, sampleRate int, err error) {
	if len(hdr) < 28 || string(hdr[0:4]) != "OggS" {
		return 0, 0, errors.New("missing OggS capture pattern")
	}
	if hdr[4] != 0 {
		return 0, 0, errors.New("unsupported Ogg stream structure version")
	}
	if hdr[5]&0x02 == 0 {
		return 0, 0, errors.New("first Ogg page missing BOS flag")
	}
	numSegments := int(hdr[26])
	pageHeaderLen := 27 + numSegments
	if pageHeaderLen > len(hdr) {
		return 0, 0, errors.New("truncated Ogg segment table")
	}
	payloadLen := 0
	for i := range numSegments {
		payloadLen += int(hdr[27+i])
	}
	pageLen := pageHeaderLen + payloadLen
	if int64(pageLen) > fileSize || pageLen > len(hdr) {
		return 0, 0, errors.New("truncated first Ogg page")
	}
	if err := verifyOggPageCRC(hdr[:pageLen]); err != nil {
		return 0, 0, err
	}
	payload := hdr[pageHeaderLen:pageLen]
	if len(payload) < 19 || string(payload[0:8]) != "OpusHead" {
		return 0, 0, errors.New("first Ogg page is not an OpusHead identification header")
	}
	if payload[8] != 1 {
		return 0, 0, errors.New("unsupported OpusHead version")
	}
	ch := int(payload[9])
	if ch < 1 || ch > 8 {
		return 0, 0, errors.New("invalid OpusHead channel count")
	}
	// Opus always decodes at 48 kHz; input sample rate in header may be 0 (unspecified).
	inSR := int(binary.LittleEndian.Uint32(payload[12:16]))
	if inSR < 8000 {
		inSR = 48000
	}
	return ch, inSR, nil
}

func verifyOggPageCRC(page []byte) error {
	if len(page) < 27 {
		return errors.New("ogg page too short")
	}
	expected := binary.LittleEndian.Uint32(page[22:26])
	var crc uint32
	for i, b := range page {
		if i >= 22 && i < 26 {
			b = 0
		}
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	if crc != expected {
		return errors.New("invalid Ogg page CRC32")
	}
	return nil
}

func inspectFLACHeader(hdr []byte) (channels int, sampleRate int, err error) {
	if len(hdr) < 42 || string(hdr[0:4]) != "fLaC" {
		return 0, 0, errors.New("truncated FLAC header")
	}
	blockType := hdr[4] & 0x7f
	blockLen := int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
	if blockType != 0 || blockLen != 34 {
		return 0, 0, errors.New("missing FLAC STREAMINFO block")
	}
	si := hdr[8:42]
	sr := int(si[10])<<12 | int(si[11])<<4 | int(si[12]>>4)
	ch := int((si[12]>>1)&0x07) + 1
	if sr < 8000 {
		return 0, 0, errors.New("invalid FLAC sample rate")
	}
	if ch < 1 || ch > 8 {
		return 0, 0, errors.New("invalid FLAC channel count")
	}
	return ch, sr, nil
}

func isISOBMFFHeader(hdr []byte, fileSize int64) bool {
	if len(hdr) < 12 || string(hdr[4:8]) != "ftyp" {
		return false
	}
	boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
	if boxSize == 1 {
		if len(hdr) < 16 {
			return false
		}
		boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
		return boxSize >= 16 && boxSize <= fileSize
	}
	return boxSize >= 12 && boxSize <= fileSize
}

func isMP3Header(hdr []byte, fileSize int64) bool {
	if len(hdr) >= 10 && string(hdr[0:3]) == "ID3" &&
		hdr[3] < 0xff && hdr[4] < 0xff &&
		hdr[6] < 0x80 && hdr[7] < 0x80 && hdr[8] < 0x80 && hdr[9] < 0x80 {
		tagSize := int64(hdr[6])<<21 | int64(hdr[7])<<14 | int64(hdr[8])<<7 | int64(hdr[9])
		return 10+tagSize < fileSize
	}
	_, _, ok := parseMPEGFrameHeader(hdr)
	return ok
}

func inspectMP3Header(f *os.File, hdr []byte, fileSize int64) (channels int, sampleRate int, err error) {
	offset := int64(0)
	buf := hdr
	if len(hdr) >= 10 && string(hdr[0:3]) == "ID3" {
		tagSize := int64(hdr[6])<<21 | int64(hdr[7])<<14 | int64(hdr[8])<<7 | int64(hdr[9])
		offset = 10 + tagSize
		if hdr[5]&0x10 != 0 {
			offset += 10
		}
		if offset >= fileSize {
			return 0, 0, errors.New("ID3 tag exceeds file size")
		}
		if offset+4 <= int64(len(hdr)) {
			buf = hdr[offset:]
		} else {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return 0, 0, err
			}
			var tmp [2048]byte
			n, rErr := io.ReadFull(f, tmp[:min(int64(len(tmp)), fileSize-offset)])
			if rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
				return 0, 0, rErr
			}
			buf = tmp[:n]
		}
	}
	for i := 0; i+4 <= len(buf); i++ {
		if ch, sr, ok := parseMPEGFrameHeader(buf[i:]); ok {
			return ch, sr, nil
		}
	}
	return 0, 0, errors.New("no valid MPEG audio frame header found")
}

func parseMPEGFrameHeader(b []byte) (channels int, sampleRate int, ok bool) {
	if len(b) < 4 {
		return 0, 0, false
	}
	if b[0] != 0xFF || (b[1]&0xE0) != 0xE0 {
		return 0, 0, false
	}
	versionBits := (b[1] >> 3) & 0x03
	layerBits := (b[1] >> 1) & 0x03
	bitrateIdx := (b[2] >> 4) & 0x0F
	sampleRateIdx := (b[2] >> 2) & 0x03
	if versionBits == 1 || layerBits == 0 || bitrateIdx == 0 || bitrateIdx == 0x0F || sampleRateIdx == 3 {
		return 0, 0, false
	}
	var srTable [3]int
	switch versionBits {
	case 3: // MPEG1
		srTable = [3]int{44100, 48000, 32000}
	case 2: // MPEG2
		srTable = [3]int{22050, 24000, 16000}
	case 0: // MPEG2.5
		srTable = [3]int{11025, 12000, 8000}
	}
	chMode := (b[3] >> 6) & 0x03
	if chMode == 3 {
		channels = 1
	} else {
		channels = 2
	}
	return channels, srTable[sampleRateIdx], true
}

func extractTagCaseInsensitive(tags map[string]string, want string) string {
	for k, v := range tags {
		if strings.EqualFold(k, want) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseContainerCreationTime(raw string) (time.Time, bool) {
	return parseContainerCreationTimeInLocation(raw, nil)
}

func parseContainerCreationTimeInLocation(raw string, defaultLoc *time.Location) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 19 {
		return time.Time{}, false
	}
	if !isDigits(s[0:4]) || s[4] != '-' ||
		!isDigits(s[5:7]) || s[7] != '-' ||
		!isDigits(s[8:10]) ||
		(s[10] != 'T' && s[10] != 't' && s[10] != ' ') ||
		!isDigits(s[11:13]) || s[13] != ':' ||
		!isDigits(s[14:16]) || s[16] != ':' ||
		!isDigits(s[17:19]) {
		return time.Time{}, false
	}

	year, _ := strconv.Atoi(s[0:4])
	month := twoDigits(s[5], s[6])
	day := twoDigits(s[8], s[9])
	hour := twoDigits(s[11], s[12])
	minute := twoDigits(s[14], s[15])
	second := twoDigits(s[17], s[18])
	if !isPlausibleRecordingYear(year) || month < 1 || month > 12 || day < 1 || day > 31 ||
		hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}

	rest := s[19:]
	var nsec int
	if len(rest) > 0 && rest[0] == '.' {
		frac, nextRest, ok := parseFractionalSeconds(rest)
		if !ok {
			return time.Time{}, false
		}
		nsec = frac
		rest = nextRest
	}

	loc, ok := parseStrictContainerTimezoneInLocation(rest, defaultLoc)
	if !ok {
		return time.Time{}, false
	}

	t := time.Date(year, time.Month(month), day, hour, minute, second, nsec, loc)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day ||
		t.Hour() != hour || t.Minute() != minute || t.Second() != second {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func parseFractionalSeconds(rest string) (int, string, bool) {
	if len(rest) < 2 || rest[0] != '.' || !isASCIIDigit(rest[1]) {
		return 0, rest, false
	}
	pos := 1
	for pos < len(rest) && isASCIIDigit(rest[pos]) {
		pos++
	}
	digits := rest[1:pos]
	if len(digits) > 9 {
		digits = digits[:9]
	}
	nsec := 0
	for i := range len(digits) {
		nsec = nsec*10 + int(digits[i]-'0')
	}
	for range 9 - len(digits) {
		nsec *= 10
	}
	return nsec, rest[pos:], true
}

func parseStrictContainerTimezone(rest string) (*time.Location, bool) {
	return parseStrictContainerTimezoneInLocation(rest, nil)
}

func parseStrictContainerTimezoneInLocation(rest string, defaultLoc *time.Location) (*time.Location, bool) {
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" {
		if defaultLoc != nil {
			return defaultLoc, true
		}
		return time.UTC, true
	}
	if strings.EqualFold(trimmed, "Z") || strings.EqualFold(trimmed, "UTC") || strings.EqualFold(trimmed, "GMT") {
		return time.UTC, true
	}
	if trimmed[0] == '+' || trimmed[0] == '-' {
		sign := 1
		if trimmed[0] == '-' {
			sign = -1
		}
		switch len(trimmed) {
		case 6:
			if !isDigits(trimmed[1:3]) || trimmed[3] != ':' || !isDigits(trimmed[4:6]) {
				return nil, false
			}
			hh := twoDigits(trimmed[1], trimmed[2])
			mm := twoDigits(trimmed[4], trimmed[5])
			if hh > 23 || mm > 59 {
				return nil, false
			}
			return time.FixedZone("", sign*(hh*3600+mm*60)), true
		case 5:
			if !isDigits(trimmed[1:5]) {
				return nil, false
			}
			hh := twoDigits(trimmed[1], trimmed[2])
			mm := twoDigits(trimmed[3], trimmed[4])
			if hh > 23 || mm > 59 {
				return nil, false
			}
			return time.FixedZone("", sign*(hh*3600+mm*60)), true
		}
	}
	return nil, false
}

var (
	reSeparatedFilenameTS  = regexp.MustCompile(`(\d{4})[-._](\d{2})[-._](\d{2})[T _-](\d{2})[:.\-](\d{2})[:.\-](\d{2})`)
	reCompactSepFilenameTS = regexp.MustCompile(`(\d{4})(\d{2})(\d{2})[T _-](\d{2})(\d{2})(\d{2})`)
	reCompact14FilenameTS  = regexp.MustCompile(`(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})`)
)

func ParseRecordingTimestampFromFilename(name string, loc *time.Location) (time.Time, bool) {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return time.Time{}, false
	}
	stem := stripAlphaExtension(base)
	if loc == nil {
		loc = time.UTC
	}

	for _, re := range []*regexp.Regexp{reSeparatedFilenameTS, reCompactSepFilenameTS, reCompact14FilenameTS} {
		if ts, ok := matchFilenameTimestamp(stem, re, loc); ok {
			return ts, true
		}
	}
	return time.Time{}, false
}

func stripAlphaExtension(base string) string {
	ext := filepath.Ext(base)
	if len(ext) <= 1 {
		return base
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return base
		}
	}
	hasAlpha := false
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
			break
		}
	}
	if !hasAlpha {
		return base
	}
	return strings.TrimSuffix(base, ext)
}

func matchFilenameTimestamp(stem string, re *regexp.Regexp, defaultLoc *time.Location) (time.Time, bool) {
	matches := re.FindAllStringSubmatchIndex(stem, -1)
	for _, idx := range matches {
		start, end := idx[0], idx[1]
		if start > 0 && isASCIIDigit(stem[start-1]) {
			continue
		}
		if end < len(stem) && isASCIIDigit(stem[end]) {
			continue
		}
		year, _ := strconv.Atoi(stem[idx[2]:idx[3]])
		month, _ := strconv.Atoi(stem[idx[4]:idx[5]])
		day, _ := strconv.Atoi(stem[idx[6]:idx[7]])
		hour, _ := strconv.Atoi(stem[idx[8]:idx[9]])
		minute, _ := strconv.Atoi(stem[idx[10]:idx[11]])
		second, _ := strconv.Atoi(stem[idx[12]:idx[13]])

		if !isPlausibleRecordingYear(year) || month < 1 || month > 12 || day < 1 || day > 31 ||
			hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 59 {
			continue
		}

		rest := stem[end:]
		var nsec int
		if len(rest) >= 2 && rest[0] == '.' && isASCIIDigit(rest[1]) {
			frac, nextRest, ok := parseFractionalSeconds(rest)
			if ok {
				nsec = frac
				rest = nextRest
			}
		}

		useLoc, tzOK := parseFilenameTimezoneSuffix(rest, defaultLoc)
		if !tzOK {
			continue
		}
		t := time.Date(year, time.Month(month), day, hour, minute, second, nsec, useLoc)
		if t.Year() != year || int(t.Month()) != month || t.Day() != day ||
			t.Hour() != hour || t.Minute() != minute || t.Second() != second {
			continue
		}
		return t.UTC(), true
	}
	return time.Time{}, false
}

func parseFilenameTimezoneSuffix(rest string, defaultLoc *time.Location) (*time.Location, bool) {
	if len(rest) == 0 {
		return defaultLoc, true
	}
	if rest[0] == 'Z' || rest[0] == 'z' {
		if len(rest) == 1 || (!isASCIILetter(rest[1]) && !isASCIIDigit(rest[1])) {
			return time.UTC, true
		}
		return defaultLoc, true
	}
	if rest[0] == '+' || rest[0] == '-' {
		sign := 1
		if rest[0] == '-' {
			sign = -1
		}
		if len(rest) >= 6 && isASCIIDigit(rest[1]) && isASCIIDigit(rest[2]) && rest[3] == ':' &&
			isASCIIDigit(rest[4]) && isASCIIDigit(rest[5]) &&
			(len(rest) == 6 || !isASCIIDigit(rest[6])) {
			hh := twoDigits(rest[1], rest[2])
			mm := twoDigits(rest[4], rest[5])
			if hh > 23 || mm > 59 {
				return nil, false
			}
			return time.FixedZone("", sign*(hh*3600+mm*60)), true
		}
		if len(rest) >= 5 && isASCIIDigit(rest[1]) && isASCIIDigit(rest[2]) &&
			isASCIIDigit(rest[3]) && isASCIIDigit(rest[4]) &&
			(len(rest) == 5 || !isASCIIDigit(rest[5])) {
			hh := twoDigits(rest[1], rest[2])
			mm := twoDigits(rest[3], rest[4])
			if hh > 23 || mm > 59 {
				return nil, false
			}
			return time.FixedZone("", sign*(hh*3600+mm*60)), true
		}
	}
	return defaultLoc, true
}

func isPlausibleRecordingYear(year int) bool {
	return year >= minRecordingYear && year <= maxRecordingYear
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isWAVHeaderPrefix(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	magicLen := min(len(b), 4)
	if !bytes.Equal(b[:magicLen], []byte("RIFF")[:magicLen]) &&
		!bytes.Equal(b[:magicLen], []byte("RF64")[:magicLen]) {
		return false
	}
	if len(b) > 8 {
		waveLen := min(len(b)-8, 4)
		if !bytes.Equal(b[8:8+waveLen], []byte("WAVE")[:waveLen]) {
			return false
		}
	}
	return true
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
