package httpjson_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func TestWriteErrorNotLeaderAndTerminalErrors(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantCode    string
		wantDecided bool
		wantMsg     string
	}{
		{
			name:        "sentinel",
			err:         api.ErrNotLeader,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
		},
		{
			name:        "wrapped_once",
			err:         fmt.Errorf("apply: %w", api.ErrNotLeader),
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
		},
		{
			name:        "wrapped_deeply",
			err:         fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", api.ErrNotLeader)),
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
		},
		{
			name:        "wrapped_with_cause",
			err:         fmt.Errorf("put agent: %w", fmt.Errorf("%w: %w", api.ErrNotLeader, errors.New("40001"))),
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
		},
		{
			name:        "api_not_leader_preserves_message",
			err:         fmt.Errorf("wrap: %w", httpjson.Errorf(api.CodeNotLeader, "standby node")),
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
			wantMsg:     "standby node",
		},
		{
			name:        "api_conflict_wins_over_not_leader",
			err:         errors.Join(api.ErrNotLeader, httpjson.Errorf(api.CodeConflict, "taken")),
			wantStatus:  http.StatusConflict,
			wantCode:    api.CodeConflict,
			wantDecided: true,
			wantMsg:     "taken",
		},
		{
			name:        "api_internal_wins_over_not_leader",
			err:         errors.Join(api.ErrNotLeader, httpjson.Errorf(api.CodeInternal, "boom")),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
			wantMsg:     "boom",
		},
		{
			name:        "uncertain_conn_done",
			err:         sql.ErrConnDone,
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "uncertain_deadline",
			err:         context.DeadlineExceeded,
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "api_unavailable_remains_retryable",
			err:         fmt.Errorf("wrap: %w", httpjson.Errorf(api.CodeUnavailable, "paused")),
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeUnavailable,
			wantDecided: false,
			wantMsg:     "paused",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/test", nil)
			httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, tt.err)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, tt.wantStatus, w.Body.String())
			}
			var out api.Error
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode error body: %v (%q)", err, w.Body.String())
			}
			if out.Code != tt.wantCode {
				t.Fatalf("code = %q, want %q", out.Code, tt.wantCode)
			}
			if got := httpjson.Decided(&out); got != tt.wantDecided {
				t.Fatalf("Decided(%+v) = %v, want %v", out, got, tt.wantDecided)
			}
			if tt.wantMsg != "" && out.Message != tt.wantMsg {
				t.Fatalf("message = %q, want %q", out.Message, tt.wantMsg)
			}
		})
	}
}

func TestWriteErrorCanceledContext(t *testing.T) {
	t.Run("not_leader_cause_writes_503_for_not_leader_and_canceled", func(t *testing.T) {
		for name, err := range map[string]error{
			"store_err":        api.ErrNotLeader,
			"context_canceled": context.Canceled,
			"wrapped_canceled": fmt.Errorf("sync: %w", context.Canceled),
		} {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				cancel(fmt.Errorf("the database lock was lost: %w", api.ErrNotLeader))
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/agent/v1/sync", nil).WithContext(ctx)
				httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, err)
				if w.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503 (body=%q)", w.Code, w.Body.String())
				}
				var out api.Error
				if decErr := json.Unmarshal(w.Body.Bytes(), &out); decErr != nil {
					t.Fatalf("decode: %v (%q)", decErr, w.Body.String())
				}
				if out.Code != api.CodeNotLeader || httpjson.Decided(&out) {
					t.Fatalf("got %+v decided=%v, want not_leader decided=false", out, httpjson.Decided(&out))
				}
			})
		}
	})

	t.Run("not_leader_cause_keeps_terminal_error", func(t *testing.T) {
		for name, tc := range map[string]struct {
			err        error
			wantStatus int
			wantCode   string
		}{
			"conn_done":    {sql.ErrConnDone, http.StatusInternalServerError, api.CodeInternal},
			"api_conflict": {httpjson.Errorf(api.CodeConflict, "taken"), http.StatusConflict, api.CodeConflict},
		} {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				cancel(fmt.Errorf("the database lock was lost: %w", api.ErrNotLeader))
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/test", nil).WithContext(ctx)
				httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, tc.err)
				if w.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body=%q)", w.Code, tc.wantStatus, w.Body.String())
				}
				var out api.Error
				if decErr := json.Unmarshal(w.Body.Bytes(), &out); decErr != nil {
					t.Fatalf("decode: %v (%q)", decErr, w.Body.String())
				}
				if out.Code != tc.wantCode || !httpjson.Decided(&out) {
					t.Fatalf("got %+v decided=%v, want %s decided=true", out, httpjson.Decided(&out), tc.wantCode)
				}
			})
		}
	})

	t.Run("plain_cancel_preserves_explicit_errors", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, tc := range []struct {
			err    error
			status int
			code   string
		}{
			{context.Canceled, http.StatusInternalServerError, api.CodeInternal},
			{api.ErrNotLeader, http.StatusServiceUnavailable, api.CodeNotLeader},
			{httpjson.Errorf(api.CodeUnavailable, "recovering"), http.StatusServiceUnavailable, api.CodeUnavailable},
		} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/test", nil).WithContext(ctx)
			httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, tc.err)
			var out api.Error
			if w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != tc.code {
				t.Errorf("%v returned %d %q, want %d %s", tc.err, w.Code, w.Body.String(), tc.status, tc.code)
			}
		}
	})
}

