//go:build linux

package qemu

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/netiso/netisotest"
)

func TestMain(m *testing.M) { netisotest.Main(m) }

// testMachine has files that are named after what they are.
func testMachine(t *testing.T, queues int) *machine {
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		must(t, err)
		t.Cleanup(func() { f.Close() })
		return f
	}
	m := &machine{
		name: "i-1", resources: api.Resources{CPU: 4, MemoryMiB: 8192, DiskGiB: 64}, mac: "02:72:68:d5:00:06",
		disk: open("disk"), base: open("base"), medium: open("medium"), console: open("console"), control: open("control"),
	}
	for i := range queues {
		m.queues = append(m.queues, open(fmt.Sprint("tap", i)))
		m.vhost = append(m.vhost, open(fmt.Sprint("vhost", i)))
	}
	return m
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// text puts the names of the files where the command line has their descriptors.
func (c command) text() string {
	s := " " + strings.Join(c.args, " ") + " "
	for i := len(c.files) - 1; i >= 0; i-- {
		name, fd := "<"+filepath.Base(c.files[i].Name())+">", fmt.Sprint(3+i)
		for _, before := range []string{"fd=", "set=", "/dev/fdset/", "fds=", ":"} {
			for _, after := range []string{" ", ",", `"`, ":"} {
				s = strings.ReplaceAll(s, before+fd+after, before+name+after)
			}
		}
	}
	return s
}

