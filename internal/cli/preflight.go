package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/service"
)

type checkStatus string

const (
	statusOK   checkStatus = "ok"
	statusWarn checkStatus = "warn"
	statusFail checkStatus = "fail"
	statusSkip checkStatus = "skip"
)

type preflightCheck struct {
	Section string      `json:"section"`
	Check   string      `json:"check"`
	Status  checkStatus `json:"status"`
	OK      bool        `json:"ok"`
	Detail  string      `json:"detail,omitempty"`
	Problem string      `json:"problem,omitempty"`
	Hint    string      `json:"hint,omitempty"`
}

type preflightReport struct {
	Mode     string           `json:"mode"`
	OK       bool             `json:"ok"`
	Server   bool             `json:"server"`
	Agent    bool             `json:"agent"`
	Checks   []preflightCheck `json:"checks"`
	Problems int              `json:"problems"`
	Warnings int              `json:"warnings"`
	Platform string           `json:"platform,omitempty"`
	Distro   string           `json:"distro,omitempty"`
	CPUs     int              `json:"cpus,omitempty"`
	Memory   int64            `json:"memory_mib,omitempty"`
	DiskFree int64            `json:"disk_free_bytes,omitempty"`
	Fit      []api.Size       `json:"fit,omitempty"`
	Others   []api.Size       `json:"others,omitempty"`
}

func (r *preflightReport) add(c preflightCheck) {
	c.OK = c.Status != statusFail
	r.Checks = append(r.Checks, c)
	switch c.Status {
	case statusFail:
		r.OK = false
		r.Problems++
	case statusWarn:
		r.Warnings++
	}
}

type preflightDeps struct {
	goos             string
	arch             api.Arch
	distro           string
	distroID         string
	distroLike       string
	serverConfigFile string
	agentConfigFile  string
	loadServer       func(string) (config.Server, error)
	previewAgent     func(string) (config.Agent, bool, error)
	checkServicePath func(string, config.Agent) error
	checkPrivilege   func(context.Context, string) []preflightCheck
	checkVirt        func(context.Context, config.Agent, preflightEnv) ([]preflightCheck, []api.Platform)
	readHost         func() (hostinfo.Info, error)
	space            func(string) (hostinfo.Disk, error)
	defaultSizes     func() []api.Size
}

type preflightEnv struct {
	goos       string
	arch       api.Arch
	distroID   string
	distroLike string
	distroName string
}

func currentPreflightEnv() preflightEnv {
	id, like, pretty := readLinuxDistro()
	return preflightEnv{
		goos:       runtime.GOOS,
		arch:       api.HostPlatform().Arch,
		distroID:   id,
		distroLike: like,
		distroName: pretty,
	}
}

func (c *cli) defaultPreflightDeps(s *share) preflightDeps {
	id, like, pretty := readLinuxDistro()
	return preflightDeps{
		goos:             runtime.GOOS,
		arch:             api.HostPlatform().Arch,
		distro:           pretty,
		distroID:         id,
		distroLike:       like,
		serverConfigFile: config.DefaultFile(string(service.Server)),
		agentConfigFile:  config.DefaultFile(string(service.Agent)),
		loadServer:       config.LoadServer,
		previewAgent:     s.previewConfig,
		checkServicePath: func(file string, cfg config.Agent) error {
			if runtime.GOOS == "linux" {
				return preflightLinuxAgentService(file, cfg)
			}
			return nil
		},
		checkPrivilege: checkPreflightPrivilege,
		checkVirt:      checkPreflightVirt,
		readHost:       hostinfo.Read,
		space:          hostinfo.Space,
		defaultSizes:   preflightDefaultSizes,
	}
}

// previewConfig computes the effective agent configuration from flags and/or
// agent.yaml without creating or modifying any files.
func (s *share) previewConfig(file string) (config.Agent, bool, error) {
	if *s == (share{}) {
		cfg, err := config.LoadAgent(file)
		if err != nil {
			return cfg, false, err
		}
		_, statErr := os.Stat(file)
		return cfg, statErr == nil, nil
	}
	a := config.Agent{Name: s.name, Limits: config.Limits{CPU: s.cpu}}
	if s.shared {
		a.Mode = "shared"
	}
	var err error
	if a.Hours, err = config.ParseHours(s.hours); err != nil {
		return a, false, err
	}
	if s.memory != "" {
		if a.Limits.Memory, err = config.ParseBytes(s.memory); err != nil {
			return a, false, err
		}
	}
	if err := a.Finish(); err != nil {
		return a, false, err
	}
	_, statErr := os.Stat(file)
	if statErr == nil {
		// Mirror share.config(): refuse conflicting options when agent.yaml already exists.
		existing, readErr := os.ReadFile(file)
		if readErr != nil {
			return a, true, readErr
		}
		minCfg := config.Agent{Name: s.name, Limits: config.Limits{CPU: s.cpu, Memory: a.Limits.Memory}, Hours: a.Hours}
		if s.shared {
			minCfg.Mode = "shared"
		}
		if !yamlEqual(existing, minCfg) {
			return a, true, fmt.Errorf("%s exists already, make your changes there and leave out the options", file)
		}
		return a, true, nil
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return a, false, statErr
	}
	return a, false, nil
}

func yamlEqual(existing []byte, a config.Agent) bool {
	text, err := yaml.Marshal(a)
	if err != nil {
		return false
	}
	return bytes.Equal(existing, text)
}

func preflightDefaultSizes() []api.Size {
	defaults := config.DefaultSizes()
	names := make([]string, 0, len(defaults))
	for name := range defaults {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]api.Size, 0, len(names))
	for _, name := range names {
		s := defaults[name]
		out = append(out, api.Size{Name: name, Platform: s.Platform(), Resources: s.Resources()})
	}
	return out
}

func preflightRoom(cfg config.Agent, info hostinfo.Info, disk hostinfo.Disk) api.Resources {
	r := hostinfo.Room(info, cfg.Limits, disk)
	if cfg.Mode == "shared" && cfg.Limits.Memory == 0 {
		r.MemoryMiB = min(r.MemoryMiB, max(info.MemoryMiB/2, 8<<10))
	}
	return r
}

func recommendedFreeBytes(goos string) int64 {
	if goos == "darwin" || goos == "windows" {
		return 150 * int64(config.GiB)
	}
	return 60 * int64(config.GiB)
}

func hostPrivilegeHint(goos, command string) string {
	switch goos {
	case "windows":
		return fmt.Sprintf("Open PowerShell with \"Run as administrator\" and run `%s`.", command)
	case "darwin":
		return "Log in at the screen of this Mac (or via Screen Sharing), then run `" + command + "`."
	default:
		return fmt.Sprintf("Run `sudo %s`.", command)
	}
}

