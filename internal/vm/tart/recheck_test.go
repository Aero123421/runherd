//go:build unix

package tart

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func controlPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	a, b, err := socketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	ca, err := net.FileConn(a)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := net.FileConn(b)
	if err != nil {
		_ = ca.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ca.Close()
		_ = cb.Close()
	})
	return ca, cb
}

func TestControlTimeoutKeepsLiveAndDrainsStaleReply(t *testing.T) {
	b := testBackend()
	base := currentPolicy(t, b)
	ours, theirs := controlPair(t)
	c := &control{conn: ours, sent: base, timeout: 60 * time.Millisecond}
	b.controls["vm"] = c

	type req struct {
		ID     string `json:"id"`
		Method string `json:"method"`
		Params policy `json:"params"`
	}
	reqs := make(chan req, 4)
	releaseFirst := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := bufio.NewScanner(theirs)
		first := true
		for in.Scan() {
			var r req
			if err := json.Unmarshal(in.Bytes(), &r); err != nil {
				t.Errorf("bad request: %v", err)
				return
			}
			reqs <- r
			if r.ID == "1" && first {
				first = false
				// Simulate slow startup on first request, then send a late reply
				// (even with an error) after Configure has already timed out.
				<-releaseFirst
				_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"stale"}}`+"\n")
				continue
			}
			first = false
			_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"`+r.ID+`","result":{"ruleCount":1}}`+"\n")
		}
	}()

	// 1. First Configure times out but MUST keep the control live.
	err := b.Configure(context.Background(), api.Reach{Allow: prefixes("10.1.0.0/16")})
	if err == nil {
		t.Fatal("expected timeout error on first Configure")
	}
	b.mu.Lock()
	stillLive := b.controls["vm"] == c
	b.mu.Unlock()
	if !stillLive {
		t.Fatal("Configure dropped control on timeout")
	}
	first := <-reqs
	if first.ID != "1" {
		t.Fatalf("first req id = %q, want 1", first.ID)
	}
	if !c.needsSync(b.configGen) {
		t.Fatal("control should require sync after timeout")
	}

	// 2. Peer resumes, emits late reply to id=1, and handles retry id=2.
	close(releaseFirst)
	if err := b.Configure(context.Background(), api.Reach{Allow: prefixes("10.2.0.0/16")}); err != nil {
		t.Fatalf("retry Configure failed: %v", err)
	}
	second := <-reqs
	if second.ID != "2" || !slices.Contains(second.Params.Allow, "out 10.2.0.0/16") {
		t.Fatalf("unexpected retry request: %+v", second)
	}
	if c.needsSync(b.configGen) {
		t.Fatal("control should be synced after matching retry reply")
	}

	// 3. Subsequent Configure continues using the same live control.
	if err := b.Configure(context.Background(), api.Reach{Allow: prefixes("10.3.0.0/16")}); err != nil {
		t.Fatalf("third Configure failed: %v", err)
	}
	third := <-reqs
	if third.ID != "1" || !slices.Contains(third.Params.Allow, "out 10.3.0.0/16") {
		t.Fatalf("unexpected third request: %+v", third)
	}
	_ = ours.Close()
	<-done
}

