package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"runherd/internal/api"
)

// runGitLab opens this VM for whoever holds the key. GitLab's runner then does the
// work through SSH, and has the VM destroyed when it is done.
func (h *Helper) runGitLab(ctx context.Context, a *api.GitLabAssignment) error {
	if err := h.authorize(a.AuthorizedKey); err != nil {
		return fmt.Errorf("authorize the key: %w", err)
	}
	if err := startSSH(ctx); err != nil {
		return fmt.Errorf("start the SSH server: %w", err)
	}
	if err := waitForSSH(ctx, "127.0.0.1:22"); err != nil {
		return err
	}
	if err := h.retry(ctx, "report that the VM is ready", func() error {
		_, err := h.agent.Do(ctx, http.MethodPost, "/guest/v1/authorized", nil, nil)
		return err
	}); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// authorize lets the key log in as the user that runs jobs, and no other key.
func (h *Helper) authorize(key string) error {
	key = strings.TrimSpace(key)
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return errors.New("the assignment does not hold exactly one key")
	}
	home, err := os.UserHomeDir()
	if h.account != nil {
		home, err = h.account.home, nil
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file := filepath.Join(dir, "authorized_keys")
	if err := replaceFile(file, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	if h.account != nil {
		if err := errors.Join(h.account.own(dir), h.account.own(file)); err != nil {
			return err
		}
	}
	return authorizeAdministrators(key)
}

// waitForSSH waits until the server introduces itself.
func waitForSSH(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		err := greet(ctx, address)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the SSH server of this VM does not answer: %w", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func greet(ctx context.Context, address string) error {
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	hello := make([]byte, 4)
	if _, err := io.ReadFull(c, hello); err != nil {
		return err
	}
	if string(hello) != "SSH-" {
		return errors.New("another program listens on port 22")
	}
	return nil
}
