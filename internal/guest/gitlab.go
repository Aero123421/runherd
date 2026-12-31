package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	// gitlabSetupTimeout bounds local SSH authorization, server start, and greeting
	// so a stuck setup fails promptly instead of hanging.
	gitlabSetupTimeout = 90 * time.Second
	// gitlabFailureReportTimeout bounds reporting a setup failure back to the agent.
	gitlabFailureReportTimeout = 10 * time.Second
)

// runGitLab opens this VM for whoever holds the key. GitLab's runner then does the
// work through SSH, and has the VM destroyed when it is done.
func (h *Helper) runGitLab(ctx context.Context, a *api.GitLabAssignment) error {
	return h.runGitLabWith(ctx, func(ctx context.Context) error {
		return h.setupGitLabSSH(ctx, a.AuthorizedKey)
	})
}

func (h *Helper) runGitLabWith(ctx context.Context, setup func(context.Context) error) error {
	if err := setup(ctx); err != nil {
		h.reportGitLabFailure(ctx, err)
		return err
	}
	// SSH is ready and may already be serving a job; retry listening under the
	// parent context without reporting a setup failure that could kill a live VM.
	if err := h.listening(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func (h *Helper) setupGitLabSSH(ctx context.Context, authorizedKey string) error {
	setupCtx, cancel := context.WithTimeout(ctx, gitlabSetupTimeout)
	defer cancel()
	if err := h.authorize(authorizedKey); err != nil {
		return fmt.Errorf("authorize the key: %w", err)
	}
	if err := startSSH(setupCtx); err != nil {
		return fmt.Errorf("start the SSH server: %w", err)
	}
	if err := waitForSSHAddrs(setupCtx, h.sshProbeAddresses()); err != nil {
		return err
	}
	return nil
}

// sshProbeAddresses returns the SSH endpoint(s) matching how the agent reaches
// this VM, avoiding false failures or false positives when a custom image sets
// ListenAddress in sshd_config.
func (h *Helper) sshProbeAddresses() []string {
	if h.Boot.Network != nil && strings.TrimSpace(h.Boot.Network.Address) != "" {
		raw := strings.TrimSpace(h.Boot.Network.Address)
		var addr netip.Addr
		if p, err := netip.ParsePrefix(raw); err == nil {
			addr = p.Addr()
		} else if a, err := netip.ParseAddr(raw); err == nil {
			addr = a
		}
		if addr.IsValid() && !addr.IsLoopback() && !addr.IsUnspecified() {
			return []string{net.JoinHostPort(addr.Unmap().String(), "22")}
		}
	}
	if u, err := url.Parse(h.Boot.AgentURL); err == nil {
		if agentAddr, err := netip.ParseAddr(u.Hostname()); err == nil && !agentAddr.IsLoopback() && !agentAddr.IsUnspecified() {
			if c, err := net.Dial("udp", net.JoinHostPort(agentAddr.Unmap().String(), "1")); err == nil {
				local := c.LocalAddr()
				_ = c.Close()
				if ua, ok := local.(*net.UDPAddr); ok {
					if la := ua.AddrPort().Addr(); la.IsValid() && !la.IsLoopback() && !la.IsUnspecified() {
						return []string{net.JoinHostPort(la.Unmap().String(), "22")}
					}
				}
			}
		}
	}
	return []string{"127.0.0.1:22", "[::1]:22"}
}

// reportGitLabFailure tells the agent that SSH setup failed so the VM ends
// promptly instead of staying in creating until the server readiness timeout.
func (h *Helper) reportGitLabFailure(ctx context.Context, err error) {
	if h.agent == nil || ctx.Err() != nil {
		return
	}
	msg := err.Error()
	if len(msg) > 1000 {
		msg = strings.ToValidUTF8(msg[:1000], "")
	}
	reportCtx, cancel := context.WithTimeout(ctx, gitlabFailureReportTimeout)
	defer cancel()
	if reportErr := h.retry(reportCtx, "report GitLab setup failure", func() error {
		_, err := h.agent.Do(reportCtx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{ExitCode: 1, Output: msg}, nil)
		return err
	}); reportErr != nil && h.Log != nil {
		h.Log.Warn("could not report GitLab setup failure", "error", reportErr)
	}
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
	return waitForSSHAddrs(ctx, []string{address})
}

// waitForSSHAddrs waits until any candidate address introduces itself as SSH.
func waitForSSHAddrs(ctx context.Context, addresses []string) error {
	if len(addresses) == 0 {
		return errors.New("the SSH server of this VM has no address to check")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		var lastErr error
		for _, address := range addresses {
			err := greet(ctx, address)
			if err == nil {
				return nil
			}
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the SSH server of this VM does not answer: %w", lastErr)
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
