package disk

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"
)

// QCOW2 is described in docs/interop/qcow2.rst of QEMU. The file consists of
// clusters. The L1 table has the positions of the L2 tables, and those have the
// positions of the clusters of the disk. All numbers are big-endian.

// qcow2Header is the beginning of the file. Extensions follow it.
type qcow2Header struct {
	Magic            [4]byte
	Version          uint32
	BackingAt        uint64
	BackingSize      uint32
	ClusterBits      uint32
	Size             uint64
	Encryption       uint32
	L1Size           uint32 // in entries
	L1At             uint64
	RefTableAt       uint64
	RefTableClusters uint32
	Snapshots        uint32
	SnapshotsAt      uint64

	// Only in version 3.
	Incompatible  uint64
	Compatible    uint64
	Autoclear     uint64
	RefcountOrder uint32
	Length        uint32 // of this header
	Compression   uint8  // may be missing
	_             [7]uint8
}

const (
	qcow2V2Length = 72
	qcow2V3Length = 104 // without Compression
	qcow2Length   = 112

	// The types of the header extensions.
	extEnd     = 0
	extFormat  = 0xe2792aca // the format of the backing file
	extFeature = 0x6803f857 // the names of features

	// Entries of L1 and L2 tables.
	entryAt         = 0x00fffffffffffe00 // the bits that are a position in the file
	entryCopied     = 1 << 63            // nothing else refers to this cluster
	entryCompressed = 1 << 62
	entryZero       = 1

	// QEMU opens no files with more than this.
	maxBacking  = 1023
	maxL1       = 32 << 20
	maxRefTable = 8 << 20
)

// qcow2 is an open QCOW2 file.
type qcow2 struct {
	qcow2Header
	file          *io.SectionReader
	size          int64 // of the disk
	cluster       int64 // size of a cluster
	backing       string
	backingFormat Format
}

const makeCopy = `make a plain copy with "qemu-img convert -O qcow2"`

func openQCOW2(file *io.SectionReader) (image, error) {
	q, err := readQCOW2(file)
	if err != nil {
		return nil, err
	}
	return &mapped{
		Info:          Info{Format: QCOW2, Size: q.size, Backing: q.backing},
		file:          file,
		find:          q.find,
		validate:      q.validate,
		backingFormat: q.backingFormat,
	}, nil
}

// readQCOW2 reads the first cluster of a QCOW2 file, and refuses files that
// cannot be read or are damaged.
func readQCOW2(file *io.SectionReader) (*qcow2, error) {
	q := &qcow2{file: file}
	var head [qcow2Length]byte
	if _, err := file.ReadAt(head[:], 0); err != nil && err != io.EOF {
		return nil, err
	}
	if _, err := binary.Decode(head[:], binary.BigEndian, &q.qcow2Header); err != nil {
		return nil, err
	}
	switch q.Version {
	case 2:
		q.Incompatible, q.Autoclear, q.Compression = 0, 0, 0
		q.RefcountOrder, q.Length = 4, qcow2V2Length
	case 3:
		if q.Length == qcow2V3Length {
			q.Compression = 0
		}
	default:
		return nil, fmt.Errorf("version %d of QCOW is not supported; %s", q.Version, makeCopy)
	}
	if q.ClusterBits < 9 || q.ClusterBits > 21 {
		return nil, damaged("clusters of 2^%d bytes", q.ClusterBits)
	}
	q.cluster = 1 << q.ClusterBits

	first := make([]byte, min(q.cluster, file.Size()))
	if err := readFull(file, first, 0); err != nil {
		return nil, err
	}
	end := uint64(len(first))
	if q.Version == 3 && (q.Length < qcow2V3Length || q.Length%8 != 0 || uint64(q.Length) > end) {
		return nil, damaged("a header of %d bytes", q.Length)
	}
	if q.BackingAt != 0 {
		if q.BackingAt > end || uint64(q.BackingSize) > min(end-q.BackingAt, maxBacking) {
			return nil, damaged("the name of the backing file is not in the header")
		}
		end = q.BackingAt
		q.backing = string(first[end:][:q.BackingSize])
	}
	var features []byte
	for at := uint64(q.Length); at+8 <= end; {
		kind, n := binary.BigEndian.Uint32(first[at:]), uint64(binary.BigEndian.Uint32(first[at+4:]))
		at += 8
		if kind == extEnd {
			break
		}
		if n > end-at {
			return nil, damaged("a header extension is too long")
		}
		switch kind {
		case extFormat:
			q.backingFormat = Format(first[at:][:n])
		case extFeature:
			features = first[at:][:n]
		}
		at += (n + 7) &^ 7
	}
	if err := q.checkFeatures(features); err != nil {
		return nil, err
	}

	var err error
	if q.size, err = diskSize(q.Size); err != nil {
		return nil, err
	}
	switch table := int64(q.L1Size) * 8; {
	case table > maxL1:
		return nil, damaged("an L1 table of %d bytes", table)
	case int64(q.L1Size) < q.entriesFor(q.size):
		return nil, damaged("the L1 table is too short for a disk of %d bytes", q.size)
	case q.L1At%uint64(q.cluster) != 0:
		return nil, damaged("the L1 table is not at the beginning of a cluster")
	case q.L1At > uint64(file.Size()) || table > file.Size()-int64(q.L1At):
		return nil, errCut
	}
	return q, nil
}

