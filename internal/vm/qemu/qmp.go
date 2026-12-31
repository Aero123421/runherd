//go:build linux

package qemu

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/vm"
)

const (
	defaultReconcileTimeout = 5 * time.Second
	reconcileRetryInterval  = 20 * time.Millisecond
)

type qmpError struct {
	command string
	desc    string
}

func (e *qmpError) Error() string {
	return fmt.Sprintf("QEMU refuses %s: %s", e.command, e.desc)
}

func isQMPError(err error) bool {
	var qe *qmpError
	return errors.As(err, &qe)
}

func isNodeNotFound(err error) bool {
	var qe *qmpError
	if !errors.As(err, &qe) {
		return false
	}
	d := strings.ToLower(qe.desc)
	return strings.Contains(d, "cannot find device=") ||
		strings.Contains(d, "cannot find node") ||
		strings.Contains(d, "failed to find node") ||
		strings.Contains(d, "no such node") ||
		strings.Contains(d, "not found")
}

func isFDSetNotFound(err error) bool {
	var qe *qmpError
	if !errors.As(err, &qe) {
		return false
	}
	d := strings.ToLower(qe.desc)
	return strings.Contains(d, "has not been found") ||
		strings.Contains(d, "not found")
}

func isDuplicateNode(err error) bool {
	var qe *qmpError
	if !errors.As(err, &qe) {
		return false
	}
	d := strings.ToLower(qe.desc)
	return strings.Contains(d, "duplicate nodes with node-name") ||
		strings.Contains(d, "already exists") ||
		strings.Contains(d, "is already in use")
}

func validSerial(serial string) error {
	if len(serial) == 0 || len(serial) > 20 {
		return fmt.Errorf("invalid disk serial %q: must be 1 to 20 ASCII letters or digits", serial)
	}
	for i := range len(serial) {
		c := serial[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return fmt.Errorf("invalid disk serial %q: must be 1 to 20 ASCII letters or digits", serial)
		}
	}
	return nil
}

func newFDOpaque(serial string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "runherd:" + serial + ":" + hex.EncodeToString(buf[:])
}

func isPortName(s string) bool {
	if !strings.HasPrefix(s, "port") || len(s) <= len("port") {
		return false
	}
	_, err := strconv.Atoi(s[len("port"):])
	return err == nil
}

func isOrphanNodeForSerial(nodeName, serial string) bool {
	if strings.HasPrefix(nodeName, "#") {
		return false
	}
	at, got, ok := strings.Cut(nodeName, "-")
	return ok && isPortName(at) && got == serial
}

func containsFDSet(s string, id int) bool {
	needle := "/dev/fdset/" + strconv.Itoa(id)
	for offset := 0; offset < len(s); {
		idx := strings.Index(s[offset:], needle)
		if idx < 0 {
			return false
		}
		end := offset + idx + len(needle)
		if end == len(s) || s[end] < '0' || s[end] > '9' {
			return true
		}
		offset = end
	}
	return false
}

func uncertainError(origErr, reconcileErr error) error {
	if reconcileErr != nil {
		return errors.Join(origErr, reconcileErr, vm.ErrAttachUncertain)
	}
	return errors.Join(origErr, vm.ErrAttachUncertain)
}

type attachAttempt struct {
	opaque             string
	nodeName           string
	attachedName       string
	fdsetID            int
	fdSent             bool
	fdKnown            bool
	fdRemoved          bool
	nodeSent           bool
	nodeCreated        bool
	nodeDefiniteFail   bool
	nodeCleaned        bool
	deviceSent         bool
	deviceDefiniteFail bool
	attached           bool
	cleanOrphans       bool
	orphansCleaned     bool
}

func (a *attachAttempt) needReconcile() bool {
	if a.attached {
		return false
	}
	if a.deviceSent && !a.deviceDefiniteFail {
		return true
	}
	if a.nodeSent && !a.nodeDefiniteFail && !a.nodeCleaned {
		return true
	}
	if a.fdSent && !a.fdRemoved {
		return true
	}
	if a.cleanOrphans && !a.orphansCleaned {
		return true
	}
	return false
}

// monitor is a connection to a running QEMU, see "QEMU QMP Reference Manual".
// QEMU serves one connection at a time.
type monitor struct {
	conn    *net.UnixConn
	replies *json.Decoder
	ctx     context.Context
	stop    func() bool
}

