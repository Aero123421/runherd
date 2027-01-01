package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

// Server is server.yaml.
type Server struct {
	DataDir string `yaml:"data_dir,omitempty"`
	// Listen serves machines, the CLI and the GitLab plugin, always over TLS.
	Listen string `yaml:"listen,omitempty"`
	// URLs are how machines reach this server, best first. With several servers
	// on one PostgreSQL database, list all of them.
	URLs []string `yaml:"urls,omitempty"`
	// Database is empty for SQLite in DataDir, or a postgres:// address.
	Database string `yaml:"database,omitempty"`
	// DatabasePasswordFile keeps the password out of Database.
	DatabasePasswordFile string `yaml:"database_password_file,omitempty"`
	// MasterKey encrypts the secrets in the database. Default: a file in
	// DataDir, made on first start.
	MasterKey KeySource `yaml:"master_key,omitempty"`
	// RevokedAgents lists exact enrollment IDs (agt-...) from prior
	// machine.remove audit records. On normal leadership startup, matching
	// machines are removed before serving or scheduling, so restoring an older
	// database snapshot does not reinstate them.
	RevokedAgents []string `yaml:"revoked_agents,omitempty"`

	UI      UI               `yaml:"ui,omitempty"`
	GitHub  []GitHub         `yaml:"github,omitempty"`
	GitLab  GitLab           `yaml:"gitlab,omitempty"`
	Sizes   map[string]Size  `yaml:"sizes"`
	Warm    map[string]Warm  `yaml:"warm,omitempty"`
	Images  map[string]Image `yaml:"images,omitempty"`
	Jobs    Jobs             `yaml:"jobs,omitempty"`
	Network ServerNetwork    `yaml:"network,omitempty"`
	Cache   Cache            `yaml:"cache,omitempty"`
	Pricing Pricing          `yaml:"pricing,omitempty"`
	Auth    Auth             `yaml:"auth,omitempty"`
	Audit   Audit            `yaml:"audit,omitempty"`
	Metrics Metrics          `yaml:"metrics,omitempty"`
	// Proxy and CAFile apply to every connection the server opens to the outside.
	Proxy  string `yaml:"proxy,omitempty"`
	CAFile string `yaml:"ca_file,omitempty"`
	Log    Log    `yaml:"log,omitempty"`
}

// Files lists what the server reads besides its settings.
func (c Server) Files() []string {
	files := []string{c.DatabasePasswordFile, c.MasterKey.File, c.UI.Cert, c.UI.Key, c.CAFile}
	for _, g := range c.GitHub {
		files = append(files, g.PrivateKeyFile)
	}
	if c.Auth.OIDC != nil {
		files = append(files, c.Auth.OIDC.ClientSecretFile)
	}
	return slices.DeleteFunc(files, func(f string) bool { return f == "" })
}

// KeySource is a file, or a command that prints the key.
type KeySource struct {
	File    string   `yaml:"file,omitempty"`
	Command []string `yaml:"command,omitempty"`
}

// UI is the web interface. It has its own listener, so that it can stay on this
// machine while the rest is reachable.
type UI struct {
	Listen string   `yaml:"listen,omitempty"` // "off" disables it
	URL    string   `yaml:"url,omitempty"`    // how browsers reach it
	URLs   []string `yaml:"urls,omitempty"`   // optional allowlisted peer UI origins for standby links
	Cert   string   `yaml:"cert,omitempty"`
	Key    string   `yaml:"key,omitempty"`
}

// GitHub is one GitHub App. Every account it is installed on becomes a target.
// An App that was connected with `runherd github connect` needs no entry; one
// with its name and without a client ID sets its policy.
type GitHub struct {
	Name           string `yaml:"name"`
	URL            string `yaml:"url,omitempty"` // https://github.com or a GHES address
	ClientID       string `yaml:"client_id,omitempty"`
	PrivateKeyFile string `yaml:"private_key_file,omitempty"`
	// SignCommand signs instead of a key file, for keys in a KMS or HSM. It gets
	// the bytes to sign on standard input and prints the RS256 signature in
	// base64.
	SignCommand []string `yaml:"sign_command,omitempty"`
	Policy      `yaml:",inline"`
}

// Policy narrows what a GitHub App may do here.
type Policy struct {
	// Only and Except pick accounts (my-org) or repositories (me/site).
	Only   []string `yaml:"only,omitempty"`
	Except []string `yaml:"except,omitempty"`
	// Labels limits which sizes are offered. Default: every size that at least
	// one machine can run.
	Labels []string `yaml:"labels,omitempty"`
	// RunnerGroup restricts which repositories of an organization may use these
	// runners, on GitHub's side.
	RunnerGroup string `yaml:"runner_group,omitempty"`
	// MinJobs gives the App's queued jobs priority while it has fewer placed
	// VMs than this floor across its scale sets. It neither reserves
	// unavailable capacity nor preempts running jobs.
	MinJobs int `yaml:"min_jobs,omitempty"`
	// MaxJobs bounds how many jobs run at once.
	MaxJobs int `yaml:"max_jobs,omitempty"`
	// Machines keeps the jobs on machines that have all these labels.
	Machines map[string]string `yaml:"machines,omitempty"`
	// AllowForks lets pull requests from forks run.
	AllowForks bool `yaml:"allow_forks,omitempty"`
}