func TestClientDoFailedDecodeDoesNotCorruptOut(t *testing.T) {
	type item struct {
		ID   string
		Size string
		Tags []string
	}
	type payload struct {
		Revision string
		Items    []item
		Meta     map[string]string
		Settings struct{ Enabled bool }
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `{"revision":"bad","items":[{"id":"old","size":"small","tags":["a"]}],"meta":{"k":"bad"},"settings":1}`)
		case 2:
			_, _ = io.WriteString(w, `{"revision":"ok","items":[{"id":"new"}],"settings":{"enabled":true}}`)
		default:
			_, _ = io.WriteString(w, `null`)
		}
	}))
	defer srv.Close()

	c := httpjson.Client{HTTP: srv.Client(), Base: srv.URL}
	out := payload{
		Revision: "prev",
		Items:    []item{{ID: "pre", Size: "large", Tags: []string{"x"}}},
		Meta:     map[string]string{"keep": "yes"},
	}
	if _, err := c.Do(t.Context(), http.MethodPost, "/sync", nil, &out); err == nil {
		t.Fatal("expected decode error on bad response")
	}
	if out.Revision != "prev" || len(out.Items) != 1 || out.Items[0].ID != "pre" || out.Items[0].Size != "large" || out.Meta["keep"] != "yes" {
		t.Fatalf("failed decode mutated out: %+v", out)
	}
	if _, err := c.Do(t.Context(), http.MethodPost, "/sync", nil, &out); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if out.Revision != "ok" || len(out.Items) != 1 || out.Items[0].ID != "new" || out.Items[0].Size != "" || len(out.Items[0].Tags) != 0 || len(out.Meta) != 0 || !out.Settings.Enabled {
		t.Fatalf("retry inherited stale fields: %+v", out)
	}
	if _, err := c.Do(t.Context(), http.MethodPost, "/sync", nil, &out); err != nil {
		t.Fatalf("null decode failed: %v", err)
	}
	if out.Revision != "" || out.Items != nil || out.Meta != nil || out.Settings.Enabled {
		t.Fatalf("null response kept stale fields: %+v", out)
	}
}

