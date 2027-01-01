package blob

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	// RecipeMagic identifies binary RHM1 chunk recipes.
	RecipeMagic = "RHM1"
	// RecipeVersion is the current binary recipe format version.
	RecipeVersion uint32 = 1
	// RecipeHeaderSize is magic (4) + version (4) + total size (8).
	RecipeHeaderSize = 16
	// RecipeEntrySize is sha256 (32) + chunk size (4).
	RecipeEntrySize = 36
	// RecipeMaxChunkSize is the maximum single chunk size accepted in a recipe.
	// Keeping this higher than the chunker's MaxChunkSize allows larger chunkers
	// in future releases without breaking wire decoding.
	RecipeMaxChunkSize uint32 = 8 << 20
	// MaxRecipeChunks caps chunks in one recipe (<= 2.25 MiB encoded).
	MaxRecipeChunks = 65_536
	// MaxRecipeBytes is the largest valid encoded recipe.
	MaxRecipeBytes = RecipeHeaderSize + MaxRecipeChunks*RecipeEntrySize
)

// ErrBadRecipe reports a malformed, oversized, or digest-mismatched chunk recipe.
var ErrBadRecipe = errors.New("chunk recipe is invalid")

// ChunkDesc describes one chunk inside a recipe.
type ChunkDesc struct {
	Digest [32]byte
	Size   uint32
}

// ChunkDigestString returns the canonical "sha256:<64-hex>" string for d.
func ChunkDigestString(d [32]byte) string {
	return "sha256:" + hex.EncodeToString(d[:])
}

// ParseChunkDigest parses a canonical "sha256:<64-hex>" string into 32 bytes.
func ParseChunkDigest(s string) ([32]byte, bool) {
	var out [32]byte
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return out, false
	}
	_, err := hex.Decode(out[:], []byte(h))
	return out, err == nil
}

// EncodeRecipe encodes total and chunks into the compact RHM1 binary format.
func EncodeRecipe(total int64, chunks []ChunkDesc) ([]byte, error) {
	if total < 0 {
		return nil, fmt.Errorf("%w: negative total size %d", ErrBadRecipe, total)
	}
	if len(chunks) > MaxRecipeChunks {
		return nil, fmt.Errorf("%w: too many chunks (%d)", ErrBadRecipe, len(chunks))
	}
	var sum int64
	for i, c := range chunks {
		if c.Size == 0 || c.Size > RecipeMaxChunkSize {
			return nil, fmt.Errorf("%w: chunk %d has invalid size %d", ErrBadRecipe, i, c.Size)
		}
		if sum > math.MaxInt64-int64(c.Size) {
			return nil, fmt.Errorf("%w: total size overflow", ErrBadRecipe)
		}
		sum += int64(c.Size)
	}
	if sum != total {
		return nil, fmt.Errorf("%w: chunk sizes sum to %d, want %d", ErrBadRecipe, sum, total)
	}
	out := make([]byte, RecipeHeaderSize+len(chunks)*RecipeEntrySize)
	copy(out[0:4], RecipeMagic)
	binary.BigEndian.PutUint32(out[4:8], RecipeVersion)
	binary.BigEndian.PutUint64(out[8:16], uint64(total))
	off := RecipeHeaderSize
	for _, c := range chunks {
		copy(out[off:off+32], c.Digest[:])
		binary.BigEndian.PutUint32(out[off+32:off+36], c.Size)
		off += RecipeEntrySize
	}
	return out, nil
}

// DecodeRecipe validates and decodes an RHM1 binary recipe. If wantTotal >= 0,
// the recipe's TotalSize must equal wantTotal.
func DecodeRecipe(b []byte, wantTotal int64) ([]ChunkDesc, int64, error) {
	if len(b) < RecipeHeaderSize || len(b) > MaxRecipeBytes {
		return nil, 0, fmt.Errorf("%w: invalid recipe length %d", ErrBadRecipe, len(b))
	}
	if string(b[0:4]) != RecipeMagic {
		return nil, 0, fmt.Errorf("%w: bad magic", ErrBadRecipe)
	}
	if ver := binary.BigEndian.Uint32(b[4:8]); ver != RecipeVersion {
		return nil, 0, fmt.Errorf("%w: unsupported version %d", ErrBadRecipe, ver)
	}
	rawTotal := binary.BigEndian.Uint64(b[8:16])
	if rawTotal > math.MaxInt64 {
		return nil, 0, fmt.Errorf("%w: total size overflow", ErrBadRecipe)
	}
	total := int64(rawTotal)
	if wantTotal >= 0 && total != wantTotal {
		return nil, 0, fmt.Errorf("%w: recipe size %d does not match %d", ErrBadRecipe, total, wantTotal)
	}
	body := b[RecipeHeaderSize:]
	if len(body)%RecipeEntrySize != 0 {
		return nil, 0, fmt.Errorf("%w: truncated entry table", ErrBadRecipe)
	}
	count := len(body) / RecipeEntrySize
	if count > MaxRecipeChunks {
		return nil, 0, fmt.Errorf("%w: too many chunks (%d)", ErrBadRecipe, count)
	}
	if total == 0 && count != 0 {
		return nil, 0, fmt.Errorf("%w: empty blob cannot have chunks", ErrBadRecipe)
	}
	chunks := make([]ChunkDesc, count)
	var sum int64
	off := 0
	for i := range count {
		copy(chunks[i].Digest[:], body[off:off+32])
		sz := binary.BigEndian.Uint32(body[off+32 : off+36])
		if sz == 0 || sz > RecipeMaxChunkSize {
			return nil, 0, fmt.Errorf("%w: chunk %d has invalid size %d", ErrBadRecipe, i, sz)
		}
		if sum > total-int64(sz) {
			return nil, 0, fmt.Errorf("%w: chunk sizes exceed total %d", ErrBadRecipe, total)
		}
		sum += int64(sz)
		chunks[i].Size = sz
		off += RecipeEntrySize
	}
	if sum != total {
		return nil, 0, fmt.Errorf("%w: chunk sizes sum to %d, want %d", ErrBadRecipe, sum, total)
	}
	return chunks, total, nil
}

// RecipeOffsets returns the starting byte offset of each chunk in chunks.
func RecipeOffsets(chunks []ChunkDesc) []int64 {
	offs := make([]int64, len(chunks))
	var cur int64
	for i, c := range chunks {
		offs[i] = cur
		cur += int64(c.Size)
	}
	return offs
}
