//go:build unix

package image

import (
	"io/fs"
	"os"
	"syscall"
)

type fileID struct {
	dev, ino uint64
}

var linkFile = os.Link

func stampFile(_ string, info fs.FileInfo) (fileStamp, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return fileStamp{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{
		id:      fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)},
		modTime: info.ModTime(),
		size:    info.Size(),
	}, true
}

func linkNoReplace(from, to string) error {
	return linkFile(from, to)
}
