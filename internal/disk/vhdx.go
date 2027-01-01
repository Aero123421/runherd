package disk

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"unicode/utf16"
)

// VHDX is described in [MS-VHDX]. The disk is cut into blocks, and the block
// allocation table (BAT) has their positions in the file. All numbers are
// little-endian. What this package writes looks like the files of New-VHD.

type guid struct {
	A    uint32
	B, C uint16
	D    [8]byte
}

func (g guid) String() string {
	return fmt.Sprintf("%08X-%04X-%04X-%X-%X", g.A, g.B, g.C, g.D[:2], g.D[2:])
}

func newGUID() (g guid) {
	var b [16]byte
	rand.Read(b[:])
	binary.Decode(b[:], binary.LittleEndian, &g)
	g.C = g.C&0x0fff | 0x4000
	g.D[0] = g.D[0]&0x3f | 0x80
	return g
}

var (
	regionBAT      = guid{0x2DC27766, 0xF623, 0x4200, [8]byte{0x9D, 0x64, 0x11, 0x5E, 0x9B, 0xFD, 0x4A, 0x08}}
	regionMetadata = guid{0x8B7CA206, 0x4790, 0x4B9A, [8]byte{0xB8, 0xFE, 0x57, 0x5F, 0x05, 0x0F, 0x88, 0x6E}}

	itemParameters = guid{0xCAA16737, 0xFA36, 0x4D43, [8]byte{0xB3, 0xB6, 0x33, 0xF0, 0xAA, 0x44, 0xE7, 0x6B}}
	itemSize       = guid{0x2FA54224, 0xCD1B, 0x4876, [8]byte{0xB2, 0x11, 0x5D, 0xBE, 0xD8, 0x3B, 0xF4, 0xB8}}
	itemDiskID     = guid{0xBECA12AB, 0xB2E6, 0x4523, [8]byte{0x93, 0xEF, 0xC3, 0x09, 0xE0, 0x00, 0xC7, 0x46}}
	itemLogical    = guid{0x8141BF1D, 0xA96F, 0x4709, [8]byte{0xBA, 0x47, 0xF2, 0x33, 0xA8, 0xFA, 0xAB, 0x5F}}
	itemPhysical   = guid{0xCDA348C7, 0x445D, 0x4471, [8]byte{0x9C, 0xC9, 0xE9, 0x88, 0x52, 0x51, 0xC5, 0x56}}
	itemParent     = guid{0xA8D35F2D, 0xB30B, 0x454D, [8]byte{0xAB, 0xF7, 0xD3, 0xD8, 0x48, 0x34, 0xAB, 0x0C}}
)

type vhdxHeader struct {
	Signature  [4]byte
	Checksum   uint32
	Sequence   uint64
	FileWrite  guid
	DataWrite  guid
	Log        guid // zero after the file was closed properly
	LogVersion uint16
	Version    uint16
	LogLength  uint32
	LogAt      uint64
}

type vhdxRegion struct {
	ID       guid
	At       uint64
	Length   uint32
	Required uint32
}

type vhdxItem struct {
	ID     guid
	At     uint32 // in the metadata region
	Length uint32
	Flags  uint32
	_      uint32
}

const (
	mib = 1 << 20

	// The file has these two twice, the second copy 64 KiB behind the first.
	vhdxHeaderAt   = 64 << 10
	vhdxHeaderSize = 4 << 10
	vhdxRegionsAt  = 192 << 10
	vhdxTableSize  = 64 << 10 // also of the metadata table

	vhdxMaxEntries = 2047 // in the tables of the regions and of the metadata
	vhdxRequired   = 4    // flag of an item that nobody may ignore
	vhdxHasParent  = 2    // flag in the parameters

	// States of a block.
	vhdxNotPresent = 0
	vhdxUndefined  = 1
	vhdxZero       = 2
	vhdxUnmapped   = 3
	vhdxPresent    = 6

	// Hyper-V chooses 32 MiB for new disks, but Linux spreads its data all over a
	// disk. Files with blocks of that size are three times as large.
	vhdxBlock    = 1 * mib
	vhdxPhysical = 4096
)