func (c *cli) runSetupPreflight(ctx context.Context, s share, serverOnly bool, deps preflightDeps) error {
	if serverOnly && s != (share{}) {
		return errors.New("--name, --shared, --hours, --cpu and --memory cannot be used with --server-only")
	}
	mode := "setup"
	if serverOnly {
		mode = "setup-server-only"
	}
	return c.runPreflight(ctx, mode, true, !serverOnly, deps)
}

func (c *cli) runJoinPreflight(ctx context.Context, _ share, deps preflightDeps) error {
	return c.runPreflight(ctx, "join", false, true, deps)
}

func (c *cli) runPreflight(ctx context.Context, mode string, checkServer, checkAgent bool, deps preflightDeps) error {
	env := preflightEnv{
		goos:       deps.goos,
		arch:       deps.arch,
		distroID:   deps.distroID,
		distroLike: deps.distroLike,
		distroName: deps.distro,
	}
	platform := deps.goos + "/" + string(deps.arch)
	rep := preflightReport{
		Mode:     mode,
		OK:       true,
		Server:   checkServer,
		Agent:    checkAgent,
		Platform: platform,
		Distro:   deps.distro,
		Checks:   []preflightCheck{},
	}

	var (
		info    hostinfo.Info
		infoErr error
	)
	if deps.readHost != nil {
		info, infoErr = deps.readHost()
		if infoErr == nil {
			rep.CPUs = info.CPUs
			rep.Memory = info.MemoryMiB
		}
	}

	if checkServer {
		section := "server"
		for _, pc := range deps.checkPrivilege(ctx, mode) {
			pc.Section = section
			rep.add(pc)
		}
		serverCfg, err := deps.loadServer(deps.serverConfigFile)
		switch {
		case errors.Is(err, fs.ErrPermission):
			rep.add(preflightCheck{
				Section: section,
				Check:   "configuration",
				Status:  statusWarn,
				Problem: fmt.Sprintf("cannot read %s: permission denied", deps.serverConfigFile),
				Hint:    hostPrivilegeHint(deps.goos, preflightCommandHint(mode)),
			})
		case err != nil:
			rep.add(preflightCheck{
				Section: section,
				Check:   "configuration",
				Status:  statusFail,
				Problem: err.Error(),
				Hint:    fmt.Sprintf("Fix %s and re-check with `runherd config check server`.", deps.serverConfigFile),
			})
		default:
			_, statErr := os.Stat(deps.serverConfigFile)
			detail := deps.serverConfigFile
			if errors.Is(statErr, fs.ErrNotExist) {
				detail += " (defaults apply)"
			}
			rep.add(preflightCheck{Section: section, Check: "configuration", Status: statusOK, Detail: detail})
			if disk, derr := deps.space(serverCfg.DataDir); derr != nil {
				pc := preflightCheck{
					Section: section,
					Check:   "disk space",
					Status:  statusWarn,
					Problem: fmt.Sprintf("cannot inspect free space for %s: %v", serverCfg.DataDir, derr),
				}
				if errors.Is(derr, fs.ErrPermission) {
					pc.Hint = hostPrivilegeHint(deps.goos, preflightCommandHint(mode))
				}
				rep.add(pc)
			} else {
				if !checkAgent {
					rep.DiskFree = disk.Free
				}
				rep.add(evaluateServerDisk(section, serverCfg.DataDir, disk))
			}
		}
		if infoErr == nil {
			rep.add(preflightCheck{
				Section: section,
				Check:   "memory and CPU",
				Status:  statusOK,
				Detail:  fmt.Sprintf("%s RAM, %d CPUs (a server needs little)", api.GiB(info.MemoryMiB), info.CPUs),
			})
		} else {
			rep.add(preflightCheck{
				Section: section,
				Check:   "memory and CPU",
				Status:  statusWarn,
				Problem: infoErr.Error(),
			})
		}
	}

	if !checkAgent {
		rep.add(preflightCheck{
			Section: "agent",
			Check:   "virtualization",
			Status:  statusSkip,
			Detail:  "skipped (--server-only: a server-only machine does not run jobs)",
		})
	} else {
		section := "agent"
		if !checkServer {
			for _, pc := range deps.checkPrivilege(ctx, mode) {
				pc.Section = section
				rep.add(pc)
			}
		}
		agentCfg, exists, err := deps.previewAgent(deps.agentConfigFile)
		assumedAgentDefaults := false
		switch {
		case errors.Is(err, fs.ErrPermission):
			assumedAgentDefaults = true
			if agentCfg.VMDir == "" || (deps.goos != "darwin" && agentCfg.Network.Subnet == "") {
				agentCfg = defaultAgentForPreflight(agentCfg, deps.goos)
			}
			rep.add(preflightCheck{
				Section: section,
				Check:   "configuration",
				Status:  statusWarn,
				Problem: fmt.Sprintf("cannot read %s: permission denied (assuming defaults for disk and subnet checks)", deps.agentConfigFile),
				Hint:    hostPrivilegeHint(deps.goos, preflightCommandHint(mode)),
			})
		case err != nil:
			rep.add(preflightCheck{
				Section: section,
				Check:   "configuration",
				Status:  statusFail,
				Problem: err.Error(),
				Hint:    fmt.Sprintf("Fix %s or adjust the flags and re-run the check.", deps.agentConfigFile),
			})
		default:
			detail := deps.agentConfigFile
			if !exists {
				detail += " (defaults apply)"
			}
			rep.add(preflightCheck{Section: section, Check: "configuration", Status: statusOK, Detail: detail})
			if err := deps.checkServicePath(deps.agentConfigFile, agentCfg); err != nil {
				if errors.Is(err, fs.ErrPermission) {
					rep.add(preflightCheck{
						Section: section,
						Check:   "service paths",
						Status:  statusWarn,
						Problem: fmt.Sprintf("cannot inspect existing service paths: %v", err),
						Hint:    hostPrivilegeHint(deps.goos, preflightCommandHint(mode)),
					})
				} else {
					rep.add(preflightCheck{
						Section: section,
						Check:   "service paths",
						Status:  statusFail,
						Problem: err.Error(),
						Hint:    fmt.Sprintf("Set absolute, non-system paths for data_dir, vm_dir, cache.tiers and log.file in %s.", deps.agentConfigFile),
					})
				}
			} else if deps.goos == "linux" {
				rep.add(preflightCheck{
					Section: section,
					Check:   "service paths",
					Status:  statusOK,
					Detail:  fmt.Sprintf("data_dir=%s vm_dir=%s", agentCfg.DataDir, agentCfg.VMDir),
				})
			}
		}

		virtChecks, guests := deps.checkVirt(ctx, agentCfg, env)
		for _, pc := range virtChecks {
			pc.Section = section
			if assumedAgentDefaults && pc.Check == "guest subnet" {
				if pc.Status == statusOK {
					pc.Detail += " (assumed default subnet)"
				} else if pc.Problem != "" {
					pc.Problem += " (assumed default subnet)"
				}
			}
			rep.add(pc)
		}

		var disk hostinfo.Disk
		haveDisk := false
		if agentCfg.VMDir != "" {
			if d, derr := deps.space(agentCfg.VMDir); derr != nil {
				pc := preflightCheck{
					Section: section,
					Check:   "disk space",
					Status:  statusWarn,
					Problem: fmt.Sprintf("cannot inspect free space for %s: %v", agentCfg.VMDir, derr),
				}
				if errors.Is(derr, fs.ErrPermission) {
					pc.Hint = hostPrivilegeHint(deps.goos, preflightCommandHint(mode))
				}
				rep.add(pc)
			} else {
				disk = d
				haveDisk = true
				rep.DiskFree = d.Free
				dc := evaluateAgentDisk(section, deps.goos, agentCfg.VMDir, d)
				if assumedAgentDefaults {
					if dc.Status == statusOK {
						dc.Detail += " (assumed default path)"
					} else if dc.Problem != "" {
						dc.Problem += " (assumed default path)"
					}
				}
				rep.add(dc)
			}
		} else {
			rep.add(preflightCheck{
				Section: section,
				Check:   "disk space",
				Status:  statusSkip,
				Detail:  "skipped (agent configuration could not be loaded)",
			})
		}

		if infoErr != nil {
			rep.add(preflightCheck{
				Section: section,
				Check:   "memory and CPU",
				Status:  statusWarn,
				Problem: infoErr.Error(),
			})
		} else if len(guests) > 0 && deps.defaultSizes != nil {
			most := preflightRoom(agentCfg, info, disk)
			if !haveDisk {
				most.DiskGiB = 1024 // avoid hiding RAM/CPU fit when disk couldn't be read
			}
			facts := api.Facts{Backends: []api.BackendFacts{{Guests: guests}}}
			fit, others := split(facts, most, deps.defaultSizes(), nil)
			rep.Fit = fit
			rep.Others = others
			if len(fit) > 0 {
				names := make([]string, 0, len(fit))
				for _, s := range fit {
					names = append(names, s.Name)
				}
				rep.add(preflightCheck{
					Section: section,
					Check:   "memory and CPU",
					Status:  statusOK,
					Detail:  fmt.Sprintf("%s RAM, %d CPUs (%s for jobs; fits: %s)", api.GiB(info.MemoryMiB), info.CPUs, api.GiB(most.MemoryMiB), strings.Join(names, ", ")),
				})
			} else {
				hint := "Add more RAM/CPUs or configure a smaller custom size in server.yaml."
				if len(others) > 0 {
					least := slices.MinFunc(others, func(a, b api.Size) int { return cmp.Compare(a.Resources.MemoryMiB, b.Resources.MemoryMiB) })
					hint = fmt.Sprintf("Not even default size %s fits (it %s). Add more RAM/disk/CPUs or configure a smaller size in server.yaml.", least.Name, least.Problem)
				}
				rep.add(preflightCheck{
					Section: section,
					Check:   "memory and CPU",
					Status:  statusWarn,
					Problem: fmt.Sprintf("no default VM size fits (%s RAM, %d CPUs, %s for jobs)", api.GiB(info.MemoryMiB), info.CPUs, api.GiB(most.MemoryMiB)),
					Hint:    hint,
				})
			}
		} else {
			rep.add(preflightCheck{
				Section: section,
				Check:   "memory and CPU",
				Status:  statusOK,
				Detail:  fmt.Sprintf("%s RAM, %d CPUs", api.GiB(info.MemoryMiB), info.CPUs),
			})
		}
	}

	if err := c.print(rep, func() { c.printPreflight(rep) }); err != nil {
		return err
	}
	if rep.Problems > 0 {
		return errors.New(count(rep.Problems, "problem", "problems") + " found")
	}
	return nil
}

