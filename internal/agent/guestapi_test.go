package agent

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestCrowd opens more connections than a VM may have.
func TestCrowd(t *testing.T) {
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ConnState = (&crowd{open: map[string]int{}}).watch
	s.Start()
	defer s.Close()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", s.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	// works reports whether the server answers on c.
	works := func(c net.Conn) bool {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			return false
		}
		n, err := c.Read(make([]byte, 16))
		if err != nil && errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
		return n > 0
	}
	var all []net.Conn
	for range guestConnections {
		all = append(all, dial())
	}
	if !works(all[0]) || !works(all[len(all)-1]) {
		t.Error("the server does not answer on a connection that is allowed")
	}
	if works(dial()) {
		t.Error("there is no limit")
	}
	all[0].Close()
	for deadline := time.Now().Add(5 * time.Second); !works(dial()); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a connection that has ended still counts")
		}
	}
}
