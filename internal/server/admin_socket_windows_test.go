//go:build windows

package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAdminSocketWindowsFailClosed(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := adminVerifyPeer(a); err == nil {
		t.Fatal("expected non-unix connection to fail closed")
	}

	called := false
	h := adminSocketHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("code=%d called=%v; want 401 and handler not called", rec.Code, called)
	}
}