func TestClientDoDisablesNonIdempotentRedirects(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(fmt.Sprintf("%s_%d", method, code), func(t *testing.T) {
				var targetHits atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"ok":true}`)
				}))
				defer target.Close()
				redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL+"/final", code)
				}))
				defer redir.Close()

				hc := redir.Client()
				c := httpjson.Client{HTTP: hc, Base: redir.URL}
				_, err := c.Do(t.Context(), method, "/start", map[string]string{"a": "b"}, &map[string]bool{})
				if err == nil {
					t.Fatal("expected redirect to fail")
				}
				if targetHits.Load() != 0 {
					t.Fatalf("redirect was followed %d times", targetHits.Load())
				}
				if hc.CheckRedirect != nil {
					t.Fatal("caller's http.Client was mutated")
				}
				if httpjson.Replayable(err) {
					t.Fatalf("redirect error must not be replayable: %v", err)
				}
			})
		}
	}

	t.Run("get_follows_redirect_when_unset", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusTemporaryRedirect)
		}))
		defer redir.Close()

		c := httpjson.Client{HTTP: redir.Client(), Base: redir.URL}
		var out map[string]bool
		if _, err := c.Do(t.Context(), http.MethodGet, "/start", nil, &out); err != nil || !out["ok"] {
			t.Fatalf("GET redirect failed: out=%v err=%v", out, err)
		}
	})

	t.Run("explicit_check_redirect_preserved", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusTemporaryRedirect)
		}))
		defer redir.Close()

		hc := redir.Client()
		called := false
		hc.CheckRedirect = func(*http.Request, []*http.Request) error {
			called = true
			return nil
		}
		c := httpjson.Client{HTTP: hc, Base: redir.URL}
		var out map[string]bool
		if _, err := c.Do(t.Context(), http.MethodPost, "/start", map[string]string{"a": "b"}, &out); err != nil || !out["ok"] || !called {
			t.Fatalf("custom CheckRedirect not preserved: out=%v called=%v err=%v", out, called, err)
		}
	})

	t.Run("authenticated_get_blocks_cross_origin_redirect", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusFound)
		}))
		defer redir.Close()

		hc := redir.Client()
		c := httpjson.Client{HTTP: hc, Base: redir.URL, Token: api.Secret("secret")}
		_, err := c.Do(t.Context(), http.MethodGet, "/start", nil, &map[string]bool{})
		if err == nil || targetHits.Load() != 0 {
			t.Fatalf("cross-origin authenticated redirect allowed: hits=%d err=%v", targetHits.Load(), err)
		}
		if hc.CheckRedirect != nil {
			t.Fatal("caller's http.Client was mutated")
		}
	})

	t.Run("authenticated_get_allows_same_origin_redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/final", http.StatusFound)
				return
			}
			if r.Header.Get("Authorization") != "Bearer secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer srv.Close()

		c := httpjson.Client{HTTP: srv.Client(), Base: srv.URL, Token: api.Secret("secret")}
		var out map[string]bool
		if _, err := c.Do(t.Context(), http.MethodGet, "/start", nil, &out); err != nil || !out["ok"] {
			t.Fatalf("same-origin authenticated redirect failed: out=%v err=%v", out, err)
		}
	})

	t.Run("authenticated_post_blocks_cross_origin_even_with_custom_check_redirect", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusTemporaryRedirect)
		}))
		defer redir.Close()

		hc := redir.Client()
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
		c := httpjson.Client{HTTP: hc, Base: redir.URL, Token: api.Secret("secret")}
		_, err := c.Do(t.Context(), http.MethodPost, "/start", map[string]string{"a": "b"}, &map[string]bool{})
		if err == nil || targetHits.Load() != 0 {
			t.Fatalf("authenticated cross-origin POST redirect allowed: hits=%d err=%v", targetHits.Load(), err)
		}
	})

	t.Run("get_blocks_https_downgrade_without_token", func(t *testing.T) {
		var httpHits atomic.Int32
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer plain.Close()
		secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/final", http.StatusFound)
		}))
		defer secure.Close()

		c := httpjson.Client{HTTP: secure.Client(), Base: secure.URL}
		_, err := c.Do(t.Context(), http.MethodGet, "/start", nil, &map[string]bool{})
		if err == nil || httpHits.Load() != 0 {
			t.Fatalf("HTTPS downgrade redirect allowed: hits=%d err=%v", httpHits.Load(), err)
		}
	})
}

func TestShutdownDoesNotAcknowledgeInterruptedWrite(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) { interruptedWrite(t, false, context.Canceled) })
	t.Run("applied before shutdown", func(t *testing.T) { interruptedWrite(t, true, context.Canceled) })
	t.Run("applied before leadership loss", func(t *testing.T) { interruptedWrite(t, true, api.ErrNotLeader) })
}

func interruptedWrite(t *testing.T, applied bool, cause error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	entered := make(chan struct{})
	srv := httptest.NewUnstartedServer(httpjson.Handle(slog.New(slog.DiscardHandler), func(r *http.Request) (any, error) {
		if applied {
			httpjson.Applied(r.Context())
		}
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	defer cancel(nil)

	timeout, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	result := make(chan error, 1)
	go func() {
		c := httpjson.Client{HTTP: srv.Client(), Base: srv.URL}
		_, err := c.Do(timeout, http.MethodPost, "/pause", nil, nil)
		result <- err
	}()
	select {
	case <-entered:
	case <-timeout.Done():
		t.Fatal("request never reached the server")
	}
	cancel(cause)
	if err := srv.Config.Shutdown(timeout); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
		t.Fatalf("interrupted write returned %v, want a terminal error", err)
	}
}

type testUncertainError struct{ err error }

func (e testUncertainError) Error() string   { return e.err.Error() }
func (e testUncertainError) Unwrap() error   { return e.err }
func (e testUncertainError) Uncertain() bool { return true }

func TestWriteErrorUncertainOutcome(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		cause       error
		wantStatus  int
		wantCode    string
		wantDecided bool
	}{
		{
			name:        "uncertain_canceled_with_not_leader_cause",
			err:         fmt.Errorf("write the audit log: %w", testUncertainError{context.Canceled}),
			cause:       api.ErrNotLeader,
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "uncertain_joined_with_not_leader",
			err:         errors.Join(api.ErrNotLeader, testUncertainError{sql.ErrConnDone}),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "uncertain_joined_with_api_not_leader",
			err:         errors.Join(httpjson.Errorf(api.CodeNotLeader, "standby"), testUncertainError{sql.ErrConnDone}),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "uncertain_joined_with_api_unavailable",
			err:         errors.Join(httpjson.Errorf(api.CodeUnavailable, "down"), testUncertainError{sql.ErrConnDone}),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    api.CodeInternal,
			wantDecided: true,
		},
		{
			name:        "uncertain_keeps_explicit_conflict",
			err:         errors.Join(httpjson.Errorf(api.CodeConflict, "taken"), testUncertainError{sql.ErrConnDone}),
			wantStatus:  http.StatusConflict,
			wantCode:    api.CodeConflict,
			wantDecided: true,
		},
		{
			name:        "known_not_leader_stays_retryable",
			err:         api.ErrNotLeader,
			cause:       api.ErrNotLeader,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    api.CodeNotLeader,
			wantDecided: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.cause != nil {
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(ctx)
				cancel(tt.cause)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/test", nil).WithContext(ctx)
			httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, tt.err)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, tt.wantStatus, w.Body.String())
			}
			var out api.Error
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode: %v (%q)", err, w.Body.String())
			}
			if out.Code != tt.wantCode || httpjson.Decided(&out) != tt.wantDecided {
				t.Fatalf("got %+v decided=%v, want %s decided=%v", out, httpjson.Decided(&out), tt.wantCode, tt.wantDecided)
			}
		})
	}
}

func TestClientDoTruncatedBodies(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		status      int
		body        string
		wantOut     bool
		wantErr     bool
		wantCode    string
		wantDecided bool
		wantErrIs   error
	}{
		{"post_truncated_200", http.MethodPost, http.StatusOK, `{"name":`, true, true, "", false, io.ErrUnexpectedEOF},
		{"post_empty_200_with_out", http.MethodPost, http.StatusOK, ``, true, true, "", false, io.EOF},
		{"post_invalid_200", http.MethodPost, http.StatusOK, `<html>ok</html>`, true, true, "", false, nil},
		{"post_200_without_out", http.MethodPost, http.StatusOK, `{"name":`, false, true, "", false, io.ErrUnexpectedEOF},
		{"post_empty_200_without_out", http.MethodPost, http.StatusOK, ``, false, false, "", false, nil},
		{"post_whitespace_200_without_out", http.MethodPost, http.StatusOK, "  \n\t ", false, false, "", false, nil},
		{"post_valid_200_without_out", http.MethodPost, http.StatusOK, `{"name":"ok"}` + "\n", false, false, "", false, nil},
		{"post_200_without_out_trailing_garbage", http.MethodPost, http.StatusOK, `{"name":"ok"}junk`, false, true, "", false, nil},
		{"post_200_without_out_second_json", http.MethodPost, http.StatusOK, `{"name":"ok"}{"extra":1}`, false, true, "", false, nil},
		{"post_200_with_out_trailing_garbage", http.MethodPost, http.StatusOK, `{"name":"ok"}junk`, true, true, "", false, nil},
		{"post_200_with_out_second_json", http.MethodPost, http.StatusOK, `{"name":"ok"}{"extra":1}`, true, true, "", false, nil},
		{"post_200_with_out_trailing_whitespace", http.MethodPost, http.StatusOK, `{"name":"ok"}` + "  \n\t", true, false, "", false, nil},
		{"put_truncated_200", http.MethodPut, http.StatusOK, `{"name":`, true, true, "", false, io.ErrUnexpectedEOF},
		{"patch_truncated_200", http.MethodPatch, http.StatusOK, `{"name":`, true, true, "", false, io.ErrUnexpectedEOF},
		{"delete_truncated_200", http.MethodDelete, http.StatusOK, `{"name":`, true, true, "", false, io.ErrUnexpectedEOF},
		{"post_truncated_503", http.MethodPost, http.StatusServiceUnavailable, `{"code":"not_lea`, true, true, api.CodeUnavailable, false, nil},
		{"post_503_not_leader_trailing_garbage", http.MethodPost, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}junk`, true, true, api.CodeUnavailable, false, nil},
		{"post_503_not_leader_second_json", http.MethodPost, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}{"x":1}`, true, true, api.CodeUnavailable, false, nil},
		{"post_503_not_leader_trailing_whitespace", http.MethodPost, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}` + " \n", true, true, api.CodeNotLeader, false, nil},
		{"post_html_502", http.MethodPost, http.StatusBadGateway, `<html>Bad Gateway</html>`, true, true, api.CodeUnavailable, false, nil},
		{"post_html_503", http.MethodPost, http.StatusServiceUnavailable, `<html>Unavailable</html>`, true, true, api.CodeUnavailable, false, nil},
		{"post_empty_500", http.MethodPost, http.StatusInternalServerError, ``, true, true, api.CodeUnavailable, false, nil},
		{"post_missing_code_503", http.MethodPost, http.StatusServiceUnavailable, `{"message":"boom"}`, true, true, api.CodeUnavailable, false, nil},
		{"post_valid_not_leader", http.MethodPost, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}`, true, true, api.CodeNotLeader, false, nil},
		{"post_valid_unavailable", http.MethodPost, http.StatusServiceUnavailable, `{"code":"unavailable","message":"recovering"}`, true, true, api.CodeUnavailable, false, nil},
		{"post_valid_internal", http.MethodPost, http.StatusInternalServerError, `{"code":"internal","message":"boom"}`, true, true, api.CodeInternal, true, nil},
		{"get_truncated_200", http.MethodGet, http.StatusOK, `{"name":`, true, true, "", false, io.ErrUnexpectedEOF},
		{"get_non_json_503", http.MethodGet, http.StatusServiceUnavailable, `busy`, true, true, api.CodeUnavailable, false, nil},
		{"head_non_json_503", http.MethodHead, http.StatusServiceUnavailable, ``, true, true, api.CodeUnavailable, false, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			c := httpjson.Client{HTTP: srv.Client(), Base: srv.URL}
			var out any
			if tt.wantOut {
				out = &struct{ Name string }{}
			}
			_, err := c.Do(t.Context(), tt.method, "/test", nil, out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			if tt.wantCode != "" && !httpjson.IsCode(err, tt.wantCode) {
				t.Fatalf("err = %v, want code %s", err, tt.wantCode)
			}
			if tt.wantCode == "" {
				var apiErr *api.Error
				if errors.As(err, &apiErr) {
					t.Fatalf("err = %v (%T), want non-api.Error", err, err)
				}
			}
			if tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs) {
				t.Fatalf("err = %v, want errors.Is %v", err, tt.wantErrIs)
			}
			if got := httpjson.Decided(err); got != tt.wantDecided {
				t.Fatalf("Decided(%v) = %v, want %v", err, got, tt.wantDecided)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientDoTrailingTruncationAndMaxBody(t *testing.T) {
	t.Run("trailing_garbage_does_not_mutate_out", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"mutated"} trailing`)
		}))
		defer srv.Close()

		c := httpjson.Client{HTTP: srv.Client(), Base: srv.URL}
		out := struct{ Name string }{Name: "orig"}
		if _, err := c.Do(t.Context(), http.MethodPost, "/test", nil, &out); err == nil {
			t.Fatal("expected error for trailing garbage")
		}
		if out.Name != "orig" {
			t.Fatalf("out mutated to %q, want orig", out.Name)
		}
	})

	t.Run("stream_error_after_valid_json_fails", func(t *testing.T) {
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := io.MultiReader(strings.NewReader(`{"name":"ok"}`), iotest.ErrReader(io.ErrUnexpectedEOF))
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(body),
				Request:    r,
			}, nil
		})}
		c := httpjson.Client{HTTP: hc, Base: "https://example.test"}
		out := struct{ Name string }{Name: "orig"}
		if _, err := c.Do(t.Context(), http.MethodPost, "/test", nil, &out); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
		if out.Name != "orig" {
			t.Fatalf("out mutated to %q, want orig", out.Name)
		}
	})

	t.Run("max_body_exact_ok_and_over_rejected", func(t *testing.T) {
		prefix := `{"name":"`
		suffix := `"}`
		exact := prefix + strings.Repeat("a", httpjson.MaxBody-len(prefix)-len(suffix)) + suffix
		trailingSpaces := `{"name":"ok"}` + strings.Repeat(" ", httpjson.MaxBody)
		errTrailingSpaces := `{"code":"not_leader","message":"standby"}` + strings.Repeat(" ", httpjson.MaxBody)

		cases := []struct {
			name     string
			status   int
			body     string
			withOut  bool
			wantErr  bool
			wantCode string
		}{
			{"exact_max_body_with_out", http.StatusOK, exact, true, false, ""},
			{"exact_max_body_without_out", http.StatusOK, exact, false, false, ""},
			{"over_max_body_with_out", http.StatusOK, exact + " ", true, true, ""},
			{"over_max_body_without_out", http.StatusOK, exact + " ", false, true, ""},
			{"valid_json_plus_spaces_over_max_body", http.StatusOK, trailingSpaces, true, true, ""},
			{"valid_json_plus_spaces_over_max_body_no_out", http.StatusOK, trailingSpaces, false, true, ""},
			{"error_over_max_body_becomes_unavailable", http.StatusServiceUnavailable, errTrailingSpaces, true, true, api.CodeUnavailable},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.status,
						Status:     fmt.Sprintf("%d %s", tc.status, http.StatusText(tc.status)),
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    r,
					}, nil
				})}
				c := httpjson.Client{HTTP: hc, Base: "https://example.test"}
				var out any
				if tc.withOut {
					out = &struct{ Name string }{Name: "orig"}
				}
				_, err := c.Do(t.Context(), http.MethodPost, "/test", nil, out)
				if (err != nil) != tc.wantErr {
					t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
				}
				if tc.wantCode != "" && !httpjson.IsCode(err, tc.wantCode) {
					t.Fatalf("err = %v, want code %s", err, tc.wantCode)
				}
				if tc.wantErr && tc.withOut {
					if got := out.(*struct{ Name string }).Name; got != "orig" {
						t.Fatalf("out mutated to %q, want orig", got)
					}
				}
			})
		}
	})
}

func TestReadRejectsTrailingDataAndOversizedBodies(t *testing.T) {
	t.Run("valid_with_whitespace", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok"}`+"  \n"))
		var in struct{ Name string }
		if err := httpjson.Read(r, &in); err != nil || in.Name != "ok" {
			t.Fatalf("Read = %v, in=%+v", err, in)
		}
	})
	for name, body := range map[string]string{
		"empty":            "",
		"trailing_garbage": `{"name":"ok"}bad`,
		"second_json":      `{"name":"ok"}{"other":1}`,
		"truncated":        `{"name":"ok"`,
		"over_max_body":    `{"name":"ok"}` + strings.Repeat(" ", httpjson.MaxBody),
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
			var in struct{ Name string }
			err := httpjson.Read(r, &in)
			if !httpjson.IsCode(err, api.CodeBadRequest) {
				t.Fatalf("Read(%s) = %v, want bad_request", name, err)
			}
		})
	}
	t.Run("preserves_max_bytes_error", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok"}        `))
		r.Body = http.MaxBytesReader(w, r.Body, 16)
		var in struct{ Name string }
		err := httpjson.Read(r, &in)
		if !httpjson.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("Read with MaxBytesReader = %v, want bad_request body too large", err)
		}
	})
}