// GitLab bounds what gitlab-runner may use.
type GitLab struct {
	// MinVMs gives queued GitLab VMs priority while GitLab has fewer placed VMs
	// than this floor across its groups. It neither reserves unavailable
	// capacity nor preempts running jobs.
	MinVMs   int               `yaml:"min_vms,omitempty"`
	MaxVMs   int               `yaml:"max_vms,omitempty"`
	Machines map[string]string `yaml:"machines,omitempty"`
}

// Size is a VM shape. Its name is what people write after runs-on.
type Size struct {
	OS         api.OS            `yaml:"os,omitempty"`
	Arch       api.Arch          `yaml:"arch,omitempty"`
	CPU        int               `yaml:"cpu,omitempty"`
	CPUReserve float64           `yaml:"cpu_reserve,omitempty"`
	Memory     Bytes             `yaml:"memory,omitempty"`
	Disk       Bytes             `yaml:"disk,omitempty"`
	Image      string            `yaml:"image,omitempty"`
	Machines   map[string]string `yaml:"machines,omitempty"`
	GPU        GPUSize           `yaml:"gpu,omitempty"`
}

// GPUSize asks for dedicated pass-through GPU devices on a Linux VM.
type GPUSize struct {
	Class string `yaml:"class,omitempty"`
	Count int    `yaml:"count,omitempty"`
}

// Platform is what the size runs.
func (s Size) Platform() api.Platform { return api.Platform{OS: s.OS, Arch: s.Arch} }

// ReserveMilli returns CPUReserve in millicores (1000 = 1 real core), rounded up
// to avoid under-reserving, or 0 when unset (legacy ratio-based accounting).
func (s Size) ReserveMilli() int {
	if s.CPUReserve <= 0 || math.IsNaN(s.CPUReserve) || math.IsInf(s.CPUReserve, 0) {
		return 0
	}
	return int(math.Ceil(s.CPUReserve*1000 - 1e-9))
}

// Resources is what a VM of the size gets.
func (s Size) Resources() api.Resources {
	return api.Resources{
		CPU:             s.CPU,
		CPUReserveMilli: s.ReserveMilli(),
		MemoryMiB:       s.Memory.MiB(),
		DiskGiB:         s.Disk.GiB(),
	}
}

// MergeLabels combines two machine label maps with AND semantics. It returns an
// error if both maps set the same key to different values.
func MergeLabels(a, b map[string]string) (map[string]string, error) {
	if len(a) == 0 && len(b) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(a)+len(b))
	maps.Copy(out, a)
	for k, v := range b {
		if prev, ok := out[k]; ok && prev != v {
			return nil, fmt.Errorf("machine label %s conflicts (%q vs %q)", k, prev, v)
		}
		out[k] = v
	}
	return out, nil
}

// GPURequest is the GPU requirement of the size.
func (s Size) GPURequest() api.GPURequest {
	if s.GPU.Count == 0 {
		return api.GPURequest{}
	}
	return api.GPURequest{Class: s.GPU.Class, Count: s.GPU.Count}
}

// Warm keeps booted VMs waiting, so that jobs start at once.
type Warm struct {
	Count       int               `yaml:"count"`
	Max         int               `yaml:"max,omitempty"`
	IdleTimeout Duration          `yaml:"idle_timeout,omitempty"`
	Hours       Hours             `yaml:"hours,omitempty"`
	Machines    map[string]string `yaml:"machines,omitempty"`
}

// Adaptive reports whether w scales between Count and Max using recent demand.
func (w Warm) Adaptive() bool {
	return w.Max > w.Count && w.IdleTimeout > 0
}

// Image is what a VM boots.
type Image struct {
	OS   api.OS   `yaml:"os,omitempty"`
	Arch api.Arch `yaml:"arch,omitempty"`
	// Source is the cloud image to build from (Linux) or a registry reference
	// (macOS). Windows images have no source: import one with
	// `runherd image import`.
	Source string `yaml:"source,omitempty"`
	// Provision is a script that runs as root at the end of a build.
	Provision string `yaml:"provision,omitempty"`
	// Rebuild is how old an image may get. GitHub gives no jobs to runners that lag
	// too far behind, so keep this well under a month.
	Rebuild Duration `yaml:"rebuild,omitempty"`
	// Builders are labels that a machine needs to build or import this image.
	// All other machines run what it makes. Default: any machine can.
	Builders map[string]string `yaml:"builders,omitempty"`
}

// Jobs bounds every job.
type Jobs struct {
	MaxDuration Duration `yaml:"max_duration,omitempty"`
	BootTimeout Duration `yaml:"boot_timeout,omitempty"`
}

// ServerNetwork is what guests may reach apart from the internet.
type ServerNetwork struct {
	AllowPrivate []Network `yaml:"allow_private,omitempty"`
	// Block is what jobs cannot reach although it has public addresses.
	Block []Network `yaml:"block,omitempty"`
	// Proxy is how guests reach the internet, where they need one. Jobs can read
	// it. NoProxy lists names that they reach without it.
	Proxy   string   `yaml:"proxy,omitempty"`
	NoProxy []string `yaml:"no_proxy,omitempty"`
	// AllowProxy permits guests to reach only the TCP port of an IPv4 literal
	// Proxy without adding its host to allow_private.
	AllowProxy bool `yaml:"allow_proxy,omitempty"`
}

func parseProxyURL(raw string) (*url.URL, error) {
	if raw != strings.TrimSpace(raw) {
		return nil, errors.New("must look like http://proxy.example.com:3128")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" || u.Host == "" || (strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":")) {
		return nil, errors.New("must look like http://proxy.example.com:3128")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("must look like http://proxy.example.com:3128")
	}
	if _, err := proxyPort(u); err != nil {
		return nil, err
	}
	return u, nil
}