// vhdxRatio returns after how many blocks the BAT has an entry for a bitmap,
// which only differencing disks use.
func vhdxRatio(block int64) int64 { return 1 << 23 * sector / block }

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// vhdx is an open VHDX file.
type vhdx struct {
	file  *io.SectionReader
	size  int64
	bat   int64
	block int64
	ratio int64
}

func openVHDX(file *io.SectionReader) (image, error) {
	var h vhdxHeader
	valid := false
	for i := range int64(2) {
		b, err := vhdxPart(file, vhdxHeaderAt+i*64<<10, vhdxHeaderSize, "head")
		if err != nil {
			return nil, err
		}
		if b == nil {
			continue
		}
		var next vhdxHeader
		binary.Decode(b, binary.LittleEndian, &next)
		switch {
		case !valid || next.Sequence > h.Sequence:
			h, valid = next, true
		case next.Sequence == h.Sequence && next != h:
			return nil, damaged("both headers have the same sequence number")
		}
	}
	switch {
	case !valid:
		return nil, damaged("both headers are wrong")
	case h.Version != 1:
		return nil, fmt.Errorf("version %d of VHDX is unknown; a newer version of Runherd may read it", h.Version)
	case h.Log != guid{}:
		return nil, errors.New("the image is in use or was not closed properly; stop its VM, or repair it by mounting it once with Mount-VHD and Dismount-VHD")
	}

	regions, err := vhdxPart(file, vhdxRegionsAt, vhdxTableSize, "regi")
	if err == nil && regions == nil {
		regions, err = vhdxPart(file, vhdxRegionsAt+64<<10, vhdxTableSize, "regi")
	}
	if err != nil {
		return nil, err
	}
	if regions == nil || binary.LittleEndian.Uint32(regions[8:]) > vhdxMaxEntries {
		return nil, damaged("both region tables are wrong")
	}
	var bat, meta vhdxRegion
	var hasBAT, hasMeta bool
	for i := range binary.LittleEndian.Uint32(regions[8:]) {
		var r vhdxRegion
		binary.Decode(regions[16+32*i:], binary.LittleEndian, &r)
		switch {
		case r.ID == regionBAT:
			if hasBAT {
				return nil, damaged("the region table has more than one BAT")
			}
			bat, hasBAT = r, true
		case r.ID == regionMetadata:
			if hasMeta {
				return nil, damaged("the region table has more than one metadata region")
			}
			meta, hasMeta = r, true
		case r.Required&1 != 0:
			return nil, fmt.Errorf("the image needs the region %v, which is unknown; a newer version of Runherd may read it", r.ID)
		}
	}
	for _, r := range []vhdxRegion{bat, meta} {
		if r.At < mib || r.Length == 0 || (r.At|uint64(r.Length))%mib != 0 {
			return nil, damaged("the BAT or the metadata has no valid place")
		}
		if r.At > uint64(file.Size()) || int64(r.Length) > file.Size()-int64(r.At) {
			return nil, errCut
		}
	}
	if bat.At < meta.At+uint64(meta.Length) && meta.At < bat.At+uint64(bat.Length) {
		return nil, damaged("the BAT and the metadata overlap")
	}

	var parameters struct{ Block, Flags uint32 }
	var size uint64
	var logical, physical uint32
	var parent guid // the kind of reference to it
	items := map[guid]any{
		itemParameters: &parameters, itemSize: &size, itemLogical: &logical, itemParent: &parent,
		itemDiskID: new(guid), itemPhysical: &physical,
	}
	requiredItems := []guid{itemParameters, itemSize, itemDiskID, itemLogical, itemPhysical}
	seen := map[guid]bool{}
	table := make([]byte, vhdxTableSize)
	if err := readFull(file, table, int64(meta.At)); err != nil {
		return nil, err
	}
	count := binary.LittleEndian.Uint16(table[10:])
	if string(table[:8]) != "metadata" || count > vhdxMaxEntries {
		return nil, damaged("the metadata table is wrong")
	}
	for i := range int(count) {
		var item vhdxItem
		binary.Decode(table[32+32*i:], binary.LittleEndian, &item)
		value, known := items[item.ID]
		if !known {
			if item.Flags&vhdxRequired != 0 {
				return nil, fmt.Errorf("the image needs the metadata %v, which is unknown; a newer version of Runherd may read it", item.ID)
			}
			continue
		}
		if seen[item.ID] {
			return nil, damaged("the metadata %v appears more than once", item.ID)
		}
		seen[item.ID] = true
		if item.ID == itemParent {
			return nil, errors.New("the image is a differencing disk; merge it into its parent with Merge-VHD, or make a full copy with Convert-VHD -VHDType Dynamic")
		}
		wantLen := uint32(binary.Size(value))
		if item.Length != wantLen {
			return nil, damaged("the metadata %v has length %d instead of %d", item.ID, item.Length, wantLen)
		}
		if uint64(item.At) < vhdxTableSize || uint64(item.At) > uint64(meta.Length) || uint64(wantLen) > uint64(meta.Length)-uint64(item.At) {
			return nil, damaged("the metadata %v has no valid place", item.ID)
		}
		b := make([]byte, wantLen)
		if err := readFull(file, b, int64(meta.At)+int64(item.At)); err != nil {
			return nil, err
		}
		binary.Decode(b, binary.LittleEndian, value)
	}
	for _, id := range requiredItems {
		if !seen[id] {
			return nil, damaged("the required metadata %v is missing", id)
		}
	}
	if parameters.Flags&vhdxHasParent != 0 || parent != (guid{}) {
		return nil, errors.New("the image is a differencing disk; merge it into its parent with Merge-VHD, or make a full copy with Convert-VHD -VHDType Dynamic")
	}
	if logical != sector {
		return nil, fmt.Errorf("the disk has logical sectors of %d bytes, and only 512 are supported; install the system on a disk made with New-VHD -LogicalSectorSizeBytes 512", logical)
	}
	if physical != sector && physical != vhdxPhysical {
		return nil, damaged("physical sectors of %d bytes", physical)
	}

	v := &vhdx{file: file, bat: int64(bat.At), block: int64(parameters.Block)}
	if v.block < mib || v.block > 256*mib || v.block&(v.block-1) != 0 {
		return nil, damaged("blocks of %d bytes", v.block)
	}
	v.ratio = vhdxRatio(v.block)
	disk, err := diskSize(size)
	if err != nil {
		return nil, err
	}
	if size == 0 || size%sector != 0 {
		return nil, damaged("virtual disk size of %d bytes", size)
	}
	if vhdxEntries(disk, v.block)*8 > int64(bat.Length) {
		return nil, damaged("the BAT is too short for a disk of %d bytes", disk)
	}
	v.size = disk
	return &mapped{Info: Info{Format: VHDX, Size: disk}, file: file, find: v.find, validate: v.validate}, nil
}

