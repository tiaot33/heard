package pipeline

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	DefaultMinChunkRunes = db.DefaultMinChunkRunes
	DefaultMaxChunkRunes = db.DefaultMaxChunkRunes
)

func BuildSemanticChunks(sessionID string, segments []db.TranscriptSegment, minRunes, maxRunes int, createdAt string) []db.SemanticChunk {
	return db.BuildSemanticChunksWithDisplayNames(sessionID, segments, nil, minRunes, maxRunes, createdAt)
}

func BuildSemanticChunksWithDisplayNames(
	sessionID string,
	segments []db.TranscriptSegment,
	displayNames map[string]string,
	minRunes int,
	maxRunes int,
	createdAt string,
) []db.SemanticChunk {
	return db.BuildSemanticChunksWithDisplayNames(sessionID, segments, displayNames, minRunes, maxRunes, createdAt)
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
