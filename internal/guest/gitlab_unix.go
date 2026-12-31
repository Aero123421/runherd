//go:build !windows

package guest

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func validSSHOwner(dirUID uint32, chown bool, targetUID, euid uint32) bool {
	if chown {
		return dirUID == 0 || dirUID == targetUID
	}
	return dirUID == euid
}

func sshOwnerInfo(acct *account) (uid, gid int, chown bool) {
	return accountOwnerInfo(acct)
}

func authorizeKeys(home, key string, acct *account) error {
	targetUID, targetGID, chown := sshOwnerInfo(acct)
	homeFD, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(homeFD) }()

	if err := unix.Mkdirat(homeFD, ".ssh", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	sshFD, err := unix.Openat(homeFD, ".ssh", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return fmt.Errorf("%s/.ssh is not a regular directory: %w", home, err)
		}
		return err
	}
	defer func() { _ = unix.Close(sshFD) }()

	var st unix.Stat_t
	if err := unix.Fstat(sshFD, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%s/.ssh is not a directory", home)
	}
	if !validSSHOwner(st.Uid, chown, uint32(targetUID), uint32(os.Geteuid())) {
		return fmt.Errorf("%s/.ssh is owned by unexpected uid %d", home, st.Uid)
	}
	if err := unix.Fchmod(sshFD, 0o700); err != nil {
		return err
	}
	if chown {
		if err := unix.Fchown(sshFD, targetUID, targetGID); err != nil {
			return err
		}
	}

	var tmpName string
	var tmpFD int
	for {
		tmpName = ".authorized_keys.tmp-" + rand.Text()
		tmpFD, err = unix.Openat(sshFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EEXIST) {
			return err
		}
	}
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = unix.Unlinkat(sshFD, tmpName, 0)
		}
	}()
	data := []byte(key + "\n")
	for len(data) > 0 {
		n, werr := unix.Write(tmpFD, data)
		if errors.Is(werr, unix.EINTR) {
			continue
		}
		if werr != nil {
			_ = unix.Close(tmpFD)
			return werr
		}
		data = data[n:]
	}
	if err := unix.Fchmod(tmpFD, 0o600); err != nil {
		_ = unix.Close(tmpFD)
		return err
	}
	if chown {
		if err := unix.Fchown(tmpFD, targetUID, targetGID); err != nil {
			_ = unix.Close(tmpFD)
			return err
		}
	}
	if err := unix.Close(tmpFD); err != nil {
		return err
	}
	if err := unix.Renameat(sshFD, tmpName, sshFD, "authorized_keys"); err != nil {
		return err
	}
	keepTmp = true
	return nil
}
