package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// qcow2Layout writes a QCOW2 file with clusters of pieceSize bytes from its
// beginning to its end: header, L1 table, the data that belongs to an L2 table
// and then that table, the next data and its table, and at last the reference
// counts.
type qcow2Layout struct {
	f       *os.File
	size    int64
	backing string
	budget  *writeBudget
	next    int64  // position of the next cluster
	entries int64  // in l1, which has full clusters
	l1, l2  []byte // l2 is the table that is being filled
	index   int64  // its entry in l1, or -1
}

// l2Span is how much of the disk an L2 table covers.
const l2Span = pieceSize / 8 * pieceSize

func newQCOW2(f *os.File, size int64, backing string) *qcow2Layout {
	entries := max(1, (size+l2Span-1)/l2Span)
	l1 := make([]byte, roundUp(entries*8, pieceSize))
	return &qcow2Layout{
		f: f, size: size, backing: backing, next: pieceSize + int64(len(l1)),
		entries: entries, l1: l1, l2: make([]byte, pieceSize), index: -1,
	}
}

func (q *qcow2Layout) place(off int64) (int64, error) {
	if i := off / l2Span; i != q.index {
		if err := q.writeL2(); err != nil {
			return 0, err
		}
		q.index = i
	}
	at := q.next
	q.next += pieceSize
	binary.BigEndian.PutUint64(q.l2[off%l2Span/pieceSize*8:], uint64(at)|entryCopied)
	return at, nil
}

func (q *qcow2Layout) writeAt(p []byte, off int64) error {
	n := int64(len(p))
	if q.budget != nil {
		if err := q.budget.check(n); err != nil {
			return err
		}
	}
	if _, err := q.f.WriteAt(p, off); err != nil {
		return err
	}
	if q.budget != nil {
		q.budget.add(n)
	}
	return nil
}

func (q *qcow2Layout) writeL2() error {
	if q.index < 0 {
		return nil
	}
	if err := q.writeAt(q.l2, q.next); err != nil {
		return err
	}
	clear(q.l2)
	binary.BigEndian.PutUint64(q.l1[q.index*8:], uint64(q.next)|entryCopied)
	q.next += pieceSize
	return nil
}

func (q *qcow2Layout) finish() ([]byte, error) {
	if err := q.writeL2(); err != nil {
		return nil, err
	}

	// Every cluster in the file is used once, those with the counts as well. A
	// block has the counts, and a table has the positions of the blocks.
	const perBlock = pieceSize / 2
	first := q.next / pieceSize
	var blocks, table int64
	for n := int64(-1); n != blocks+table; {
		n = blocks + table
		blocks = (first + n + perBlock - 1) / perBlock
		table = roundUp(blocks*8, pieceSize) / pieceSize
	}

	var extensions []byte
	if q.backing != "" {
		extensions = binary.BigEndian.AppendUint32(extensions, extFormat)
		extensions = binary.BigEndian.AppendUint32(extensions, uint32(len(QCOW2)))
		extensions = append(extensions, QCOW2+"\x00\x00\x00"...) // filled up to 8 bytes
		extensions = append(extensions, make([]byte, 8)...)      // extEnd
	}
	headBytes := int64(qcow2Length + len(extensions) + len(q.backing))
	if q.budget != nil {
		remaining := int64(len(q.l1)) + (blocks+table)*pieceSize + headBytes
		if err := q.budget.checkNow(remaining); err != nil {
			return nil, err
		}
	}

	if err := q.writeAt(q.l1, pieceSize); err != nil {
		return nil, err
	}
	counts := bytes.Repeat([]byte{0, 1}, perBlock)
	positions := make([]byte, table*pieceSize)
	for i := range blocks {
		left := first + blocks + table - i*perBlock
		clear(counts[2*min(left, perBlock):])
		if err := q.writeAt(counts, q.next); err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint64(positions[i*8:], uint64(q.next))
		q.next += pieceSize
	}
	if err := q.writeAt(positions, q.next); err != nil {
		return nil, err
	}
	if q.budget != nil {
		if err := q.budget.check(headBytes); err != nil {
			return nil, err
		}
		q.budget.add(headBytes)
	}

	h := qcow2Header{
		Magic: [4]byte{'Q', 'F', 'I', 0xfb}, Version: 3, Length: qcow2Length,
		ClusterBits: 16, Size: uint64(q.size),
		L1Size: uint32(q.entries), L1At: pieceSize,
		RefTableAt: uint64(q.next), RefTableClusters: uint32(table), RefcountOrder: 4,
	}
	if q.backing != "" {
		h.BackingAt = uint64(qcow2Length + len(extensions))
		h.BackingSize = uint32(len(q.backing))
	}
	head, err := binary.Append(nil, binary.BigEndian, h)
	return append(append(head, extensions...), q.backing...), err
}

