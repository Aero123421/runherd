package config

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestDurationOverflowAndFiniteParsing(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0s":           0,
		"0d":           0,
		"1.5d":         36 * time.Hour,
		"1.5d1h":       37 * time.Hour,
		"0.5d":         12 * time.Hour,
		"36500d":       36500 * Day,
		"0.000000001d": 86400 * time.Nanosecond,
	} {
		got, err := ParseDuration(in)
		if err != nil || got.D() != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"NaNd", "nan d", "Infd", "-Infd", "+Infd", "infd",
		"36500d2000000h", "36501d", "106752d",
		"+1h", "+1d", "-1d", "1d-1h", "1d+1h",
		"1e2d", "0x1d", "1_0d", "1.d", ".d",
		"1.0000000000001d", "1d 2h", "1d1d",
	} {
		if got, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) = %v, want error", in, got)
		}
	}

	// Direct Go struct values bypassing YAML must still reject non-positive and
	// overflowing retention/timeout durations so time.Now().Add(-d - time.Hour)
	// and integer second division never wrap or become zero.
	for name, mutate := range map[string]struct {
		fn   func(*Server)
		want string
	}{
		"negative audit retention": {func(c *Server) { c.Audit.Retention = -1 }, "audit.retention"},
		"overflow audit retention": {func(c *Server) { c.Audit.Retention = Duration(math.MaxInt64) }, "audit.retention"},
		"negative cache retention": {func(c *Server) { c.Cache.Retention = -Duration(time.Hour) }, "cache.retention"},
		"overflow cache retention": {func(c *Server) { c.Cache.Retention = Duration(math.MaxInt64) }, "cache.retention"},
		"sub-second boot timeout":  {func(c *Server) { c.Jobs.BootTimeout = Duration(500 * time.Millisecond) }, "jobs.boot_timeout"},
		"sub-second max duration":  {func(c *Server) { c.Jobs.MaxDuration = Duration(500 * time.Millisecond) }, "jobs.max_duration"},
		"overflow boot timeout":    {func(c *Server) { c.Jobs.BootTimeout = maxDuration + 1 }, "jobs.boot_timeout"},
		"overflow max duration":    {func(c *Server) { c.Jobs.MaxDuration = maxDuration + 1 }, "jobs.max_duration"},
		"negative auth session":    {func(c *Server) { c.Auth.Session = -1 }, "auth.session"},
		"overflow auth session":    {func(c *Server) { c.Auth.Session = maxDuration + 1 }, "auth.session"},
		"overflow warm idleTimeout": {func(c *Server) {
			c.Warm = map[string]Warm{"runherd-linux": {Count: 0, Max: 1, IdleTimeout: maxDuration + 1}}
		}, "idle_timeout"},
		"negative image rebuild": {func(c *Server) { c.Images = map[string]Image{"linux-x64": {Rebuild: -1}} }, "images.linux-x64.rebuild"},
		"overflow image rebuild": {func(c *Server) { c.Images = map[string]Image{"linux-x64": {Rebuild: maxDuration + 1}} }, "images.linux-x64.rebuild"},
	} {
		t.Run(name, func(t *testing.T) {
			c := Server{DataDir: t.TempDir()}
			mutate.fn(&c)
			if err := c.Finish(); err == nil || !strings.Contains(err.Error(), mutate.want) {
				t.Errorf("Finish() error = %v, want %q", err, mutate.want)
			}
		})
	}

	// Millisecond audit retention must still work (used by tamper/retention tests).
	c := Server{DataDir: t.TempDir(), Audit: Audit{Retention: Duration(time.Millisecond)}}
	if err := c.Finish(); err != nil {
		t.Errorf("millisecond audit retention rejected: %v", err)
	}

	// Agent duration bounds.
	for name, mutate := range map[string]struct {
		fn   func(*Agent)
		want string
	}{
		"negative demote_after": {func(c *Agent) { c.Cache.DemoteAfter = -1 }, "cache.demote_after"},
		"overflow demote_after": {func(c *Agent) { c.Cache.DemoteAfter = maxDuration + 1 }, "cache.demote_after"},
		"negative idle_after":   {func(c *Agent) { c.Shared.IdleAfter = -1 }, "shared.idle_after"},
		"overflow idle_after":   {func(c *Agent) { c.Shared.IdleAfter = maxDuration + 1 }, "shared.idle_after"},
	} {
		t.Run(name, func(t *testing.T) {
			a := Agent{DataDir: t.TempDir()}
			mutate.fn(&a)
			if err := a.Finish(); err == nil || !strings.Contains(err.Error(), mutate.want) {
				t.Errorf("Agent.Finish() error = %v, want %q", err, mutate.want)
			}
		})
	}

	// YAML overflow and sub-second job timeouts.
	for name, tt := range map[string]struct{ yaml, want string }{
		"audit overflow":      {"audit: {retention: 36500d2000000h}\n", "too large"},
		"audit nan":           {"audit: {retention: NaNd}\n", "not a duration"},
		"cache above cap":     {"cache: {retention: 1000000h}\n", "cache.retention"},
		"sub-second boot":     {"jobs: {boot_timeout: 500ms}\n", "jobs.boot_timeout"},
		"sub-second max":      {"jobs: {max_duration: 500ms}\n", "jobs.max_duration"},
		"non-scalar duration": {"cache: {retention: [14d]}\n", "duration string"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadServer(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
		})
	}
}

