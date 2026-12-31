package blob

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestPreallocate(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "file"))
	check(t, err)
	defer f.Close()
	done, err := preallocate(f, 0, mib)
	check(t, err)
	if !done {
		t.Skip("the file system here cannot do that")
	}
	info, err := f.Stat()
	check(t, err)
	if got := info.Sys().(*syscall.Stat_t).Blocks * 512; got < mib {
		t.Errorf("the file has %d bytes on the disk", got)
	}
}

func TestWriteOut(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "file"))
	check(t, err)
	defer f.Close()
	const size = 20*mib + 1
	onlyInMemory := func() uint64 {
		var c unix.Cachestat_t
		err := unix.Cachestat(uint(f.Fd()), &unix.CachestatRange{Len: size}, &c, 0)
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skip("the kernel here does not tell")
		}
		check(t, err)
		return c.Dirty + c.Writeback
	}
	_, err = f.Write(content(1, size))
	check(t, err)
	check(t, writeOut(f, size))
	left := onlyInMemory()
	check(t, f.Sync())
	if onlyInMemory() > 0 {
		t.Skip("the file system here is in memory")
	}
	if left > 0 {
		t.Errorf("%d pages were left for the sync", left)
	}
}

func TestDeviceRotates(t *testing.T) {
	sys := t.TempDir()
	write := func(path, text string) {
		path = filepath.Join(sys, path)
		check(t, os.MkdirAll(filepath.Dir(path), 0o755))
		check(t, os.WriteFile(path, []byte(text), 0o644))
	}
	link := func(from, to string) {
		check(t, os.MkdirAll(filepath.Dir(filepath.Join(sys, from)), 0o755))
		check(t, os.Symlink(filepath.Join(sys, to), filepath.Join(sys, from)))
	}
	// Two HDDs, two SSDs and a virtual disk, with what is built of them.
	for _, d := range []struct{ dir, dev, rotational string }{
		{"devices/ata1/block/sda", "8:0", "1"},
		{"devices/ata2/block/sdb", "8:16", "1"},
		{"devices/pci/nvme0/nvme0n1", "259:0", "0"},
		{"devices/pci/nvme1/nvme1n1", "259:1", "0"},
		{"devices/pci/virtio3/block/vda", "254:0", "1"},
		{"devices/virtual/block/md0", "9:0", "0"},
		{"devices/virtual/block/md1", "9:1", "0"},
		{"devices/virtual/block/dm-0", "253:0", "0"},
		{"devices/virtual/block/dm-1", "253:1", "0"},
		{"devices/virtual/block/dm-2", "253:2", "0"},
	} {
		write(d.dir+"/dev", d.dev+"\n")
		write(d.dir+"/queue/rotational", d.rotational+"\n")
		link("dev/block/"+d.dev, d.dir)
	}
	for _, p := range []struct{ dir, dev string }{
		{"devices/ata1/block/sda/sda1", "8:1"},
		{"devices/ata2/block/sdb/sdb1", "8:17"},
		{"devices/pci/nvme0/nvme0n1/nvme0n1p2", "259:2"},
		{"devices/virtual/block/md0/md0p1", "259:9"},
	} {
		write(p.dir+"/dev", p.dev+"\n")
		write(p.dir+"/partition", "1\n")
		link("dev/block/"+p.dev, p.dir)
	}
	check(t, os.MkdirAll(filepath.Join(sys, "devices/ata1/block/sda/slaves"), 0o755)) // empty for real disks
	for _, m := range []struct{ of, member string }{
		{"md0", "devices/ata1/block/sda/sda1"},
		{"md0", "devices/ata2/block/sdb/sdb1"},
		{"md1", "devices/pci/nvme0/nvme0n1/nvme0n1p2"},
		{"md1", "devices/pci/nvme1/nvme1n1"},
		{"dm-0", "devices/virtual/block/md0"},
		{"dm-1", "devices/virtual/block/md1"},
		{"dm-2", "devices/pci/nvme1/nvme1n1"}, // a volume on an SSD and an HDD
		{"dm-2", "devices/ata2/block/sdb/sdb1"},
	} {
		link("devices/virtual/block/"+m.of+"/slaves/"+filepath.Base(m.member), m.member)
	}
	link("devices/pci/virtio3/driver", "bus/virtio/drivers/virtio_blk")
	link("devices/pci/virtio3/block/vda/device", "devices/pci/virtio3")

	for _, c := range []struct {
		what         string
		major, minor uint32
		want         bool
		unknown      bool
	}{
		{"an HDD", 8, 0, true, false},
		{"a partition of an HDD", 8, 1, true, false},
		{"an SSD", 259, 0, false, false},
		{"a partition of an SSD", 259, 2, false, false},
		{"a RAID of HDDs", 9, 0, true, false},
		{"a partition of a RAID of HDDs", 259, 9, true, false},
		{"a RAID of SSDs", 9, 1, false, false},
		{"a volume on a RAID of HDDs", 253, 0, true, false},
		{"a volume on a RAID of SSDs", 253, 1, false, false},
		{"a volume on both", 253, 2, true, false},
		{"a virtual disk", 254, 0, false, true},
		{"no disk", 1, 2, false, true},
	} {
		got, err := deviceRotates(sys, c.major, c.minor)
		if got != c.want || (err != nil) != c.unknown {
			t.Errorf("%s: %v, %v", c.what, got, err)
		}
	}
}