// vhdxPart reads a part that begins with a signature and a checksum. The result
// is nil if they are wrong.
func vhdxPart(file io.ReaderAt, at, size int64, signature string) ([]byte, error) {
	b := make([]byte, size)
	if err := readFull(file, b, at); err != nil {
		return nil, err
	}
	sum := binary.LittleEndian.Uint32(b[4:])
	clear(b[4:8]) // is zero while it is calculated
	if string(b[:4]) != signature || crc32.Checksum(b, castagnoli) != sum {
		return nil, nil
	}
	return b, nil
}

// vhdxEntries returns how many entries the BAT of a disk has.
func vhdxEntries(size, block int64) int64 {
	blocks := (size + block - 1) / block
	return blocks + max(0, blocks-1)/vhdxRatio(block)
}

// find is the one for mapped.
func (v *vhdx) find(off, n int64) (extent, error) {
	index, in := off/v.block, off%v.block
	count := min((in+n+v.block-1)/v.block, v.ratio-index%v.ratio)
	e, err := lookUp(v.file, v.bat+(index+index/v.ratio)*8, count, binary.LittleEndian, v.entry)
	e.at += in
	e.n = min(n, e.n-in)
	return e, err
}

// entry returns the block that an entry of the BAT stands for.
func (v *vhdx) entry(e uint64) (extent, error) {
	switch state := e & 7; state {
	case vhdxNotPresent, vhdxUndefined, vhdxZero, vhdxUnmapped:
		return extent{kind: zero, n: v.block}, nil
	case vhdxPresent:
		at := e &^ (mib - 1)
		if at < mib {
			return extent{}, damaged("a block is where the headers are")
		}
		if at >= uint64(v.file.Size()) {
			return extent{}, errCut
		}
		return extent{kind: stored, n: v.block, at: int64(at)}, nil
	default:
		return extent{}, damaged("a block has the state %d", state)
	}
}

