//go:build windows

package image

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

type fileID struct {
	vol, idxHi, idxLo uint32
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