// checkFeatures refuses images that use what is not supported here. names is the
// table with the names of the features, if the file has one.
func (q *qcow2) checkFeatures(names []byte) error {
	if q.Encryption != 0 {
		return errors.New("the image is encrypted; " + makeCopy)
	}
	if q.Incompatible == 0 {
		if q.Compression != 0 {
			return damaged("compression of type %d without the feature bit for it", q.Compression)
		}
		return nil
	}
	bit := bits.TrailingZeros64(q.Incompatible)
	switch bit {
	case 0:
		return errors.New(`the image was not closed properly; repair it with "qemu-img check -r all"`)
	case 1:
		return errors.New(`the image is marked as corrupt; repair it with "qemu-img check -r all"`)
	case 2:
		return errors.New("the image keeps its data in an external data file; " + makeCopy)
	case 3:
		return errors.New("the image is not compressed with zlib but with zstd; " + makeCopy)
	case 4:
		return errors.New("the image has subclusters (extended L2 entries); " + makeCopy)
	}
	name := fmt.Sprintf("bit %d", bit)
	for ; len(names) >= 48; names = names[48:] {
		if names[0] == 0 && int(names[1]) == bit {
			name = strings.TrimRight(string(names[2:48]), "\x00")
		}
	}
	return fmt.Errorf("the image needs the feature %q, which is not supported; %s", name, makeCopy)
}

// entriesFor returns how many entries the L1 table of a disk has.
func (q *qcow2) entriesFor(size int64) int64 {
	perEntry := q.cluster / 8 * q.cluster
	return (size + perEntry - 1) / perEntry
}

// find is the one for mapped. It does not keep the tables in memory: the system
// does that well enough, and they can be very large.
func (q *qcow2) find(off, n int64) (extent, error) {
	perTable := q.cluster / 8
	index, in := off/q.cluster, off%q.cluster
	l1, l2 := index/perTable, index%perTable

	if l1 >= int64(q.L1Size) { // behind the end of the disk, see growQCOW2
		return extent{kind: missing, n: n}, nil
	}
	var entry [8]byte
	if err := readFull(q.file, entry[:], int64(q.L1At)+l1*8); err != nil {
		return extent{}, err
	}
	table := int64(binary.BigEndian.Uint64(entry[:]) & entryAt)
	if table == 0 {
		return extent{kind: missing, n: min(n, (perTable-l2)*q.cluster-in)}, nil
	}
	if table%q.cluster != 0 {
		return extent{}, damaged("the L2 table at byte %d is not at the beginning of a cluster", table)
	}
	count := min((in+n+q.cluster-1)/q.cluster, perTable-l2)
	e, err := lookUp(q.file, table+l2*8, count, binary.BigEndian, q.entry)
	if err != nil {
		return extent{}, err
	}
	switch e.kind {
	case packed:
		e.skip = in
	case stored:
		// The file may end inside its last cluster. The rest of that is zero.
		if left := q.file.Size() - e.at; left < e.n {
			if in >= left {
				e.kind = zero
			} else {
				e.n = left
			}
		}
		e.at += in
	}
	e.n = min(n, e.n-in)
	return e, nil
}

