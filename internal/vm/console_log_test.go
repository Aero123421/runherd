package vm

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestConsoleLogWithinLimitIsExact(t *testing.T) {
	const limit = 128
	const tail = 32
	for _, size := range []int{0, 1, 59, 60, 127, 128} {
		input := bytes.Repeat([]byte("abcdefghij"), (size+9)/10)[:size]
		var out bytes.Buffer
		log := NewConsoleLog(&out, limit, tail)
		// Write in small chunks to exercise head->ring transition.
		for off := 0; off < len(input); off += 7 {
			end := min(off+7, len(input))
			n, err := log.Write(input[off:end])
			if err != nil || n != end-off {
				t.Fatalf("size=%d Write: n=%d err=%v", size, n, err)
			}
		}
		if err := log.Flush(); err != nil {
			t.Fatalf("size=%d Flush: %v", size, err)
		}
		if err := log.Flush(); err != nil {
			t.Fatalf("size=%d second Flush: %v", size, err)
		}
		if !bytes.Equal(out.Bytes(), input) {
			t.Fatalf("size=%d: got %q, want %q", size, out.Bytes(), input)
		}
	}
}

func TestConsoleLogPreservesTailOnOverflow(t *testing.T) {
	const limit = 128
	const tail = 32
	marker := "runherd-image img-1 ok runner=1\n"
	if len(marker) != tail {
		t.Fatalf("marker length %d != tail %d", len(marker), tail)
	}
	head := bytes.Repeat([]byte("H"), 1024)
	full := append(head, marker...)

	for _, chunk := range []int{1, 5, 17, 64, 512, len(full)} {
		var out bytes.Buffer
		log := NewConsoleLog(&out, limit, tail)
		for off := 0; off < len(full); off += chunk {
			end := min(off+chunk, len(full))
			n, err := log.Write(full[off:end])
			if err != nil || n != end-off {
				t.Fatalf("chunk=%d Write: n=%d err=%v", chunk, n, err)
			}
		}
		if err := log.Flush(); err != nil {
			t.Fatalf("chunk=%d Flush: %v", chunk, err)
		}
		got := out.String()
		if len(got) != limit {
			t.Fatalf("chunk=%d: len=%d, want %d", chunk, len(got), limit)
		}
		if !strings.HasPrefix(got, "HHHH") {
			t.Fatalf("chunk=%d: head missing: %q", chunk, got)
		}
		if !strings.Contains(got, consoleTruncatedMarker) {
			t.Fatalf("chunk=%d: truncation marker missing: %q", chunk, got)
		}
		if !strings.HasSuffix(got, marker) {
			t.Fatalf("chunk=%d: tail=%q, want %q", chunk, got[len(got)-tail:], marker)
		}
	}
}

func TestConsoleLogEdgeLimits(t *testing.T) {
	t.Run("zero limit discards", func(t *testing.T) {
		var out bytes.Buffer
		log := NewConsoleLog(&out, 0, 16)
		if n, err := log.Write([]byte("abc")); err != nil || n != 3 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		if err := log.Flush(); err != nil || out.Len() != 0 {
			t.Fatalf("len=%d err=%v", out.Len(), err)
		}
	})
	t.Run("zero tail caps head", func(t *testing.T) {
		var out bytes.Buffer
		log := NewConsoleLog(&out, 5, 0)
		_, _ = log.Write([]byte("abcdefgh"))
		_ = log.Flush()
		if out.String() != "abcde" {
			t.Fatalf("got %q", out.String())
		}
	})
	t.Run("tail equals limit keeps pure tail", func(t *testing.T) {
		var out bytes.Buffer
		log := NewConsoleLog(&out, 8, 8)
		_, _ = log.Write([]byte("0123456789ab"))
		_ = log.Flush()
		if out.String() != "456789ab" {
			t.Fatalf("got %q", out.String())
		}
	})
	t.Run("gap smaller than marker omits marker", func(t *testing.T) {
		var out bytes.Buffer
		log := NewConsoleLog(&out, 20, 8)
		_, _ = log.Write([]byte("012345678901234567890123456789"))
		_ = log.Flush()
		if got := out.String(); len(got) != 20 || !strings.HasPrefix(got, "012345678901") || !strings.HasSuffix(got, "23456789") {
			t.Fatalf("got %q", got)
		}
	})
}

func TestConsoleLogRingWrapPositions(t *testing.T) {
	// Sweep all wrap offsets around bufCap and tailCap.
	const limit = 100
	const tail = 16
	for total := limit - 5; total <= limit+200; total++ {
		input := make([]byte, total)
		for i := range input {
			input[i] = byte('a' + i%26)
		}
		var out bytes.Buffer
		log := NewConsoleLog(&out, limit, tail)
		_, _ = log.Write(input)
		if err := log.Flush(); err != nil {
			t.Fatalf("total=%d Flush: %v", total, err)
		}
		if total <= limit {
			if !bytes.Equal(out.Bytes(), input) {
				t.Fatalf("total=%d: mismatch", total)
			}
			continue
		}
		got := out.Bytes()
		if len(got) != limit {
			t.Fatalf("total=%d: len=%d, want %d", total, len(got), limit)
		}
		if !bytes.Equal(got[len(got)-tail:], input[len(input)-tail:]) {
			t.Fatalf("total=%d: tail=%q, want %q", total, got[len(got)-tail:], input[len(input)-tail:])
		}
	}
}

type failWriter struct {
	err error
}

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestConsoleLogPropagatesWriteError(t *testing.T) {
	boom := errors.New("disk full")
	log := NewConsoleLog(failWriter{err: boom}, 128, 32)
	if _, err := log.Write([]byte("hello")); !errors.Is(err, boom) {
		t.Fatalf("Write err=%v, want %v", err, boom)
	}
	if err := log.Flush(); !errors.Is(err, boom) {
		t.Fatalf("Flush err=%v, want %v", err, boom)
	}
}

func TestConsoleLogConcurrentFlushRace(t *testing.T) {
	var out bytes.Buffer
	log := NewConsoleLog(&out, 128, 32)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			_, _ = log.Write([]byte("0123456789"))
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			_ = log.Flush()
		}
	}()
	wg.Wait()
	if err := log.Flush(); err != nil && !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Flush: %v", err)
	}
}

func TestConsoleLogBoundedMemory64MiB(t *testing.T) {
	// Write 65 MiB without buffering the full output in RAM.
	var discard bytes.Buffer
	log := NewConsoleLog(&discardWriter{tail: &discard, keepFrom: DefaultConsoleLimit - 1024}, DefaultConsoleLimit, DefaultConsoleTail)
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for range 65 {
		if _, err := log.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	marker := []byte("runherd-image img-1 ok runner=2.330.0 done=1\n")
	if _, err := log.Write(marker); err != nil {
		t.Fatal(err)
	}
	if err := log.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(log.ring) != 0 {
		t.Errorf("ring should be cleared after Flush, got %d", len(log.ring))
	}
	if !bytes.HasSuffix(discard.Bytes(), marker) {
		t.Errorf("marker missing from tail: %q", discard.Bytes())
	}
}

type discardWriter struct {
	written  int64
	keepFrom int64
	tail     *bytes.Buffer
}

func (d *discardWriter) Write(p []byte) (int, error) {
	end := d.written + int64(len(p))
	if end > d.keepFrom {
		start := max(d.keepFrom-d.written, 0)
		d.tail.Write(p[start:])
	}
	d.written = end
	return len(p), nil
}