func preflightCommandHint(mode string) string {
	switch mode {
	case "setup-server-only":
		return "runherd setup --server-only"
	case "join":
		return "runherd join -"
	default:
		return "runherd setup"
	}
}

func evaluateServerDisk(section, dir string, d hostinfo.Disk) preflightCheck {
	if hostinfo.LowDisk(d) {
		return preflightCheck{
			Section: section,
			Check:   "disk space",
			Status:  statusFail,
			Problem: fmt.Sprintf("only %s free on %s", config.Bytes(d.Free), dir),
			Hint:    "Free disk space or set data_dir to a larger volume in server.yaml.",
		}
	}
	return preflightCheck{
		Section: section,
		Check:   "disk space",
		Status:  statusOK,
		Detail:  fmt.Sprintf("%s free on %s", config.Bytes(d.Free), dir),
	}
}

func evaluateAgentDisk(section, goos, dir string, d hostinfo.Disk) preflightCheck {
	rec := recommendedFreeBytes(goos)
	if hostinfo.LowDisk(d) {
		return preflightCheck{
			Section: section,
			Check:   "disk space",
			Status:  statusFail,
			Problem: fmt.Sprintf("only %s free on %s (too low to start VMs)", config.Bytes(d.Free), dir),
			Hint:    fmt.Sprintf("Free disk space (at least %s recommended for runner jobs) or move vm_dir in agent.yaml.", config.Bytes(rec)),
		}
	}
	if d.Free < rec {
		return preflightCheck{
			Section: section,
			Check:   "disk space",
			Status:  statusWarn,
			Problem: fmt.Sprintf("%s free on %s (recommended: at least %s)", config.Bytes(d.Free), dir, config.Bytes(rec)),
			Hint:    fmt.Sprintf("Leave at least %s free for VM images and job disks, or move vm_dir in agent.yaml.", config.Bytes(rec)),
		}
	}
	return preflightCheck{
		Section: section,
		Check:   "disk space",
		Status:  statusOK,
		Detail:  fmt.Sprintf("%s free on %s", config.Bytes(d.Free), dir),
	}
}

func (c *cli) printPreflight(rep preflightReport) {
	title := "Preflight check"
	switch rep.Mode {
	case "setup-server-only":
		title += " (setup --server-only)"
	case "setup":
		title += " (setup: server + runner machine)"
	case "join":
		title += " (join: runner machine)"
	}
	if rep.Distro != "" {
		c.line("%s on %s (%s):", title, rep.Distro, rep.Platform)
	} else if rep.Platform != "" {
		c.line("%s on %s:", title, rep.Platform)
	} else {
		c.line("%s:", title)
	}

	lastSection := ""
	for _, pc := range rep.Checks {
		if pc.Section != lastSection {
			lastSection = pc.Section
			c.line("")
			switch pc.Section {
			case "server":
				c.line("Server:")
			case "agent":
				c.line("Runner machine:")
			default:
				c.line("%s:", pc.Section)
			}
		}
		label := "ok  "
		msg := pc.Detail
		switch pc.Status {
		case statusWarn:
			label = "warn"
			msg = pc.Problem
		case statusFail:
			label = "FAIL"
			msg = pc.Problem
		case statusSkip:
			label = "skip"
			msg = pc.Detail
		}
		if msg != "" {
			c.line("  %s  %s: %s", label, pc.Check, msg)
		} else {
			c.line("  %s  %s", label, pc.Check)
		}
		if pc.Hint != "" {
			c.line("        hint: %s", pc.Hint)
		}
	}

	c.line("")
	switch {
	case rep.Problems > 0:
		msg := fmt.Sprintf("Not ready: %s", count(rep.Problems, "problem", "problems"))
		if rep.Warnings > 0 {
			msg += ", " + count(rep.Warnings, "warning", "warnings")
		}
		c.line("%s. Fix the items above and run the check again.", msg)
	case rep.Warnings > 0:
		c.line("Ready with %s. Review the hints above before running the real command.", count(rep.Warnings, "warning", "warnings"))
	default:
		c.line("All checks passed. Ready to run `%s`.", preflightCommandHint(rep.Mode))
	}
	if rep.Mode == "setup" || rep.Mode == "setup-server-only" {
		c.line("No changes were made and GitHub was not contacted.")
	} else {
		c.line("No changes were made and no join token was required.")
	}
}