// growQCOW2 updates the disk size and, when needed, relocates tables. For v3
// images where multiple header fields change, the dirty bit guards the header
// update against partial writes. For v2 images (which lack a dirty bit),
// changed header fields are written and synced in an order where every
// intermediate state remains valid (at most leaving leaked clusters). Errors
// from freeing old tables, syncing, and closing are all returned.
func growQCOW2(path string, size int64) (err error) {
	img, err := open(path)
	if err != nil {
		return err
	}
	defer img.close()
	if err := checkZero(img, img.info().Size, size); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if e := f.Close(); err == nil {
			err = e
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	q, err := readQCOW2(io.NewSectionReader(f, 0, st.Size()))
	if err != nil {
		return err
	}
	if q.Snapshots != 0 || q.Autoclear != 0 {
		return errors.New("it has snapshots or bitmaps; " + makeCopy)
	}

	old := q.qcow2Header
	q.Size = uint64(size)
	var free func() error
	headEnd := qcow2EndSize
	if entries := q.entriesFor(size); entries > int64(old.L1Size) {
		if entries*8 > maxL1 {
			return errors.New("its clusters are too small for a disk of that size; " + makeCopy)
		}
		q.L1Size = uint32(entries)
		used, space := int64(old.L1Size)*8, roundUp(int64(old.L1Size)*8, q.cluster)
		if entries*8 <= space {
			headEnd = qcow2EndL1Size
			_, err = f.WriteAt(make([]byte, space-used), int64(old.L1At)+used)
		} else {
			headEnd = qcow2EndRefTable
			free, err = q.moveTables(f, old)
		}
		if err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
	}
	head, err := binary.Append(nil, binary.BigEndian, q.qcow2Header)
	if err != nil {
		return err
	}
	if err := writeQCOW2Header(f, old, q.qcow2Header, head, headEnd, nil); err != nil {
		return err
	}
	if free != nil {
		if err := free(); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
	}
	return nil
}

// Header field byte ranges in big-endian QCOW2 headers.
const (
	qcow2OffSize       = 24
	qcow2EndSize       = 32
	qcow2OffL1Size     = 36
	qcow2EndL1Size     = 40
	qcow2OffL1At       = 40
	qcow2EndL1At       = 48
	qcow2OffRefTableAt = 48
	qcow2EndRefTableAt = 56
	qcow2EndRefTable   = 60
	qcow2OffIncompat   = 72
)

type headerWrite struct {
	off, end int
}

// v2GrowSteps returns header writes ordered so every intermediate state of a
// QCOW2 v2 Grow stays valid (at most leaving leaked clusters). When
// RefTableClusters grows, RefTableAt and RefTableClusters are updated together
// (bytes [48:60] in sector 0) so the active refcount table always covers its
// own clusters.
func v2GrowSteps(old, next qcow2Header, headEnd int) []headerWrite {
	var steps []headerWrite
	if headEnd >= qcow2EndRefTable {
		if next.RefTableClusters != old.RefTableClusters {
			steps = append(steps, headerWrite{qcow2OffRefTableAt, qcow2EndRefTable})
		} else if next.RefTableAt != old.RefTableAt {
			steps = append(steps, headerWrite{qcow2OffRefTableAt, qcow2EndRefTableAt})
		}
		if next.L1At != old.L1At {
			steps = append(steps, headerWrite{qcow2OffL1At, qcow2EndL1At})
		}
	}
	if headEnd >= qcow2EndL1Size && next.L1Size != old.L1Size {
		steps = append(steps, headerWrite{qcow2OffL1Size, qcow2EndL1Size})
	}
	steps = append(steps, headerWrite{qcow2OffSize, qcow2EndSize})
	return steps
}

// writeQCOW2Header writes the changed header fields. afterStep, if non-nil, is
// invoked after each durable step (used by fault-injection tests).
func writeQCOW2Header(f *os.File, old, next qcow2Header, head []byte, headEnd int, afterStep func(step int) error) error {
	if next.Version == 3 {
		guardDirty := headEnd > qcow2EndSize
		if guardDirty {
			var dirty [8]byte
			binary.BigEndian.PutUint64(dirty[:], old.Incompatible|1)
			if _, err := f.WriteAt(dirty[:], qcow2OffIncompat); err != nil {
				return err
			}
			if err := f.Sync(); err != nil {
				return err
			}
		}
		if _, err := f.WriteAt(head[qcow2OffSize:headEnd], qcow2OffSize); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		if guardDirty {
			var clean [8]byte
			binary.BigEndian.PutUint64(clean[:], old.Incompatible)
			if _, err := f.WriteAt(clean[:], qcow2OffIncompat); err != nil {
				return err
			}
			if err := f.Sync(); err != nil {
				return err
			}
		}
		return nil
	}
	for i, s := range v2GrowSteps(old, next, headEnd) {
		if _, err := f.WriteAt(head[s.off:s.end], int64(s.off)); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		if afterStep != nil {
			if err := afterStep(i); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkZero makes sure that what comes to light when a disk grows is zero. That
// can be the rest of its last cluster, or the end of a larger backing file.
func checkZero(img image, off, end int64) error {
	buf := make([]byte, pieceSize)
	for {
		from, to, err := img.data(off, end)
		if err != nil || from == to {
			return err
		}
		p := buf[:min(to-from, pieceSize)]
		if err := img.read(p, from); err != nil {
			return err
		}
		if !isZero(p) {
			return errors.New("it has data behind its end; " + makeCopy)
		}
		off = from + int64(len(p))
	}
}

// moveTables writes a larger L1 table to the end of the file and sets q to it.
// The new clusters may need more blocks of reference counts, and those a larger
// table, so this one moves as well. free gives back the clusters of the old
// tables, once the header is written.
func (q *qcow2) moveTables(f *os.File, old qcow2Header) (free func() error, err error) {
	if q.RefcountOrder != 4 {
		return nil, errors.New("its reference counts do not have 16 bits; " + makeCopy)
	}
	oldSize := int64(old.RefTableClusters) * q.cluster
	if old.RefTableAt == 0 || old.RefTableAt%uint64(q.cluster) != 0 || oldSize == 0 || oldSize > maxRefTable {
		return nil, damaged("the table of the reference counts has no valid place")
	}
	positions := make([]byte, oldSize)
	if err := readFull(q.file, positions, int64(old.RefTableAt)); err != nil {
		return nil, err
	}

	perBlock := q.cluster / 2
	clusters := func(size int64) int64 { return (size + q.cluster - 1) / q.cluster }
	first := clusters(q.file.Size())
	l1 := clusters(int64(q.L1Size) * 8)
	var blocks []int64 // that are missing
	var table int64
	end := first + l1
	for n := int64(-1); n != end; {
		n = end
		blocks = blocks[:0]
		for i := first / perBlock; i <= (end-1)/perBlock; i++ {
			if i*8 >= oldSize || binary.BigEndian.Uint64(positions[i*8:]) == 0 {
				blocks = append(blocks, i)
			}
		}
		table = max(int64(old.RefTableClusters), clusters(((end-1)/perBlock+1)*8))
		if table*q.cluster > maxRefTable {
			return nil, errors.New("its clusters are too small for more reference counts; " + makeCopy)
		}
		end = first + l1 + table + int64(len(blocks))
	}

	// The new clusters are in this order: L1 table, table of the blocks, blocks.
	if err := f.Truncate(end * q.cluster); err != nil {
		return nil, err
	}
	content := make([]byte, int64(old.L1Size)*8)
	if err := readFull(q.file, content, int64(old.L1At)); err != nil {
		return nil, err
	}
	if _, err := f.WriteAt(content, first*q.cluster); err != nil {
		return nil, err
	}
	positions = append(positions, make([]byte, table*q.cluster-oldSize)...)
	for i, b := range blocks {
		binary.BigEndian.PutUint64(positions[b*8:], uint64(end-int64(len(blocks)-i))*uint64(q.cluster))
	}
	if _, err := f.WriteAt(positions, (first+l1)*q.cluster); err != nil {
		return nil, err
	}

	// count changes the reference counts of n clusters.
	count := func(cluster, n int64, from, to uint16) error {
		for ; n > 0; cluster, n = cluster+1, n-1 {
			block := int64(binary.BigEndian.Uint64(positions[cluster/perBlock*8:]) & entryAt)
			at := block + cluster%perBlock*2
			var b [2]byte
			if err := readFull(f, b[:], at); err != nil {
				return err
			}
			if block == 0 || block%q.cluster != 0 || binary.BigEndian.Uint16(b[:]) != from {
				return fmt.Errorf(`the reference count of cluster %d is wrong; repair the image with "qemu-img check -r all"`, cluster)
			}
			binary.BigEndian.PutUint16(b[:], to)
			if _, err := f.WriteAt(b[:], at); err != nil {
				return err
			}
		}
		return nil
	}
	countOld := func(to uint16) error {
		return errors.Join(
			count(int64(old.L1At)/q.cluster, clusters(int64(old.L1Size)*8), 1, to),
			count(int64(old.RefTableAt)/q.cluster, int64(old.RefTableClusters), 1, to))
	}
	// The counts of the old tables only have to be right by now.
	if err := errors.Join(countOld(1), count(first, end-first, 0, 1)); err != nil {
		return nil, err
	}
	q.L1At = uint64(first * q.cluster)
	q.RefTableAt = uint64((first + l1) * q.cluster)
	q.RefTableClusters = uint32(table)
	return func() error { return countOld(0) }, nil
}
