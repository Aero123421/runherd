//go:build linux

package qemu

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/vm"
)

// monitor is a connection to a running QEMU, see "QEMU QMP Reference Manual".
// QEMU serves one connection at a time.
type monitor struct {
	conn    *net.UnixConn
	replies *json.Decoder
}

// connect does not wait for QEMU, so it works as soon as the socket is there.
func connect(socket string, patience time.Duration) (*monitor, error) {
	conn, err := net.DialTimeout("unix", socket, patience)
	if err != nil {
		return nil, err
	}
	// QEMU is what a guest gets hold of first when it breaks out, so there is a
	// limit for how long and how much it may talk.
	_ = conn.SetDeadline(time.Now().Add(patience))
	return &monitor{conn: conn.(*net.UnixConn), replies: json.NewDecoder(io.LimitReader(conn, 1<<20))}, nil
}

func (m *monitor) close() { m.conn.Close() }

// greet waits until QEMU is ready for commands. It has set up the VM by then.
func (m *monitor) greet() error {
	var greeting struct{ QMP *struct{} }
	if err := m.replies.Decode(&greeting); err != nil {
		return err
	}
	return m.do("qmp_capabilities", nil, nil, nil)
}

// do runs a command and stores what it returns in result. When there is a file, QEMU
// gets it as well.
func (m *monitor) do(command string, arguments map[string]any, file *os.File, result any) error {
	request, err := json.Marshal(map[string]any{"execute": command, "arguments": arguments})
	if arguments == nil {
		request, err = json.Marshal(map[string]any{"execute": command})
	}
	if err != nil {
		return err
	}
	var rights []byte
	if file != nil {
		rights = unix.UnixRights(int(file.Fd()))
	}
	if _, _, err := m.conn.WriteMsgUnix(request, rights, nil); err != nil {
		return err
	}
	for {
		var reply struct {
			Return json.RawMessage
			Error  *struct{ Desc string }
		}
		if err := m.replies.Decode(&reply); err != nil {
			return fmt.Errorf("QEMU does not answer %s: %w", command, err)
		}
		switch {
		case reply.Error != nil:
			return fmt.Errorf("QEMU refuses %s: %s", command, reply.Error.Desc)
		case reply.Return == nil: // an event
		case result == nil:
			return nil
		default:
			return json.Unmarshal(reply.Return, result)
		}
	}
}

// attach adds a read-only disk to the VM, unless it has one with this serial.
func (m *monitor) attach(d vm.Disk) error {
	f, err := os.Open(d.Path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Disks are named after their port and serial.
	var devices []struct{ Name string }
	if err := m.do("qom-list", map[string]any{"path": "/machine/peripheral"}, nil, &devices); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, device := range devices {
		if at, serial, ok := strings.Cut(device.Name, "-"); ok {
			if serial == d.Serial {
				return nil
			}
			used[at] = true
		}
	}
	bus := ""
	for i := ports - 1; i >= 0; i-- {
		if !used[port(i)] {
			bus = port(i)
		}
	}
	if bus == "" {
		return fmt.Errorf("the VM has %d disks already: %w", ports, vm.ErrUnsupported)
	}

	var set struct {
		ID int `json:"fdset-id"`
	}
	if err := m.do("add-fd", nil, f, &set); err != nil {
		return err
	}
	name := bus + "-" + d.Serial
	if err := m.do("blockdev-add", readOnly(name, fmt.Sprintf("/dev/fdset/%d", set.ID)), nil, nil); err != nil {
		return err
	}
	err = m.do("device_add", drive(map[string]any{"id": name, "drive": name, "serial": d.Serial, "bus": bus}), nil, nil)
	if err != nil {
		err = errors.Join(err, m.do("blockdev-del", map[string]any{"node-name": name}, nil, nil))
	}
	return err
}