// --- OS / distro detection and actionable hints

// parseOSRelease parses key/value fields from Linux /etc/os-release content.
func parseOSRelease(text string) (id, idLike, prettyName string) {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "ID":
			id = strings.ToLower(v)
		case "ID_LIKE":
			idLike = strings.ToLower(v)
		case "PRETTY_NAME":
			prettyName = v
		}
	}
	return id, idLike, prettyName
}

func readLinuxDistro() (id, idLike, prettyName string) {
	if runtime.GOOS != "linux" {
		return "", "", ""
	}
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "", "", "Linux"
	}
	id, idLike, prettyName = parseOSRelease(string(b))
	if prettyName == "" {
		prettyName = "Linux"
	}
	return id, idLike, prettyName
}

// distroFamily returns "debian", "fedora", "arch", or "" for unknown distros.
func distroFamily(id, idLike string) string {
	tokens := strings.Fields(id + " " + idLike)
	for _, t := range tokens {
		switch t {
		case "debian", "ubuntu":
			return "debian"
		case "fedora", "rhel", "centos", "rocky", "almalinux", "ol", "amzn":
			return "fedora"
		case "arch", "manjaro", "endeavouros":
			return "arch"
		}
	}
	return ""
}

// linuxInstallCommand returns the OS/distro-specific install command for the
// given dependency keys ("qemu", "firmware", "nft").
func linuxInstallCommand(id, idLike string, arch api.Arch, deps ...string) string {
	fam := distroFamily(id, idLike)
	pkgs := func(family string) []string {
		var out []string
		for _, dep := range deps {
			switch dep {
			case "qemu":
				switch family {
				case "debian":
					if arch == api.ARM64 {
						out = append(out, "qemu-system-arm")
					} else {
						out = append(out, "qemu-system-x86")
					}
				case "fedora":
					out = append(out, "qemu-kvm")
				case "arch":
					out = append(out, "qemu-base")
				}
			case "firmware":
				if arch != api.ARM64 {
					continue
				}
				switch family {
				case "debian":
					out = append(out, "qemu-efi-aarch64")
				case "fedora", "arch":
					out = append(out, "edk2-aarch64")
				}
			case "nft":
				out = append(out, "nftables")
			}
		}
		return out
	}
	switch fam {
	case "debian":
		if p := pkgs("debian"); len(p) > 0 {
			return "sudo apt install " + strings.Join(p, " ")
		}
	case "fedora":
		if p := pkgs("fedora"); len(p) > 0 {
			return "sudo dnf install " + strings.Join(p, " ")
		}
	case "arch":
		if p := pkgs("arch"); len(p) > 0 {
			return "sudo pacman -S " + strings.Join(p, " ")
		}
	}
	var parts []string
	if p := pkgs("debian"); len(p) > 0 {
		parts = append(parts, "Debian/Ubuntu: sudo apt install "+strings.Join(p, " "))
	}
	if p := pkgs("fedora"); len(p) > 0 {
		parts = append(parts, "Fedora/RHEL: sudo dnf install "+strings.Join(p, " "))
	}
	if p := pkgs("arch"); len(p) > 0 {
		parts = append(parts, "Arch: sudo pacman -S "+strings.Join(p, " "))
	}
	return strings.Join(parts, "; ")
}

