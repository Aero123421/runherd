package httpjson

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientNilHTTPUsesFiniteTimeout(t *testing.T) {
	if defaultClient == nil || defaultClient.Timeout <= 0 {
		t.Fatalf("defaultClient timeout = %v, want > 0", defaultClient)
	}
	prev := defaultClient
	defaultClient = &http.Client{Timeout: 50 * time.Millisecond}
	t.Cleanup(func() { defaultClient = prev })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := Client{Base: srv.URL}
	start := time.Now()
	_, err := c.Do(t.Context(), http.MethodPost, "/slow", nil, nil)
	if err == nil {
		t.Fatal("expected timeout error when Client.HTTP is nil")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("request waited %v, expected ~50ms timeout", elapsed)
	}
	if defaultClient.CheckRedirect != nil {
		t.Fatal("defaultClient.CheckRedirect was mutated")
	}
	if http.DefaultClient.CheckRedirect != nil {
		t.Fatal("http.DefaultClient.CheckRedirect was mutated")
	}
}
