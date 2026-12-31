// Package logging opens the log that the configuration asks for.
package logging

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/private"
)

// Open returns the logger for a configuration.
func Open(c config.Log) (*slog.Logger, error) {
	var out io.Writer = os.Stderr
	crashes, crashed := c.File+".crash", time.Time{}
	if c.File != "" {
		if err := private.Dir(filepath.Dir(c.File)); err != nil {
			return nil, err
		}
		f, err := openFile(c.File, maxSize)
		if err != nil {
			return nil, err
		}
		out = f
		// A service without a terminal would take the reason of a crash with it. It is
		// started again at once, and that must not wipe the reason out.
		if crash, when, err := openCrashFile(crashes, maxSize); err == nil {
			crashed = when
			_ = debug.SetCrashOutput(crash, debug.CrashOptions{})
			crash.Close()
		}
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.Level)); err != nil {
		return nil, err
	}
	o := &slog.HandlerOptions{Level: level}
	log := slog.New(slog.NewTextHandler(out, o))
	if c.Format == "json" {
		log = slog.New(slog.NewJSONHandler(out, o))
	}
	if !crashed.IsZero() {
		log.Warn("it has crashed before, and this file says why", "file", crashes, "last", crashed)
	}
	return log, nil
}

const maxSize = 20 << 20

var truncatedSuffix = []byte("... [truncated]\n")

func openCrashFile(path string, max int64) (*os.File, time.Time, error) {
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	var crashed time.Time
	if st, err := os.Stat(path); err == nil {
		if st.Size() > max {
			// If renaming fails, truncate when reopening so the crash log stays within max.
			if err := os.Rename(path, path+".old"); err != nil {
				flags |= os.O_TRUNC
			}
		} else if st.Size() > 0 {
			crashed = st.ModTime()
		}
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, time.Time{}, err
	}
	return f, crashed, nil
}

// file is a log file that never grows beyond max.
type file struct {
	path string
	max  int64

	mu   sync.Mutex
	f    *os.File
	size int64
}

func openFile(path string, max int64) (*file, error) {
	l := &file{path: path, max: max}
	return l, l.open(false)
}

func (l *file) open(truncate bool) error {
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if truncate {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(l.path, flags, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, st.Size()
	return nil
}

func (l *file) close() {
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}

func (l *file) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		if err := l.open(false); err != nil {
			return 0, err
		}
	}
	if l.max <= 0 {
		return len(b), nil
	}
	if l.size+int64(len(b)) > l.max && l.size > 0 {
		l.close() // Windows cannot rename open files
		// If renaming fails, truncate when reopening so the file still stays within max.
		truncate := os.Rename(l.path, l.path+".old") != nil
		if err := l.open(truncate); err != nil {
			return 0, err
		}
	}
	out := b
	truncated := false
	if int64(len(out)) > l.max {
		truncated = true
		out = append([]byte(nil), b[:l.max]...)
		if b[len(b)-1] == '\n' {
			if len(out) >= len(truncatedSuffix) {
				copy(out[len(out)-len(truncatedSuffix):], truncatedSuffix)
			} else if len(out) > 0 {
				out[len(out)-1] = '\n'
			}
		}
	}
	n, err := l.f.Write(out)
	l.size += int64(n)
	if err != nil || !truncated {
		return n, err
	}
	return len(b), nil
}