func parseQEMUVersion(text string) (major, minor int, ok bool) {
	line, _, _ := strings.Cut(text, "\n")
	if _, err := fmt.Sscanf(line, "QEMU emulator version %d.%d", &major, &minor); err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func versionOlder(version, than string) bool {
	v := strings.Split(version, ".")
	for i, s := range strings.Split(than, ".") {
		want, _ := strconv.Atoi(s)
		var have int
		if i < len(v) {
			var err error
			if have, err = strconv.Atoi(v[i]); err != nil {
				return false
			}
		}
		if have != want {
			return have < want
		}
	}
	return false
}

// --- Pure evaluators for each platform (unit-testable on any host)

type linuxFacts struct {
	isRoot           bool
	hasSystemd       bool
	qemuPath         string
	qemuVersion      string // raw output of --version
	qemuErr          error
	kvmExists        bool
	kvmNeedRoot      bool
	kvmIoctlErr      error
	kvmPermProblem   bool
	vhostExists      bool
	vhostNeedRoot    bool
	vhostErr         error
	nestedEnabled    bool
	nestedModule     string // "kvm_intel" or "kvm_amd" when explicitly disabled
	needFirmware     bool
	firmwarePath     string
	firmwareErr      error
	pidfdErr         error
	nftPath          string
	nftNotInPath     bool
	nftObstacleErr   error
	tunExists        bool
	tunNeedRoot      bool
	tunErr           error
	ipForward        string
	ipForwardCanEdit bool
	arpIgnore        string
	subnet           string
	overlapAddr      string
}

func evaluateLinuxFacts(f linuxFacts, env preflightEnv) ([]preflightCheck, []api.Platform) {
	var checks []preflightCheck
	missingPkgs := []string{}
	addMissing := func(pkg string) {
		if !slices.Contains(missingPkgs, pkg) {
			missingPkgs = append(missingPkgs, pkg)
		}
	}

	// QEMU
	switch {
	case f.qemuPath == "":
		addMissing("qemu")
		checks = append(checks, preflightCheck{
			Check:   "QEMU",
			Status:  statusFail,
			Problem: "QEMU is missing",
			Hint:    linuxInstallCommand(env.distroID, env.distroLike, env.arch, "qemu"),
		})
	case f.qemuErr != nil:
		checks = append(checks, preflightCheck{
			Check:   "QEMU",
			Status:  statusFail,
			Problem: fmt.Sprintf("%s failed to run: %v", f.qemuPath, f.qemuErr),
			Hint:    "Reinstall QEMU: " + linuxInstallCommand(env.distroID, env.distroLike, env.arch, "qemu"),
		})
	default:
		major, minor, ok := parseQEMUVersion(f.qemuVersion)
		if !ok {
			checks = append(checks, preflightCheck{
				Check:   "QEMU",
				Status:  statusFail,
				Problem: fmt.Sprintf("cannot determine QEMU version from %s", f.qemuPath),
				Hint:    "Install QEMU 8.2 or newer: " + linuxInstallCommand(env.distroID, env.distroLike, env.arch, "qemu"),
			})
		} else if major < 8 || (major == 8 && minor < 2) {
			checks = append(checks, preflightCheck{
				Check:   "QEMU",
				Status:  statusFail,
				Problem: fmt.Sprintf("QEMU %d.%d is too old (8.2 or newer is required)", major, minor),
				Hint:    "Upgrade your distribution or install QEMU 8.2+: " + linuxInstallCommand(env.distroID, env.distroLike, env.arch, "qemu"),
			})
		} else {
			checks = append(checks, preflightCheck{
				Check:  "QEMU",
				Status: statusOK,
				Detail: fmt.Sprintf("%s (%d.%d)", f.qemuPath, major, minor),
			})
		}
	}

	// KVM
	switch {
	case !f.kvmExists:
		checks = append(checks, preflightCheck{
			Check:   "KVM",
			Status:  statusFail,
			Problem: "/dev/kvm is missing",
			Hint:    "Turn on hardware virtualization (Intel VT-x or AMD-V) in BIOS/UEFI settings, or enable nested virtualization if this machine is a VM.",
		})
	case f.kvmIoctlErr != nil:
		checks = append(checks, preflightCheck{
			Check:   "KVM",
			Status:  statusFail,
			Problem: fmt.Sprintf("KVM cannot create VMs: %v", f.kvmIoctlErr),
			Hint:    "Stop other hypervisors on this machine (such as VirtualBox) and try again.",
		})
	case f.kvmPermProblem:
		checks = append(checks, preflightCheck{
			Check:   "KVM",
			Status:  statusFail,
			Problem: "only root may use /dev/kvm",
			Hint:    "Run: sudo groupadd --system kvm; sudo chgrp kvm /dev/kvm; sudo chmod 660 /dev/kvm",
		})
	case f.kvmNeedRoot:
		checks = append(checks, preflightCheck{
			Check:   "KVM",
			Status:  statusWarn,
			Problem: "/dev/kvm exists, but full verification needs root",
			Hint:    "Re-run with `sudo` to verify KVM VM creation.",
		})
	default:
		checks = append(checks, preflightCheck{
			Check:  "KVM",
			Status: statusOK,
			Detail: "/dev/kvm is available",
		})
	}

	// vhost_net
	switch {
	case !f.vhostExists:
		checks = append(checks, preflightCheck{
			Check:   "vhost_net",
			Status:  statusFail,
			Problem: "/dev/vhost-net is missing",
			Hint:    "Run: sudo modprobe vhost_net && echo vhost_net | sudo tee /etc/modules-load.d/vhost_net.conf",
		})
	case f.vhostNeedRoot:
		checks = append(checks, preflightCheck{
			Check:   "vhost_net",
			Status:  statusWarn,
			Problem: "/dev/vhost-net exists, but access verification needs root",
			Hint:    "Re-run with `sudo` to verify access to /dev/vhost-net.",
		})
	case f.vhostErr != nil:
		checks = append(checks, preflightCheck{
			Check:   "vhost_net",
			Status:  statusFail,
			Problem: fmt.Sprintf("cannot use /dev/vhost-net: %v", f.vhostErr),
			Hint:    "Run: sudo modprobe vhost_net && echo vhost_net | sudo tee /etc/modules-load.d/vhost_net.conf",
		})
	default:
		checks = append(checks, preflightCheck{
			Check:  "vhost_net",
			Status: statusOK,
			Detail: "/dev/vhost-net is available",
		})
	}

	// Nested virtualization (only when requested in agent.yaml)
	if f.nestedEnabled {
		if env.arch == api.ARM64 {
			checks = append(checks, preflightCheck{
				Check:   "nested virtualization",
				Status:  statusFail,
				Problem: "guests on ARM64 cannot use nested virtualization",
				Hint:    "Remove `nested: true` from agent.yaml.",
			})
		} else if f.nestedModule != "" {
			checks = append(checks, preflightCheck{
				Check:   "nested virtualization",
				Status:  statusFail,
				Problem: fmt.Sprintf("%s has nested virtualization disabled", f.nestedModule),
				Hint:    fmt.Sprintf("Run: echo 'options %s nested=1' | sudo tee /etc/modprobe.d/%s.conf and restart this machine.", f.nestedModule, f.nestedModule),
			})
		} else {
			checks = append(checks, preflightCheck{
				Check:  "nested virtualization",
				Status: statusOK,
				Detail: "enabled",
			})
		}
	}

	// UEFI firmware (ARM64 only)
	if f.needFirmware {
		if f.firmwarePath == "" {
			addMissing("firmware")
			problem := "ARM64 UEFI firmware is missing"
			if f.firmwareErr != nil {
				problem = fmt.Sprintf("ARM64 UEFI firmware is missing or unreadable: %v", f.firmwareErr)
			}
			checks = append(checks, preflightCheck{
				Check:   "UEFI firmware",
				Status:  statusFail,
				Problem: problem,
				Hint:    linuxInstallCommand(env.distroID, env.distroLike, env.arch, "firmware"),
			})
		} else {
			checks = append(checks, preflightCheck{
				Check:  "UEFI firmware",
				Status: statusOK,
				Detail: f.firmwarePath,
			})
		}
	}

	// pidfd
	if f.pidfdErr != nil {
		checks = append(checks, preflightCheck{
			Check:   "kernel (pidfd)",
			Status:  statusFail,
			Problem: fmt.Sprintf("pidfd is unavailable: %v", f.pidfdErr),
			Hint:    "Use Linux kernel 5.4 or newer.",
		})
	} else {
		checks = append(checks, preflightCheck{
			Check:  "kernel (pidfd)",
			Status: statusOK,
			Detail: "supported",
		})
	}

	// nftables
	switch {
	case f.nftPath == "":
		addMissing("nft")
		checks = append(checks, preflightCheck{
			Check:   "nftables",
			Status:  statusFail,
			Problem: "nft is missing",
			Hint:    linuxInstallCommand(env.distroID, env.distroLike, env.arch, "nft"),
		})
	case f.nftObstacleErr != nil:
		checks = append(checks, preflightCheck{
			Check:   "nftables",
			Status:  statusFail,
			Problem: f.nftObstacleErr.Error(),
			Hint:    "Adjust conflicting firewall rules or ensure nft works as root.",
		})
	case f.nftNotInPath && f.isRoot:
		checks = append(checks, preflightCheck{
			Check:   "nftables",
			Status:  statusWarn,
			Problem: fmt.Sprintf("%s is installed, but not in PATH to inspect firewall rules", f.nftPath),
			Hint:    fmt.Sprintf("Ensure %s is in PATH when inspecting firewall rules.", path.Dir(f.nftPath)),
		})
	case !f.isRoot:
		checks = append(checks, preflightCheck{
			Check:   "nftables",
			Status:  statusWarn,
			Problem: fmt.Sprintf("%s is installed, but inspecting firewall rules needs root", f.nftPath),
			Hint:    "Re-run with `sudo` to verify there are no conflicting firewall rules.",
		})
	default:
		checks = append(checks, preflightCheck{
			Check:  "nftables",
			Status: statusOK,
			Detail: f.nftPath,
		})
	}

	// TUN
	switch {
	case !f.tunExists:
		checks = append(checks, preflightCheck{
			Check:   "TUN (/dev/net/tun)",
			Status:  statusFail,
			Problem: "/dev/net/tun is missing",
			Hint:    "Run: sudo modprobe tun",
		})
	case f.tunNeedRoot:
		checks = append(checks, preflightCheck{
			Check:   "TUN (/dev/net/tun)",
			Status:  statusWarn,
			Problem: "/dev/net/tun exists, but access verification needs root",
			Hint:    "Re-run with `sudo` to verify access to /dev/net/tun.",
		})
	case f.tunErr != nil:
		checks = append(checks, preflightCheck{
			Check:   "TUN (/dev/net/tun)",
			Status:  statusFail,
			Problem: fmt.Sprintf("cannot access /dev/net/tun: %v", f.tunErr),
			Hint:    "Run: sudo modprobe tun",
		})
	default:
		checks = append(checks, preflightCheck{
			Check:  "TUN (/dev/net/tun)",
			Status: statusOK,
			Detail: "/dev/net/tun is available",
		})
	}

	// IP forwarding & ARP ignore
	if f.ipForward == "1" {
		checks = append(checks, preflightCheck{
			Check:  "IP forwarding",
			Status: statusOK,
			Detail: "enabled",
		})
	} else if !f.isRoot {
		checks = append(checks, preflightCheck{
			Check:  "IP forwarding",
			Status: statusOK,
			Detail: "currently off (the agent enables it automatically when running as root)",
		})
	} else if !f.ipForwardCanEdit {
		checks = append(checks, preflightCheck{
			Check:   "IP forwarding",
			Status:  statusFail,
			Problem: "IP forwarding is disabled and cannot be changed by the agent",
			Hint:    "Run: sudo sysctl -w net.ipv4.ip_forward=1",
		})
	} else {
		checks = append(checks, preflightCheck{
			Check:  "IP forwarding",
			Status: statusOK,
			Detail: "writable (the agent will enable it when starting)",
		})
	}

	if f.arpIgnore != "" && f.arpIgnore != "0" {
		checks = append(checks, preflightCheck{
			Check:   "ARP ignore",
			Status:  statusFail,
			Problem: fmt.Sprintf("net.ipv4.conf.all.arp_ignore is %s (guests cannot reach this machine)", f.arpIgnore),
			Hint:    "Run: sudo sysctl -w net.ipv4.conf.all.arp_ignore=0",
		})
	}

	// Subnet overlap
	if f.overlapAddr != "" {
		checks = append(checks, preflightCheck{
			Check:   "guest subnet",
			Status:  statusFail,
			Problem: fmt.Sprintf("this machine has address %s, which overlaps guest subnet %s", f.overlapAddr, f.subnet),
			Hint:    "Set network.subnet in agent.yaml to an unused private network, such as 192.168.213.0/24.",
		})
	} else if f.subnet != "" {
		checks = append(checks, preflightCheck{
			Check:  "guest subnet",
			Status: statusOK,
			Detail: f.subnet + " does not overlap local interfaces",
		})
	}

	// Combined install hint if multiple packages are missing.
	if len(missingPkgs) > 1 {
		checks = append(checks, preflightCheck{
			Check:   "missing packages",
			Status:  statusWarn,
			Problem: fmt.Sprintf("%d required packages are missing", len(missingPkgs)),
			Hint:    "Install them together: " + linuxInstallCommand(env.distroID, env.distroLike, env.arch, missingPkgs...),
		})
	}

	return checks, []api.Platform{{OS: api.Linux, Arch: env.arch}}
}

type macOSFacts struct {
	appleSilicon  bool
	macOS         string
	tart          string
	softnet       string
	softnetPath   string
	softnetRoot   bool
	runningAsRoot bool
	unprotected   bool
}

func evaluateMacOSPrivilege(euid, uid int, sessionErr error, mode string) preflightCheck {
	if euid == 0 {
		return preflightCheck{
			Check:   "GUI session",
			Status:  statusFail,
			Problem: "on a Mac, Runherd runs as the person who is logged in: call this without sudo",
			Hint:    fmt.Sprintf("Run `%s` without sudo.", preflightCommandHint(mode)),
		}
	}
	if sessionErr != nil {
		return preflightCheck{
			Check:   "GUI session",
			Status:  statusWarn,
			Problem: "not logged in at the screen of this Mac (SSH alone is not enough)",
			Hint:    hostPrivilegeHint("darwin", preflightCommandHint(mode)),
		}
	}
	return preflightCheck{
		Check:  "GUI session",
		Status: statusOK,
		Detail: fmt.Sprintf("logged in (gui/%d)", uid),
	}
}

func checkMacSoftnetRoot(euid int, isSetuidRoot bool, checkSudo func() bool) bool {
	if isSetuidRoot {
		return true
	}
	if euid == 0 {
		return false
	}
	return checkSudo != nil && checkSudo()
}

func evaluateMacOSFacts(f macOSFacts) ([]preflightCheck, []api.Platform) {
	const (
		minMacOS   = "26"
		minTart    = "2.40.0"
		minSoftnet = "0.25.0"
	)
	var checks []preflightCheck
	if !f.appleSilicon {
		checks = append(checks, preflightCheck{
			Check:   "processor",
			Status:  statusFail,
			Problem: "this Mac has an Intel processor; macOS and Linux guests require Apple silicon",
			Hint:    "Use a Mac with Apple silicon to run jobs, or run `runherd setup --server-only` on this Mac.",
		})
	} else {
		checks = append(checks, preflightCheck{Check: "processor", Status: statusOK, Detail: "Apple silicon"})
	}
	if f.macOS == "" {
		checks = append(checks, preflightCheck{Check: "macOS version", Status: statusWarn, Problem: "could not determine macOS version"})
	} else if versionOlder(f.macOS, minMacOS) {
		checks = append(checks, preflightCheck{
			Check:   "macOS version",
			Status:  statusFail,
			Problem: fmt.Sprintf("macOS %s is too old (at least macOS %s is required)", f.macOS, minMacOS),
			Hint:    "Update macOS to version " + minMacOS + " or newer.",
		})
	} else {
		checks = append(checks, preflightCheck{Check: "macOS version", Status: statusOK, Detail: "macOS " + f.macOS})
	}
	switch {
	case f.tart == "":
		checks = append(checks, preflightCheck{
			Check:   "Tart",
			Status:  statusFail,
			Problem: "Tart is not installed",
			Hint:    "Run `brew install openai/tools/tart openai/tools/softnet` (install Homebrew from https://brew.sh first if needed).",
		})
	case versionOlder(f.tart, minTart):
		checks = append(checks, preflightCheck{
			Check:   "Tart",
			Status:  statusFail,
			Problem: fmt.Sprintf("Tart %s is too old (at least %s is required)", f.tart, minTart),
			Hint:    "Run `brew upgrade openai/tools/tart`.",
		})
	default:
		checks = append(checks, preflightCheck{Check: "Tart", Status: statusOK, Detail: f.tart})
	}
	softnetStatus := statusFail
	if f.unprotected {
		softnetStatus = statusWarn
	}
	switch {
	case f.softnet == "":
		checks = append(checks, preflightCheck{
			Check:   "Softnet",
			Status:  softnetStatus,
			Problem: "Softnet is not installed (it keeps guests away from your local network)",
			Hint:    "Run `brew install openai/tools/softnet` (or set `network.unprotected: true` in agent.yaml only on an isolated trusted machine).",
		})
	case versionOlder(f.softnet, minSoftnet):
		checks = append(checks, preflightCheck{
			Check:   "Softnet",
			Status:  softnetStatus,
			Problem: fmt.Sprintf("Softnet %s is too old (at least %s is required)", f.softnet, minSoftnet),
			Hint:    "Run `brew upgrade openai/tools/softnet`.",
		})
	case !f.softnetRoot:
		path := cmp.Or(f.softnetPath, "$(brew --prefix)/bin/softnet")
		hint := fmt.Sprintf("Run `sudo chown root '%[1]s' && sudo chmod u+s '%[1]s'` (and again after updating Softnet).", path)
		if f.runningAsRoot {
			hint = fmt.Sprintf("Re-run without sudo to check sudoers access, or run `sudo chown root '%[1]s' && sudo chmod u+s '%[1]s'`.", path)
		}
		checks = append(checks, preflightCheck{
			Check:   "Softnet",
			Status:  softnetStatus,
			Problem: "Softnet cannot act as root yet",
			Hint:    hint,
		})
	default:
		checks = append(checks, preflightCheck{Check: "Softnet", Status: statusOK, Detail: f.softnet + " (privileged)"})
	}
	return checks, []api.Platform{{OS: api.MacOS, Arch: api.ARM64}, {OS: api.Linux, Arch: api.ARM64}}
}

type windowsNAT struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
}