func TestCommand(t *testing.T) {
	c := host{arch: api.X64}.command(testMachine(t, 2))
	text := c.text()
	for _, want := range []string{
		" -name runherd-i-1 ", " -nodefaults ", " -no-user-config ", " -display none ", " -no-reboot ", " -smp 4 ", " -m 8192M ",
		" -sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny ",
		" -machine q35,accel=kvm,vmport=off,hpet=off,sata=off,smbus=off,i8042=off,usb=off,dump-guest-core=off,mem-merge=off ",
		" -cpu host,vmx=off,svm=off ",
		" -chardev socket,id=control,server=on,wait=off,fd=<control> -qmp chardev:control ",
		" -chardev file,id=console,append=on,path=/dev/fdset/<console> -serial chardev:console ",
		` -blockdev {"backing":null,"driver":"qcow2","file":{"driver":"file","filename":"/dev/fdset/<base>","read-only":true},"node-name":"base","read-only":true} `,
		` -blockdev {"backing":"base","cache":{"direct":false,"no-flush":true},"discard":"unmap","driver":"qcow2",` +
			`"file":{"cache":{"direct":false,"no-flush":true},"discard":"unmap","driver":"file","filename":"/dev/fdset/<disk>"},"node-name":"disk"} `,
		` -device {"bootindex":1,"disable-legacy":"on","drive":"disk","driver":"virtio-blk-pci","iothread":"io","rerror":"report","werror":"report"} `,
		` -blockdev {"driver":"raw","file":{"driver":"file","filename":"/dev/fdset/<medium>","read-only":true},"node-name":"medium","read-only":true} `,
		" -netdev tap,id=net,fds=<tap0>:<tap1>,vhost=on,vhostfds=<vhost0>:<vhost1> ",
		` -device {"disable-legacy":"on","driver":"virtio-net-pci","mac":"02:72:68:d5:00:06","mq":true,"netdev":"net","romfile":"","vectors":6} `,
		" -device virtio-balloon-pci,disable-legacy=on,free-page-reporting=on ",
		`"id":"port11"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s is missing in:\n%s", want, text)
		}
	}
	if len(c.files) != 9 {
		t.Errorf("%d files", len(c.files))
	}
	// Exactly the files that have a name are in a set.
	if n := strings.Count(text, " -add-fd fd=<"); n != 4 {
		t.Errorf("%d files with a name:\n%s", n, text)
	}
	addresses := map[string]bool{}
	for i, a := range c.args {
		if !strings.HasPrefix(a, "{") {
			continue
		}
		var v struct{ Driver, Addr string }
		if err := json.Unmarshal([]byte(a), &v); err != nil || c.args[i-1] != "-device" && c.args[i-1] != "-blockdev" {
			t.Errorf("%s %s: %v", c.args[i-1], a, err)
		}
		if v.Driver == "pcie-root-port" {
			addresses[v.Addr] = true
		}
	}
	if len(addresses) != 12 || !addresses["0x10.7"] || !addresses["0x11.3"] {
		t.Errorf("ports for disks are at %v", addresses)
	}
}

func TestCommandVariants(t *testing.T) {
	arg := func(c command, option string) string {
		if i := slices.Index(c.args, option); i >= 0 {
			return c.args[i+1]
		}
		return ""
	}
	if got := arg(host{arch: api.X64, nested: true}.command(testMachine(t, 1)), "-cpu"); got != "host" {
		t.Errorf("with virtualization for guests: -cpu %s", got)
	}

	c := host{arch: api.ARM64, firmware: "/uefi.fd"}.command(testMachine(t, 1))
	if arg(c, "-machine") != "virt,accel=kvm,gic-version=host,dump-guest-core=off,mem-merge=off" || arg(c, "-cpu") != "host" || arg(c, "-bios") != "/uefi.fd" {
		t.Errorf("ARM64: %s", c.text())
	}
	if !strings.Contains(c.text(), " tap,id=net,fds=<tap0>,vhost=on,vhostfds=<vhost0> ") || !strings.Contains(c.text(), `"mq":false`) {
		t.Errorf("one queue: %s", c.text())
	}

	m := testMachine(t, 1)
	m.lasting, m.base = true, nil
	c = host{arch: api.X64}.command(m)
	if text := c.text(); slices.Contains(c.args, "-no-reboot") || strings.Contains(text, `"no-flush":true`) || strings.Contains(text, "base") {
		t.Errorf("a disk that is needed later: %s", text)
	}
}

func TestVersions(t *testing.T) {
	for text, want := range map[string]string{
		"QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1.20)\nCopyright (c) 2003-2023\n": "",
		"QEMU emulator version 10.0.0 (qemu-kvm-10.0.0-14.el10)\n":                               "",
		"QEMU emulator version 8.1.5 (v8.1.5)\n":                                                 "QEMU 8.1 is too old",
		"QEMU emulator version 7.2.11\n":                                                         "QEMU 7.2 is too old",
		"hello\n":                                                                                `"hello"`,
	} {
		if err := checkVersion(text); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestNames(t *testing.T) {
	for _, id := range []string{"i-abc123", "build_ubuntu-24.04"} {
		if err := valid(id); err != nil {
			t.Error(err)
		}
	}
	for _, id := range []string{"", ".", "..", "a/b", "../a", "lost+found", "a,b", "a b", "ä"} {
		if valid(id) == nil {
			t.Errorf("%q is a valid name", id)
		}
	}
}

func TestTrim(t *testing.T) {
	file := filepath.Join(t.TempDir(), "log")
	must(t, trim(file)) // there is none yet
	log, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	must(t, err)
	defer log.Close()
	line := func(i int) string { return fmt.Sprintf("%0126d\n", i) }
	written := 0
	write := func(lines int) {
		var s strings.Builder
		for range lines {
			s.WriteString(line(written))
			written++
		}
		_, err := log.WriteString(s.String())
		must(t, err)
	}
	for range 5 {
		write(20000)
		must(t, trim(file))
	}
	write(1)
	content, err := os.ReadFile(file)
	must(t, err)
	content = []byte(strings.TrimLeft(string(content), "\x00")) // where the file system can only make holes
	if len(content) > 5<<20 || len(content) < 1<<20 || !strings.HasSuffix(string(content), line(written-2)+line(written-1)) {
		t.Errorf("%d bytes are left, ending with %q", len(content), content[max(0, len(content)-300):])
	}
	if got := tail(file); len(got) > 1000 || !strings.HasSuffix(got, fmt.Sprint(written-1)) {
		t.Errorf("the end is %q", got)
	}
}
