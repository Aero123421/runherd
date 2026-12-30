package tart

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// None of this runs, because New fails on Windows.

func ownSession() *syscall.SysProcAttr { return nil }

func lockHolder(string) int { return 0 }

func allocated(info fs.FileInfo) int64 { return info.Size() }

func socketPair() (ours, theirs *os.File, err error) { return nil, nil, errors.ErrUnsupported }
