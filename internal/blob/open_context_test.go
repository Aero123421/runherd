package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
)

func TestOpenContextStopsWaitingForPromotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, hdd(t.TempDir(), 8*mib))
		d := add(t, s, content(23, mib))
		synctest.Wait()
		s.mu.Lock()
		tr := &transfer{digest: d, source: s.blobs[d].hdd, changed: make(chan struct{})}
		s.transfers[d] = tr
		s.mu.Unlock()
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		result := make(chan error, 1)
		read := func(fetch bool) {
			var f *File
			var err error
			if fetch {
				f, err = s.Fetch(ctx, d, mib, nil)
			} else {
				f, err = s.OpenContext(ctx, d)
			}
			if f != nil {
				f.Close()
			}
			result <- err
		}
		go read(false)
		go read(true)
		synctest.Wait()
		if tr.followers != 2 {
			t.Fatalf("followers before cancel = %d", tr.followers)
		}
		why := errors.New("guest left")
		cancel(why)
		for range 2 {
			if err := <-result; !errors.Is(err, why) {
				t.Errorf("cancellation returned %v", err)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if tr.followers != 0 || s.transfers[d] != tr {
			t.Fatal("canceling one reader disrupted a shared promotion")
		}
		delete(s.transfers, d)
	})
}

func TestReimportAfterDiskChangeInSameProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var log bytes.Buffer
		s, _ := open(t, logTo(&log), ssd(dir, 10*mib))
		data := content(41, mib)
		d := add(t, s, data)
		synctest.Wait()
		path, release, err := s.Pin(t.Context(), d)
		check(t, err)
		check(t, os.WriteFile(path, content(42, mib), 0600))
		release()
		if add(t, s, data) != d {
			t.Fatal("unexpected digest after re-import")
		}
		got, err := read(s, d)
		check(t, err)
		if !bytes.Equal(got, data) {
			t.Fatal("re-import discarded good bytes after disk contents changed")
		}
	})
}