// entry returns the cluster that an entry of an L2 table stands for.
func (q *qcow2) entry(v uint64) (extent, error) {
	e := extent{n: q.cluster}
	switch {
	case v&entryCompressed != 0:
		// The higher bits are the number of sectors after the first.
		sizeBits := q.ClusterBits - 8
		atBits := 62 - sizeBits
		e.kind = packed
		e.at = int64(v & (1<<atBits - 1))
		e.size = int64(v>>atBits&(1<<sizeBits-1)+1)*sector - e.at%sector
	case v&entryZero != 0 && q.Version < 3:
		return e, damaged("an L2 table has a zero cluster, which came with version 3")
	case v&entryZero != 0:
		e.kind = zero
	case v&entryAt != 0:
		e.kind = stored
		e.at = int64(v & entryAt)
		if e.at%q.cluster != 0 {
			return e, damaged("the data at byte %d is not at the beginning of a cluster", e.at)
		}
		if e.at >= q.file.Size() {
			return e, errCut
		}
	}
	return e, nil
}

const maxValidateSeenL2 = 262144 // bounds memory used to deduplicate L2 table scans

// validate verifies the L1 table and every referenced L2 table and cluster
// range without materializing sparse contents.
func (q *qcow2) validate(ctx context.Context) error {
	return q.validateWithLimit(ctx, maxValidateSeenL2)
}

func (q *qcow2) validateWithLimit(ctx context.Context, maxSeenL2 int) error {
	if q.RefcountOrder > 6 {
		return damaged("refcount order %d", q.RefcountOrder)
	}
	if q.RefTableAt != 0 || q.RefTableClusters != 0 {
		if q.RefTableAt == 0 || q.RefTableClusters == 0 || q.RefTableAt%uint64(q.cluster) != 0 || uint64(q.RefTableClusters) > uint64(maxRefTable)/uint64(q.cluster) {
			return damaged("the table of the reference counts has no valid place")
		}
		refBytes := int64(q.RefTableClusters) * q.cluster
		if q.RefTableAt > uint64(q.file.Size()) || refBytes > q.file.Size()-int64(q.RefTableAt) {
			return errCut
		}
		refBuf := make([]byte, min(refBytes, 64<<10))
		for off := int64(0); off < refBytes; {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(int64(len(refBuf)), refBytes-off)
			if err := readFull(q.file, refBuf[:n], int64(q.RefTableAt)+off); err != nil {
				return err
			}
			for i := int64(0); i < n; i += 8 {
				block := int64(binary.BigEndian.Uint64(refBuf[i:]))
				if block == 0 {
					continue
				}
				if block&^entryAt != 0 || block%q.cluster != 0 {
					return damaged("the refcount block at byte %d is not at the beginning of a cluster", block)
				}
				if block >= q.file.Size() || q.cluster > q.file.Size()-block {
					return errCut
				}
			}
			off += n
		}
	}
	l1Bytes := int64(q.L1Size) * 8
	if l1Bytes == 0 {
		return nil
	}
	l1Buf := make([]byte, min(l1Bytes, 64<<10))
	l2Buf := make([]byte, q.cluster)
	var seen map[int64]struct{}
	if q.L1Size > 1 {
		seen = make(map[int64]struct{})
	}
	for off := int64(0); off < l1Bytes; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(l1Buf)), l1Bytes-off)
		if err := readFull(q.file, l1Buf[:n], int64(q.L1At)+off); err != nil {
			return err
		}
		for i := int64(0); i < n; i += 8 {
			table := int64(binary.BigEndian.Uint64(l1Buf[i:]) & entryAt)
			if table == 0 {
				continue
			}
			if table%q.cluster != 0 {
				return damaged("the L2 table at byte %d is not at the beginning of a cluster", table)
			}
			if table >= q.file.Size() || q.cluster > q.file.Size()-table {
				return errCut
			}
			if seen != nil {
				if _, ok := seen[table]; ok {
					continue
				}
				if len(seen) >= maxSeenL2 {
					return fmt.Errorf("the image has more than %d distinct L2 tables, which exceeds the validation limit; %s", maxSeenL2, makeCopy)
				}
				seen[table] = struct{}{}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := readFull(q.file, l2Buf, table); err != nil {
				return err
			}
			for j := int64(0); j < q.cluster; j += 8 {
				e, err := q.entry(binary.BigEndian.Uint64(l2Buf[j:]))
				if err != nil {
					return err
				}
				if e.kind == packed && (e.at == 0 || e.size <= 0 || e.at >= q.file.Size() || e.size-sector >= q.file.Size()-e.at) {
					return errCut
				}
			}
		}
		off += n
	}
	return nil
}
