package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]Bytes{"16GiB": 16 * GiB, "1.5 TiB": 1536 * GiB, "500MB": 500_000_000, "0B": 0, "7kib": 7 * KiB} {
		if got, err := ParseBytes(in); err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "16", "GiB", "-1GiB", "NaNGiB", "99999999999TiB", "1XB"} {
		if got, err := ParseBytes(in); err == nil {
			t.Errorf("ParseBytes(%q) = %d, want an error", in, got)
		}
	}
	for b, want := range map[Bytes]string{16 * GiB: "16GiB", 1536 * GiB: "1.5TiB", 4 * TiB: "4TiB", 100: "100B", 1500 * MiB: "1.5GiB"} {
		if got := b.String(); got != want {
			t.Errorf("Bytes(%d).String() = %q, want %q", b, got, want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"14d": 14 * Day, "1d12h": 36 * time.Hour, "90s": 90 * time.Second, "6h": 6 * time.Hour} {
		got, err := ParseDuration(in)
		if err != nil || got.D() != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "14", "-1h", "d", "xd", "1d5"} {
		if got, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) = %v, want an error", in, got)
		}
	}
	for d, want := range map[time.Duration]string{14 * Day: "14d", 6 * time.Hour: "6h", 5 * time.Minute: "5m", 90 * time.Second: "1m30s", 90 * time.Minute: "1h30m"} {
		if got := Duration(d).String(); got != want {
			t.Errorf("Duration(%v).String() = %q, want %q", d, got, want)
		}
	}
}

func TestHours(t *testing.T) {
	// 2026-12-28 is a Monday.
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, 28+d, h, m, 0, 0, time.Local) }
	tests := []struct {
		hours string
		at    time.Time
		want  bool
	}{
		{"", day(0, 3, 0), true},
		{"mon-fri 08:00-20:00", day(0, 8, 0), true},
		{"mon-fri 08:00-20:00", day(0, 20, 0), false},
		{"mon-fri 08:00-20:00", day(5, 12, 0), false},
		{"mon-fri 19:00-08:00", day(0, 23, 0), true},
		{"mon-fri 19:00-08:00", day(1, 7, 59), true},
		{"mon-fri 19:00-08:00", day(5, 7, 0), true},  // Friday night
		{"mon-fri 19:00-08:00", day(0, 7, 0), false}, // Sunday night
		{"fri-mon 00:00-24:00", day(6, 5, 0), true},  // wraps around the week
		{"fri-mon 00:00-24:00", day(2, 5, 0), false},
		{"sat 10:00-12:00, 03:00-04:00", day(2, 3, 30), true},
	}
	for _, tt := range tests {
		h, err := ParseHours(tt.hours)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.Contains(tt.at); got != tt.want {
			t.Errorf("%q contains %v = %v, want %v", tt.hours, tt.at.Format("Mon 15:04"), got, tt.want)
		}
	}
	for _, in := range []string{"mon", "mon 8-9", "mon 08:00", "abc 08:00-09:00", "mon 25:00-26:00", "mon 08:0-09:00", "a b c"} {
		if _, err := ParseHours(in); err == nil {
			t.Errorf("ParseHours(%q): want an error", in)
		}
	}
}