// validate checks every payload block entry in the BAT and verifies that
// present blocks lie completely within the file.
func (v *vhdx) validate(ctx context.Context) error {
	entries := vhdxEntries(v.size, v.block)
	buf := make([]byte, min(entries*8, 64<<10))
	for i := int64(0); i < entries; {
		if err := ctx.Err(); err != nil {
			return err
		}
		count := min(int64(len(buf)/8), entries-i)
		n := count * 8
		if err := readFull(v.file, buf[:n], v.bat+i*8); err != nil {
			return err
		}
		for j := range count {
			if (i+j)%(v.ratio+1) == v.ratio {
				continue // sector bitmap entry
			}
			e, err := v.entry(binary.LittleEndian.Uint64(buf[j*8:]))
			if err != nil {
				return err
			}
			if e.kind == stored && v.block > v.file.Size()-e.at {
				return errCut
			}
		}
		i += count
	}
	return nil
}

// vhdxLayout writes a dynamic VHDX file: headers, log, metadata, BAT, and the
// blocks in the order in which they come. The BAT is streamed in fixed-size
// chunks so writer memory stays bounded regardless of virtual disk size.
type vhdxLayout struct {
	f          *os.File
	ctx        context.Context
	budget     *writeBudget
	size       int64
	entries    int64
	batLen     int64
	batEntries int64
	ratio      int64
	next       int64  // position of the next block
	chunkStart int64  // first entry index currently buffered in chunk
	chunk      []byte // fixed-size window into the BAT
	lastEntry  int64  // entry index of the last placed block, or -1
	lastAt     int64  // file offset of the last placed block
}

const (
	vhdxLogAt      = 1 * mib
	vhdxMetadataAt = 2 * mib
	vhdxBATAt      = 3 * mib
	vhdxBATChunk   = 1 * mib // 131072 entries per chunk
)

func newVHDX(f *os.File, size int64) *vhdxLayout {
	entries := vhdxEntries(size, vhdxBlock)
	batLen := roundUp(max(1, entries)*8, mib)
	v := &vhdxLayout{
		f:          f,
		ctx:        context.Background(),
		size:       size,
		entries:    entries,
		batLen:     batLen,
		batEntries: batLen / 8,
		ratio:      vhdxRatio(vhdxBlock),
		next:       vhdxBATAt + batLen,
		chunk:      make([]byte, min(batLen, vhdxBATChunk)),
		lastEntry:  -1,
	}
	v.fillChunk(0)
	return v
}

func (v *vhdxLayout) fillChunk(start int64) {
	v.chunkStart = start
	clear(v.chunk)
	n := min(int64(len(v.chunk)/8), max(0, v.entries-start))
	for j := range n {
		if (start+j)%(v.ratio+1) != v.ratio {
			binary.LittleEndian.PutUint64(v.chunk[j*8:], vhdxZero)
		}
	}
}

func (v *vhdxLayout) flushChunk() error {
	if v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			return err
		}
	}
	_, err := v.f.WriteAt(v.chunk, vhdxBATAt+v.chunkStart*8)
	return err
}

func (v *vhdxLayout) place(off int64) (int64, error) {
	index := off / vhdxBlock
	entryIdx := index + index/v.ratio
	if entryIdx == v.lastEntry {
		return v.lastAt + off%vhdxBlock, nil
	}
	if entryIdx < v.chunkStart {
		return 0, fmt.Errorf("VHDX blocks must be placed in ascending order (got %d before %d)", entryIdx, v.chunkStart)
	}
	perChunk := int64(len(v.chunk) / 8)
	targetStart := (entryIdx / perChunk) * perChunk
	for v.chunkStart < targetStart {
		if err := v.flushChunk(); err != nil {
			return 0, err
		}
		v.fillChunk(v.chunkStart + perChunk)
	}
	at := v.next
	v.next += vhdxBlock
	v.lastEntry = entryIdx
	v.lastAt = at
	binary.LittleEndian.PutUint64(v.chunk[(entryIdx-v.chunkStart)*8:], uint64(at)|vhdxPresent)
	return at + off%vhdxBlock, nil
}

