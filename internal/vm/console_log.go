package vm

import (
	"io"
	"sync"
)

const (
	// DefaultConsoleLimit bounds the size of a build's console file.
	DefaultConsoleLimit = 64 << 20
	// DefaultConsoleTail is the suffix preserved when a console exceeds its limit.
	DefaultConsoleTail = 64 << 10

	consoleTruncatedMarker = "\n... [console output truncated] ...\n"
)

// ConsoleLog writes up to maxBytes of guest console output to an underlying
// writer while keeping memory bounded. When output exceeds maxBytes, the head
// is kept, a truncation marker is inserted (when there is room), and the last
// tailBytes are preserved in a fixed-size ring buffer written by Flush.
//
// Input of length <= maxBytes is passed through verbatim without a marker.
type ConsoleLog struct {
	mu      sync.Mutex
	w       io.Writer
	head    int64
	tailCap int
	bufCap  int
	marker  string
	ring    []byte
	pos     int
	dropped bool
	err     error
}

// NewConsoleLog returns a ConsoleLog writing to w with total output capped at
// maxBytes and preserving the final tailBytes after overflow.
func NewConsoleLog(w io.Writer, maxBytes int64, tailBytes int) *ConsoleLog {
	c := &ConsoleLog{w: w}
	switch {
	case maxBytes <= 0:
		return c
	case tailBytes <= 0:
		c.head = maxBytes
	case int64(tailBytes) >= maxBytes:
		c.tailCap = int(maxBytes)
		c.bufCap = int(maxBytes)
	case maxBytes-int64(tailBytes) > int64(len(consoleTruncatedMarker)):
		c.marker = consoleTruncatedMarker
		c.tailCap = tailBytes
		c.bufCap = tailBytes + len(consoleTruncatedMarker)
		c.head = maxBytes - int64(c.bufCap)
	default:
		c.tailCap = tailBytes
		c.bufCap = tailBytes
		c.head = maxBytes - int64(tailBytes)
	}
	return c
}

// Write records p in the console log. It accepts all bytes unless the
// underlying writer fails while writing the head.
func (c *ConsoleLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, c.err
	}
	orig := len(p)
	if c.head > 0 {
		take := p[:min(int64(len(p)), c.head)]
		n, err := c.w.Write(take)
		c.head -= int64(n)
		if err != nil {
			c.err = err
			return n, err
		}
		if n < len(take) {
			c.err = io.ErrShortWrite
			return n, c.err
		}
		p = p[n:]
	}
	if len(p) > 0 && c.bufCap > 0 {
		c.pushRing(p)
	}
	return orig, nil
}

func (c *ConsoleLog) pushRing(p []byte) {
	if c.ring == nil {
		c.ring = make([]byte, 0, c.bufCap)
	}
	if len(c.ring) < c.bufCap {
		take := min(c.bufCap-len(c.ring), len(p))
		c.ring = append(c.ring, p[:take]...)
		p = p[take:]
		if len(p) == 0 {
			return
		}
		c.pos = 0
	}
	c.dropped = true
	if len(p) >= c.bufCap {
		copy(c.ring, p[len(p)-c.bufCap:])
		c.pos = 0
		return
	}
	first := copy(c.ring[c.pos:], p)
	if first < len(p) {
		copy(c.ring, p[first:])
		c.pos = len(p) - first
	} else {
		c.pos = (c.pos + first) % c.bufCap
	}
}

// Flush writes any buffered tail (preceded by a truncation marker when bytes
// were dropped) to the underlying writer. Flush is safe to call more than once.
func (c *ConsoleLog) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if len(c.ring) == 0 {
		return nil
	}
	ring := c.ring
	dropped := c.dropped
	c.ring = nil
	c.dropped = false
	if !dropped {
		c.err = writeAll(c.w, ring)
		return c.err
	}
	if c.marker != "" {
		if err := writeAll(c.w, []byte(c.marker)); err != nil {
			c.err = err
			return err
		}
	}
	start := c.pos - c.tailCap
	if start >= 0 {
		c.err = writeAll(c.w, ring[start:c.pos])
		return c.err
	}
	if err := writeAll(c.w, ring[c.bufCap+start:]); err != nil {
		c.err = err
		return err
	}
	c.err = writeAll(c.w, ring[:c.pos])
	return c.err
}

func writeAll(w io.Writer, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	n, err := w.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}
