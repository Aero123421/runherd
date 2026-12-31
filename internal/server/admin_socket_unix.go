//go:build !windows

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func adminListenPlatform(ctx context.Context, dir, name string) (net.Listener, error) {
	dir = filepath.Clean(dir)
	path := filepath.Join(dir, name)
	self := uint32(os.Geteuid())

	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open admin socket directory %s: %w", dir, err)
	}
	keepDir := false
	defer func() {
		if !keepDir {
			_ = unix.Close(dirfd)
		}
	}()

	var dst unix.Stat_t
	if err := unix.Fstat(dirfd, &dst); err != nil {
		return nil, fmt.Errorf("stat admin socket directory %s: %w", dir, err)
	}
	if dst.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if dst.Uid != self {
		return nil, fmt.Errorf("%s is owned by uid %d, want %d", dir, dst.Uid, self)
	}
	if dst.Mode&0o077 != 0 {
		return nil, fmt.Errorf("%s has permissions %04o; admin socket directory must not be accessible to group or others", dir, dst.Mode&0o777)
	}

	if err := adminClearStaleSocket(ctx, dirfd, path, name, self); err != nil {
		return nil, err
	}

	// Bind and restrict a staging socket inside the verified 0700 directory so
	// admin.sock is never visible with wider permissions than 0600, without
	// mutating process-wide umask. A 9-byte staging name (".<8 hex>") is
	// shorter than "admin.sock" (10 bytes), so sun_path limits are preserved.
	var (
		l       net.Listener
		tmpName string
	)
	for range 8 {
		var rnd [4]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, fmt.Errorf("generate staging socket name: %w", err)
		}
		candidate := "." + hex.EncodeToString(rnd[:])
		tmpPath := filepath.Join(dir, candidate)
		l, err = (&net.ListenConfig{}).Listen(ctx, "unix", tmpPath)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		tmpName = candidate
		break
	}
	if l == nil {
		return nil, fmt.Errorf("could not allocate staging socket in %s", dir)
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		_ = l.Close()
		return nil, fmt.Errorf("unexpected listener type %T for %s", l, path)
	}
	ul.SetUnlinkOnClose(false)

	var tst unix.Stat_t
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = l.Close()
			if tst.Ino != 0 {
				adminUnlinkIfSameSocket(dirfd, tmpName, tst)
			} else {
				_ = unix.Unlinkat(dirfd, tmpName, 0)
			}
		}
	}()

	if err := unix.Fstatat(dirfd, tmpName, &tst, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if tst.Mode&unix.S_IFMT != unix.S_IFSOCK || tst.Uid != self {
		return nil, fmt.Errorf("staging socket %s has unexpected type or owner", filepath.Join(dir, tmpName))
	}
	if err := unix.Fchmodat(dirfd, tmpName, 0o600, 0); err != nil {
		return nil, err
	}
	var tstAfter unix.Stat_t
	if err := unix.Fstatat(dirfd, tmpName, &tstAfter, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if tstAfter.Mode&unix.S_IFMT != unix.S_IFSOCK || tstAfter.Dev != tst.Dev || tstAfter.Ino != tst.Ino || tstAfter.Uid != self || tstAfter.Mode&0o777 != 0o600 {
		return nil, fmt.Errorf("staging socket %s failed permission or identity verification", filepath.Join(dir, tmpName))
	}

	if err := adminRenameNoReplace(dirfd, dir, tmpName, name); err != nil {
		return nil, fmt.Errorf("publish admin socket %s: %w", path, err)
	}
	cleanupTmp = false

	var pst unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &pst, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = l.Close()
		adminUnlinkIfSameSocket(dirfd, name, tst)
		return nil, err
	}
	if pst.Mode&unix.S_IFMT != unix.S_IFSOCK || pst.Dev != tst.Dev || pst.Ino != tst.Ino || pst.Uid != self || pst.Mode&0o777 != 0o600 {
		_ = l.Close()
		adminUnlinkIfSameSocket(dirfd, name, tst)
		return nil, fmt.Errorf("published admin socket %s failed verification", path)
	}

	keepDir = true
	return &adminListener{
		Listener: l,
		verify:   adminVerifyPeer,
		closeExtra: func() {
			adminUnlinkIfSameSocket(dirfd, name, pst)
			_ = unix.Close(dirfd)
		},
	}, nil
}

func adminClearStaleSocket(ctx context.Context, dirfd int, path, name string, self uint32) error {
	var sst unix.Stat_t
	err := unix.Fstatat(dirfd, name, &sst, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if sst.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("%s is not a socket; refusing to replace it", path)
	}
	if !adminPeerAllowed(sst.Uid, self) {
		return fmt.Errorf("%s is owned by uid %d; refusing to replace it", path, sst.Uid)
	}

	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("another server answers on %s", path)
	}
	if os.IsTimeout(err) || errors.Is(err, syscall.EAGAIN) {
		return fmt.Errorf("another server answers on %s", path)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("cannot verify existing socket %s: %w", path, err)
	}

	// Re-check identity without following symlinks before removing a stale socket.
	var sst2 unix.Stat_t
	err = unix.Fstatat(dirfd, name, &sst2, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if sst2.Mode&unix.S_IFMT != unix.S_IFSOCK || sst2.Dev != sst.Dev || sst2.Ino != sst.Ino || !adminPeerAllowed(sst2.Uid, self) {
		return fmt.Errorf("%s changed while checking stale socket; refusing to remove it", path)
	}
	if err := unix.Unlinkat(dirfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return nil
}

func adminUnlinkIfSameSocket(dirfd int, name string, want unix.Stat_t) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return
	}
	if st.Mode&unix.S_IFMT == unix.S_IFSOCK && st.Dev == want.Dev && st.Ino == want.Ino {
		_ = unix.Unlinkat(dirfd, name, 0)
	}
}

func adminVerifyPeer(c net.Conn) (string, error) {
	return adminVerifyPeerWith(c, uint32(os.Geteuid()), adminPeerUID)
}

func adminVerifyPeerWith(c net.Conn, self uint32, getPeer func(net.Conn) (uint32, error)) (string, error) {
	uid, err := getPeer(c)
	if err != nil {
		return "", fmt.Errorf("verify local peer: %w", err)
	}
	if !adminPeerAllowed(uid, self) {
		return "", fmt.Errorf("reject local peer uid %d (want %d or 0)", uid, self)
	}
	return adminPeerName(uid), nil
}

func adminPeerAllowed(uid, self uint32) bool {
	return uid == self || uid == 0
}

func adminPeerUID(c net.Conn) (uint32, error) {
	u, ok := c.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("unexpected connection type %T", c)
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		uid     uint32
		peerErr error
	)
	if err := raw.Control(func(fd uintptr) {
		uid, peerErr = adminPeerID(int(fd))
	}); err != nil {
		return 0, err
	}
	if peerErr != nil {
		return 0, peerErr
	}
	return uid, nil
}

func adminPeerName(uid uint32) string {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(id); err == nil && u.Username != "" {
		return u.Username
	}
	return id
}
