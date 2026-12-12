package ingest

import (
	"context"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type AudioProbe struct {
	Channels     int
	SampleRateHz int
	DurationMs   int64
}

// ProbeAudio inspects a local audio file for channel count, sample rate, and duration.
// WAV files are parsed directly in pure Go; other formats fall back to ffprobe if installed.
func ProbeAudio(ctx context.Context, path string) (AudioProbe, error) {
	if strings.EqualFold(filepath.Ext(path), ".wav") {
		if probe, err := probeWAV(path); err == nil {
			return probe, nil
		}
	}
	// Also try WAV header sniff regardless of temp extension (e.g. .tmp).
	if probe, err := probeWAV(path); err == nil {
		return probe, nil
	}
	return probeWithFFprobe(ctx, path)
}

func probeWAV(path string) (AudioProbe, error) {
	f, err := os.Open(path)
	if err != nil {
		return AudioProbe{}, err
	}
	defer f.Close()

	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return AudioProbe{}, err
	}
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return AudioProbe{}, errors.New("not a RIFF/WAVE file")
	}

	var (
		hasFmt       bool
		hasData      bool
		channels     int
		sampleRateHz int
		byteRate     uint32
		dataSize     uint32
	)

	var chunkHdr [8]byte
	for {
		if _, err := io.ReadFull(f, chunkHdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return AudioProbe{}, err
		}
		chunkID := string(chunkHdr[0:4])
		chunkSize := binary.LittleEndian.Uint32(chunkHdr[4:8])

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return AudioProbe{}, errors.New("wav fmt chunk too short")
			}
			var fmtBuf [16]byte
			if _, err := io.ReadFull(f, fmtBuf[:]); err != nil {
				return AudioProbe{}, err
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
					return AudioProbe{}, err
				}
			}
		case "data":
			dataSize = chunkSize
			hasData = true
			if hasFmt {
				goto done
			}
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return AudioProbe{}, err
			}
		default:
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return AudioProbe{}, err
			}
		}
	}

done:
	if !hasFmt {
		return AudioProbe{}, errors.New("wav missing fmt chunk")
	}

	var durationMs int64
	if hasData && byteRate > 0 {
		durationMs = int64(math.Round(float64(dataSize) * 1000.0 / float64(byteRate)))
	}
	return AudioProbe{
		Channels:     channels,
		SampleRateHz: sampleRateHz,
		DurationMs:   durationMs,
	}, nil
}

type ffprobeOutput struct {
	Streams []struct {
		Channels   int    `json:"channels"`
		SampleRate string `json:"sample_rate"`
		Duration   string `json:"duration"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func probeWithFFprobe(ctx context.Context, path string) (AudioProbe, error) {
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
		"-show_entries", "stream=channels,sample_rate,duration:format=duration",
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
	return p, nil
}