type windowsFacts struct {
	Administrator bool         `json:"administrator"`
	Server        bool         `json:"server"`
	Home          bool         `json:"home"`
	Service       string       `json:"service"`
	Module        bool         `json:"module"`
	Hypervisor    bool         `json:"hypervisor"`
	Feature       string       `json:"feature"`
	Firmware      bool         `json:"firmware"`
	Nats          []windowsNAT `json:"nats"`
	NatErr        string       `json:"nat_error"`
	Subnet        string       `json:"-"`
	OverlapAddr   string       `json:"-"`
	ProbeErr      string       `json:"-"`
}

func evaluateWindowsFacts(f windowsFacts, env preflightEnv) ([]preflightCheck, []api.Platform) {
	if env.arch != api.X64 {
		return []preflightCheck{{
			Check:   "architecture",
			Status:  statusFail,
			Problem: fmt.Sprintf("Windows %s cannot run Runherd jobs yet (Windows x64 is required)", env.arch),
			Hint:    "Use a Windows x64 machine to run jobs, or run `runherd setup --server-only`.",
		}}, nil
	}
	guests := []api.Platform{{OS: api.Windows, Arch: api.X64}, {OS: api.Linux, Arch: api.X64}}
	if f.ProbeErr != "" {
		return []preflightCheck{{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "could not inspect Hyper-V: " + f.ProbeErr,
			Hint:    "Run this check in an elevated 64-bit PowerShell prompt to inspect Hyper-V.",
		}}, guests
	}
	installCmd := "Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All"
	if f.Server {
		installCmd = "Install-WindowsFeature -Name Hyper-V -IncludeManagementTools"
	}
	var hyperV preflightCheck
	switch {
	case f.Service == "" && f.Home:
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "Windows Home does not include Hyper-V",
			Hint:    "Use Windows Pro, Enterprise, Education or Windows Server to run jobs, or use `runherd setup --server-only`.",
		}
	case f.Feature == "EnablePending":
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "Hyper-V is enabled, but a restart is required before it becomes active",
			Hint:    "Restart this machine, then run the check again.",
		}
	case f.Feature == "Disabled" || f.Feature == "DisabledWithPayloadRemoved":
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "Hyper-V is disabled on this machine",
			Hint:    fmt.Sprintf("Run `%s` in an elevated PowerShell prompt, then restart this machine.", installCmd),
		}
	case f.Service == "" || !f.Module:
		hint := fmt.Sprintf("Run `%s` in an elevated PowerShell prompt, then restart this machine.", installCmd)
		if !f.Administrator && f.Feature == "" {
			hint = fmt.Sprintf("Run this check in an elevated PowerShell prompt to check for a pending reboot, or install Hyper-V with `%s` and restart this machine.", installCmd)
		}
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "Hyper-V is missing or not completely installed",
			Hint:    hint,
		}
	case !f.Hypervisor && !f.Firmware:
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "hardware virtualization is turned off in firmware",
			Hint:    "Enable Intel VT-x, AMD-V or SVM in BIOS/UEFI settings (or nested virtualization if this machine is a VM).",
		}
	case !f.Hypervisor:
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: "Hyper-V is installed, but its hypervisor is not running",
			Hint:    "Run `bcdedit /set hypervisorlaunchtype auto` in an elevated PowerShell prompt, then restart this machine.",
		}
	case f.Service != "Running":
		hyperV = preflightCheck{
			Check:   "Hyper-V",
			Status:  statusFail,
			Problem: fmt.Sprintf("the Hyper-V service (vmms) is not running (state: %s)", cmp.Or(f.Service, "unknown")),
			Hint:    "Run `Start-Service vmms` in an elevated PowerShell prompt.",
		}
	default:
		hyperV = preflightCheck{
			Check:  "Hyper-V",
			Status: statusOK,
			Detail: "installed and running (vmms running)",
		}
	}
	checks := []preflightCheck{hyperV}
	if f.OverlapAddr != "" {
		checks = append(checks, preflightCheck{
			Check:   "guest subnet",
			Status:  statusFail,
			Problem: fmt.Sprintf("this machine has address %s, which overlaps guest subnet %s", f.OverlapAddr, f.Subnet),
			Hint:    "Set network.subnet in agent.yaml to an unused private network, such as 192.168.213.0/24.",
		})
	} else if f.Subnet != "" {
		checks = append(checks, preflightCheck{
			Check:  "guest subnet",
			Status: statusOK,
			Detail: f.Subnet + " does not overlap local interfaces",
		})
	}
	if f.NatErr != "" {
		checks = append(checks, preflightCheck{
			Check:   "NAT network",
			Status:  statusWarn,
			Problem: "could not inspect existing Windows NAT networks: " + f.NatErr,
		})
	} else if f.Subnet != "" && len(f.Nats) > 0 {
		if c, ok := evaluateWindowsNAT(f.Subnet, f.Nats); ok {
			checks = append(checks, c)
		}
	}
	return checks, guests
}