func TestParseBytesExact(t *testing.T) {
	for in, want := range map[string]Bytes{
		"1.25GiB":              GiB + 256*MiB,
		"0.125GiB":             128 * MiB,
		"0.001KB":              1,
		"1.50000000000000GiB":  GiB + 512*MiB,
		"4611686018427387903B": Bytes(math.MaxInt64 / 2),
	} {
		if got, err := ParseBytes(in); err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{
		"0.5B", "1.5B", "0.1B", "1.3GiB",
		"InfGiB", "-InfGiB", "+1GiB", "1_000MB", "0x10GiB", "1e5GiB",
		"1.GiB", ".GiB", "4611686018427387904B", "1.000000000000000000001GiB",
	} {
		if got, err := ParseBytes(in); err == nil {
			t.Errorf("ParseBytes(%q) = %d, want error", in, got)
		}
	}
	if _, err := LoadAgent(write(t, "limits: {memory: [16GiB]}\n")); err == nil || !strings.Contains(err.Error(), "size string") {
		t.Errorf("non-scalar size error = %v, want size string", err)
	}
	if _, err := LoadServer(write(t, "network: {block: [[10.0.0.0/8]]}\n")); err == nil || !strings.Contains(err.Error(), "network string") {
		t.Errorf("non-scalar network error = %v, want network string", err)
	}
}

func TestAgentSubnetFullRFC1918(t *testing.T) {
	for _, good := range []string{
		"10.0.0.0/8",
		"10.213.0.0/16",
		"10.213.4.0/24",
		"172.16.0.0/12",
		"172.31.255.0/24",
		"192.168.0.0/16",
		"192.168.10.0/24",
	} {
		c, err := LoadAgent(write(t, "network: {subnet: "+good+"}\n"))
		if err != nil {
			t.Errorf("subnet %s unexpectedly rejected: %v", good, err)
		} else if c.Network.Subnet != good {
			t.Errorf("subnet = %q, want %q", c.Network.Subnet, good)
		}
	}
	for _, bad := range []string{
		"10.0.0.0/7",
		"172.16.0.0/11",
		"192.168.0.0/15",
		"100.64.0.0/10",
		"169.254.0.0/16",
		"192.168.1.0/25",
		"10.0.0.1/24",
		"0.0.0.0/8",
		"fd00::/48",
		"::ffff:10.0.0.0/112",
	} {
		if _, err := LoadAgent(write(t, "network: {subnet: '"+bad+"'}\n")); err == nil || !strings.Contains(err.Error(), "network.subnet") {
			t.Errorf("subnet %s error = %v, want network.subnet rejection", bad, err)
		}
	}
}

func TestYAMLStrictTypesAndHours(t *testing.T) {
	for name, tt := range map[string]struct{ yaml, want string }{
		"numeric name":      {"name: 123\n", "must be a string"},
		"boolean name":      {"name: false\n", "must be a string"},
		"null name":         {"name: null\n", "must be a string"},
		"hours sequence":    {"hours: ['mon-fri 19:00-08:00']\n", "schedule string"},
		"hours map":         {"hours: {mon: '08:00-20:00'}\n", "schedule string"},
		"hours int":         {"hours: 123\n", "schedule string"},
		"hours bool":        {"hours: true\n", "schedule string"},
		"limits.vms float":  {"limits: {vms: 0.5}\n", "whole number"},
		"limits.cpu float":  {"limits: {cpu: 1.5}\n", "whole number"},
		"cpu_ratio nan":     {"cpu_ratio: .nan\n", "finite number"},
		"cpu_ratio inf":     {"cpu_ratio: .inf\n", "finite number"},
		"cpu_ratio neginf":  {"cpu_ratio: -.inf\n", "finite number"},
		"cpu_ratio string":  {"cpu_ratio: '2'\n", "finite number"},
		"limits neg memory": {"limits: {memory: -1GiB}\n", "not a size"},
		"nested string":     {"nested: 'yes'\n", "true or false"},
		"dns unspecified":   {"network: {dns: [0.0.0.0]}\n", "network.dns[0]"},
		"dns multicast":     {"network: {dns: [224.0.0.1]}\n", "network.dns[0]"},
	} {
		t.Run("agent/"+name, func(t *testing.T) {
			if _, err := LoadAgent(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadAgent(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
		})
	}

	if a, err := LoadAgent(write(t, "name: '123'\n")); err != nil || a.Name != "123" {
		t.Fatalf("quoted name: got %q, error %v", a.Name, err)
	}

	// Direct NaN/Inf and negative limits bypassing YAML.
	for name, mutate := range map[string]struct {
		fn   func(*Agent)
		want string
	}{
		"nan cpu_ratio":     {func(a *Agent) { a.CPURatio = math.NaN() }, "cpu_ratio"},
		"inf cpu_ratio":     {func(a *Agent) { a.CPURatio = math.Inf(1) }, "cpu_ratio"},
		"neg limits.memory": {func(a *Agent) { a.Limits.Memory = -1 }, "limits"},
		"neg limits.disk":   {func(a *Agent) { a.Limits.Disk = -1 }, "limits"},
		"neg tier max":      {func(a *Agent) { a.Cache.Tiers = []Tier{{Path: t.TempDir(), Max: -1}} }, "cache.tiers[0].max"},
	} {
		t.Run("direct/"+name, func(t *testing.T) {
			a := Agent{DataDir: t.TempDir()}
			mutate.fn(&a)
			if err := a.Finish(); err == nil || !strings.Contains(err.Error(), mutate.want) {
				t.Errorf("Agent.Finish() error = %v, want %q", err, mutate.want)
			}
		})
	}

	// Signed clock hour must be rejected.
	if _, err := ParseHours("mon +8:00-09:00"); err == nil {
		t.Error("ParseHours accepted signed hour")
	}

	// Network zone must be rejected.
	if _, err := ParseNetwork("fe80::1%eth0"); err == nil {
		t.Error("ParseNetwork accepted address with zone")
	}
	if n, err := ParseNetwork("10.0.8.0/24"); err != nil || n.Prefix != netip.MustParsePrefix("10.0.8.0/24") {
		t.Errorf("ParseNetwork valid prefix = %v, %v", n, err)
	}

	// Server float truncation.
	for name, tt := range map[string]struct{ yaml, want string }{
		"warm count float":  {"warm: {runherd-linux: {count: 0.5}}\n", "whole number"},
		"github max float":  {"github: [{name: a, max_jobs: 1.5}]\n", "whole number"},
		"gitlab max float":  {"gitlab: {max_vms: 2.5}\n", "whole number"},
		"size cpu float":    {"sizes: {big: {cpu: 2.5}}\n", "whole number"},
		"size image nonstr": {"sizes: {big: {image: [linux-x64]}}\n", "must be a string"},
	} {
		t.Run("server/"+name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadServer(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
		})
	}
}

func TestListenAndOriginValidation(t *testing.T) {
	// Main, UI, metrics, and peer listeners.
	for name, tt := range map[string]struct{ yaml, want string }{
		"listen no port":      {"listen: 0.0.0.0\n", "listen"},
		"listen empty port":   {"listen: '0.0.0.0:'\n", "listen"},
		"listen bare colon":   {"listen: ':'\n", "listen"},
		"listen port range":   {"listen: ':70000'\n", "listen"},
		"listen leading zero": {"listen: ':07443'\n", "listen"},
		"listen named port":   {"listen: ':https'\n", "listen"},
		"ui listen no port":   {"ui: {listen: 127.0.0.1}\n", "ui.listen"},
		"metrics empty port":  {"metrics: {listen: '127.0.0.1:'}\n", "metrics.listen"},
		"metrics port range":  {"metrics: {listen: ':65536'}\n", "metrics.listen"},
	} {
		t.Run("listen/"+name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadServer(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
		})
	}

	// Ephemeral port 0 is allowed (used in tests).
	if err := (&Server{DataDir: t.TempDir(), Listen: "127.0.0.1:0", UI: UI{Listen: "off"}}).Finish(); err != nil {
		t.Errorf("listen 127.0.0.1:0 rejected: %v", err)
	}

	// Strict origin checks on server urls, ui.url, github.url, and auth.oidc.issuer.
	for name, tt := range map[string]struct{ yaml, want string }{
		"urls query":          {"urls: ['https://runherd.example.com:7443?a=1']\n", "urls[0]"},
		"urls empty query":    {"urls: ['https://runherd.example.com:7443?']\n", "urls[0]"},
		"urls fragment":       {"urls: ['https://runherd.example.com:7443#f']\n", "urls[0]"},
		"urls bare hash":      {"urls: ['https://runherd.example.com:7443#']\n", "urls[0]"},
		"urls userinfo":       {"urls: ['https://u:p@runherd.example.com:7443']\n", "urls[0]"},
		"urls double slash":   {"urls: ['https://runherd.example.com:7443//']\n", "urls[0]"},
		"urls port zero":      {"urls: ['https://runherd.example.com:0']\n", "urls[0]"},
		"ui query":            {"ui: {url: 'https://ci.example.com?a=1'}\n", "ui.url"},
		"ui fragment":         {"ui: {url: 'https://ci.example.com#x'}\n", "ui.url"},
		"ui bare hash":        {"ui: {url: 'https://ci.example.com#'}\n", "ui.url"},
		"ui userinfo":         {"ui: {url: 'https://u:p@ci.example.com'}\n", "ui.url"},
		"github query":        {"github: [{name: a, url: 'https://github.com?x=1'}]\n", "github[0].url"},
		"github fragment":     {"github: [{name: a, url: 'https://github.com#x'}]\n", "github[0].url"},
		"github double slash": {"github: [{name: a, url: 'https://github.com//'}]\n", "github[0].url"},
		"github userinfo":     {"github: [{name: a, url: 'https://u:p@github.com'}]\n", "github[0].url"},
		"oidc query":          {"auth: {oidc: {issuer: 'https://idp.example.com/realm?a=1', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		"oidc fragment":       {"auth: {oidc: {issuer: 'https://idp.example.com/realm#x', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		"oidc bare hash":      {"auth: {oidc: {issuer: 'https://idp.example.com/realm#', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		"oidc userinfo":       {"auth: {oidc: {issuer: 'https://u:p@idp.example.com/realm', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		"empty role group":    {"auth: {roles: [{role: viewer, groups: ['']}]}\n", "auth.roles[0].groups"},
		"blank role group":    {"auth: {roles: [{role: viewer, groups: ['  ']}]}\n", "auth.roles[0].groups"},
		"empty role user":     {"auth: {roles: [{role: viewer, users: ['']}]}\n", "auth.roles[0].users"},
		"empty cache group":   {"cache: {scope: group, groups: {'': ['org/*']}}\n", "cache.groups"},
		"empty cache pat":     {"cache: {scope: group, groups: {g: ['']}}\n", "cache.groups.g"},
		"db missing host":     {"database: 'postgres:///runherd'\n", "database"},
		"db bad port secret":  {"database: 'postgres://u:supersecret@db.internal:99999/runherd'\n", "database"},
		"db pw without db":    {"database_password_file: /etc/pw\n", "database_password_file"},
		"empty master cmd":    {"master_key: {command: ['']}\n", "master_key.command"},
		"empty sign cmd":      {"github: [{name: a, client_id: c, sign_command: ['']}]\n", "github[0].sign_command"},
		"bad server proxy":    {"proxy: 'ftp://proxy.internal:21'\n", "proxy"},
	} {
		t.Run("server/"+name, func(t *testing.T) {
			_, err := LoadServer(write(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadServer(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Errorf("error leaked secret: %v", err)
			}
		})
	}

	// Trailing slash is allowed and normalized on server URLs, UI URL, and GitHub URL.
	c, err := LoadServer(write(t, `
urls: ['https://runherd.example.com:7443/']
ui: {url: 'https://ci.example.com/'}
github: [{name: ghes, url: 'https://ghes.example.com/'}]
database: 'postgres://u@/runherd?host=/var/run/postgresql'
auth:
  oidc: {issuer: 'https://idp.example.com/realms/main', client_id: c}
  roles: [{role: viewer, groups: [eng]}]
`))
	if err != nil {
		t.Fatalf("valid server config rejected: %v", err)
	}
	if c.URLs[0] != "https://runherd.example.com:7443" || c.UI.URL != "https://ci.example.com" || c.GitHub[0].URL != "https://ghes.example.com" {
		t.Errorf("trailing slashes not normalized: urls=%v ui=%q github=%q", c.URLs, c.UI.URL, c.GitHub[0].URL)
	}

	// Agent peer listener, peer URL, and proxy validation.
	for name, tt := range map[string]struct{ yaml, want string }{
		"peer listen no port": {"peer: {listen: 0.0.0.0}\n", "peer.listen"},
		"peer listen range":   {"peer: {listen: ':99999'}\n", "peer.listen"},
		"peer url http":       {"peer: {url: 'http://peer.example:7444'}\n", "peer.url"},
		"peer url query":      {"peer: {url: 'https://peer.example:7444?a=1'}\n", "peer.url"},
		"peer url fragment":   {"peer: {url: 'https://peer.example:7444#x'}\n", "peer.url"},
		"peer url bare hash":  {"peer: {url: 'https://peer.example:7444#'}\n", "peer.url"},
		"peer url path":       {"peer: {url: 'https://peer.example:7444/p'}\n", "peer.url"},
		"peer url double":     {"peer: {url: 'https://peer.example:7444//'}\n", "peer.url"},
		"peer url userinfo":   {"peer: {url: 'https://u:p@peer.example:7444'}\n", "peer.url"},
		"agent proxy bad":     {"proxy: 'ftp://u:supersecret@proxy:21'\n", "proxy"},
	} {
		t.Run("agent/"+name, func(t *testing.T) {
			_, err := LoadAgent(write(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadAgent(%q) error = %v, want %q", tt.yaml, err, tt.want)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Errorf("error leaked secret: %v", err)
			}
		})
	}
	a, err := LoadAgent(write(t, "peer: {url: 'https://peer.example:7444/'}\nproxy: 'socks5://proxy.example:1080'\n"))
	if err != nil {
		t.Fatalf("valid agent config rejected: %v", err)
	}
	if a.Peer.URL != "https://peer.example:7444" {
		t.Errorf("peer.url = %q, want trimmed", a.Peer.URL)
	}
}

func TestEmptySizesAndWriteEventsPreserved(t *testing.T) {
	c, err := LoadServer(write(t, "sizes: {}\ncache: {write_events: []}\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(c.Sizes) != 0 || len(c.Cache.WriteEvents) != 0 {
		t.Fatalf("expected explicit empties, got sizes=%d write_events=%v", len(c.Sizes), c.Cache.WriteEvents)
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var round Server
	if err := decode(data, &round); err != nil {
		t.Fatalf("decode marshaled server: %v", err)
	}
	if round.Sizes == nil || len(round.Sizes) != 0 {
		t.Errorf("sizes lost on marshal round-trip: %#v", round.Sizes)
	}
	if round.Cache.WriteEvents == nil || len(round.Cache.WriteEvents) != 0 {
		t.Errorf("cache.write_events lost on marshal round-trip: %#v", round.Cache.WriteEvents)
	}
	if err := round.Finish(); err != nil {
		t.Fatal(err)
	}
	if len(round.Sizes) != 0 || len(round.Cache.WriteEvents) != 0 {
		t.Errorf("explicit empties replaced with defaults after round-trip: sizes=%d write_events=%v", len(round.Sizes), round.Cache.WriteEvents)
	}
}

func TestOriginValidationRedactsSecrets(t *testing.T) {
	const secret = "super-secret-value-99"
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"urls userinfo", "urls: ['https://u:" + secret + "@runherd.example.com:7443']\n", "urls[0]"},
		{"urls query", "urls: ['https://runherd.example.com:7443?token=" + secret + "']\n", "urls[0]"},
		{"urls fragment", "urls: ['https://runherd.example.com:7443#" + secret + "']\n", "urls[0]"},
		{"urls unparseable", "urls: ['https://u:" + secret + "%zz@runherd.example.com']\n", "urls[0]"},
		{"ui userinfo", "ui: {url: 'https://u:" + secret + "@ci.example.com'}\n", "ui.url"},
		{"ui query", "ui: {url: 'https://ci.example.com?api_key=" + secret + "'}\n", "ui.url"},
		{"github userinfo", "github: [{name: a, url: 'https://u:" + secret + "@github.example.com'}]\n", "github[0].url"},
		{"github query", "github: [{name: a, url: 'https://github.example.com?t=" + secret + "'}]\n", "github[0].url"},
		{"oidc issuer userinfo", "auth: {oidc: {issuer: 'https://u:" + secret + "@idp.example.com/realm', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		{"oidc issuer query", "auth: {oidc: {issuer: 'https://idp.example.com/realm?k=" + secret + "', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		{"oidc issuer fragment", "auth: {oidc: {issuer: 'https://idp.example.com/realm#" + secret + "', client_id: c}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.issuer"},
		{"jwks origin userinfo", "auth: {oidc: {issuer: 'https://idp.example.com', client_id: c, trusted_jwks_origins: ['https://u:" + secret + "@keys.example.com']}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.trusted_jwks_origins[0]"},
		{"jwks origin query", "auth: {oidc: {issuer: 'https://idp.example.com', client_id: c, trusted_jwks_origins: ['https://keys.example.com?key=" + secret + "']}, roles: [{role: viewer, groups: [g]}]}\n", "auth.oidc.trusted_jwks_origins[0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadServer(write(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadServer() error = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}

	// Control: clean invalid URL without credentials still reports its visible address.
	if _, err := LoadServer(write(t, "github: [{name: a, url: 'https://github.com/me'}]\n")); err == nil || !strings.Contains(err.Error(), "https://github.com/me") {
		t.Errorf("clean invalid URL missing from error: %v", err)
	}
	if _, err := LoadServer(write(t, "urls: ['https://u:"+secret+"@runherd.example.com']\n")); err == nil || !strings.Contains(err.Error(), "redacted@runherd.example.com") {
		t.Errorf("expected redacted marker with host, got: %v", err)
	}
}