func write(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	text = strings.ReplaceAll(text, "path: /", "path: "+filepath.VolumeName(p)+"/") // only Windows has drives
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServerDefaults(t *testing.T) {
	c, err := LoadServer(write(t, "github: [{name: a, client_id: Iv1, private_key_file: /k}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub[0].URL != "https://github.com" || c.Cache.Scope != "repository" || len(c.Sizes) == 0 {
		t.Errorf("defaults are missing: %+v", c)
	}
	if got := c.Sizes["runherd-linux"].Image; got != "linux-x64" {
		t.Errorf("image = %q", got)
	}
	c, err = LoadServer(write(t, "images: {mine: {provision: x}, linux-x64: {rebuild: 3d}}\nsizes: {big: {image: mine}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if mine, std := c.Images["mine"], c.Images["linux-x64"]; mine.Source != std.Source || mine.Source == "" || mine.Provision != "x" || std.Rebuild.D() != 3*Day {
		t.Errorf("an image of one's own does not start from the built-in one: %+v, %+v", mine, std)
	}
	if err := c.Finish(); err != nil {
		t.Errorf("Finish must be repeatable: %v", err)
	}
}

func TestPolicyForConnectedApp(t *testing.T) {
	c, err := LoadServer(write(t, "github: [{name: a, max_jobs: 3}]\n"))
	if err != nil || c.GitHub[0].MaxJobs != 3 || c.GitHub[0].RunnerGroup != "default" {
		t.Errorf("got %+v, %v", c.GitHub, err)
	}
}

func TestServerErrors(t *testing.T) {
	for name, tt := range map[string]struct{ yaml, want string }{
		"unknown option":        {"retentoin: 3d\n", "retentoin"},
		"line number":           {"data_dir: /x\ncache: {retention: soon}\n", "line 2"},
		"plain http":            {"urls: ['http://a:1']\n", "urls[0]"},
		"account in url":        {"github: [{name: a, url: 'https://github.com/me', client_id: x, private_key_file: /k}]\n", "github[0].url"},
		"key missing":           {"github: [{name: a, client_id: x}]\n", "private_key_file or sign_command"},
		"client id missing":     {"github: [{name: a, private_key_file: /k}]\n", "github[0].client_id"},
		"reserved label":        {"sizes: {ubuntu-latest: {}}\n", "belongs to GitHub"},
		"bad label":             {"sizes: {'Big One': {}}\n", "sizes.Big One"},
		"unknown image":         {"sizes: {big: {image: nope}}\n", "no image"},
		"wrong image":           {"sizes: {big: {image: macos-arm64}}\n", "macos-arm64 is for"},
		"tiny":                  {"sizes: {big: {memory: 10MiB}}\n", "at least 1GiB"},
		"ui over http":          {"ui: {url: 'http://runherd.lan'}\n", "ui.url"},
		"ui on the network":     {"ui: {listen: '0.0.0.0:7480'}\n", "ui.listen"},
		"ui below a path":       {"ui: {url: 'https://example.com/runherd'}\n", "without a path"},
		"warm without size":     {"warm: {nope: {count: 1}}\n", "no size"},
		"groups missing":        {"cache: {scope: group}\n", "cache.groups"},
		"sso without roles":     {"auth: {oidc: {issuer: 'https://i', client_id: x}}\n", "auth.roles"},
		"sso over http":         {"auth: {oidc: {issuer: 'http://i', client_id: x}}\n", "auth.oidc.issuer"},
		"role for nothing":      {"auth: {roles: [{role: viewer, users: [a@b.c], targets: ['']}]}\n", "auth.roles[0].targets"},
		"metrics without port":  {"metrics: {listen: localhost}\n", "metrics.listen"},
		"proxy without scheme":  {"network: {proxy: 'proxy.lan:3128'}\n", "network.proxy"},
		"proxy out of reach":    {"network: {proxy: 'http://10.0.0.9:3128', allow_private: [10.0.1.0/24]}\n", "allow_private"},
		"proxy that is blocked": {"network: {proxy: 'http://130.92.0.9:3128', block: [130.92.0.0/16]}\n", "allow_private"},
		"proxy in an overlay":   {"network: {proxy: 'http://100.64.0.9:3128'}\n", "allow_private"},
		"proxy with IPv6":       {"network: {proxy: 'http://[fd00::9]:3128', allow_private: ['fd00::/8']}\n", "IPv4"},
		"proxy on the machine":  {"network: {proxy: 'http://127.0.0.1:3128', allow_private: [127.0.0.1]}\n", "itself"},
		"no network":            {"network:\n  block: [LAN]\n", `line 2: "LAN" is not an address or network`},
		"no_proxy in one line":  {"network: {no_proxy: ['a.lan,b.lan']}\n", "network.no_proxy[0]"},
		"gitlab role for users": {"auth: {roles: [{role: gitlab, users: [a]}]}\n", "auth.roles[0].role"},
		"two documents":         {"data_dir: /a\n---\ndata_dir: /b\n", "one YAML document"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadServer(write(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestReach(t *testing.T) {
	c, err := LoadServer(write(t, "network: {allow_private: [192.168.1.5, 10.1.2.3/16, 'fd00::/8', 10.1.0.0/16], block: ['fd00::1']}\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := api.Reach{Allow: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("192.168.1.5/32")}}
	if got := c.Network.Reach(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestGuestProxy(t *testing.T) {
	for file, want := range map[string]*api.Proxy{
		"network: {allow_private: [10.0.0.0/8]}\n": nil,
		"network: {proxy: 'http://me:secret@10.0.0.9:3128', no_proxy: [.lan], allow_private: [10.0.0.0/24, 10.0.1.1]}\n": {
			URL: "http://me:secret@10.0.0.9:3128", Direct: []string{".lan", "10.0.0.0/24", "10.0.1.1"},
		},
		"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true}\n": {URL: "http://10.0.5.20:3128"}, // not added to Direct/Allow
		"network: {proxy: 'http://proxy.lan:3128'}\n":                    {URL: "http://proxy.lan:3128"}, // nobody knows its address here
		"network: {proxy: 'http://8.8.8.8:3128'}\n":                      {URL: "http://8.8.8.8:3128"},   // jobs reach it anyway
	} {
		c, err := LoadServer(write(t, file))
		if err != nil {
			t.Errorf("%s: %v", file, err)
		} else if got := c.Network.GuestProxy(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", file, got, want)
		}
	}
}

func TestAllowProxy(t *testing.T) {
	for name, tt := range map[string]struct {
		yaml string
		want string
	}{
		"explicit port":       {"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true}\n", "10.0.5.20:3128"},
		"trailing slash":      {"network: {proxy: 'http://10.0.5.20:3128/', allow_proxy: true}\n", "10.0.5.20:3128"},
		"http default port":   {"network: {proxy: 'http://10.0.5.20', allow_proxy: true}\n", "10.0.5.20:80"},
		"https default port":  {"network: {proxy: 'https://172.16.4.9', allow_proxy: true}\n", "172.16.4.9:443"},
		"overlay address":     {"network: {proxy: 'http://100.64.0.9:3128', allow_proxy: true}\n", "100.64.0.9:3128"},
		"public address":      {"network: {proxy: 'http://130.92.0.9:8080', allow_proxy: true}\n", "130.92.0.9:8080"},
		"credentials allowed": {"network: {proxy: 'http://user:secret@192.168.1.9:3128', allow_proxy: true}\n", "192.168.1.9:3128"},
		"opt-out preserves":   {"network: {proxy: 'http://10.0.5.20:3128', allow_private: [10.0.5.20]}\n", ""},
		"explicit false":      {"network: {proxy: 'http://10.0.5.20:3128', allow_private: [10.0.5.20], allow_proxy: false}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := LoadServer(write(t, tt.yaml))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			reach := c.Network.Reach()
			if tt.want == "" {
				if reach.AllowProxy != nil {
					t.Fatalf("AllowProxy = %v, want nil", reach.AllowProxy)
				}
				return
			}
			if reach.AllowProxy == nil || reach.AllowProxy.String() != tt.want {
				t.Fatalf("AllowProxy = %v, want %s", reach.AllowProxy, tt.want)
			}
			if len(reach.Allow) != 0 {
				t.Fatalf("Allow = %v, want empty (proxy host must not be added to allow_private)", reach.Allow)
			}
		})
	}

	for name, tt := range map[string]struct{ yaml, want string }{
		"empty proxy":                {"network: {allow_proxy: true}\n", "requires network.proxy"},
		"hostname proxy":             {"network: {proxy: 'http://proxy.lan:3128', allow_proxy: true}\n", "IPv4 address"},
		"opt-out still rejects":      {"network: {proxy: 'http://10.0.5.20:3128'}\n", "allow_private"},
		"blocked exact host":         {"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true, block: [10.0.5.20]}\n", "network.block"},
		"blocked subnet":             {"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true, block: [10.0.5.0/24]}\n", "network.block"},
		"blocked all":                {"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true, block: [0.0.0.0/0]}\n", "network.block"},
		"blocked public":             {"network: {proxy: 'http://130.92.0.9:3128', allow_proxy: true, block: [130.92.0.0/16]}\n", "network.block"},
		"blocked despite allow":      {"network: {proxy: 'http://10.0.5.20:3128', allow_proxy: true, allow_private: [10.0.5.20], block: [10.0.5.0/24]}\n", "network.block"},
		"loopback":                   {"network: {proxy: 'http://127.0.0.1:3128', allow_proxy: true}\n", "itself"},
		"loopback range":             {"network: {proxy: 'http://127.0.0.2:3128', allow_proxy: true}\n", "itself"},
		"localhost":                  {"network: {proxy: 'http://localhost:3128', allow_proxy: true}\n", "itself"},
		"unspecified":                {"network: {proxy: 'http://0.0.0.0:3128', allow_proxy: true}\n", "cannot be allowed"},
		"this network":               {"network: {proxy: 'http://0.1.2.3:3128', allow_proxy: true}\n", "cannot be allowed"},
		"link-local metadata":        {"network: {proxy: 'http://169.254.169.254:80', allow_proxy: true}\n", "cannot be allowed"},
		"link-local":                 {"network: {proxy: 'http://169.254.1.2:3128', allow_proxy: true}\n", "cannot be allowed"},
		"azure metadata":             {"network: {proxy: 'http://168.63.129.16:80', allow_proxy: true}\n", "cannot be allowed"},
		"alibaba metadata":           {"network: {proxy: 'http://100.100.100.200:80', allow_proxy: true}\n", "cannot be allowed"},
		"ietf protocol":              {"network: {proxy: 'http://192.0.0.1:3128', allow_proxy: true}\n", "cannot be allowed"},
		"anycast relay":              {"network: {proxy: 'http://192.88.99.1:3128', allow_proxy: true}\n", "cannot be allowed"},
		"multicast":                  {"network: {proxy: 'http://224.0.0.1:3128', allow_proxy: true}\n", "cannot be allowed"},
		"reserved high":              {"network: {proxy: 'http://240.0.0.1:3128', allow_proxy: true}\n", "cannot be allowed"},
		"broadcast":                  {"network: {proxy: 'http://255.255.255.255:3128', allow_proxy: true}\n", "cannot be allowed"},
		"ipv6":                       {"network: {proxy: 'http://[fd00::9]:3128', allow_proxy: true}\n", "IPv4"},
		"ipv4 mapped ipv6":           {"network: {proxy: 'http://[::ffff:10.0.5.20]:3128', allow_proxy: true}\n", "IPv4"},
		"bracketed ipv4":             {"network: {proxy: 'http://[10.0.5.20]:3128', allow_proxy: true}\n", "network.proxy"},
		"non-canonical ipv4":         {"network: {proxy: 'http://127.1:3128', allow_proxy: true}\n", "IPv4 address"},
		"octal ipv4":                 {"network: {proxy: 'http://010.0.0.1:3128', allow_proxy: true}\n", "IPv4 address"},
		"bad scheme":                 {"network: {proxy: 'socks5://10.0.5.20:1080', allow_proxy: true}\n", "network.proxy"},
		"missing scheme":             {"network: {proxy: '10.0.5.20:3128', allow_proxy: true}\n", "network.proxy"},
		"empty port":                 {"network: {proxy: 'http://10.0.5.20:', allow_proxy: true}\n", "empty port"},
		"port zero":                  {"network: {proxy: 'http://10.0.5.20:0', allow_proxy: true}\n", "TCP port"},
		"port overflow":              {"network: {proxy: 'http://10.0.5.20:65536', allow_proxy: true}\n", "TCP port"},
		"port leading zero":          {"network: {proxy: 'http://10.0.5.20:03128', allow_proxy: true}\n", "TCP port"},
		"non-numeric port":           {"network: {proxy: 'http://10.0.5.20:abc', allow_proxy: true}\n", "network.proxy"},
		"path rejected":              {"network: {proxy: 'http://10.0.5.20:3128/proxy', allow_proxy: true}\n", "network.proxy"},
		"double slash rejected":      {"network: {proxy: 'http://10.0.5.20:3128//', allow_proxy: true}\n", "network.proxy"},
		"query rejected":             {"network: {proxy: 'http://10.0.5.20:3128?a=1', allow_proxy: true}\n", "network.proxy"},
		"empty query rejected":       {"network: {proxy: 'http://10.0.5.20:3128?', allow_proxy: true}\n", "network.proxy"},
		"fragment rejected":          {"network: {proxy: 'http://10.0.5.20:3128#f', allow_proxy: true}\n", "network.proxy"},
		"surrounding space rejected": {"network: {proxy: ' http://10.0.5.20:3128', allow_proxy: true}\n", "network.proxy"},
		"secret not leaked on error": {"network: {proxy: 'http://u:supersecret@10.0.5.20:0', allow_proxy: true}\n", "TCP port"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadServer(write(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("error leaked credentials: %v", err)
			}
		})
	}

	// Direct Reach() call without Finish() must still enforce block and address checks.
	blocked := ServerNetwork{
		Proxy:      "http://10.0.5.20:3128",
		AllowProxy: true,
		Block:      []Network{{Prefix: netip.MustParsePrefix("10.0.5.0/24")}},
	}
	if got := blocked.Reach().AllowProxy; got != nil {
		t.Fatalf("Reach() returned blocked AllowProxy %v", got)
	}
	meta := ServerNetwork{Proxy: "http://169.254.169.254:80", AllowProxy: true}
	if got := meta.Reach().AllowProxy; got != nil {
		t.Fatalf("Reach() returned unsuitable AllowProxy %v", got)
	}
}

func TestAgentConfig(t *testing.T) {
	c, err := LoadAgent(write(t, `
hours: "mon-fri 19:00-08:00"
limits: {cpu: 8, memory: 16GiB}
cache:
  tiers:
    - {path: /fast, kind: ssd}
    - {path: /mnt/hdd, kind: hdd, max: 4TiB}
network: {subnet: 10.213.0.0/16}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "schedule" || c.Cache.Tiers[1].Max != 4*TiB || c.Network.Subnet != "10.213.0.0/16" || c.CPURatio != 1 {
		t.Errorf("got %+v", c)
	}
	for yaml, want := range map[string]string{
		"mode: schedule\n":                            "hours",
		"cache: {tiers: [{path: rel}]}\n":             "absolute",
		"cache: {tiers: [{path: /a}, {path: /a/}]}\n": "twice",
		"network: {subnet: 8.8.0.0/16}\n":             "network.subnet",
		"network: {subnet: 10.1.2.3/16}\n":            "network.subnet",
		"backend: xen\n":                              "backend",
		"cpu_ratio: 0.5\n":                            "cpu_ratio",
	} {
		if _, err := LoadAgent(write(t, yaml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error = %v, want it to mention %q", yaml, err, want)
		}
	}
}

func TestDefaultDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("only for systemd")
	}
	t.Setenv("STATE_DIRECTORY", "/var/lib/runherd/server")
	if got := DefaultDir("server"); got != "/var/lib/runherd/server" {
		t.Errorf("a service keeps its data in %s", got)
	}
	if got := DefaultDir("agent"); got == "/var/lib/runherd/server" {
		t.Error("the agent takes the server's directory")
	}
}

func TestServerUsesOneDataDirectory(t *testing.T) {
	root := t.TempDir()
	c := Server{DataDir: filepath.Join(root, "link") + string(filepath.Separator) + ".."}
	if err := c.Finish(); err != nil {
		t.Fatal(err)
	}
	if c.DataDir != root || c.MasterKey.File != filepath.Join(root, "master.key") {
		t.Fatalf("different directories for data %q and key %q", c.DataDir, c.MasterKey.File)
	}
}
