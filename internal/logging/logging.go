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
		if st, err := os.Stat(crashes); err == nil && st.Size() > maxSize {
			_ = os.Rename(crashes, crashes+".old")
		} else if err == nil && st.Size() > 0 {
			crashed = st.ModTime()
		}
		if crash, err := os.OpenFile(crashes, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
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
	return l, l.open()
}

func (l *file) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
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

func (l *file) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size+int64(len(b)) > l.max && l.size > 0 {
		l.f.Close() // Windows cannot rename open files
		// When renaming fails, the log goes on in the same file.
		_ = os.Rename(l.path, l.path+".old")
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(b)
	l.size += int64(n)
	return n, err
}