func TestControlPartialBytesPreservedAcrossTimeout(t *testing.T) {
	ours, theirs := controlPair(t)
	c := &control{conn: ours, timeout: 60 * time.Millisecond}

	sendRest := make(chan struct{})
	restSent := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := bufio.NewScanner(theirs)
		if !in.Scan() {
			return
		}
		_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"1","res`)
		<-sendRest
		_, _ = io.WriteString(theirs, `ult":{}}`+"\n")
		close(restSent)
		if !in.Scan() {
			return
		}
		var r struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(in.Bytes(), &r)
		_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"`+r.ID+`","result":{}}`+"\n")
	}()

	p1 := newPolicy(7470, api.Reach{Allow: prefixes("10.1.0.0/16")}, nil)
	fatal, err := c.setPolicy(p1, 1)
	if err == nil || fatal {
		t.Fatalf("expected non-fatal timeout error, got fatal=%v err=%v", fatal, err)
	}
	c.mu.Lock()
	partialLen := len(c.pending)
	c.mu.Unlock()
	if partialLen == 0 {
		t.Fatal("expected partial JSON bytes buffered across timeout")
	}
	// Send retry only after server has flushed rest of req 1.
	close(sendRest)
	select {
	case <-restSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server to flush remainder of reply 1")
	}
	// Retrying the same policy while stale > 0 must resend with a new id and succeed.
	fatal, err = c.setPolicy(p1, 1)
	if err != nil || fatal {
		t.Fatalf("expected retry with partial buffered reply to succeed, got fatal=%v err=%v", fatal, err)
	}
	if !c.sent.equal(p1) || c.stale != 0 {
		t.Fatalf("unexpected control state after retry: stale=%d sent=%+v", c.stale, c.sent)
	}
	_ = ours.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake peer to exit")
	}
}

func TestSyncBootedControlAfterStartupTimeout(t *testing.T) {
	b := testBackend()
	base := currentPolicy(t, b)
	ours, theirs := controlPair(t)
	c := &control{conn: ours, sent: base, gen: 0, timeout: 60 * time.Millisecond}
	b.controls["vm"] = c

	ready := make(chan struct{})
	applied := make(chan policy, 2)
	go func() {
		defer close(applied)
		in := bufio.NewScanner(theirs)
		for in.Scan() {
			var r struct {
				ID     string `json:"id"`
				Params policy `json:"params"`
			}
			if err := json.Unmarshal(in.Bytes(), &r); err != nil {
				return
			}
			if r.ID == "1" {
				<-ready
				_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"1","result":{}}`+"\n")
				continue
			}
			applied <- r.Params
			_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"`+r.ID+`","result":{}}`+"\n")
		}
	}()

	proxy := netip.MustParseAddrPort("10.0.5.20:3128")
	if err := b.Configure(context.Background(), api.Reach{AllowProxy: &proxy}); err == nil {
		t.Fatal("expected timeout while Softnet is not yet ready")
	}
	// Softnet becomes ready just as booted() finishes.
	close(ready)
	if err := b.syncBootedControl("vm", c); err != nil {
		t.Fatalf("syncBootedControl failed: %v", err)
	}

	select {
	case got := <-applied:
		if !slices.Contains(got.Allow, "out proto tcp 10.0.5.20/32 port 3128") {
			t.Fatalf("syncBootedControl applied wrong policy: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for syncBootedControl")
	}
	b.mu.Lock()
	live := b.controls["vm"] == c
	b.mu.Unlock()
	if !live {
		t.Fatal("control should remain live after syncBootedControl")
	}
	_ = ours.Close()
}

func TestControlFatalErrorDropsAndDropControlIfSafe(t *testing.T) {
	b := testBackend()
	base := currentPolicy(t, b)
	ours, theirs := net.Pipe()
	c := &control{conn: ours, sent: base}
	b.controls["vm"] = c
	_ = theirs.Close()

	if err := b.Configure(context.Background(), api.Reach{Allow: prefixes("10.1.0.0/16")}); err == nil {
		t.Fatal("expected fatal EOF error")
	}
	b.mu.Lock()
	_, exists := b.controls["vm"]
	b.mu.Unlock()
	if exists {
		t.Fatal("fatal EOF should drop control")
	}

	// dropControlIf must not remove a replacement control.
	r1, r2 := net.Pipe()
	defer r1.Close()
	defer r2.Close()
	replacement := &control{conn: r1, sent: base}
	b.controls["vm"] = replacement
	b.dropControlIf("vm", c)
	b.mu.Lock()
	kept := b.controls["vm"] == replacement
	b.mu.Unlock()
	if !kept {
		t.Fatal("dropControlIf removed replacement control")
	}
}

func TestSyncBootedControlWaitsForConfigureAndReportsErrors(t *testing.T) {
	t.Run("waits for held configMu instead of skipping", func(t *testing.T) {
		b := testBackend()
		base := currentPolicy(t, b)
		ours, theirs := controlPair(t)
		c := &control{conn: ours, sent: base, gen: 0, timeout: 60 * time.Millisecond}
		b.controls["vm"] = c

		applied := make(chan policy, 2)
		go func() {
			defer close(applied)
			in := bufio.NewScanner(theirs)
			for in.Scan() {
				var r struct {
					ID     string `json:"id"`
					Params policy `json:"params"`
				}
				if err := json.Unmarshal(in.Bytes(), &r); err != nil {
					return
				}
				applied <- r.Params
				_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"`+r.ID+`","result":{}}`+"\n")
			}
		}()

		// Hold configMu simulating a concurrent Configure still finishing another VM
		// after advancing configGen (e.g., having timed out on vm earlier).
		b.configMu.Lock()
		b.mu.Lock()
		b.reach = api.Reach{Allow: prefixes("10.9.0.0/16")}
		b.configGen = 1
		b.mu.Unlock()

		syncDone := make(chan error, 1)
		go func() {
			syncDone <- b.syncBootedControlContext(t.Context(), "vm", c)
		}()

		// Wait briefly with a deadline check only to prove it hasn't skipped via TryLock.
		select {
		case err := <-syncDone:
			b.configMu.Unlock()
			t.Fatalf("syncBootedControl returned early while configMu was held (err=%v)", err)
		case <-time.After(40 * time.Millisecond):
		}

		// Once Configure releases configMu, syncBootedControl must sync the VM.
		b.configMu.Unlock()
		if err := <-syncDone; err != nil {
			t.Fatalf("syncBootedControl failed after waiting: %v", err)
		}
		select {
		case got := <-applied:
			if !slices.Contains(got.Allow, "out 10.9.0.0/16") {
				t.Fatalf("syncBootedControl applied wrong policy: %+v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for synced policy")
		}
		if c.needsSync(b.configGen) {
			t.Fatal("control still marked needing sync after syncBootedControl")
		}
		_ = ours.Close()
	})

	t.Run("configMu wait timeout returns error", func(t *testing.T) {
		b := testBackend()
		base := currentPolicy(t, b)
		ours, _ := controlPair(t)
		c := &control{conn: ours, sent: base, gen: 0}
		b.controls["vm"] = c

		b.configMu.Lock()
		defer b.configMu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		err := b.syncBootedControlContext(ctx, "vm", c)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
	})

	t.Run("policy computation failure is returned", func(t *testing.T) {
		b := testBackend()
		base := currentPolicy(t, b)
		ours, _ := controlPair(t)
		c := &control{conn: ours, sent: base, gen: 0}
		b.controls["vm"] = c
		b.configGen = 1
		b.listOwn = func() ([]netip.Prefix, error) { return nil, errors.New("ifaces down") }
		err := b.syncBootedControlContext(t.Context(), "vm", c)
		if err == nil || !strings.Contains(err.Error(), "ifaces down") {
			t.Fatalf("expected policy error, got %v", err)
		}
	})

	t.Run("non-fatal setPolicy failure returns error and keeps control", func(t *testing.T) {
		b := testBackend()
		base := currentPolicy(t, b)
		ours, _ := controlPair(t)
		c := &control{conn: ours, sent: base, gen: 0, timeout: 50 * time.Millisecond}
		b.controls["vm"] = c
		b.reach = api.Reach{Allow: prefixes("10.8.0.0/16")}
		b.configGen = 1
		err := b.syncBootedControlContext(t.Context(), "vm", c)
		if err == nil {
			t.Fatal("expected timeout error from syncBootedControl")
		}
		b.mu.Lock()
		live := b.controls["vm"] == c
		b.mu.Unlock()
		if !live {
			t.Fatal("non-fatal timeout should keep control live for retry")
		}
		if !c.needsSync(b.configGen) {
			t.Fatal("control must remain dirty after failed sync")
		}
	})

	t.Run("fatal setPolicy failure returns error and drops control", func(t *testing.T) {
		b := testBackend()
		base := currentPolicy(t, b)
		ours, theirs := net.Pipe()
		c := &control{conn: ours, sent: base, gen: 0}
		b.controls["vm"] = c
		b.reach = api.Reach{Allow: prefixes("10.7.0.0/16")}
		b.configGen = 1
		_ = theirs.Close()
		err := b.syncBootedControlContext(t.Context(), "vm", c)
		if err == nil {
			t.Fatal("expected fatal EOF error from syncBootedControl")
		}
		b.mu.Lock()
		_, exists := b.controls["vm"]
		b.mu.Unlock()
		if exists {
			t.Fatal("fatal sync error should drop control")
		}
	})

	t.Run("control lost during boot cannot confirm the new policy", func(t *testing.T) {
		b := testBackend()
		ours, theirs := net.Pipe()
		defer theirs.Close()
		c := &control{conn: ours, sent: currentPolicy(t, b)}
		b.controls["vm"] = c
		b.configGen++
		b.dropControlIf("vm", c)
		if err := b.syncBootedControlContext(t.Context(), "vm", c); err == nil {
			t.Fatal("accepted a running VM after losing the control connection")
		}
	})

	t.Run("boot stops VM when post-boot sync fails", func(t *testing.T) {
		dir := t.TempDir()
		b := fakeMac(t, dir)
		b.listOwn = func() ([]netip.Prefix, error) { return prefixes("198.51.100.10/24"), nil }
		b.listBridges = func() ([]netip.Prefix, error) { return nil, nil }
		b.checking.Lock()
		b.checked, b.softnet, b.problem = time.Now(), true, nil
		b.checking.Unlock()

		const name = guestPrefix + "syncfail"
		if err := newVM(b.vmDir(name), []byte(`{"os":"darwin"}`), nil); err != nil {
			t.Fatal(err)
		}
		// Hold configMu during boot's post-boot sync? No, boot needs configMu to start.
		// Simulate a post-boot sync error by changing reach and failing listOwn after launch.
		failList := false
		b.listOwn = func() ([]netip.Prefix, error) {
			if failList {
				return nil, errors.New("sync network boom")
			}
			return prefixes("198.51.100.10/24"), nil
		}
		// Trigger a gen bump after start by running a short context deadline on post-boot sync:
		// better, hold configMu only after the process launches via a goroutine watching b.controls.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		bootErr := make(chan error, 1)
		go func() {
			_, err := b.boot(ctx, name)
			bootErr <- err
		}()
		// Bump configGen once control is registered so syncBootedControl must run policyWithGen.
		deadline := time.Now().Add(5 * time.Second)
		for {
			b.mu.Lock()
			c := b.controls[name]
			if c != nil {
				failList = true
				b.configGen++
				b.mu.Unlock()
				break
			}
			b.mu.Unlock()
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for control registration")
			}
			time.Sleep(5 * time.Millisecond)
		}
		err := <-bootErr
		if err == nil || !strings.Contains(err.Error(), "sync network boom") {
			t.Fatalf("expected boot to fail with sync error, got %v", err)
		}
		if pid, err := b.holder(name); err != nil || pid != 0 {
			t.Fatalf("expected VM stopped after failed post-boot sync, still held by pid %d (err=%v)", pid, err)
		}
	})
}
