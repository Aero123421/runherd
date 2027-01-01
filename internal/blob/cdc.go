package blob

import (
	"crypto/sha256"
	"io"
)

const (
	// MinChunkSize is the smallest chunk Normalized FastCDC produces before EOF.
	MinChunkSize = 256 << 10 // 256 KiB
	// AvgChunkSize is the target mean chunk size for Normalized FastCDC.
	AvgChunkSize = 1 << 20 // 1 MiB
	// MaxChunkSize is the largest chunk Normalized FastCDC produces.
	MaxChunkSize = 2 << 20 // 2 MiB
	// MinChunkedBlob is the threshold below which blobs stay unindexed flat files.
	MinChunkedBlob = 1 << 20 // 1 MiB

	// Normalized FastCDC masks applied to the top bits of the rolling Gear hash
	// so every tested bit reflects the preceding 64-byte window.
	// Before AvgChunkSize: p = 2^-21 (tighter); from AvgChunkSize: p = 2^-19.
	cdcMaskS = uint64(((1 << 21) - 1) << (64 - 21))
	cdcMaskL = uint64(((1 << 19) - 1) << (64 - 19))
)

// gearTable holds deterministic 64-bit random constants for the Gear rolling hash.
var gearTable [256]uint64

func init() {
	// SplitMix64 seeded with SHA-256 H0 constant.
	x := uint64(0x6a09e667f3bcc908)
	for i := range gearTable {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		gearTable[i] = z ^ (z >> 31)
	}
}

// findCut returns the byte length of the next chunk within buf using Normalized
// FastCDC. buf must be non-empty and at most MaxChunkSize bytes.
func findCut(buf []byte, eof bool) int {
	n := len(buf)
	if n <= MinChunkSize {
		if eof {
			return n
		}
		return n
	}
	limit := min(n, MaxChunkSize)
	mid := min(AvgChunkSize, limit)

	var h uint64
	// Seed the 64-byte rolling window just before MinChunkSize so the first
	// tested position reflects real content bytes.
	start := max(MinChunkSize-64, 0)
	for i := start; i < MinChunkSize; i++ {
		h = (h << 1) + gearTable[buf[i]]
	}
	for i := MinChunkSize; i < mid; i++ {
		h = (h << 1) + gearTable[buf[i]]
		if h&cdcMaskS == 0 {
			return i + 1
		}
	}
	for i := mid; i < limit; i++ {
		h = (h << 1) + gearTable[buf[i]]
		if h&cdcMaskL == 0 {
			return i + 1
		}
	}
	return limit
}

// SplitCDC splits r into deterministic Normalized FastCDC chunks and calls fn
// with each chunk's SHA-256 digest and raw bytes. The slice passed to fn is
// reused across calls.
func SplitCDC(r io.Reader, fn func(digest [32]byte, data []byte) error) error {
	buf := make([]byte, MaxChunkSize)
	have := 0
	eof := false
	for {
		if !eof && have < len(buf) {
			n, err := io.ReadFull(r, buf[have:])
			have += n
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				eof = true
			} else if err != nil {
				return err
			}
		}
		if have == 0 {
			return nil
		}
		cut := findCut(buf[:have], eof)
		chunk := buf[:cut]
		if err := fn(sha256.Sum256(chunk), chunk); err != nil {
			return err
		}
		if cut < have {
			copy(buf, buf[cut:have])
		}
		have -= cut
		if eof && have == 0 {
			return nil
		}
	}
}

// IndexCDC reads r and returns its total length and FastCDC chunk descriptors.
func IndexCDC(r io.Reader) (total int64, chunks []ChunkDesc, err error) {
	err = SplitCDC(r, func(digest [32]byte, data []byte) error {
		if len(chunks) >= MaxRecipeChunks {
			return ErrBadRecipe
		}
		total += int64(len(data))
		chunks = append(chunks, ChunkDesc{Digest: digest, Size: uint32(len(data))})
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return total, chunks, nil
}