func TestBtrfsFSInfoLayout(t *testing.T) {
	var args btrfsIOCTLFSInfoArgs
	if got := unsafe.Sizeof(args); got != 1024 {
		t.Fatalf("sizeof(btrfsIOCTLFSInfoArgs) = %d, want 1024", got)
	}
	if got := unsafe.Offsetof(args.fsid); got != 16 {
		t.Errorf("offsetof(fsid) = %d, want 16", got)
	}
	if got := unsafe.Offsetof(args.flags); got != 48 {
		t.Errorf("offsetof(flags) = %d, want 48", got)
	}
	if got := unsafe.Offsetof(args.metadataUUID); got != 64 {
		t.Errorf("offsetof(metadataUUID) = %d, want 64", got)
	}
	if btrfsIOCFSInfo != 0x8400941f {
		t.Errorf("btrfsIOCFSInfo = %#x, want 0x8400941f", btrfsIOCFSInfo)
	}
}

func TestDiskIDFromStat(t *testing.T) {
	dev := func(major, minor uint32) uint64 { return unix.Mkdev(major, minor) }
	uuidA := [btrfsFSIDSize]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80}
	uuidB := [btrfsFSIDSize]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x81}

	extA, extAOK := diskIDFromStat(unix.Stat_t{Dev: dev(8, 1)}, unix.Statfs_t{}, false, [btrfsFSIDSize]byte{}, false)
	extB, extBOK := diskIDFromStat(unix.Stat_t{Dev: dev(8, 2)}, unix.Statfs_t{}, false, [btrfsFSIDSize]byte{}, false)
	if !extAOK || !extBOK || extA == extB {
		t.Errorf("ext devices: (%q, %v) vs (%q, %v)", extA, extAOK, extB, extBOK)
	}

	// Subvolumes of the same Btrfs filesystem have different st_dev and can
	// have different statfs.f_fsid, but share the BTRFS_IOC_FS_INFO UUID.
	btrfsSub1FS := unix.Statfs_t{Type: unix.BTRFS_SUPER_MAGIC, Fsid: unix.Fsid{Val: [2]int32{0x1234, 0x0001}}}
	btrfsSub2FS := unix.Statfs_t{Type: unix.BTRFS_SUPER_MAGIC, Fsid: unix.Fsid{Val: [2]int32{0x1234, 0x0002}}}
	sub1, ok1 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 30)}, btrfsSub1FS, true, uuidA, true)
	sub2, ok2 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 31)}, btrfsSub2FS, true, uuidA, true)
	// Even if statfs.f_fsid happens to match across filesystems, distinct UUIDs stay distinct.
	subOther, okOther := diskIDFromStat(unix.Stat_t{Dev: dev(0, 32)}, btrfsSub1FS, true, uuidB, true)
	if !ok1 || !ok2 || sub1 != sub2 || !okOther || sub1 == subOther {
		t.Errorf("btrfs subvolumes: (%q,%v) (%q,%v) (%q,%v)", sub1, ok1, sub2, ok2, subOther, okOther)
	}
	if sub1 != "btrfs:0123456789abcdef1020304050607080" {
		t.Errorf("btrfs id = %q, want %q", sub1, "btrfs:0123456789abcdef1020304050607080")
	}

	// When BTRFS_IOC_FS_INFO is unavailable, do not trust statfs.f_fsid even if non-zero and identical.
	fb1, fbOK1 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 30)}, btrfsSub1FS, true, uuidA, false)
	fb2, fbOK2 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 31)}, btrfsSub1FS, true, uuidA, false)
	if !fbOK1 || !fbOK2 || fb1 == fb2 {
		t.Errorf("btrfs ioctl fallback should ignore f_fsid and stay per-subvolume: (%q,%v) (%q,%v)", fb1, fbOK1, fb2, fbOK2)
	}

	// Zero UUID from BTRFS_IOC_FS_INFO also falls back conservatively per subvolume.
	z1, zok1 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 30)}, btrfsSub1FS, true, [btrfsFSIDSize]byte{}, true)
	z2, zok2 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 31)}, btrfsSub1FS, true, [btrfsFSIDSize]byte{}, true)
	if !zok1 || !zok2 || z1 == z2 {
		t.Errorf("btrfs zero uuid should stay distinct per subvolume: (%q,%v) (%q,%v)", z1, zok1, z2, zok2)
	}
	if id, ok := diskIDFromStat(unix.Stat_t{Dev: 0}, btrfsSub1FS, true, [btrfsFSIDSize]byte{}, false); ok || id != "" {
		t.Errorf("btrfs fallback with zero dev: (%q, %v), want (\"\", false)", id, ok)
	}

	tmp1, tok1 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 40)}, unix.Statfs_t{Type: unix.TMPFS_MAGIC}, true, uuidA, true)
	tmp2, tok2 := diskIDFromStat(unix.Stat_t{Dev: dev(0, 41)}, unix.Statfs_t{Type: unix.TMPFS_MAGIC}, true, uuidA, true)
	if !tok1 || !tok2 || tmp1 == tmp2 {
		t.Errorf("tmpfs mounts: (%q,%v) (%q,%v)", tmp1, tok1, tmp2, tok2)
	}
	if id, ok := diskIDFromStat(unix.Stat_t{Dev: dev(0, 50)}, unix.Statfs_t{}, false, uuidA, true); ok || id != "" {
		t.Errorf("anonymous dev with failed statfs: (%q, %v), want (\"\", false)", id, ok)
	}
	if id, ok := diskIDFromStat(unix.Stat_t{Dev: 0}, unix.Statfs_t{}, false, [btrfsFSIDSize]byte{}, false); ok || id != "" {
		t.Errorf("zero dev: (%q, %v), want (\"\", false)", id, ok)
	}
}

