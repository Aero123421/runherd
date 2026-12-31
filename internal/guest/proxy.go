package guest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	shellProxyBegin = "# runherd-proxy begin"
	shellProxyEnd   = "# runherd-proxy end"
)

var proxyVarNames = []string{
	"http_proxy", "https_proxy", "no_proxy",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
}

// mergeNoProxy combines comma-separated NO_PROXY lists, trimming whitespace,
// dropping empty entries, and deduplicating case-insensitively while keeping
// the first occurrence's order and spelling.
func mergeNoProxy(lists ...string) string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for item := range strings.SplitSeq(list, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			key := strings.ToLower(item)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, item)
		}
	}
	return strings.Join(out, ",")
}

// validateProxyEnv checks that env contains only known proxy variables with no
// control characters that could break file or shell formats. Error messages
// never include variable values because proxy URLs may contain credentials.
func validateProxyEnv(env []string) error {
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !slices.Contains(proxyVarNames, name) {
			return fmt.Errorf("unexpected proxy variable %q", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("proxy variable %s contains a control character", name)
		}
	}
	return nil
}

// noProxyFromEnv collects both no_proxy and NO_PROXY values from env entries.
func noProxyFromEnv(env []string) []string {
	var out []string
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, "no_proxy") && value != "" {
			out = append(out, value)
		}
	}
	return out
}

// guestProxy returns p with existing NO_PROXY entries (both cases) and the
// actual VM and agent endpoints merged into Direct.
func (h *Helper) guestProxy(p api.Proxy, f *forwarder, existing ...string) api.Proxy {
	direct := slices.Clone(p.Direct)
	direct = append(direct, existing...)
	if f != nil {
		direct = append(direct, f.Direct...)
	}
	if agent, err := url.Parse(h.Boot.AgentURL); err == nil && agent.Hostname() != "" {
		direct = append(direct, agent.Hostname())
	}
	if n := h.Boot.Network; n != nil {
		if addr, _, _ := strings.Cut(n.Address, "/"); addr != "" {
			direct = append(direct, addr)
		}
	}
	direct = append(direct, api.CacheHost)
	p.Direct = direct
	return p
}

// applyProxy tells jobs how to reach the internet while keeping local cache,
// VM, and agent endpoints direct. For GitLab assignments, cleanup restores
// any scoped OS setting written for SSH sessions.
func (h *Helper) applyProxy(ctx context.Context, p api.Proxy, f *forwarder, gitlab bool) (func(), error) {
	existing := h.existingGuestNoProxy()
	if f == nil && h.Boot.Network == nil {
		if agent, err := url.Parse(h.Boot.AgentURL); err == nil && agent.Hostname() != "" && !isLoopback(agent.Hostname()) {
			if ip, err := h.ownAddress(agentAddr(agent)); err == nil && ip != "" {
				existing = append(existing, ip)
			}
		}
	}
	env := h.guestProxy(p, f, existing...).Environment()
	if err := validateProxyEnv(env); err != nil {
		return nil, err
	}
	if gitlab {
		return h.applyGitLabProxy(ctx, env)
	}
	if h.account != nil {
		return nil, h.account.setEnvironment(ctx, env)
	}
	return nil, setProcessEnv(env)
}

func setProcessEnv(env []string) error {
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

// formatEnvFileValue formats a value for /etc/environment without shell
// expansion while avoiding comment or word-splitting ambiguities.
func formatEnvFileValue(name, value string) (string, error) {
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("proxy variable %s contains a control character", name)
	}
	if strings.ContainsRune(value, '#') {
		// pam_env(8) strips comments starting at '#' before quote parsing.
		return "", fmt.Errorf("proxy variable %s contains '#'", name)
	}
	needsQuote := strings.ContainsAny(value, " \t\"'")
	if !needsQuote {
		return value, nil
	}
	if !strings.ContainsRune(value, '"') {
		return `"` + value + `"`, nil
	}
	if !strings.ContainsRune(value, '\'') {
		return "'" + value + "'", nil
	}
	return "", fmt.Errorf("proxy variable %s contains both single and double quotes", name)
}

// updateEnvironmentFile replaces existing entries for env keys in existing and
// appends the new entries.
func updateEnvironmentFile(existing string, env []string) (string, error) {
	if err := validateProxyEnv(env); err != nil {
		return "", err
	}
	replace := map[string]bool{}
	lines := make([]string, 0, len(env))
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		replace[name] = true
		formatted, err := formatEnvFileValue(name, value)
		if err != nil {
			return "", err
		}
		lines = append(lines, name+"="+formatted)
	}
	var kept []string
	for line := range strings.Lines(existing) {
		trimmed := strings.TrimRight(line, "\r\n")
		check := strings.TrimPrefix(strings.TrimSpace(trimmed), "export ")
		if name, _, ok := strings.Cut(check, "="); ok && replace[strings.TrimSpace(name)] {
			continue
		}
		kept = append(kept, trimmed)
	}
	var b strings.Builder
	for _, line := range kept {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// shellSingleQuote quotes value literally for POSIX sh, bash, and zsh.
func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// renderShellProxyBlock formats env as literal single-quoted export lines
// bounded by managed markers.
func renderShellProxyBlock(env []string) (string, error) {
	if err := validateProxyEnv(env); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(shellProxyBegin)
	b.WriteByte('\n')
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		b.WriteString("export ")
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(shellSingleQuote(value))
		b.WriteByte('\n')
	}
	b.WriteString(shellProxyEnd)
	b.WriteByte('\n')
	return b.String(), nil
}

// updateShellProxyFile inserts or replaces the managed proxy block in existing.
func updateShellProxyFile(existing string, env []string) (string, error) {
	block, err := renderShellProxyBlock(env)
	if err != nil {
		return "", err
	}
	var kept strings.Builder
	inBlock := false
	for line := range strings.Lines(existing) {
		trimmed := strings.TrimRight(line, "\r\n")
		switch trimmed {
		case shellProxyBegin:
			if inBlock {
				return "", errors.New("profile file has nested runherd proxy markers")
			}
			inBlock = true
			continue
		case shellProxyEnd:
			if !inBlock {
				return "", errors.New("profile file has unmatched runherd proxy end marker")
			}
			inBlock = false
			continue
		}
		if !inBlock {
			kept.WriteString(trimmed)
			kept.WriteByte('\n')
		}
	}
	if inBlock {
		return "", errors.New("profile file has unclosed runherd proxy marker")
	}
	kept.WriteString(block)
	return kept.String(), nil
}

// applyShellProxyBlock writes env into a user-scoped shell startup file with
// mode 0600 and returns a cleanup function that restores the prior file state.
func applyShellProxyBlock(path string, env []string) (func(), error) {
	var (
		existed  bool
		origData []byte
		origMode fs.FileMode
	)
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", path)
		}
		existed = true
		origMode = info.Mode().Perm()
		origData, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	updated, err := updateShellProxyFile(string(origData), env)
	if err != nil {
		return nil, err
	}
	if err := replaceFile(path, []byte(updated), 0o600); err != nil {
		return nil, err
	}
	return func() {
		if existed {
			_ = replaceFile(path, origData, origMode)
		} else {
			_ = os.Remove(path)
		}
	}, nil
}