func evaluateWindowsNAT(subnetStr string, nats []windowsNAT) (preflightCheck, bool) {
	guests, err := netip.ParsePrefix(subnetStr)
	if err != nil {
		return preflightCheck{}, false
	}
	var other *windowsNAT
	for i := range nats {
		n := &nats[i]
		p, perr := netip.ParsePrefix(n.Prefix)
		if perr == nil && p.Masked().Contains(guests.Addr()) && p.Bits() <= guests.Bits() {
			return preflightCheck{}, false
		}
		if n.Name != "runherd" {
			other = n
		}
	}
	if other == nil {
		return preflightCheck{}, false
	}
	return preflightCheck{
		Check:   "NAT network",
		Status:  statusFail,
		Problem: fmt.Sprintf("Windows supports one NAT network and %q (%s) exists already", other.Name, other.Prefix),
		Hint:    fmt.Sprintf("Remove it with `Remove-NetNat -Name %q`, or set network.subnet in agent.yaml to an unused part of it.", other.Name),
	}, true
}

func stripPSModulePath(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, v := range environ {
		if strings.HasPrefix(strings.ToUpper(v), "PSMODULEPATH=") {
			continue
		}
		out = append(out, v)
	}
	return out
}

func defaultAgentForPreflight(base config.Agent, goos string) config.Agent {
	def := base
	if def.Name == "" {
		def.Name = "host"
	}
	if err := def.FinishForOS(goos); err == nil {
		return def
	}
	if def.DataDir == "" {
		def.DataDir = config.DefaultDir("agent")
	}
	if def.VMDir == "" {
		def.VMDir = filepath.Join(def.DataDir, "vms")
	}
	if def.Network.Subnet == "" && goos != "darwin" {
		def.Network.Subnet = "10.213.0.0/16"
	}
	return def
}