func TestResolveDiskID(t *testing.T) {
	dev := func(major, minor uint32) uint64 { return unix.Mkdev(major, minor) }
	uuidA := [btrfsFSIDSize]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x00, 0xee, 0xff}

	t.Run("nearest existing dir across btrfs subvolumes", func(t *testing.T) {
		var opened []string
		var closed int
		var btrfsCalls int
		ops := diskOps{
			stat: func(path string, st *unix.Stat_t) error {
				switch path {
				case "/mnt/btrfs/sub1":
					st.Dev, st.Mode = dev(0, 30), unix.S_IFDIR|0o755
					return nil
				case "/mnt/btrfs/sub2":
					st.Dev, st.Mode = dev(0, 31), unix.S_IFDIR|0o755
					return nil
				default:
					return unix.ENOENT
				}
			},
			statfs: func(string, *unix.Statfs_t) error {
				t.Fatal("statfs should not be called when open succeeds")
				return nil
			},
			open: func(path string, mode uint32) (int, error) {
				opened = append(opened, path)
				if path == "/mnt/btrfs/sub1" {
					return 101, nil
				}
				return 102, nil
			},
			close: func(int) error {
				closed++
				return nil
			},
			fstat: func(fd int, st *unix.Stat_t) error {
				if fd == 101 {
					st.Dev, st.Mode = dev(0, 30), unix.S_IFDIR|0o755
				} else {
					st.Dev, st.Mode = dev(0, 31), unix.S_IFDIR|0o755
				}
				return nil
			},
			fstatfs: func(fd int, fs *unix.Statfs_t) error {
				fs.Type = unix.BTRFS_SUPER_MAGIC
				if fd == 101 {
					fs.Fsid = unix.Fsid{Val: [2]int32{0x1111, 0x0001}}
				} else {
					fs.Fsid = unix.Fsid{Val: [2]int32{0x1111, 0x0002}}
				}
				return nil
			},
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
				btrfsCalls++
				return uuidA, true
			},
		}
		id1, ok1 := resolveDiskID("/mnt/btrfs/sub1/missing/deep/", ops)
		id2, ok2 := resolveDiskID("/mnt/btrfs/sub2/also/missing", ops)
		if !ok1 || !ok2 || id1 != id2 {
			t.Fatalf("got (%q,%v) and (%q,%v), want matching btrfs UUID", id1, ok1, id2, ok2)
		}
		if len(opened) != 2 || opened[0] != "/mnt/btrfs/sub1" || opened[1] != "/mnt/btrfs/sub2" {
			t.Errorf("opened = %v, want [/mnt/btrfs/sub1 /mnt/btrfs/sub2]", opened)
		}
		if closed != 2 || btrfsCalls != 2 {
			t.Errorf("closed=%d btrfsCalls=%d, want 2, 2", closed, btrfsCalls)
		}
	})

	t.Run("block device skips open and ioctl", func(t *testing.T) {
		ops := diskOps{
			stat: func(path string, st *unix.Stat_t) error {
				if path == "/ext" {
					st.Dev, st.Mode = dev(8, 1), unix.S_IFDIR|0o755
					return nil
				}
				return unix.ENOENT
			},
			open: func(string, uint32) (int, error) {
				t.Fatal("open should not be called for non-anonymous device")
				return -1, nil
			},
		}
		id, ok := resolveDiskID("/ext/a/b", ops)
		if !ok || id != "dev:2049" {
			t.Errorf("got (%q, %v), want (\"dev:2049\", true)", id, ok)
		}
	})

	t.Run("open failure on btrfs falls back conservatively without f_fsid", func(t *testing.T) {
		makeOps := func(minor uint32, statfsErr error) diskOps {
			return diskOps{
				stat: func(path string, st *unix.Stat_t) error {
					st.Dev, st.Mode = dev(0, minor), unix.S_IFDIR|0o111
					return nil
				},
				open: func(string, uint32) (int, error) { return -1, unix.EACCES },
				statfs: func(_ string, fs *unix.Statfs_t) error {
					if statfsErr != nil {
						return statfsErr
					}
					fs.Type = unix.BTRFS_SUPER_MAGIC
					fs.Fsid = unix.Fsid{Val: [2]int32{0x9999, 0x8888}}
					return nil
				},
				btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
					t.Fatal("btrfsID should not be called when open failed")
					return [btrfsFSIDSize]byte{}, false
				},
			}
		}
		id1, ok1 := resolveDiskID("/sub1", makeOps(30, nil))
		id2, ok2 := resolveDiskID("/sub2", makeOps(31, nil))
		if !ok1 || !ok2 || id1 == id2 {
			t.Errorf("open failure fallback: (%q,%v) vs (%q,%v), want distinct per-subvolume IDs", id1, ok1, id2, ok2)
		}
		if id, ok := resolveDiskID("/sub1", makeOps(30, unix.EACCES)); ok || id != "" {
			t.Errorf("open+statfs failure: (%q,%v), want (\"\", false)", id, ok)
		}
	})

	t.Run("btrfs ioctl failure falls back per subvolume", func(t *testing.T) {
		closed := false
		ops := diskOps{
			stat: func(_ string, st *unix.Stat_t) error {
				st.Dev, st.Mode = dev(0, 42), unix.S_IFDIR|0o755
				return nil
			},
			open:  func(string, uint32) (int, error) { return 7, nil },
			close: func(int) error { closed = true; return nil },
			fstat: func(_ int, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 42), unix.S_IFDIR|0o755; return nil },
			fstatfs: func(_ int, fs *unix.Statfs_t) error {
				fs.Type = unix.BTRFS_SUPER_MAGIC
				fs.Fsid = unix.Fsid{Val: [2]int32{1, 2}}
				return nil
			},
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) { return [btrfsFSIDSize]byte{}, false },
		}
		id, ok := resolveDiskID("/sub", ops)
		if !ok || id != "dev:42" || !closed {
			t.Errorf("got (%q,%v) closed=%v, want (\"dev:42\", true) closed=true", id, ok, closed)
		}
	})

	t.Run("fstat mode change to fifo skips btrfs ioctl", func(t *testing.T) {
		ops := diskOps{
			stat:    func(_ string, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 44), unix.S_IFREG|0o600; return nil },
			open:    func(string, uint32) (int, error) { return 8, nil },
			close:   func(int) error { return nil },
			fstat:   func(_ int, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 44), unix.S_IFIFO|0o600; return nil },
			fstatfs: func(_ int, fs *unix.Statfs_t) error { fs.Type = unix.BTRFS_SUPER_MAGIC; return nil },
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
				t.Fatal("btrfsID must not be called on non-dir/non-reg fd")
				return [btrfsFSIDSize]byte{}, false
			},
		}
		id, ok := resolveDiskID("/changed", ops)
		if !ok || id != "dev:44" {
			t.Errorf("got (%q,%v), want (\"dev:44\", true)", id, ok)
		}
	})

	t.Run("fstat switching to block device skips fstatfs and ioctl", func(t *testing.T) {
		ops := diskOps{
			stat:  func(_ string, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 45), unix.S_IFDIR|0o755; return nil },
			open:  func(string, uint32) (int, error) { return 9, nil },
			close: func(int) error { return nil },
			fstat: func(_ int, st *unix.Stat_t) error { st.Dev, st.Mode = dev(8, 2), unix.S_IFDIR|0o755; return nil },
			fstatfs: func(int, *unix.Statfs_t) error {
				t.Fatal("fstatfs should not be called after fstat sees non-anonymous device")
				return nil
			},
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
				t.Fatal("btrfsID should not be called after fstat sees non-anonymous device")
				return [btrfsFSIDSize]byte{}, false
			},
		}
		id, ok := resolveDiskID("/remounted", ops)
		if !ok || id != "dev:2050" {
			t.Errorf("got (%q,%v), want (\"dev:2050\", true)", id, ok)
		}
	})

	t.Run("non-btrfs anonymous fs skips btrfs ioctl", func(t *testing.T) {
		ops := diskOps{
			stat:    func(_ string, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 43), unix.S_IFDIR|0o755; return nil },
			open:    func(string, uint32) (int, error) { return 10, nil },
			close:   func(int) error { return nil },
			fstat:   func(_ int, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 43), unix.S_IFDIR|0o755; return nil },
			fstatfs: func(_ int, fs *unix.Statfs_t) error { fs.Type = unix.TMPFS_MAGIC; return nil },
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
				t.Fatal("btrfsID should not be called for tmpfs")
				return [btrfsFSIDSize]byte{}, false
			},
		}
		id, ok := resolveDiskID("/tmp", ops)
		if !ok || id != "dev:43" {
			t.Errorf("got (%q,%v), want (\"dev:43\", true)", id, ok)
		}
	})

	t.Run("stat errors and missing root", func(t *testing.T) {
		if id, ok := resolveDiskID("/a/b", diskOps{stat: func(string, *unix.Stat_t) error { return unix.EACCES }}); ok || id != "" {
			t.Errorf("EACCES: got (%q,%v), want (\"\", false)", id, ok)
		}
		if id, ok := resolveDiskID("/a/b", diskOps{stat: func(string, *unix.Stat_t) error { return unix.ENOENT }}); ok || id != "" {
			t.Errorf("all ENOENT: got (%q,%v), want (\"\", false)", id, ok)
		}
		closed := false
		fstatErrOps := diskOps{
			stat:  func(_ string, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 46), unix.S_IFDIR|0o755; return nil },
			open:  func(string, uint32) (int, error) { return 11, nil },
			close: func(int) error { closed = true; return nil },
			fstat: func(int, *unix.Stat_t) error { return unix.ESTALE },
		}
		if id, ok := resolveDiskID("/stale", fstatErrOps); ok || id != "" || !closed {
			t.Errorf("fstat error: got (%q,%v) closed=%v, want (\"\", false) closed=true", id, ok, closed)
		}
		closed = false
		fstatfsErrOps := diskOps{
			stat:    func(_ string, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 47), unix.S_IFDIR|0o755; return nil },
			open:    func(string, uint32) (int, error) { return 12, nil },
			close:   func(int) error { closed = true; return nil },
			fstat:   func(_ int, st *unix.Stat_t) error { st.Dev, st.Mode = dev(0, 47), unix.S_IFDIR|0o755; return nil },
			fstatfs: func(int, *unix.Statfs_t) error { return unix.EIO },
			btrfsID: func(int) ([btrfsFSIDSize]byte, bool) {
				t.Fatal("btrfsID should not be called when fstatfs failed")
				return [btrfsFSIDSize]byte{}, false
			},
		}
		if id, ok := resolveDiskID("/fstatfs-err", fstatfsErrOps); ok || id != "" || !closed {
			t.Errorf("fstatfs error: got (%q,%v) closed=%v, want (\"\", false) closed=true", id, ok, closed)
		}
	})
}