func validateOutboundProxy(field, raw string) error {
	if raw != strings.TrimSpace(raw) {
		return fmt.Errorf("%s: must look like http://proxy.example.com:3128", field)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || u.Host == "" || (strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":")) {
		return fmt.Errorf("%s: must look like http://proxy.example.com:3128", field)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("%s: must use http://, https://, socks5:// or socks5h://", field)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%s: must not have a query or fragment", field)
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		if _, err := parsePort(u.Port(), strings.HasSuffix(u.Host, ":"), false); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

func parseOriginURL(raw string, allowHTTP bool) (*url.URL, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return nil, errors.New("must not be empty or have surrounding space")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("is not a valid URL")
	}
	if strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":") {
		return nil, errors.New("is not a valid URL")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		if allowHTTP {
			return nil, errors.New("must use http:// or https://")
		}
		return nil, errors.New("must use https://")
	}
	if u.Path != "" && u.Path != "/" {
		return nil, errors.New("without a path")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("must not have a query or fragment")
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		if _, err := parsePort(u.Port(), strings.HasSuffix(u.Host, ":"), false); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func validateListen(field, addr string) error {
	if addr == "" || addr != strings.TrimSpace(addr) {
		return fmt.Errorf("%s: must be host:port", field)
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if _, err := parsePort(port, port == "", true); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

func parsePort(portStr string, empty, allowZero bool) (uint16, error) {
	if empty {
		return 0, errors.New("has an empty port")
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || (!allowZero && p == 0) || strconv.FormatUint(p, 10) != portStr {
		if allowZero {
			return 0, errors.New("must use a TCP port between 0 and 65535")
		}
		return 0, errors.New("must use a TCP port between 1 and 65535")
	}
	return uint16(p), nil
}

func proxyPort(u *url.URL) (uint16, error) {
	if strings.HasSuffix(u.Host, ":") {
		return 0, errors.New("has an empty port")
	}
	portStr := u.Port()
	if portStr == "" {
		if u.Scheme == "https" {
			return 443, nil
		}
		return 80, nil
	}
	return parsePort(portStr, false, false)
}

func parseProxyEndpoint(raw string) (netip.AddrPort, error) {
	u, err := parseProxyURL(raw)
	if err != nil {
		return netip.AddrPort{}, err
	}
	port, err := proxyPort(u)
	if err != nil {
		return netip.AddrPort{}, err
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return netip.AddrPort{}, errors.New("must use an IPv4 address, not a hostname")
	}
	if !vm.ProxyAddress(addr) {
		return netip.AddrPort{}, fmt.Errorf("%s cannot be allowed with network.allow_proxy", addr)
	}
	return netip.AddrPortFrom(addr, port), nil
}

// GuestProxy returns what guests have to know about the proxy, or nil.
func (n ServerNetwork) GuestProxy() *api.Proxy {
	if n.Proxy == "" {
		return nil
	}
	p := &api.Proxy{URL: n.Proxy, Direct: slices.Clone(n.NoProxy)}
	for _, a := range n.AllowPrivate {
		p.Direct = append(p.Direct, a.String())
	}
	return p
}

// Reach returns where guests may go.
func (n ServerNetwork) Reach() api.Reach {
	ipv4 := func(list []Network) (out []netip.Prefix) {
		for _, p := range list {
			if p.Addr().Is4() {
				out = append(out, p.Prefix)
			}
		}
		slices.SortFunc(out, netip.Prefix.Compare)
		return slices.Compact(out)
	}
	reach := api.Reach{Allow: ipv4(n.AllowPrivate), Block: ipv4(n.Block)}
	if n.AllowProxy && n.Proxy != "" {
		if ap, err := parseProxyEndpoint(n.Proxy); err == nil {
			alone := netip.PrefixFrom(ap.Addr(), ap.Addr().BitLen())
			if !vm.Within(alone, reach.Block) {
				reach.AllowProxy = &ap
			}
		}
	}
	return reach
}

// Cache is the policy for cached data. Repositories cannot change it.
type Cache struct {
	Disabled bool `yaml:"disabled,omitempty"`
	// Scope is how far a cache can be read: repository, group or organization.
	// Whatever the scope, a job only ever writes to its own repository's cache,
	// and others only read what the default branch wrote.
	Scope  string              `yaml:"scope,omitempty"`
	Groups map[string][]string `yaml:"groups,omitempty"`
	// Retention drops entries nobody used for this long.
	Retention      Duration `yaml:"retention,omitempty"`
	MaxSizePerRepo Bytes    `yaml:"max_size_per_repo,omitempty"`
	MaxEntrySize   Bytes    `yaml:"max_entry_size,omitempty"`
	// WriteEvents are the events whose jobs may write to a branch's cache. Pull
	// requests always write to a cache of their own that no branch reads.
	WriteEvents []string `yaml:"write_events"`
}

// Auth decides who may use the web interface and the API.
type Auth struct {
	OIDC           *OIDC      `yaml:"oidc,omitempty"`
	Roles          []RoleRule `yaml:"roles,omitempty"`
	Session        Duration   `yaml:"session,omitempty"`
	TrustedProxies []Network  `yaml:"trusted_proxies,omitempty"`
}

// OIDC is the company's sign-in service.
type OIDC struct {
	Issuer             string   `yaml:"issuer"`
	ClientID           string   `yaml:"client_id"`
	ClientSecretFile   string   `yaml:"client_secret_file,omitempty"`
	GroupsClaim        string   `yaml:"groups_claim,omitempty"`
	Scopes             []string `yaml:"scopes,omitempty"`
	TrustedJWKSOrigins []string `yaml:"trusted_jwks_origins,omitempty"`
	RevalidateEvery    Duration `yaml:"revalidate_every,omitempty"`
}

// RoleRule gives a role to users or groups. The highest matching role wins.
type RoleRule struct {
	Role    api.Role `yaml:"role"`
	Users   []string `yaml:"users,omitempty"`  // e-mail addresses
	Groups  []string `yaml:"groups,omitempty"` // as in the groups claim
	Targets []string `yaml:"targets,omitempty"`
}

// Audit keeps a record of everything people do.
type Audit struct {
	Retention Duration `yaml:"retention,omitempty"`
	// File gets a copy of every event as JSON lines, for a log collector. It begins
	// with the first event after it was set.
	File string `yaml:"file,omitempty"`
}

// Metrics serves Prometheus at /metrics. There is no sign-in, and the numbers name
// accounts, machines and sizes, so only Prometheus should reach the address.
type Metrics struct {
	Listen string `yaml:"listen,omitempty"` // default: off
}

// DefaultSizes are offered when the file does not say otherwise. The small ones fit
// on a computer with 8 GB of memory.
func DefaultSizes() map[string]Size {
	linux := func(arch api.Arch, cpu int, mem Bytes) Size {
		return Size{OS: api.Linux, Arch: arch, CPU: cpu, Memory: mem, Disk: 64 * GiB}
	}
	return map[string]Size{
		"runherd-linux":             linux(api.X64, 4, 8*GiB),
		"runherd-linux-small":       linux(api.X64, 2, 4*GiB),
		"runherd-linux-medium":      linux(api.X64, 4, 16*GiB),
		"runherd-linux-large":       linux(api.X64, 8, 32*GiB),
		"runherd-linux-arm64":       linux(api.ARM64, 4, 8*GiB),
		"runherd-linux-arm64-small": linux(api.ARM64, 2, 4*GiB),
		"runherd-macos":             {OS: api.MacOS, Arch: api.ARM64, CPU: 4, Memory: 8 * GiB, Disk: 100 * GiB},
		"runherd-macos-small":       {OS: api.MacOS, Arch: api.ARM64, CPU: 2, Memory: 4 * GiB, Disk: 100 * GiB},
		"runherd-windows":           {OS: api.Windows, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 100 * GiB},
	}
}

// DefaultImages are the images the default sizes use.
func DefaultImages() map[string]Image {
	const ubuntu = "https://cloud-images.ubuntu.com/minimal/releases/noble/release/ubuntu-24.04-minimal-cloudimg-"
	return map[string]Image{
		"linux-x64":   {OS: api.Linux, Arch: api.X64, Source: ubuntu + "amd64.img"},
		"linux-arm64": {OS: api.Linux, Arch: api.ARM64, Source: ubuntu + "arm64.img"},
		"macos-arm64": {OS: api.MacOS, Arch: api.ARM64, Source: "ghcr.io/cirruslabs/macos-tahoe-base:latest"},
		"windows-x64": {OS: api.Windows, Arch: api.X64},
	}
}

// DefaultWriteEvents are events that only people with write access can cause,
// and that run code from the branch itself. pull_request_target, issue_comment
// and workflow_run are left out on purpose: they run in the default branch's
// name but often handle a stranger's code.
var DefaultWriteEvents = []string{"push", "schedule", "workflow_dispatch", "repository_dispatch", "release", "merge_group", "delete", "create"}

// LoadServer reads path. A missing file is fine when it is the default one:
// everything has a default.
func LoadServer(path string) (Server, error) {
	var c Server
	err := load(path, &c)
	if errors.Is(err, os.ErrNotExist) && path == DefaultFile("server") {
		err = nil
	}
	if err != nil {
		return c, err
	}
	if err := c.Finish(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Finish fills in defaults and checks the result.
func (c *Server) Finish() error {
	if c.DataDir == "" {
		c.DataDir = DefaultDir("server")
	}
	// Backup, permissions and the server must use the same directory that
	// filepath.Join uses for the database and the default master key.
	c.DataDir = filepath.Clean(c.DataDir)
	if c.Listen == "" {
		c.Listen = ":7443"
	}
	if c.MasterKey.File == "" && len(c.MasterKey.Command) == 0 {
		c.MasterKey.File = filepath.Join(c.DataDir, "master.key")
	}
	if c.UI.Listen == "" {
		c.UI.Listen = "127.0.0.1:7480"
	}
	if c.UI.URL == "" && c.UI.Listen != "off" {
		if _, port, err := net.SplitHostPort(c.UI.Listen); err == nil && port != "" {
			c.UI.URL = "http://localhost:" + port
			if c.UI.Cert != "" {
				c.UI.URL = "https://localhost:" + port
			}
		}
	}
	for i := range c.GitHub {
		g := &c.GitHub[i]
		if g.URL == "" {
			g.URL = "https://github.com"
		}
		if g.RunnerGroup == "" {
			g.RunnerGroup = "default"
		}
	}
	if c.Sizes == nil {
		c.Sizes = DefaultSizes()
	}
	for name, s := range c.Sizes {
		c.Sizes[name] = s.withDefaults()
	}
	// An image with a name of its own starts from the built-in one for its
	// platform.
	images := DefaultImages()
	for name, img := range c.Images {
		base, ok := images[name]
		if !ok {
			img.OS, img.Arch = platform(img.OS, img.Arch)
			base = DefaultImages()[string(img.OS)+"-"+string(img.Arch)]
		}
		images[name] = img.over(base)
	}
	for name, img := range images {
		if img.Rebuild == 0 {
			img.Rebuild = Duration(7 * Day)
		}
		images[name] = img
	}
	c.Images = images
	if c.Jobs.MaxDuration == 0 {
		c.Jobs.MaxDuration = Duration(6 * 3600 * 1e9)
	}
	if c.Jobs.BootTimeout == 0 {
		c.Jobs.BootTimeout = Duration(5 * 60 * 1e9)
	}
	if c.Cache.Scope == "" {
		c.Cache.Scope = "repository"
	}
	if c.Cache.Retention == 0 {
		c.Cache.Retention = Duration(14 * Day)
	}
	if c.Cache.MaxSizePerRepo == 0 {
		c.Cache.MaxSizePerRepo = 50 * GiB
	}
	if c.Cache.MaxEntrySize == 0 {
		c.Cache.MaxEntrySize = min(20*GiB, c.Cache.MaxSizePerRepo)
	}
	if c.Cache.WriteEvents == nil {
		c.Cache.WriteEvents = slices.Clone(DefaultWriteEvents)
	}
	if c.Auth.Session == 0 {
		c.Auth.Session = Duration(12 * 3600 * 1e9)
	}
	if o := c.Auth.OIDC; o != nil {
		if o.GroupsClaim == "" {
			o.GroupsClaim = "groups"
		}
		if o.Scopes == nil {
			o.Scopes = []string{"openid", "email", "profile"}
		}
		if o.RevalidateEvery == 0 {
			o.RevalidateEvery = Duration(15 * time.Minute)
		}
	}
	if c.Audit.Retention == 0 {
		c.Audit.Retention = Duration(400 * Day)
	}
	c.Log.setDefaults()
	if err := c.validate(); err != nil {
		return err
	}
	for i, u := range c.URLs {
		c.URLs[i] = strings.TrimRight(u, "/")
	}
	if c.UI.URL != "" {
		c.UI.URL = strings.TrimRight(c.UI.URL, "/")
	}
	for i, u := range c.UI.URLs {
		c.UI.URLs[i] = strings.TrimRight(u, "/")
	}
	for i := range c.GitHub {
		c.GitHub[i].URL = strings.TrimRight(c.GitHub[i].URL, "/")
	}
	return nil
}

func (s Size) withDefaults() Size {
	s.OS, s.Arch = platform(s.OS, s.Arch)
	if s.CPU == 0 {
		s.CPU = 4
	}
	if s.Memory == 0 {
		s.Memory = 8 * GiB
	}
	if s.Disk == 0 {
		s.Disk = 64 * GiB
		if s.OS != api.Linux {
			s.Disk = 100 * GiB
		}
	}
	if s.Image == "" {
		s.Image = string(s.OS) + "-" + string(s.Arch)
	}
	return s
}

// platform fills in what people leave out.
func platform(os api.OS, arch api.Arch) (api.OS, api.Arch) {
	os = cmp.Or(os, api.Linux)
	if arch == "" && os == api.MacOS {
		arch = api.ARM64
	}
	return os, cmp.Or(arch, api.X64)
}

func (i Image) over(base Image) Image {
	if i.OS != "" {
		base.OS = i.OS
	}
	if i.Arch != "" {
		base.Arch = i.Arch
	}
	if i.Source != "" {
		base.Source = i.Source
	}
	if i.Provision != "" {
		base.Provision = i.Provision
	}
	if i.Rebuild != 0 {
		base.Rebuild = i.Rebuild
	}
	base.Builders = i.Builders
	return base
}

// GitHub accepts a scale set name of up to 45 characters or so and shows it as
// the label; stay well inside and avoid characters that need quoting in YAML.
var labelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,38}[a-z0-9])?$`)

// reservedLabels would capture jobs meant for GitHub's own runners.
var reservedLabels = regexp.MustCompile(`^(ubuntu|windows|macos)-|^(self-hosted|linux|windows|macos|x64|arm64)$`)

// agentIDPattern matches exact enrollment IDs produced by id.New("agt").
var agentIDPattern = regexp.MustCompile(`^agt-[0-9abcdefghjkmnpqrstvwxyz]{16}$`)

// ValidateRevokedAgents checks all IDs before startup replays any removals.
func (c *Server) ValidateRevokedAgents() error {
	for i, agentID := range c.RevokedAgents {
		if !agentIDPattern.MatchString(agentID) {
			return fmt.Errorf("revoked_agents[%d]: %q must be an exact enrollment ID (agt- followed by 16 Crockford base32 characters)", i, agentID)
		}
	}
	return nil
}

// redactURL formats raw for validation errors without exposing userinfo, query
// parameters, or fragments.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return "[redacted]"
	}
	if u.User != nil {
		u.User = url.User("redacted")
	}
	if u.RawQuery != "" || u.ForceQuery {
		u.RawQuery = "redacted"
		u.ForceQuery = false
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func (c *Server) validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	errs = append(errs, c.Log.validate(), oneOf("cache.scope", c.Cache.Scope, "repository", "group", "organization"))
	if err := validateListen("listen", c.Listen); err != nil {
		errs = append(errs, err)
	}
	for i, u := range c.URLs {
		if _, err := parseOriginURL(u, false); err != nil {
			bad("urls[%d]: %q must look like https://runherd.example.com:7443 (%v)", i, redactURL(u), err)
		}
	}
	errs = append(errs, c.ValidateRevokedAgents())
	if c.Database != "" {
		if !strings.HasPrefix(c.Database, "postgres://") && !strings.HasPrefix(c.Database, "postgresql://") {
			bad("database: must be empty or start with postgres://")
		} else if u, err := url.Parse(c.Database); err != nil || u.Opaque != "" || u.Fragment != "" || strings.Contains(c.Database, "#") || ((u.Host == "" || u.Hostname() == "") && u.Query().Get("host") == "") {
			bad("database: must be empty or a valid postgres:// URL")
		} else if u.Host != "" && (u.Port() != "" || strings.HasSuffix(u.Host, ":")) {
			if _, err := parsePort(u.Port(), strings.HasSuffix(u.Host, ":"), false); err != nil {
				bad("database: %v", err)
			}
		}
	}
	if c.DatabasePasswordFile != "" && c.Database == "" {
		bad("database_password_file: requires database to be set")
	}
	if c.MasterKey.File != "" && len(c.MasterKey.Command) > 0 {
		bad("master_key: set file or command, not both")
	}
	if len(c.MasterKey.Command) > 0 && strings.TrimSpace(c.MasterKey.Command[0]) == "" {
		bad("master_key.command: first element must not be empty")
	}
	if c.Proxy != "" {
		if err := validateOutboundProxy("proxy", c.Proxy); err != nil {
			errs = append(errs, err)
		}
	}
	if c.UI.Listen != "off" {
		listenErr := validateListen("ui.listen", c.UI.Listen)
		if listenErr != nil {
			errs = append(errs, listenErr)
		}
		var u *url.URL
		if c.UI.URL != "" {
			var err error
			if u, err = parseOriginURL(c.UI.URL, true); err != nil {
				bad("ui.url: %q must look like https://ci.example.com, without a path (%v)", redactURL(c.UI.URL), err)
			} else if u.Scheme == "http" && !isLoopbackName(u.Hostname()) {
				bad("ui.url: use https for anything but localhost, sign-in cookies would travel in the clear")
			}
		} else if listenErr == nil {
			bad("ui.url: is required")
		}
		if (c.UI.Cert == "") != (c.UI.Key == "") {
			bad("ui: set both cert and key, or neither")
		}
		for i, raw := range c.UI.URLs {
			if _, err := parseOriginURL(raw, false); err != nil {
				bad("ui.urls[%d]: %q must look like https://runherd-1.example.com, without a path (%v)", i, redactURL(raw), err)
			}
		}
		if listenErr == nil {
			host, _, _ := net.SplitHostPort(c.UI.Listen)
			if !isLoopbackName(host) && c.UI.Cert == "" && u != nil && u.Scheme != "https" {
				bad("ui.listen: %s is reachable from other machines, set cert and key, or put a TLS proxy in front and set ui.url", c.UI.Listen)
			}
		}
	}
	names := map[string]bool{}
	for i, g := range c.GitHub {
		where := fmt.Sprintf("github[%d]", i)
		if strings.TrimSpace(g.Name) == "" || names[g.Name] {
			bad("%s.name: every entry needs its own name", where)
		}
		names[g.Name] = true
		if _, err := parseOriginURL(g.URL, false); err != nil {
			bad("%s.url: %q must be https://github.com or the address of your GitHub Enterprise Server; accounts go into `only` (%v)", where, redactURL(g.URL), err)
		}
		switch hasKey, hasCommand := g.PrivateKeyFile != "", len(g.SignCommand) > 0; {
		case hasKey && hasCommand, g.ClientID != "" && !hasKey && !hasCommand:
			bad("%s: set private_key_file or sign_command", where)
		case g.ClientID == "" && (hasKey || hasCommand):
			bad("%s.client_id: missing", where)
		case hasCommand && strings.TrimSpace(g.SignCommand[0]) == "":
			bad("%s.sign_command: first element must not be empty", where)
		}
		if g.MinJobs < 0 {
			bad("%s.min_jobs: must not be negative", where)
		}
		if g.MaxJobs < 0 {
			bad("%s.max_jobs: must not be negative", where)
		}
		if g.MaxJobs > 0 && g.MinJobs > g.MaxJobs {
			bad("%s.min_jobs: must not exceed max_jobs (%d)", where, g.MaxJobs)
		}
		for _, l := range g.Labels {
			if s, ok := c.Sizes[l]; !ok {
				bad("%s.labels: there is no size %q", where, l)
			} else if _, err := MergeLabels(g.Machines, s.Machines); err != nil {
				bad("%s.labels: size %q conflicts with %s.machines: %v", where, l, where, err)
			}
		}
		validateMachineLabels(where+".machines", g.Machines, bad)
	}
	if c.GitLab.MinVMs < 0 {
		bad("gitlab.min_vms: must not be negative")
	}
	if c.GitLab.MaxVMs < 0 {
		bad("gitlab.max_vms: must not be negative")
	}
	if c.GitLab.MaxVMs > 0 && c.GitLab.MinVMs > c.GitLab.MaxVMs {
		bad("gitlab.min_vms: must not exceed max_vms (%d)", c.GitLab.MaxVMs)
	}
	validateMachineLabels("gitlab.machines", c.GitLab.Machines, bad)
	for name, img := range c.Images {
		if !labelPattern.MatchString(name) {
			bad("images.%s: an image name may have up to 40 lower case letters, digits, dots, dashes and underscores", name)
		}
		if img.OS == api.Linux && !strings.HasPrefix(img.Source, "https://") {
			bad("images.%s.source: must start with https://", name)
		}
		if img.Rebuild <= 0 || img.Rebuild > maxDuration {
			bad("images.%s.rebuild: must be positive and at most 36500d", name)
		}
		validateMachineLabels("images."+name+".builders", img.Builders, bad)
	}
	if c.Jobs.MaxDuration < Duration(time.Second) || c.Jobs.MaxDuration > maxDuration {
		bad("jobs.max_duration: must be between 1s and 36500d")
	}
	if c.Jobs.BootTimeout < Duration(time.Second) || c.Jobs.BootTimeout > maxDuration {
		bad("jobs.boot_timeout: must be between 1s and 36500d")
	}
	for name, s := range c.Sizes {
		errs = append(errs, c.validateSize(name, s))
	}
	for name, w := range c.Warm {
		s, ok := c.Sizes[name]
		if !ok {
			bad("warm: there is no size %q", name)
		} else if s.GPU.Count > 0 {
			bad("warm.%s: GPU sizes cannot be kept warm", name)
		}
		if w.Count < 0 || w.Count > 100 {
			bad("warm.%s.count: must be between 0 and 100", name)
		}
		if w.Max < 0 || w.Max > 100 {
			bad("warm.%s.max: must be between 0 and 100", name)
		} else if w.Max > 0 && w.Max < w.Count {
			bad("warm.%s.max: must be at least count (%d)", name, w.Count)
		}
		if w.IdleTimeout < 0 {
			bad("warm.%s.idle_timeout: must not be negative", name)
		} else if w.IdleTimeout > maxDuration {
			bad("warm.%s.idle_timeout: must be at most 36500d", name)
		} else if w.IdleTimeout > 0 && w.Max == 0 {
			bad("warm.%s.idle_timeout: requires max to be set", name)
		} else if w.Max > w.Count && w.IdleTimeout == 0 {
			bad("warm.%s.idle_timeout: must be set when max exceeds count", name)
		}
		validateMachineLabels("warm."+name+".machines", w.Machines, bad)
		if ok {
			if _, err := MergeLabels(w.Machines, s.Machines); err != nil {
				bad("warm.%s.machines: conflicts with sizes.%s.machines: %v", name, name, err)
			}
		}
	}
	for i, p := range c.Network.AllowPrivate {
		if !p.IsValid() {
			bad("network.allow_private[%d]: is not an address or network", i)
		}
	}
	for i, p := range c.Network.Block {
		if !p.IsValid() {
			bad("network.block[%d]: is not an address or network", i)
		}
	}
	if c.Network.AllowProxy && c.Network.Proxy == "" {
		bad("network.allow_proxy: requires network.proxy to be set to an IPv4 address")
	}
	if c.Network.Proxy != "" {
		// The address may hold a password, so it is not repeated.
		u, err := parseProxyURL(c.Network.Proxy)
		if err != nil {
			bad("network.proxy: %v", err)
		} else if isLoopbackName(u.Hostname()) {
			bad("network.proxy: jobs cannot reach a proxy on the machine itself")
		} else if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
			alone, reach := netip.PrefixFrom(addr, addr.BitLen()), c.Network.Reach()
			if !addr.Is4() {
				bad("network.proxy: jobs only have IPv4, so give the proxy's IPv4 address or its name")
			} else if c.Network.AllowProxy {
				if !vm.ProxyAddress(addr) {
					bad("network.proxy: %s cannot be allowed with network.allow_proxy", addr)
				} else if vm.Within(alone, reach.Block) {
					bad("network.proxy: %s is blocked by network.block", addr)
				}
			} else if vm.Within(alone, slices.Concat(vm.Reserved, reach.Block)) && !vm.Within(alone, reach.Allow) {
				bad("network.proxy: jobs cannot reach %s, so name it in network.allow_private as well", addr)
			}
		} else if c.Network.AllowProxy {
			bad("network.allow_proxy: requires network.proxy to use an IPv4 address, not a hostname")
		}
	}
	for i, name := range c.Network.NoProxy {
		if name == "" || strings.ContainsAny(name, ", \t\n\"'") {
			bad("network.no_proxy[%d]: must be one name, such as .example.com", i)
		}
	}
	if c.Cache.Retention <= 0 || c.Cache.Retention > maxDuration {
		bad("cache.retention: must be positive and at most 36500d")
	}
	if c.Cache.MaxSizePerRepo < 0 {
		bad("cache.max_size_per_repo: must not be negative")
	}
	if c.Cache.MaxEntrySize < 0 {
		bad("cache.max_entry_size: must not be negative")
	}
	if c.Cache.Scope == "group" && len(c.Cache.Groups) == 0 {
		bad("cache.groups: scope group needs at least one group")
	}
	for name, patterns := range c.Cache.Groups {
		if strings.TrimSpace(name) == "" {
			bad("cache.groups: group name must not be empty")
		}
		for _, p := range patterns {
			if p == "" {
				bad("cache.groups.%s: pattern must not be empty", name)
			} else if _, err := path.Match(p, ""); err != nil {
				bad("cache.groups.%s: %q is not a valid pattern", name, p)
			}
		}
	}
	if c.Cache.MaxEntrySize > c.Cache.MaxSizePerRepo {
		bad("cache.max_entry_size: must not exceed max_size_per_repo")
	}
	if c.Audit.Retention <= 0 || c.Audit.Retention > maxDuration {
		bad("audit.retention: must be positive and at most 36500d")
	}
	if c.Auth.Session <= 0 || c.Auth.Session > maxDuration {
		bad("auth.session: must be positive and at most 36500d")
	}
	for i, p := range c.Auth.TrustedProxies {
		if !p.IsValid() {
			bad("auth.trusted_proxies[%d]: is not an address or network", i)
		}
	}
	for i, r := range c.Auth.Roles {
		if !r.Role.Valid() || r.Role == api.RoleGitLab {
			bad("auth.roles[%d].role: must be viewer, operator or admin", i)
		}
		if len(r.Users)+len(r.Groups) == 0 {
			bad("auth.roles[%d]: name at least one user or group", i)
		}
		if slices.ContainsFunc(r.Users, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			bad("auth.roles[%d].users: must not contain empty names", i)
		}
		if slices.ContainsFunc(r.Groups, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			bad("auth.roles[%d].groups: must not contain empty names", i)
		}
		if slices.ContainsFunc(r.Targets, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			bad("auth.roles[%d].targets: must not contain empty names", i)
		}
	}
	if o := c.Auth.OIDC; o != nil {
		if o.Issuer == "" || o.ClientID == "" {
			bad("auth.oidc: issuer and client_id are required")
		} else if o.Issuer != strings.TrimSpace(o.Issuer) {
			bad("auth.oidc.issuer: must not have surrounding space")
		} else if u, err := url.Parse(o.Issuer); err != nil || u.Scheme != "https" || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(o.Issuer, "#") || (strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":")) {
			bad("auth.oidc.issuer: %q must start with https:// and must not contain credentials, query or fragment", redactURL(o.Issuer))
		} else if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
			if _, err := parsePort(u.Port(), strings.HasSuffix(u.Host, ":"), false); err != nil {
				bad("auth.oidc.issuer: %v", err)
			}
		}
		for i, origin := range o.TrustedJWKSOrigins {
			if _, err := parseOriginURL(origin, false); err != nil {
				bad("auth.oidc.trusted_jwks_origins[%d]: %q must look like https://keys.example.com, without a path (%v)", i, redactURL(origin), err)
			}
		}
		if o.RevalidateEvery < 0 || o.RevalidateEvery > maxDuration {
			bad("auth.oidc.revalidate_every: must be positive and at most 36500d")
		}
		if len(c.Auth.Roles) == 0 {
			bad("auth.roles: without a rule, nobody who signs in may do anything")
		}
	}
	if l := c.Metrics.Listen; l != "" && l != "off" {
		if err := validateListen("metrics.listen", l); err != nil {
			errs = append(errs, err)
		}
	}
	c.validatePricing(bad)
	return errors.Join(errs...)
}

func (c *Server) validateSize(name string, s Size) error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("sizes.%s"+format, append([]any{name}, args...)...))
	}
	if !labelPattern.MatchString(name) {
		bad(": a size name may have up to 40 lower case letters, digits, dots, dashes and underscores")
	}
	if reservedLabels.MatchString(name) {
		bad(": this name belongs to GitHub's own runners")
	}
	errs = append(errs,
		oneOf("sizes."+name+".os", string(s.OS), string(api.Linux), string(api.MacOS), string(api.Windows)),
		oneOf("sizes."+name+".arch", string(s.Arch), string(api.X64), string(api.ARM64)))
	if s.CPU < 1 || s.CPU > 512 {
		bad(".cpu: must be between 1 and 512")
	}
	if s.CPUReserve != 0 {
		if math.IsNaN(s.CPUReserve) || math.IsInf(s.CPUReserve, 0) || s.CPUReserve < 0.25 || s.CPUReserve > float64(s.CPU) {
			bad(".cpu_reserve: must be a finite number between 0.25 and cpu (%d)", s.CPU)
		}
	}
	validateMachineLabels("sizes."+name+".machines", s.Machines, bad)
	if s.Memory < GiB || s.Disk < 10*GiB {
		bad(": needs at least 1GiB of memory and 10GiB of disk")
	}
	if img, ok := c.Images[s.Image]; !ok {
		bad(".image: there is no image %q", s.Image)
	} else if img.OS != s.OS || img.Arch != s.Arch {
		bad(".image: %s is for %s/%s", s.Image, img.OS, img.Arch)
	}
	if s.GPU.Count < 0 {
		bad(".gpu.count: must not be negative")
	} else if s.GPU.Count > 1 {
		bad(".gpu.count: only 0 or 1 GPU per VM is supported")
	}
	if s.GPU.Class != "" {
		if s.GPU.Count == 0 {
			bad(".gpu.class: requires gpu.count to be set")
		}
		if !labelPattern.MatchString(s.GPU.Class) {
			bad(".gpu.class: must have 1 to 40 lower case letters, digits, dots, dashes and underscores")
		}
	}
	if s.GPU.Count > 0 && s.OS != api.Linux {
		bad(".gpu: GPU passthrough is only supported for Linux VMs")
	}
	return errors.Join(errs...)
}

func validateMachineLabels(field string, labels map[string]string, bad func(string, ...any)) {
	for k, v := range labels {
		if k == "" {
			bad("%s: label key must not be empty", field)
		} else if v == "" {
			bad("%s.%s: label value must not be empty", field, k)
		}
	}
}

func isLoopbackName(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback()
}
