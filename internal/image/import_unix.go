//go:build unix

package image

import (
	"encoding/json"
	"io/fs"
	"os"
	"syscall"
)

type fileID struct {
	dev, ino uint64
}

type persistedUnixFileID struct {
	Dev *uint64 `json:"dev"`
	Ino *uint64 `json:"ino"`
}

func marshalFileID(id fileID) (json.RawMessage, error) {
	return json.Marshal(struct {
		Dev uint64 `json:"dev"`
		Ino uint64 `json:"ino"`
	}{Dev: id.dev, Ino: id.ino})
}

func unmarshalFileID(raw json.RawMessage) (fileID, bool) {
	if len(raw) == 0 {
		return fileID{}, false
	}
	var v persistedUnixFileID
	if err := json.Unmarshal(raw, &v); err != nil || v.Dev == nil || v.Ino == nil {
		return fileID{}, false
	}
	return fileID{dev: *v.Dev, ino: *v.Ino}, true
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
