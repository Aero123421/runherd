package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"runherd/internal/api"
)

// gatewayHost stands in agent_url for the default gateway. Hosts that leave the
// VMs' network to the system only know their own address there once a VM is up.
const gatewayHost = "_gateway"

// connect sets up the network, if the host does not do it, and finds the agent.
func (h *Helper) connect(ctx context.Context) error {
	if n := h.Boot.Network; n != nil {
		if err := setAddress(ctx, *n); err != nil {
			return fmt.Errorf("set up the network: %w", err)
		}
	}
	agent, err := url.Parse(h.Boot.AgentURL)
	if err != nil {
		return fmt.Errorf("the agent's address: %w", err)
	}
	if agent.Hostname() != gatewayHost {
		return nil
	}
	gateway, err := defaultGateway()
	if err != nil {
		h.Log.Info("waiting for the network", "reason", err)
	}
	for err != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		gateway, err = defaultGateway()
	}
	agent.Host = net.JoinHostPort(gateway, agent.Port())
	h.Boot.AgentURL = agent.String()
	return nil
}

// nameAgent lets api.CacheHost mean the agent in the hosts file.
func nameAgent(ctx context.Context, address string) error {
	path := "/etc/hosts"
	if runtime.GOOS == "windows" {
		path = filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts")
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data := hostsFile(old, address)
	err = os.WriteFile(path, data, 0o644)
	if runtime.GOOS != "darwin" || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// On macOS the helper runs as the user who is logged in, who may become root.
	cmd := exec.CommandContext(ctx, "sudo", "-n", "tee", path)
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Run()
}

func hostsFile(old []byte, address string) []byte {
	var b bytes.Buffer
	for line := range bytes.Lines(old) {
		if !bytes.Contains(line, []byte(api.CacheHost)) {
			b.Write(bytes.TrimRight(line, "\r\n"))
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "%s %s\n", address, api.CacheHost)
	return b.Bytes()
}

// command runs a program of the system and makes an error of what it says.
func command(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(out[:min(len(out), 500)]))
	}
	return nil
}