func lookNFT(lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) string {
	if p, err := lookPath("nft"); err == nil {
		return p
	}
	for _, cand := range []string{"/usr/sbin/nft", "/sbin/nft"} {
		if st, err := stat(cand); err == nil && !st.IsDir() && st.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func filterNetisoNFTErrors(err error) error {
	if err == nil {
		return nil
	}
	var lines []string
	for line := range strings.Lines(err.Error()) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// tun, ip_forward, arp_ignore and subnet overlap are reported separately.
		if strings.Contains(line, "/dev/net/tun") ||
			strings.Contains(line, "ip_forward") ||
			strings.Contains(line, "arp_ignore") ||
			strings.Contains(line, "network.subnet") {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil
	}
	return errors.New(strings.Join(lines, "; "))
}

func checkFirmwareTraversal(path string, stat func(string) (os.FileInfo, error)) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for dir := filepath.Dir(abs); ; dir = filepath.Dir(dir) {
		st, err := stat(dir)
		if err != nil {
			return err
		}
		if st.Mode().Perm()&0o001 == 0 {
			return fmt.Errorf("directory %s is not traversable by QEMU VM users (mode %04o)", dir, st.Mode().Perm())
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return nil
}

// hintsForError returns OS/distro-specific actionable hints matching a runtime
// host.Check error from real setup or join.
func hintsForError(err error, env preflightEnv) []string {
	if err == nil {
		return nil
	}
	msg := err.Error()
	var hints []string
	add := func(h string) {
		if h != "" && !slices.Contains(hints, h) {
			hints = append(hints, h)
		}
	}
	switch env.goos {
	case "linux":
		var pkgs []string
		if strings.Contains(msg, "QEMU is missing") || strings.Contains(msg, "QEMU ") && strings.Contains(msg, "too old") || strings.Contains(msg, "cannot find the version of QEMU") {
			pkgs = append(pkgs, "qemu")
		}
		if strings.Contains(msg, "firmware for VMs is missing") {
			pkgs = append(pkgs, "firmware")
		}
		if strings.Contains(msg, "nft is missing") {
			pkgs = append(pkgs, "nft")
		}
		if len(pkgs) > 0 {
			add("Install dependencies: " + linuxInstallCommand(env.distroID, env.distroLike, env.arch, pkgs...))
		}
		if strings.Contains(msg, "/dev/kvm is missing") {
			add("Turn on virtualization (Intel VT-x or AMD-V) in BIOS/UEFI settings, or enable nested virtualization if this machine is a VM.")
		}
		if strings.Contains(msg, "agent must run as root") || strings.Contains(msg, "run the agent as root") {
			add("Run the command with `sudo`.")
		}
		if strings.Contains(msg, "vhost_net") {
			add("Run: sudo modprobe vhost_net && echo vhost_net | sudo tee /etc/modules-load.d/vhost_net.conf")
		}
		if strings.Contains(msg, "/dev/net/tun") {
			add("Run: sudo modprobe tun")
		}
		if strings.Contains(msg, "overlaps") || strings.Contains(msg, "network.subnet") {
			add("Set network.subnet in agent.yaml to an unused private network, such as 192.168.213.0/24.")
		}
	case "darwin":
		if strings.Contains(msg, "Tart is not installed") {
			add("Run `brew install openai/tools/tart openai/tools/softnet` (install Homebrew from https://brew.sh first if needed).")
		}
		if strings.Contains(msg, "Softnet") && strings.Contains(msg, "not installed") {
			add("Run `brew install openai/tools/softnet`.")
		}
	case "windows":
		if strings.Contains(msg, "EnablePending") || strings.Contains(msg, "not active yet") {
			add("Restart this machine to finish enabling Hyper-V, then re-run.")
		}
		if strings.Contains(msg, "administrator rights") {
			add("Open PowerShell with \"Run as administrator\" and re-run.")
		}
	}
	return hints
}

// formatErrorWithHintsWrapped preserves errors.Is/As for err while appending hints.
func formatErrorWithHintsWrapped(prefix string, err error, hints []string) error {
	if len(hints) == 0 {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	var b strings.Builder
	for _, h := range hints {
		fmt.Fprintf(&b, "\n  hint: %s", h)
	}
	return fmt.Errorf("%s: %w%s", prefix, err, b.String())
}

func checkSubnetOverlap(subnetStr string, addrs []netip.Prefix) string {
	if subnetStr == "" {
		return ""
	}
	subnet, err := netip.ParsePrefix(subnetStr)
	if err != nil {
		return ""
	}
	for _, p := range addrs {
		if p.Addr().Is4() && p.Masked().Overlaps(subnet.Masked()) {
			return p.String()
		}
	}
	return ""
}