func (v *vhdxLayout) finish() ([]byte, error) {
	if err := v.f.Truncate(v.next); err != nil {
		return nil, err
	}
	perChunk := int64(len(v.chunk) / 8)
	for v.chunkStart < v.batEntries {
		if err := v.flushChunk(); err != nil {
			return nil, err
		}
		nextStart := v.chunkStart + perChunk
		if nextStart < v.batEntries {
			v.fillChunk(nextStart)
		} else {
			v.chunkStart = nextStart
		}
	}
	const user, disk = 0, 2 // whom an item describes: the file or the disk
	metadata, err := binary.Append(nil, binary.LittleEndian, struct {
		Signature [8]byte
		_         uint16
		Count     uint16
		_         [20]byte
		Items     [5]vhdxItem
		_         [vhdxTableSize - 32 - 5*32]byte

		Block, Flags      uint32
		Size              uint64
		Logical, Physical uint32
		DiskID            guid
	}{
		Signature: [8]byte([]byte("metadata")),
		Count:     5,
		Items: [5]vhdxItem{
			{ID: itemParameters, At: vhdxTableSize, Length: 8, Flags: vhdxRequired | user},
			{ID: itemSize, At: vhdxTableSize + 8, Length: 8, Flags: vhdxRequired | disk},
			{ID: itemLogical, At: vhdxTableSize + 16, Length: 4, Flags: vhdxRequired | disk},
			{ID: itemPhysical, At: vhdxTableSize + 20, Length: 4, Flags: vhdxRequired | disk},
			{ID: itemDiskID, At: vhdxTableSize + 24, Length: 16, Flags: vhdxRequired | disk},
		},
		Block: vhdxBlock, Size: uint64(v.size), Logical: sector, Physical: vhdxPhysical, DiskID: newGUID(),
	})
	if err != nil {
		return nil, err
	}
	head := []byte("vhdxfile")
	for _, u := range utf16.Encode([]rune("runherd")) {
		head = binary.LittleEndian.AppendUint16(head, u)
	}
	if v.budget != nil {
		remaining := int64(len(metadata)) + 2*vhdxHeaderSize + 2*vhdxTableSize + int64(len(head))
		if err := v.budget.checkNow(remaining); err != nil {
			return nil, err
		}
	}
	if err := v.writeAt(metadata, vhdxMetadataAt); err != nil {
		return nil, err
	}

	h := vhdxHeader{
		Signature: [4]byte([]byte("head")), FileWrite: newGUID(), DataWrite: newGUID(),
		Version: 1, LogLength: mib, LogAt: vhdxLogAt,
	}
	regions := struct {
		Signature [4]byte
		Checksum  uint32
		Count     uint32
		_         uint32
		Regions   [2]vhdxRegion
	}{
		Signature: [4]byte([]byte("regi")),
		Count:     2,
		Regions: [2]vhdxRegion{
			{regionBAT, vhdxBATAt, uint32(v.batLen), 1},
			{regionMetadata, vhdxMetadataAt, mib, 1},
		},
	}
	for i := range int64(2) {
		h.Sequence = uint64(i) + 1
		if err := v.writePart(vhdxHeaderAt+i*64<<10, vhdxHeaderSize, h); err != nil {
			return nil, err
		}
		if err := v.writePart(vhdxRegionsAt+i*64<<10, vhdxTableSize, regions); err != nil {
			return nil, err
		}
	}
	if v.budget != nil {
		headLen := int64(len(head))
		if err := v.budget.check(headLen); err != nil {
			return nil, err
		}
		v.budget.add(headLen)
	}
	return head, nil
}

func (v *vhdxLayout) writeAt(p []byte, off int64) error {
	n := int64(len(p))
	if v.budget != nil {
		if err := v.budget.check(n); err != nil {
			return err
		}
	}
	if _, err := v.f.WriteAt(p, off); err != nil {
		return err
	}
	if v.budget != nil {
		v.budget.add(n)
	}
	return nil
}

// writePart writes what vhdxPart reads.
func (v *vhdxLayout) writePart(at int64, size int, part any) error {
	b := make([]byte, size)
	if _, err := binary.Encode(b, binary.LittleEndian, part); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b, castagnoli))
	return v.writeAt(b, at)
}
