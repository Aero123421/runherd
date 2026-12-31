package agent

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/server"
)

// join starts a server and adds a machine to it.
func join(t *testing.T) *Link {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	cfg := config.Server{DataDir: filepath.Join(t.TempDir(), "server"), Listen: addr, UI: config.UI{Listen: "off"}}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := server.New(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	<-s.Addr
	token, err := s.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Join(t.Context(), dir, token.Join.Reveal(), "one", api.Facts{}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLink(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *Link) sync(ctx context.Context, seq uint64, resp *api.SyncResponse, wait int) error {
	_, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s", Seq: seq, Revision: resp.Revision, WaitSeconds: wait}, resp)
	return err
}

// TestReplacedWhileWorking gets a new certificate while a request is open, which
// is the usual case: that request, the next ones and other connections must all
// go through, or the agent would think that it was removed.
func TestReplacedWhileWorking(t *testing.T) {
	l := join(t)
	var resp api.SyncResponse
	if err := l.sync(t.Context(), 1, &resp, 0); err != nil {
		t.Fatal(err)
	}
	open := make(chan error, 1)
	held := resp
	go func() { open <- l.sync(t.Context(), 2, &held, 2) }()
	time.Sleep(200 * time.Millisecond)

	old, _ := l.certificate()
	if err := l.renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if now, _ := l.certificate(); now != old {
		t.Error("a new certificate was replaced at once")
	}
	if err := l.replace(t.Context()); err != nil {
		t.Fatal(err)
	}
	if now, _ := l.certificate(); now.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) == 0 {
		t.Fatal("it is the same certificate")
	}
	// Another program on this machine, or a tunnel, uses the new one.
	other, err := OpenLink(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &api.WhoAmI{}); err != nil {
		t.Errorf("the new certificate is refused: %v", err)
	}
	if err := l.sync(t.Context(), 3, &resp, 0); err != nil {
		t.Errorf("the next request: %v", err)
	}
	if err := <-open; err != nil && !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("the request that was open: %v", err)
	}
	if err := l.sync(t.Context(), 4, &resp, 0); err != nil {
		t.Errorf("the request after that: %v", err)
	}
}
