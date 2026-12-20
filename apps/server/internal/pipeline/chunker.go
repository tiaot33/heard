package pipeline

import (
	"encoding/binary"
	json "encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	DefaultMinChunkRunes = 300
	DefaultMaxChunkRunes = 500
)

type chunkPiece struct {
	speaker   string
	startMs   int64
	endMs     int64
	formatted string
	runeLen   int
}

func BuildSemanticChunks(sessionID string, segments []db.TranscriptSegment, minRunes, maxRunes int, createdAt string) []db.SemanticChunk {
	return BuildSemanticChunksWithDisplayNames(sessionID, segments, nil, minRunes, maxRunes, createdAt)
}

func BuildSemanticChunksWithDisplayNames(
	sessionID string,
	segments []db.TranscriptSegment,
	displayNames map[string]string,
	minRunes int,
	maxRunes int,
	createdAt string,
) []db.SemanticChunk {
	if len(segments) == 0 {
		return nil
	}
	if minRunes <= 0 {
		minRunes = DefaultMinChunkRunes
	}
	if maxRunes < minRunes {
		maxRunes = max(DefaultMaxChunkRunes, minRunes)
	}

	var (
		chunks     []db.SemanticChunk
		curPieces  []chunkPiece
		curRunes   int
		chunkIndex int
	)

	flush := func() {
		if len(curPieces) == 0 {
			return
		}
		var (
			b        strings.Builder
			speakers []string
			startMs  = curPieces[0].startMs
			endMs    = curPieces[0].endMs
		)
		for i, p := range curPieces {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.formatted)
			if p.startMs < startMs {
				startMs = p.startMs
			}
			if p.endMs > endMs {
				endMs = p.endMs
			}
			if !slices.Contains(speakers, p.speaker) {
				speakers = append(speakers, p.speaker)
			}
		}
		spkBytes, _ := json.Marshal(speakers)
		chunks = append(chunks, db.SemanticChunk{
			ID:                uuid.NewV7().String(),
			SessionID:         sessionID,
			ChunkIndex:        chunkIndex,
			StartMs:           startMs,
			EndMs:             max(startMs, endMs),
			SpeakerLabelsJSON: string(spkBytes),
			Text:              b.String(),
			CreatedAt:         createdAt,
		})
		chunkIndex++
		curPieces = curPieces[:0]
		curRunes = 0
	}

	appendPiece := func(p chunkPiece) {
		if len(curPieces) == 0 {
			curPieces = append(curPieces, p)
			curRunes = p.runeLen
			return
		}
		curPieces = append(curPieces, p)
		curRunes += 1 + p.runeLen
	}

	for _, seg := range segments {
		text := strings.TrimSpace(seg.EffectiveText())
		if text == "" {
			continue
		}
		speaker := seg.SpeakerLabel
		if speaker == "" {
			speaker = "spk_0"
		}
		displaySpeaker := speaker
		if dn := strings.TrimSpace(displayNames[speaker]); dn != "" {
			displaySpeaker = dn
		}
		prefix := displaySpeaker + ": "
		prefixRunes := utf8.RuneCountInString(prefix)
		runes := []rune(text)
		totalContent := len(runes)
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		spanMs := endMs - startMs

		offset := 0
		for offset < totalContent {
			if offset > 0 {
				for offset < totalContent && (runes[offset] == ' ' || runes[offset] == '\t' || runes[offset] == '\n') {
					offset++
				}
				if offset >= totalContent {
					break
				}
			}

			remain := totalContent - offset
			sep := 0
			if len(curPieces) > 0 {
				sep = 1
			}

			if curRunes+sep+prefixRunes+remain <= maxRunes {
				partText := strings.TrimSpace(string(runes[offset:]))
				if partText != "" {
					partStart := startMs + (spanMs*int64(offset))/int64(totalContent)
					f := prefix + partText
					appendPiece(chunkPiece{
						speaker:   speaker,
						startMs:   partStart,
						endMs:     max(partStart, endMs),
						formatted: f,
						runeLen:   utf8.RuneCountInString(f),
					})
				}
				break
			}

			if len(curPieces) > 0 && curRunes >= minRunes {
				flush()
				continue
			}

			availContent := maxRunes - curRunes - sep - prefixRunes
			if availContent < 1 {
				if len(curPieces) > 0 {
					flush()
					continue
				}
				availContent = 1
			}

			takeMax := min(remain, availContent)
			minContent := max(1, min(takeMax, minRunes-curRunes-sep-prefixRunes))
			take := chooseSplitLength(runes[offset:offset+takeMax], minContent)

			partText := strings.TrimSpace(string(runes[offset : offset+take]))
			if partText != "" {
				partStart := startMs + (spanMs*int64(offset))/int64(totalContent)
				partEnd := startMs + (spanMs*int64(offset+take))/int64(totalContent)
				f := prefix + partText
				appendPiece(chunkPiece{
					speaker:   speaker,
					startMs:   partStart,
					endMs:     max(partStart, partEnd),
					formatted: f,
					runeLen:   utf8.RuneCountInString(f),
				})
				flush()
			}
			offset += take
		}
	}
	flush()

	return chunks
}

func chooseSplitLength(window []rune, minLen int) int {
	n := len(window)
	if n <= 1 {
		return n
	}
	minIdx := max(0, min(n, minLen)-1)

	for i := n - 1; i >= minIdx; i-- {
		if isSentenceBoundary(window[i]) {
			return i + 1
		}
	}
	for i := n - 1; i >= minIdx; i-- {
		if isClauseBoundary(window[i]) {
			return i + 1
		}
	}
	return n
}

func isSentenceBoundary(r rune) bool {
	switch r {
	case '。', '！', '？', '.', '!', '?', '\n':
		return true
	default:
		return false
	}
}

func isClauseBoundary(r rune) bool {
	switch r {
	case '；', ';', '，', ',', '、', ' ':
		return true
	default:
		return false
	}
}

func EncodeFloat32Blob(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:(i+1)*4], math.Float32bits(v))
	}
	return buf
}

func DecodeFloat32Blob(blob []byte) ([]float32, error) {
	if len(blob)%4 != 0 {
		return nil, fmt.Errorf("invalid float32 blob length %d: must be a multiple of 4", len(blob))
	}
	if len(blob) == 0 {
		return nil, nil
	}
	vec := make([]float32, len(blob)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : (i+1)*4]))
	}
	return vec, nil
}