// connect does not wait for QEMU, so it works as soon as the socket is there.
func connect(ctx context.Context, socket string, patience time.Duration) (*monitor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: patience}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	// QEMU is what a guest gets hold of first when it breaks out, so there is a
	// limit for how long and how much it may talk.
	_ = conn.SetDeadline(time.Now().Add(patience))
	unixConn := conn.(*net.UnixConn)
	// Interrupt blocked reads/writes promptly if ctx is cancelled or its
	// deadline expires. Because AfterFunc runs only after ctx.Err() is set,
	// callers reliably observe context.Canceled / context.DeadlineExceeded.
	stop := context.AfterFunc(ctx, func() {
		_ = unixConn.SetDeadline(time.Unix(1, 0))
	})
	return &monitor{
		conn:    unixConn,
		replies: json.NewDecoder(io.LimitReader(conn, 1<<20)),
		ctx:     ctx,
		stop:    stop,
	}, nil
}

func (m *monitor) close() {
	if m.stop != nil {
		m.stop()
	}
	_ = m.conn.Close()
}

// greet waits until QEMU is ready for commands. It has set up the VM by then.
func (m *monitor) greet() error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	var greeting struct{ QMP *struct{} }
	if err := m.replies.Decode(&greeting); err != nil {
		if ctxErr := m.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	if greeting.QMP == nil {
		return errors.New("QEMU did not send a QMP greeting")
	}
	return m.do("qmp_capabilities", nil, nil, nil)
}

// do runs a command and stores what it returns in result. When there is a file, QEMU
// gets it as well.
func (m *monitor) do(command string, arguments map[string]any, file *os.File, result any) error {
	_, _, err := m.doSent(command, arguments, file, result)
	return err
}

// doSent runs a command and also reports whether the request was written to the
// socket and whether QEMU sent a reply (return or error).
func (m *monitor) doSent(command string, arguments map[string]any, file *os.File, result any) (sent bool, replied bool, err error) {
	if err := m.ctx.Err(); err != nil {
		return false, false, err
	}
	request, err := json.Marshal(map[string]any{"execute": command, "arguments": arguments})
	if arguments == nil {
		request, err = json.Marshal(map[string]any{"execute": command})
	}
	if err != nil {
		return false, false, err
	}
	var rights []byte
	if file != nil {
		rights = unix.UnixRights(int(file.Fd()))
	}
	n, _, err := m.conn.WriteMsgUnix(request, rights, nil)
	if err != nil {
		sent = n > 0
		if ctxErr := m.ctx.Err(); ctxErr != nil {
			return sent, false, ctxErr
		}
		return sent, false, err
	}
	sent = true
	for {
		var reply struct {
			Return json.RawMessage
			Error  *struct{ Desc string }
		}
		if err := m.replies.Decode(&reply); err != nil {
			if ctxErr := m.ctx.Err(); ctxErr != nil {
				return true, false, ctxErr
			}
			return true, false, fmt.Errorf("QEMU does not answer %s: %w", command, err)
		}
		switch {
		case reply.Error != nil:
			return true, true, &qmpError{command: command, desc: reply.Error.Desc}
		case reply.Return == nil: // an event
		case result == nil:
			return true, true, m.ctx.Err()
		default:
			if err := json.Unmarshal(reply.Return, result); err != nil {
				if ctxErr := m.ctx.Err(); ctxErr != nil {
					return true, true, ctxErr
				}
				return true, true, err
			}
			return true, true, m.ctx.Err()
		}
	}
}

type blockNodeInfo struct {
	NodeName string `json:"node-name"`
	File     string `json:"file"`
	Image    *struct {
		Filename string `json:"filename"`
	} `json:"image"`
}

func (n blockNodeInfo) referencesFDSet(id int) bool {
	if containsFDSet(n.File, id) {
		return true
	}
	if n.Image != nil && containsFDSet(n.Image.Filename, id) {
		return true
	}
	return false
}

type fdsetInfo struct {
	ID  int `json:"fdset-id"`
	FDs []struct {
		FD     int    `json:"fd"`
		Opaque string `json:"opaque"`
	} `json:"fds"`
}

