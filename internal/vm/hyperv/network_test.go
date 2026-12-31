package hyperv

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestPlanNAT(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	for _, c := range []struct {
		name   string
		nats   []nat
		create bool
		err    string
	}{
		{"none", nil, true, ""},
		{"ours", []nat{{"runherd", "10.213.0.0/16"}}, false, ""},
		{"ours next to another", []nat{{"docker", "172.28.0.0/20"}, {"runherd", "10.213.0.0/16"}}, false, ""},
		{"ours before the subnet changed", []nat{{"runherd", "10.99.0.0/16"}}, true, ""},
		{"a larger one of somebody else", []nat{{"lab", "10.0.0.0/8"}}, false, ""},
		{"another", []nat{{"docker", "172.28.0.0/20"}}, false, "`Remove-NetNat -Name \"docker\"`"},
		{"a smaller one", []nat{{"lab", "10.213.7.0/24"}}, false, "lab"},
		{"one that is no network", []nat{{"odd", ""}}, false, "odd"},
	} {
		create, err := planNAT(guests, c.nats)
		if create != c.create || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, %v", c.name, create, err)
		}
	}
}

func TestOverlap(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	with := func(name, address string) []adapter {
		return []adapter{lan, {Name: name, Addresses: []netip.Prefix{netip.MustParsePrefix(address)}}}
	}
	if err := overlap(guests, with("vEthernet (runherd)", "10.213.0.1/16")); err != nil {
		t.Error(err)
	}
	for _, address := range []string{"10.213.4.5/24", "10.1.2.3/8"} {
		if err := overlap(guests, with("Office", address)); err == nil || !strings.Contains(err.Error(), "Office") || !strings.Contains(err.Error(), "network.subnet") {
			t.Errorf("%s: %v", address, err)
		}
	}
}

func TestResolvers(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	list := func(s ...string) (out []netip.Addr) {
		for _, a := range s {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	uplink := &adapter{DNS: list("127.0.0.1", "fe80::1", "192.168.1.1", "10.213.0.1", "169.254.1.1", "192.168.1.1", "::ffff:9.9.9.9")}
	for _, c := range []struct {
		configured []string
		uplink     *adapter
		want       []netip.Addr
	}{
		{nil, uplink, list("192.168.1.1", "9.9.9.9")},
		{[]string{"1.1.1.1"}, uplink, list("1.1.1.1")},
		{nil, nil, nil},
		{[]string{"2606:4700:4700::1111"}, uplink, nil}, // guests cannot reach it, so asking others would be a surprise
	} {
		if got := resolvers(c.configured, c.uplink, guests); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v", c.configured, got)
		}
	}
}

func TestConnect(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	for range 3 {
		if err := b.Configure(t.Context(), api.Reach{}); err != nil {
			t.Fatal(err)
		}
	}
	setup := m.requests(t, "network")
	if len(setup) != 1 || string(setup[0]) != `{"address":"127.77.0.1","bits":16,"name":"runherd","port":7470,"subnet":"127.77.0.0/16"}` {
		t.Fatalf("%s", setup)
	}
	if got := m.requests(t, "nat"); len(got) != 1 || string(got[0]) != `{"name":"runherd","subnet":"127.77.0.0/16"}` {
		t.Fatalf("%s", got)
	}

	// Somebody creates a NAT of his own, which costs us ours.
	m.answer(t, "network", `{"nats":[{"name":"docker","prefix":"172.28.0.0/20"}]}`)
	b.connected = b.connected.Add(-2 * time.Minute)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Errorf("the rules do not depend on the NAT, but: %v", err)
	}
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("a VM without internet starts: %v", err)
	}
	m.answer(t, "probe", `{"administrator":true,"service":"Running","module":true,"hypervisor":true}`)
	if _, err := b.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("Probe says %v", err)
	}
	m.answer(t, "network", `{"nats":[{"name":"runherd","prefix":"127.77.0.0/16"}]}`)
	b.connected = b.connected.Add(-2 * time.Minute)
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err != nil {
		t.Error(err)
	}
	if n := len(m.requests(t, "nat")); n != 1 {
		t.Errorf("created a NAT %d times", n)
	}

	// A machine can come into a network that uses the same addresses.
	hotel := lan
	hotel.Addresses = []netip.Prefix{netip.MustParsePrefix("127.77.3.4/24")}
	m.setAdapters(hotel, inner)
	n := len(m.requests(t, "network"))
	if err := b.Start(t.Context(), testSpec(t, "vm-2")); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("error is %v", err)
	}
	if len(m.requests(t, "network")) != n {
		t.Error("changed the network of the machine")
	}
}

