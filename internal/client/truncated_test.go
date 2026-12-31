package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTruncatedSuccessIsNotRetried(t *testing.T) {
	var attempts atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("wrong method %s", r.Method)
		}
		attempts.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"name":`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		_, _ = io.WriteString(w, `{"name":"second"}`)
	}))
	defer second.Close()
	c := &Client{http: first.Client(), servers: []string{first.URL, second.URL}}
	var got struct{ Name string }
	err := c.Do(t.Context(), http.MethodPost, "review-example", struct{}{}, &got)
	t.Logf("POST calls=%d error=%v received=%s", attempts.Load(), err, got.Name)
	if attempts.Load() != 1 || err == nil {
		t.Error("post repeated or reported success following a truncated 200 response")
	}
}

func TestMutatingTruncatedNon2xxDoesNotRetry(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"truncated_not_leader_503", http.StatusServiceUnavailable, `{"code":"not_lea`},
		{"html_502", http.StatusBadGateway, `<html>Bad Gateway</html>`},
		{"empty_500", http.StatusInternalServerError, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer first.Close()
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				_, _ = io.WriteString(w, `{"name":"second"}`)
			}))
			defer second.Close()
			c := &Client{http: first.Client(), servers: []string{first.URL, second.URL}}
			var got struct{ Name string }
			err := c.Do(t.Context(), http.MethodPost, "mutate", struct{}{}, &got)
			if attempts.Load() != 1 || err == nil {
				t.Fatalf("calls=%d err=%v, want 1 call and terminal error", attempts.Load(), err)
			}
		})
	}
}

func TestNotLeaderAndReadOnlyGetStillRetry(t *testing.T) {
	t.Run("post_known_not_leader_retries", func(t *testing.T) {
		var attempts atomic.Int32
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"not_leader","message":"standby"}`)
		}))
		defer first.Close()
		second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = io.WriteString(w, `{"name":"leader"}`)
		}))
		defer second.Close()
		c := &Client{http: first.Client(), servers: []string{first.URL, second.URL}}
		var got struct{ Name string }
		if err := c.Do(t.Context(), http.MethodPost, "mutate", struct{}{}, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if attempts.Load() != 2 || got.Name != "leader" {
			t.Fatalf("calls=%d name=%q, want 2 and leader", attempts.Load(), got.Name)
		}
	})

	for _, tc := range []struct {
		name   string
		method string
		status int
		body   string
	}{
		{"get_truncated_200", http.MethodGet, http.StatusOK, `{"name":`},
		{"get_non_json_503", http.MethodGet, http.StatusServiceUnavailable, `temporarily down`},
		{"head_non_json_503", http.MethodHead, http.StatusServiceUnavailable, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer first.Close()
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				_, _ = io.WriteString(w, `{"name":"leader"}`)
			}))
			defer second.Close()
			c := &Client{http: first.Client(), servers: []string{first.URL, second.URL}}
			var got struct{ Name string }
			var out any = &got
			if tc.method == http.MethodHead {
				out = nil
			}
			if err := c.Do(t.Context(), tc.method, "read", nil, out); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if attempts.Load() != 2 || (tc.method != http.MethodHead && got.Name != "leader") {
				t.Fatalf("calls=%d name=%q, want 2 and leader", attempts.Load(), got.Name)
			}
		})
	}
}

func TestMutatingTransportAndUnavailablePolicy(t *testing.T) {
	const (
		s1 = "https://one.example:7443"
		s2 = "https://two.example:7443"
		s3 = "https://three.example:7443"
	)

	t.Run("does not replay on ambiguous errors", func(t *testing.T) {
		cases := []struct {
			name string
			do   func(*http.Request) (*http.Response, error)
		}{
			{"eof", func(*http.Request) (*http.Response, error) { return nil, io.EOF }},
			{"read_reset", func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
			}},
			{"deadline", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
			{"unavailable_503", func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Status:     "503 Service Unavailable",
					Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","message":"busy"}`)),
					Request:    r,
				}, nil
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				c := &Client{
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "one.example:7443" {
							s1Hits.Add(1)
							return tc.do(r)
						}
						s2Hits.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Body:       io.NopCloser(strings.NewReader(`{"name":"second"}`)),
							Request:    r,
						}, nil
					})},
					servers: []string{s1, s2},
				}
				var got struct{ Name string }
				if err := c.Do(t.Context(), http.MethodPost, "mutate", struct{}{}, &got); err == nil {
					t.Fatal("expected error")
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 0 || c.servers[0] != s1 {
					t.Fatalf("s1=%d s2=%d first=%s, want 1, 0, %s", s1Hits.Load(), s2Hits.Load(), c.servers[0], s1)
				}
			})
		}
	})

	t.Run("not_leader followed by eof or 502 does not return ErrStandby or try third", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			do      func(*http.Request) (*http.Response, error)
			wantSub string
		}{
			{"eof", func(*http.Request) (*http.Response, error) { return nil, io.EOF }, "EOF"},
			{"html_502", func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Status:     "502 Bad Gateway",
					Body:       io.NopCloser(strings.NewReader(`<html>Bad Gateway</html>`)),
					Request:    r,
				}, nil
			}, "502 Bad Gateway"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				c := &Client{
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						hits.Add(1)
						if r.URL.Host == "one.example:7443" {
							return &http.Response{
								StatusCode: http.StatusServiceUnavailable,
								Status:     "503 Service Unavailable",
								Body:       io.NopCloser(strings.NewReader(`{"code":"not_leader","message":"standby"}`)),
								Request:    r,
							}, nil
						}
						return tc.do(r)
					})},
					servers: []string{s1, s2, s3},
				}
				err := c.Do(t.Context(), http.MethodPost, "mutate", struct{}{}, nil)
				if err == nil || errors.Is(err, ErrStandby) || !strings.Contains(err.Error(), tc.wantSub) || hits.Load() != 2 {
					t.Fatalf("err=%v hits=%d, want %q (not ErrStandby) and 2 hits", err, hits.Load(), tc.wantSub)
				}
			})
		}
	})

	t.Run("retries on pre-send dial and dns failures", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"dial_refused", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
			{"dns_error", &net.DNSError{Err: "no such host", Name: "one.example"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				c := &Client{
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "one.example:7443" {
							s1Hits.Add(1)
							return nil, tc.err
						}
						s2Hits.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Body:       io.NopCloser(strings.NewReader(`{"name":"leader"}`)),
							Request:    r,
						}, nil
					})},
					servers: []string{s1, s2},
				}
				var got struct{ Name string }
				if err := c.Do(t.Context(), http.MethodPost, "mutate", struct{}{}, &got); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 1 || got.Name != "leader" || c.servers[0] != s2 {
					t.Fatalf("s1=%d s2=%d name=%q first=%s", s1Hits.Load(), s2Hits.Load(), got.Name, c.servers[0])
				}
			})
		}
	})

	t.Run("preserves caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var hits atomic.Int32
		c := &Client{
			http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				hits.Add(1)
				cancel()
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}
			})},
			servers: []string{s1, s2},
		}
		err := c.Do(ctx, http.MethodPost, "mutate", struct{}{}, nil)
		if !errors.Is(err, context.Canceled) || hits.Load() != 1 {
			t.Fatalf("err=%v hits=%d, want Canceled and 1 hit", err, hits.Load())
		}
	})
}