func (m *monitor) listPeripherals() (map[string]bool, map[string]string, error) {
	var devices []struct{ Name string }
	_, replied, err := m.doSent("qom-list", map[string]any{"path": "/machine/peripheral"}, nil, &devices)
	if err != nil && !(replied && !isQMPError(err) && len(devices) > 0) {
		return nil, nil, err
	}
	used := map[string]bool{}
	bySerial := map[string]string{}
	for _, device := range devices {
		if at, serial, ok := strings.Cut(device.Name, "-"); ok {
			used[at] = true
			bySerial[serial] = device.Name
		}
	}
	return used, bySerial, err
}

func (m *monitor) deleteNode(name string) error {
	err := m.do("blockdev-del", map[string]any{"node-name": name}, nil, nil)
	if err != nil && isNodeNotFound(err) {
		return nil
	}
	return err
}

func (m *monitor) removeFDSet(id int) error {
	err := m.do("remove-fd", map[string]any{"fdset-id": id}, nil, nil)
	if err != nil && isFDSetNotFound(err) {
		return nil
	}
	return err
}

func (m *monitor) deleteOrphanNodes(serial string) error {
	return m.deleteOrphanNodesExcept(serial, "")
}

func (m *monitor) deleteOrphanNodesExcept(serial, keepNode string) error {
	var nodes []blockNodeInfo
	if err := m.do("query-named-block-nodes", nil, nil, &nodes); err != nil {
		return err
	}
	for _, n := range nodes {
		if keepNode != "" && n.NodeName == keepNode {
			continue
		}
		if isOrphanNodeForSerial(n.NodeName, serial) {
			if err := m.deleteNode(n.NodeName); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *monitor) removeOrphanFDs(exactOpaque, prefixOpaque string, excludeID int) error {
	return m.removeOrphanFDsExceptNode(exactOpaque, prefixOpaque, excludeID, "")
}

func (m *monitor) removeOrphanFDsExceptNode(exactOpaque, prefixOpaque string, excludeID int, skipReferencedBy string) error {
	var nodes []blockNodeInfo
	if err := m.do("query-named-block-nodes", nil, nil, &nodes); err != nil {
		return err
	}
	var fdsets []fdsetInfo
	if err := m.do("query-fdsets", nil, nil, &fdsets); err != nil {
		return err
	}
	for _, fs := range fdsets {
		if excludeID >= 0 && fs.ID == excludeID {
			continue
		}
		matched := false
		for _, fd := range fs.FDs {
			if (exactOpaque != "" && fd.Opaque == exactOpaque) ||
				(prefixOpaque != "" && strings.HasPrefix(fd.Opaque, prefixOpaque)) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		referencedByOther := false
		referencedBySkip := false
		for _, n := range nodes {
			if n.referencesFDSet(fs.ID) {
				if skipReferencedBy != "" && n.NodeName == skipReferencedBy {
					referencedBySkip = true
				} else {
					referencedByOther = true
					break
				}
			}
		}
		if referencedByOther {
			return fmt.Errorf("fdset %d is still referenced by a block node", fs.ID)
		}
		if referencedBySkip {
			continue
		}
		if err := m.removeFDSet(fs.ID); err != nil {
			return err
		}
	}
	return nil
}

// attach adds a read-only disk to the VM, unless it has one with this serial.
func (m *monitor) attach(d vm.Disk) error {
	return m.attachAttempt(d, &attachAttempt{opaque: newFDOpaque(d.Serial)})
}

func (m *monitor) attachAttempt(d vm.Disk, attempt *attachAttempt) error {
	if err := validSerial(d.Serial); err != nil {
		return err
	}
	if err := m.ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(d.Path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Disks are named after their port and serial.
	used, bySerial, err := m.listPeripherals()
	if attachedName, ok := bySerial[d.Serial]; ok {
		attempt.attached = true
		attempt.attachedName = attachedName
		if err != nil {
			return err
		}
		if attempt.cleanOrphans && !attempt.orphansCleaned {
			if err := m.deleteOrphanNodesExcept(d.Serial, attachedName); err != nil {
				return err
			}
			if err := m.removeOrphanFDsExceptNode("", "runherd:"+d.Serial+":", -1, attachedName); err != nil {
				return err
			}
			attempt.orphansCleaned = true
		}
		return m.ctx.Err()
	}
	if err != nil {
		return err
	}
	if attempt.cleanOrphans {
		if err := m.deleteOrphanNodes(d.Serial); err != nil {
			return err
		}
		if err := m.removeOrphanFDs("", "runherd:"+d.Serial+":", -1); err != nil {
			return err
		}
		attempt.orphansCleaned = true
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
		ID *int `json:"fdset-id"`
	}
	sent, replied, err := m.doSent("add-fd", map[string]any{"opaque": attempt.opaque}, f, &set)
	attempt.fdSent = sent
	if replied && !isQMPError(err) && set.ID != nil {
		attempt.fdKnown = true
		attempt.fdsetID = *set.ID
	}
	if err != nil {
		if replied && isQMPError(err) {
			attempt.fdRemoved = true // QEMU refused add-fd; no fdset was created
		}
		return err
	}

	if !attempt.fdKnown {
		return errors.New("QEMU add-fd reply did not include fdset-id")
	}

	name := bus + "-" + d.Serial
	attempt.nodeName = name
	addBlockdev := func() (bool, bool, error) {
		return m.doSent("blockdev-add", readOnly(name, fmt.Sprintf("/dev/fdset/%d", attempt.fdsetID)), nil, nil)
	}
	sent, replied, err = addBlockdev()
	attempt.nodeSent = sent
	if err != nil && replied && isDuplicateNode(err) && !attempt.cleanOrphans && m.ctx.Err() == nil {
		// Recover from an orphan node left behind before an agent restart.
		attempt.cleanOrphans = true
		if delErr := m.deleteOrphanNodes(d.Serial); delErr != nil {
			return errors.Join(err, delErr)
		}
		if fdErr := m.removeOrphanFDs("", "runherd:"+d.Serial+":", attempt.fdsetID); fdErr != nil {
			return errors.Join(err, fdErr)
		}
		attempt.orphansCleaned = true
		sent, replied, err = addBlockdev()
		attempt.nodeSent = sent
	}
	if replied && err == nil {
		attempt.nodeCreated = true
	}
	if err != nil {
		if replied && isQMPError(err) {
			attempt.nodeDefiniteFail = true
			if m.ctx.Err() == nil && attempt.fdKnown {
				if rmErr := m.removeFDSet(attempt.fdsetID); rmErr == nil {
					attempt.fdRemoved = true
				} else {
					err = errors.Join(err, rmErr)
				}
			}
		}
		return err
	}

	sent, replied, err = m.doSent("device_add", drive(map[string]any{"id": name, "drive": name, "serial": d.Serial, "bus": bus}), nil, nil)
	attempt.deviceSent = sent
	if replied && !isQMPError(err) {
		// QEMU returned success for device_add even if ctx expired concurrently.
		attempt.attached = true
		attempt.attachedName = name
		return err
	}
	if replied && isQMPError(err) {
		attempt.deviceDefiniteFail = true
		if m.ctx.Err() == nil {
			delErr := m.deleteNode(name)
			if delErr == nil {
				attempt.nodeCleaned = true
				if attempt.fdKnown {
					if rmErr := m.removeFDSet(attempt.fdsetID); rmErr == nil {
						attempt.fdRemoved = true
					} else {
						err = errors.Join(err, rmErr)
					}
				}
			} else {
				err = errors.Join(err, delErr)
			}
		}
	}
	return err
}

func (b *Backend) reconcileWait() time.Duration {
	if b.reconcileTimeout > 0 {
		return b.reconcileTimeout
	}
	return defaultReconcileTimeout
}

func isTransientConnectErr(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF)
}

func (b *Backend) connectReconcile(ctx context.Context, socket string) (*monitor, error) {
	timeout := b.reconcileWait()
	for {
		m, err := connect(ctx, socket, timeout)
		if err == nil {
			if err = m.greet(); err == nil {
				return m, nil
			}
			m.close()
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !isTransientConnectErr(err) {
			return nil, err
		}
		t := time.NewTimer(reconcileRetryInterval)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
	}
}

// reconcileAttach checks real QEMU state over an independent bounded QMP
// connection after an ambiguous or partially rolled-back attach attempt.
func (b *Backend) reconcileAttach(socket string, d vm.Disk, attempt *attachAttempt, origErr error) error {
	rctx, cancel := context.WithTimeout(context.Background(), b.reconcileWait())
	defer cancel()

	rm, err := b.connectReconcile(rctx, socket)
	if err != nil {
		return uncertainError(origErr, fmt.Errorf("reconcile connect: %w", err))
	}
	defer rm.close()

	return reconcileWithMonitor(rm, d, attempt, origErr)
}

func reconcileWithMonitor(rm *monitor, d vm.Disk, attempt *attachAttempt, origErr error) error {
	_, bySerial, err := rm.listPeripherals()
	if err != nil {
		return uncertainError(origErr, fmt.Errorf("reconcile qom-list: %w", err))
	}
	if attachedName, ok := bySerial[d.Serial]; ok {
		attempt.attached = true
		attempt.attachedName = attachedName
		nodeClean := true
		var cleanupErrs []error
		if attempt.nodeSent && attempt.nodeName != "" && attempt.nodeName != attachedName && !attempt.nodeDefiniteFail && !attempt.nodeCleaned {
			if err := rm.deleteNode(attempt.nodeName); err != nil {
				nodeClean = false
				cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile blockdev-del %s: %w", attempt.nodeName, err))
			} else {
				attempt.nodeCleaned = true
			}
		}
		if attempt.cleanOrphans && !attempt.orphansCleaned {
			if err := rm.deleteOrphanNodesExcept(d.Serial, attachedName); err != nil {
				nodeClean = false
				cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan nodes: %w", err))
			}
		}
		if nodeClean {
			if attempt.fdKnown && !attempt.fdRemoved && attempt.nodeName != "" && attempt.nodeName != attachedName {
				if err := rm.removeFDSet(attempt.fdsetID); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile remove-fd %d: %w", attempt.fdsetID, err))
				} else {
					attempt.fdRemoved = true
				}
			} else if attempt.fdSent && !attempt.nodeSent && !attempt.fdRemoved && attempt.opaque != "" {
				if err := rm.removeOrphanFDsExceptNode(attempt.opaque, "", -1, attachedName); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan fd: %w", err))
				} else {
					attempt.fdRemoved = true
				}
			}
			if attempt.cleanOrphans && !attempt.orphansCleaned {
				if err := rm.removeOrphanFDsExceptNode("", "runherd:"+d.Serial+":", -1, attachedName); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan fds: %w", err))
				} else {
					attempt.orphansCleaned = true
				}
			}
		}
		if len(cleanupErrs) > 0 {
			return errors.Join(origErr, errors.Join(cleanupErrs...), vm.ErrAttached, vm.ErrAttachUncertain)
		}
		if errors.Is(origErr, context.Canceled) || errors.Is(origErr, context.DeadlineExceeded) {
			return errors.Join(origErr, vm.ErrAttached)
		}
		// A late completion after a transport drop succeeded in QEMU.
		return nil
	}

	nodeClean := true
	var cleanupErrs []error
	if attempt.nodeSent && attempt.nodeName != "" && !attempt.nodeDefiniteFail && !attempt.nodeCleaned {
		if err := rm.deleteNode(attempt.nodeName); err != nil {
			nodeClean = false
			cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile blockdev-del %s: %w", attempt.nodeName, err))
		} else {
			attempt.nodeCleaned = true
		}
	}
	if attempt.cleanOrphans && !attempt.orphansCleaned {
		if err := rm.deleteOrphanNodes(d.Serial); err != nil {
			nodeClean = false
			cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan nodes: %w", err))
		}
	}
	if nodeClean {
		if attempt.fdKnown && !attempt.fdRemoved {
			if err := rm.removeFDSet(attempt.fdsetID); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile remove-fd %d: %w", attempt.fdsetID, err))
			} else {
				attempt.fdRemoved = true
			}
		} else if attempt.fdSent && !attempt.fdKnown && !attempt.fdRemoved && attempt.opaque != "" {
			if err := rm.removeOrphanFDs(attempt.opaque, "", -1); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan fd: %w", err))
			} else {
				attempt.fdRemoved = true
			}
		}
		if attempt.cleanOrphans && !attempt.orphansCleaned {
			if err := rm.removeOrphanFDs("", "runherd:"+d.Serial+":", -1); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("reconcile orphan fds: %w", err))
			} else {
				attempt.orphansCleaned = true
			}
		}
	}
	if len(cleanupErrs) > 0 {
		return uncertainError(origErr, errors.Join(cleanupErrs...))
	}
	return origErr
}