// The port for guests works again after somebody removed the switch.
func TestListen(t *testing.T) {
	b, m := testBackend(t)
	l, address, err := b.Listen(t.Context(), 7470)
	if err != nil {
		t.Skip(err) // Macs only have 127.0.0.1
	}
	defer l.Close()
	if address != "http://127.77.0.1:7470" || l.Addr().String() != "127.77.0.1:7470" {
		t.Errorf("%s, %s", address, l.Addr())
	}
	accepted := make(chan error, 1)
	accept := func() {
		c, err := l.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}
	go accept()
	m.setAdapters(lan)
	time.AfterFunc(100*time.Millisecond, func() { m.setAdapters(lan, inner) })
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.requests(t, "network")); n != 2 {
		t.Errorf("the network was set up %d times", n)
	}
	c, err := net.Dial("tcp4", "127.77.0.1:7470")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := <-accepted; err != nil {
		t.Error(err)
	}
	go accept()
	l.Close()
	if err := <-accepted; err == nil {
		t.Error("accepts connections after the end")
	}
	if err := l.(*listener).reopen(); err != nil {
		t.Error(err)
	}
	if c, err := net.Dial("tcp4", "127.77.0.1:7470"); err == nil {
		c.Close()
		t.Error("came back after it was closed")
	}
}

func TestProbe(t *testing.T) {
	good := facts{Administrator: true, Service: "Running", Module: true, Hypervisor: true}
	for _, c := range []struct {
		name   string
		change func(*facts)
		want   string // part of the message, empty when there is no problem
	}{
		{"fine", func(*facts) {}, ""},
		{"no rights", func(f *facts) { *f = facts{Server: true} }, "administrator rights"},
		{"client without Hyper-V", func(f *facts) { *f = facts{Administrator: true, Firmware: true, Feature: "Disabled"} }, "Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All"},
		{"server without Hyper-V", func(f *facts) { *f = facts{Administrator: true, Server: true, Firmware: true, Feature: "Disabled"} }, "Install-WindowsFeature -Name Hyper-V -IncludeManagementTools"},
		{"Windows Home", func(f *facts) { *f = facts{Administrator: true, Home: true, Firmware: true} }, "Windows Home has no Hyper-V"},
		{"before the restart", func(f *facts) { *f = facts{Administrator: true, Feature: "EnablePending"} }, "restart this machine"},
		{"without the cmdlets", func(f *facts) { f.Module = false }, "not completely installed"},
		{"firmware", func(f *facts) { f.Hypervisor = false }, "firmware settings"},
		{"hypervisor turned off", func(f *facts) { f.Hypervisor, f.Firmware = false, true }, "hypervisorlaunchtype auto"},
		{"service", func(f *facts) { f.Service = "Stopped" }, "Start-Service vmms"},
	} {
		f := good
		c.change(&f)
		if err := f.problem(); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	b, m := testBackend(t)
	m.answer(t, "probe", asJSON(t, good))
	for range 3 {
		got, err := b.Probe(t.Context())
		if want := (api.BackendFacts{Name: "hyperv", Guests: []api.Platform{{OS: api.Windows, Arch: api.X64}, linux}}); err != nil || asJSON(t, got) != asJSON(t, want) {
			t.Fatalf("%+v, %v", got, err)
		}
	}
	if n := len(m.requests(t, "probe")); n != 1 {
		t.Errorf("asked Windows %d times", n)
	}
	var in json.RawMessage
	if in = m.requests(t, "probe")[0]; string(in) != "null" {
		t.Errorf("%s", in)
	}
}
