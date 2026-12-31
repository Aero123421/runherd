package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettledWith(t *testing.T) {
	t.Run("passed error returns immediately", func(t *testing.T) {
		want := errors.New("start failed")
		called := false
		err := settledWith(t.Context(), Server, want, func(context.Context, Role) (State, error) {
			called = true
			return State{Running: true}, nil
		}, func(context.Context, Role) string { return "" }, time.Second, 10*time.Millisecond)
		if !errors.Is(err, want) || called {
			t.Fatalf("got err=%v called=%v", err, called)
		}
	})

	t.Run("slow failure after first poll is caught", func(t *testing.T) {
		polls := 0
		err := settledWith(t.Context(), Server, nil, func(context.Context, Role) (State, error) {
			polls++
			return State{Running: polls < 3}, nil
		}, func(context.Context, Role) string { return "db migration failed" }, 80*time.Millisecond, 15*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "db migration failed") || polls != 3 {
			t.Fatalf("got err=%v polls=%d", err, polls)
		}
	})

	t.Run("status error is propagated", func(t *testing.T) {
		want := errors.New("manager unavailable")
		err := settledWith(t.Context(), Server, nil, func(context.Context, Role) (State, error) {
			return State{}, want
		}, func(context.Context, Role) string { return "" }, 50*time.Millisecond, 10*time.Millisecond)
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	})

	t.Run("healthy service stays up through window", func(t *testing.T) {
		polls := 0
		err := settledWith(t.Context(), Agent, nil, func(context.Context, Role) (State, error) {
			polls++
			return State{Running: true}, nil
		}, func(context.Context, Role) string { return "" }, 50*time.Millisecond, 15*time.Millisecond)
		if err != nil || polls < 2 {
			t.Fatalf("got err=%v polls=%d", err, polls)
		}
	})

	t.Run("context cancellation returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := settledWith(ctx, Server, nil, func(context.Context, Role) (State, error) {
			return State{Running: true}, nil
		}, func(context.Context, Role) string { return "" }, time.Second, 50*time.Millisecond)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})
}

func TestRequireExistingDir(t *testing.T) {
	dir := t.TempDir()
	if err := requireExistingDir(dir); err != nil {
		t.Fatalf("existing dir failed: %v", err)
	}
	missing := filepath.Join(dir, "missing")
	if err := requireExistingDir(missing); err == nil || !strings.Contains(err.Error(), "service install server") {
		t.Fatalf("missing dir got %v", err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireExistingDir(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("regular file got %v", err)
	}
}
