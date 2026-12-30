//go:build unix

package tart

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPolicy(t *testing.T) {
	prefixes := func(s ...string) (all []netip.Prefix) {
		for _, p := range s {
			all = append(all, netip.MustParsePrefix(p))
		}
		return all
	}
	always := policy{
		Allow: []string{"out proto tcp @host port 7470", "out proto udp @host port 53", "out proto tcp @host port 53", "in proto tcp @host"},
		Block: []string{
			"in proto tcp 10.0.0.0/8", "in proto udp 10.0.0.0/8",
			"in proto tcp 172.16.0.0/12", "in proto udp 172.16.0.0/12",
			"in proto tcp 192.168.0.0/16", "in proto udp 192.168.0.0/16",
		},
	}
	for name, c := range map[string]struct {
		private, own []string
		allow, block []string // besides the usual ones
	}{
		"nothing is private":                     {own: []string{"192.168.1.5"}},
		"public address of the Mac":              {own: []string{"192.168.1.5", "17.0.0.1"}, block: []string{"out 17.0.0.1/32"}},
		"the Mac is in the network":              {private: []string{"192.168.1.0/24"}, own: []string{"192.168.1.5"}, allow: []string{"out 192.168.1.0/24"}, block: []string{"out 192.168.1.5/32"}},
		"the Mac is not in the network":          {private: []string{"10.1.0.0/16"}, own: []string{"192.168.1.5"}, allow: []string{"out 10.1.0.0/16"}},
		"somebody allowed the Mac's own address": {private: []string{"192.168.1.5/32"}, own: []string{"192.168.1.5"}, allow: []string{"out 192.168.1.5/32"}},
	} {
		t.Run(name, func(t *testing.T) {
			var own []netip.Addr
			for _, a := range c.own {
				own = append(own, netip.MustParseAddr(a))
			}
			want := policy{
				Allow: slices.Concat(always.Allow, c.allow),
				Block: slices.Concat([]string{"out @host"}, c.block, always.Block),
			}
			if got := newPolicy(7470, prefixes(c.private...), own); !got.equal(want) {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
	if got := (policy{Allow: []string{"out proto tcp @host port 1", "out 10.0.0.0/8"}, Block: []string{"out @host"}}).flags(3); !slices.Equal(got, []string{
		"--net-softnet", "--net-softnet-allow=out proto tcp @host port 1,out 10.0.0.0/8", "--net-softnet-block=out @host", "--net-softnet-control-fd=3",
	}) {
		t.Errorf("flags: %q", got)
	}
}

// softnet answers like Softnet does and keeps the requests.
func softnet(t *testing.T, conn net.Conn, answers ...string) <-chan policy {
	got := make(chan policy, len(answers))
	go func() {
		defer conn.Close()
		in := bufio.NewScanner(conn)
		for _, answer := range answers {
			if !in.Scan() {
				return
			}
			var request struct {
				Method string
				Params policy
			}
			if err := json.Unmarshal(in.Bytes(), &request); err != nil || request.Method != "softnet.policy.set" {
				t.Errorf("request %s: %v", in.Bytes(), err)
			}
			got <- request.Params
			if _, err := io.WriteString(conn, answer+"\n"); err != nil {
				t.Error(err)
			}
		}
	}()
	return got
}

func currentPolicy(t *testing.T, b *Backend) policy {
	t.Helper()
	p, err := b.policy()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigureReachesRunningVMs(t *testing.T) {
	b := &Backend{o: Options{Log: slog.New(slog.DiscardHandler)}, port: 7470, controls: map[string]*control{}}
	first := currentPolicy(t, b)
	add := func(name string, answers ...string) <-chan policy {
		ours, theirs := net.Pipe()
		b.controls[name] = &control{conn: ours, sent: first}
		return softnet(t, theirs, answers...)
	}
	const answer = `{"jsonrpc":"2.0","id":"1","result":{"allow":["out 10.1.0.0/16"],"block":["out @host"],"ruleCount":2}}`
	good := add("good", answer, answer)
	add("gone")
	ctx := context.Background()
	if err := b.Configure(ctx, nil); err != nil || len(b.controls) != 2 {
		t.Fatalf("nothing has changed, but: %v", err)
	}
	err := b.Configure(ctx, []string{"10.1.2.3/16", "192.168.7.7", "fd00::/8"})
	if err == nil || !strings.Contains(err.Error(), "the VM gone keeps its network rules") || strings.Contains(err.Error(), "good") {
		t.Errorf("got %v", err)
	}
	if p := <-good; !slices.Contains(p.Allow, "out 10.1.0.0/16") || !slices.Contains(p.Allow, "out 192.168.7.7/32") {
		t.Errorf("Softnet got %q", p)
	}
	for range 2 { // the second time without a request
		if err := b.Configure(ctx, nil); err != nil {
			t.Error(err)
		}
	}
	if p := <-good; !p.equal(first) {
		t.Errorf("Softnet got %q", p)
	}
	if err := b.Configure(ctx, []string{"everything"}); err == nil {
		t.Error("nonsense was accepted")
	}
}

func TestSoftnetRefuses(t *testing.T) {
	ours, theirs := net.Pipe()
	softnet(t, theirs, `{"jsonrpc":"2.0","id":"1","error":{"code":-32602,"message":"bad rule"}}`)
	c := &control{conn: ours}
	if err := c.set(newPolicy(7470, nil, nil)); err == nil || err.Error() != "bad rule" {
		t.Errorf("got %v", err)
	}
}

func TestListenerClosesStrangers(t *testing.T) {
	b := &Backend{o: Options{Dir: t.TempDir()}}
	l, address, err := b.Listen(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		accepted <- err
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if address != "http://_gateway:"+port {
		t.Errorf("guests are told %s", address)
	}
	c, err := net.Dial("tcp4", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the connection stays open: %v", err)
	}
	l.Close()
	if err := <-accepted; err == nil {
		t.Error("a connection was accepted that did not come from a VM")
	}
}

func TestSameNetwork(t *testing.T) {
	own := netip.MustParsePrefix("192.168.64.1/24")
	for remote, want := range map[string]bool{
		"192.168.64.7": true, "192.168.64.1": false, "192.168.65.7": false, "127.0.0.1": false, "10.0.0.2": false,
	} {
		if got := sameNetwork(own, netip.MustParseAddr(remote)); got != want {
			t.Errorf("%s: %v", remote, got)
		}
	}
}

func TestOnlyVMs(t *testing.T) {
	const head = `bridge100: flags=8a63<UP,BROADCAST,SMART,RUNNING,ALLMULTI,SIMPLEX,MULTICAST> mtu 1500
	options=3<RXCSUM,TXCSUM>
	ether 5e:52:30:c4:7d:64
	inet 192.168.64.1 netmask 0xffffff00 broadcast 192.168.64.255
	Configuration:
		id 0:0:0:0:0:0 priority 0 hellotime 0 fwddelay 0
		maxage 0 holdcnt 0 proto stp maxaddr 100 timeout 1200
		root id 0:0:0:0:0:0 priority 0 ifcost 0 port 0
		ipfilter disabled flags 0x0
`
	const vmenet0 = "\tmember: vmenet0 flags=3<LEARNING,DISCOVER>\n\t        ifmaxaddr 0 port 18 priority 0 path cost 0\n"
	const wifi = "\tmember: ap1 flags=3<LEARNING,DISCOVER>\n\t        ifmaxaddr 0 port 12 priority 0 path cost 0\n"
	const tail = "\tnd6 options=201<PERFORMNUD,DAD>\n\tmedia: autoselect\n\tstatus: active\n"
	for name, c := range map[string]struct {
		output string
		want   bool
	}{
		"VMs":              {head + vmenet0 + strings.ReplaceAll(vmenet0, "vmenet0", "vmenet11") + tail, true},
		"Internet Sharing": {head + wifi + tail, false},
		"both":             {head + vmenet0 + wifi + tail, false},
		"nobody":           {head + tail, false},
		"gone":             {"", false},
	} {
		if got := onlyVMs(c.output); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	for name, want := range map[string]bool{"bridge100": true, "bridge1002": true, "bridge0": false, "bridge99": false, "en0": false} {
		if vmBridge.MatchString(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}