func TestReplayableAndCanRetry(t *testing.T) {
	dialErr := fmt.Errorf("request: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
	dnsErr := fmt.Errorf("request: %w", &net.DNSError{Err: "no such host", Name: "server.example"})
	readErr := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
	writeErr := &net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken pipe")}
	notLeader := httpjson.Errorf(api.CodeNotLeader, "standby")
	unavailable := httpjson.Errorf(api.CodeUnavailable, "unexpected 503")
	internal := httpjson.Errorf(api.CodeInternal, "boom")
	conflict := httpjson.Errorf(api.CodeConflict, "exists")

	cases := []struct {
		name           string
		err            error
		wantReplayable bool
		wantGet        bool
		wantHead       bool
		wantOptions    bool
		wantEmpty      bool
		wantPost       bool
		wantDelete     bool
	}{
		{"nil", nil, false, false, false, false, false, false, false},
		{"not_leader", notLeader, true, true, true, true, true, true, true},
		{"wrapped_not_leader", fmt.Errorf("call: %w", notLeader), true, true, true, true, true, true, true},
		{"dial_error", dialErr, true, true, true, true, true, true, true},
		{"dns_error", dnsErr, true, true, true, true, true, true, true},
		{"unavailable", unavailable, false, true, true, true, true, false, false},
		{"eof", io.EOF, false, true, true, true, true, false, false},
		{"unexpected_eof", io.ErrUnexpectedEOF, false, true, true, true, true, false, false},
		{"read_error", readErr, false, true, true, true, true, false, false},
		{"write_error", writeErr, false, true, true, true, true, false, false},
		{"deadline", context.DeadlineExceeded, false, true, true, true, true, false, false},
		{"internal_decided", internal, false, false, false, false, false, false, false},
		{"conflict_decided", conflict, false, false, false, false, false, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := httpjson.Replayable(tc.err); got != tc.wantReplayable {
				t.Errorf("Replayable(%v) = %v, want %v", tc.err, got, tc.wantReplayable)
			}
			for _, m := range []struct {
				method string
				want   bool
			}{
				{http.MethodGet, tc.wantGet},
				{http.MethodHead, tc.wantHead},
				{http.MethodOptions, tc.wantOptions},
				{"", tc.wantEmpty},
				{http.MethodPost, tc.wantPost},
				{http.MethodDelete, tc.wantDelete},
			} {
				if got := httpjson.CanRetry(m.method, tc.err); got != m.want {
					t.Errorf("CanRetry(%q, %v) = %v, want %v", m.method, tc.err, got, m.want)
				}
			}
		})
	}
}
