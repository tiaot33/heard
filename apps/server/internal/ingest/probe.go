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
	wavUnknownChunkSize uint32 = 0xFFFFFFFF
	minRecordingYear           = 2000
	maxRecordingYear           = 2100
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
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return wavProbeResult{}, errors.New("not a RIFF/WAVE file")
	}
	riffSize := binary.LittleEndian.Uint32(header[4:8])

	var (
		hasFmt             bool
		hasData            bool
		incomplete         bool
		channels           int
		sampleRateHz       int
		byteRate           uint32
		effectiveDataBytes int64
	)

	var chunkHdr [8]byte
	for {
		if _, err := io.ReadFull(f, chunkHdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return wavProbeResult{}, err
		}
		chunkID := string(chunkHdr[0:4])
		chunkSize := binary.LittleEndian.Uint32(chunkHdr[4:8])

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return wavProbeResult{}, errors.New("wav fmt chunk too short")
			}
			var fmtBuf [16]byte
			if _, err := io.ReadFull(f, fmtBuf[:]); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					incomplete = riffSize != wavUnknownChunkSize && int64(riffSize)+8 > fileSize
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

			switch {
			case chunkSize == wavUnknownChunkSize:
				effectiveDataBytes = availableBytes
			case int64(chunkSize) > availableBytes:
				effectiveDataBytes = availableBytes
				incomplete = true
			default:
				effectiveDataBytes = int64(chunkSize)
			}

			if hasFmt || chunkSize == wavUnknownChunkSize {
				goto done
			}
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return wavProbeResult{}, err
			}
		default:
			if chunkSize == wavUnknownChunkSize {
				goto done
			}
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return wavProbeResult{}, err
			}
		}
	}

done:
	if !hasData && riffSize != wavUnknownChunkSize && int64(riffSize)+8 > fileSize {
		incomplete = true
	}
	if !hasFmt {
		return wavProbeResult{Incomplete: incomplete}, errors.New("wav missing fmt chunk")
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
	if p.CreationTime == nil && len(parsed.Streams) > 0 {
		if raw := extractTagCaseInsensitive(parsed.Streams[0].Tags, "creation_time"); raw != "" {
			if ts, ok := parseContainerCreationTimeInLocation(raw, defaultLoc); ok {
				p.CreationTime = new(ts)
			}
		}
	}
	return p, nil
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
	riffLen := min(len(b), 4)
	if !bytes.Equal(b[:riffLen], []byte("RIFF")[:riffLen]) {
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