func TestBtrfsFSIDTempDir(t *testing.T) {
	dir := t.TempDir()
	var st unix.Stat_t
	check(t, unix.Stat(dir, &st))
	fd, err := openForDiskID(dir, st.Mode)
	check(t, err)
	defer unix.Close(fd)
	var fs unix.Statfs_t
	check(t, unix.Fstatfs(fd, &fs))
	uuid, ok := btrfsFSID(fd)
	if fs.Type == unix.BTRFS_SUPER_MAGIC {
		if !ok || uuid == [btrfsFSIDSize]byte{} {
			t.Errorf("expected valid btrfs UUID on btrfs tempdir, got (%x, %v)", uuid, ok)
		}
	} else if ok {
		t.Errorf("expected btrfsFSID to fail on non-btrfs fs type %#x, got %x", fs.Type, uuid)
	}
}

func TestDiskIDRealPaths(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	check(t, os.Mkdir(sub, 0o700))
	missing := filepath.Join(sub, "does", "not", "exist")
	idDir, okDir := diskID(dir)
	idSub, okSub := diskID(sub)
	idMissing, okMissing := diskID(missing)
	if !okDir || !okSub || !okMissing || idDir != idSub || idDir != idMissing {
		t.Errorf("same filesystem paths differed: (%q,%v) (%q,%v) (%q,%v)", idDir, okDir, idSub, okSub, idMissing, okMissing)
	}
}
