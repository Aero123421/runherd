//go:build windows

package image

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

type fileID struct {
	vol, idxHi, idxLo uint32
}

type persistedWindowsFileID struct {
	Vol   *uint32 `json:"vol"`
	IdxHi *uint32 `json:"idx_hi"`
	IdxLo *uint32 `json:"idx_lo"`
}

func marshalFileID(id fileID) (json.RawMessage, error) {
	return json.Marshal(struct {
		Vol   uint32 `json:"vol"`
		IdxHi uint32 `json:"idx_hi"`
		IdxLo uint32 `json:"idx_lo"`
	}{Vol: id.vol, IdxHi: id.idxHi, IdxLo: id.idxLo})
}

func unmarshalFileID(raw json.RawMessage) (fileID, bool) {
	if len(raw) == 0 {
		return fileID{}, false
	}
	var v persistedWindowsFileID
	if err := json.Unmarshal(raw, &v); err != nil || v.Vol == nil || v.IdxHi == nil || v.IdxLo == nil {
		return fileID{}, false
	}
	return fileID{vol: *v.Vol, idxHi: *v.IdxHi, idxLo: *v.IdxLo}, true
}

func stampFile(path string, info fs.FileInfo) (fileStamp, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return fileStamp{}, false
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fileStamp{}, false
	}
	h, err := windows.CreateFile(p, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fileStamp{}, false
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return fileStamp{}, false
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return fileStamp{}, false
	}
	return fileStamp{
		id:      fileID{vol: fi.VolumeSerialNumber, idxHi: fi.FileIndexHigh, idxLo: fi.FileIndexLow},
		modTime: time.Unix(0, fi.LastWriteTime.Nanoseconds()),
		size:    int64(fi.FileSizeHigh)<<32 | int64(fi.FileSizeLow),
	}, true
}

func renameNoReplace(from, to string) (viaLink bool, err error) {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return false, err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return false, err
	}
	for wait := time.Millisecond; ; wait *= 2 {
		err := windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_WRITE_THROUGH)
		if err == nil {
			return false, nil
		}
		if err == windows.ERROR_ALREADY_EXISTS || err == windows.ERROR_FILE_EXISTS {
			return false, &os.PathError{Op: "rename", Path: to, Err: fs.ErrExist}
		}
		if wait > time.Second || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return false, &os.PathError{Op: "rename", Path: to, Err: err}
		}
		time.Sleep(wait)
	}
}
