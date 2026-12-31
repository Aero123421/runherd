package guest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

var (
	linuxEnvironmentFile = "/etc/environment"
	linuxSystemdDir      = "/run/systemd/system"
)

func (h *Helper) existingGuestNoProxy() []string {
	if h.account != nil {
		data, err := os.ReadFile(linuxEnvironmentFile)
		if err != nil {
			return nil
		}
		return noProxyFromEnv(parseEnvironment(string(data)))
	}
	return noProxyFromEnv(os.Environ())
}

func (h *Helper) applyGitLabProxy(ctx context.Context, env []string) (func(), error) {
	if h.account == nil {
		// Without --user, avoid mutating machine-wide /etc/environment.
		return nil, setProcessEnv(env)
	}
	return h.account.setEnvironmentWithRestore(ctx, env)
}

func (a *account) setEnvironmentWithRestore(ctx context.Context, env []string) (func(), error) {
	// Check PAM formatting before a failed setup could trigger a restore.
	if _, err := updateEnvironmentFile("", env); err != nil {
		return nil, err
	}
	var (
		existed  bool
		origData []byte
		origMode fs.FileMode
	)
	if info, err := os.Stat(linuxEnvironmentFile); err == nil {
		existed = true
		origMode = info.Mode().Perm()
		if origData, err = os.ReadFile(linuxEnvironmentFile); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	systemdActive := hasSystemd()
	var prevSystemd map[string]string
	if systemdActive {
		var err error
		prevSystemd, err = captureSystemdProxyEnv(ctx)
		if err != nil {
			return nil, err
		}
	}

	cleanup := func() {
		if existed {
			_ = writeEnvironmentFile(linuxEnvironmentFile, origData, origMode)
		} else {
			_ = os.Remove(linuxEnvironmentFile)
		}
		if systemdActive {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			restoreSystemdProxyEnv(restoreCtx, prevSystemd)
		}
	}

	if err := a.setEnvironment(ctx, env); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
}

func writeEnvironmentFile(path string, data []byte, mode fs.FileMode) error {
	err := replaceFile(path, data, mode)
	if errors.Is(err, syscall.EBUSY) {
		return writeBoundEnvironmentFile(path, data, mode)
	}
	return err
}

// writeBoundEnvironmentFile updates a bind-mounted /etc/environment in place
// without following symlinks or overwriting non-regular files.
func writeBoundEnvironmentFile(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	return f.Close()
}

func hasSystemd() bool {
	_, err := os.Stat(linuxSystemdDir)
	return err == nil
}

func captureSystemdProxyEnv(ctx context.Context) (map[string]string, error) {
	bin, ok := systemBinaryPath("systemctl")
	if !ok {
		return nil, errors.New("systemctl not found in standard system directories")
	}
	out, err := exec.CommandContext(ctx, bin, "show-environment").Output()
	if err != nil {
		// Do not include stdout/stderr because systemctl show-environment may contain secrets.
		return nil, fmt.Errorf("systemctl show-environment: %w", err)
	}
	return parseSystemdEnvironment(string(out))
}

// parseSystemdEnvironment parses `systemctl show-environment` output without
// PAM '#' comment stripping so proxy values containing '#' are preserved verbatim.
func parseSystemdEnvironment(out string) (map[string]string, error) {
	prev := map[string]string{}
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		name, rawVal, ok := strings.Cut(line, "=")
		if !ok || name == "" || strings.ContainsFunc(name, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			return nil, errors.New("cannot parse systemctl show-environment output")
		}
		if !slices.Contains(proxyVarNames, name) {
			continue
		}
		val, err := unquoteSystemdValue(name, rawVal)
		if err != nil {
			return nil, err
		}
		prev[name] = val
	}
	return prev, nil
}

// unquoteSystemdValue decodes a single value emitted by `systemctl show-environment`
// (unquoted with literal '#', POSIX single/double quotes, backslash escapes, or
// ANSI-C $'...' quoting). Errors never include the value.
func unquoteSystemdValue(name, raw string) (string, error) {
	var b strings.Builder
	bad := func() (string, error) {
		return "", fmt.Errorf("cannot parse systemd proxy variable %s", name)
	}
	for i := 0; i < len(raw); {
		switch raw[i] {
		case '\'':
			i++
			end := strings.IndexByte(raw[i:], '\'')
			if end < 0 {
				return bad()
			}
			b.WriteString(raw[i : i+end])
			i += end + 1
		case '"':
			i++
			closed := false
			for i < len(raw) {
				ch := raw[i]
				if ch == '"' {
					i++
					closed = true
					break
				}
				if ch == '\\' {
					if i+1 >= len(raw) {
						return bad()
					}
					next := raw[i+1]
					switch next {
					case '$', '`', '"', '\\':
						b.WriteByte(next)
						i += 2
						continue
					case '\n':
						i += 2
						continue
					}
				}
				b.WriteByte(ch)
				i++
			}
			if !closed {
				return bad()
			}
		case '$':
			if i+1 < len(raw) && raw[i+1] == '\'' {
				i += 2
				closed := false
				for i < len(raw) {
					ch := raw[i]
					if ch == '\'' {
						i++
						closed = true
						break
					}
					if ch != '\\' {
						b.WriteByte(ch)
						i++
						continue
					}
					if i+1 >= len(raw) {
						return bad()
					}
					i++
					switch raw[i] {
					case 'a':
						b.WriteByte('\a')
						i++
					case 'b':
						b.WriteByte('\b')
						i++
					case 'e', 'E':
						b.WriteByte('\x1b')
						i++
					case 'f':
						b.WriteByte('\f')
						i++
					case 'n':
						b.WriteByte('\n')
						i++
					case 'r':
						b.WriteByte('\r')
						i++
					case 't':
						b.WriteByte('\t')
						i++
					case 'v':
						b.WriteByte('\v')
						i++
					case '\\', '\'', '"', '?':
						b.WriteByte(raw[i])
						i++
					case 'x':
						if i+2 >= len(raw) {
							return bad()
						}
						v, err := strconv.ParseUint(raw[i+1:i+3], 16, 8)
						if err != nil {
							return bad()
						}
						b.WriteByte(byte(v))
						i += 3
					case '0', '1', '2', '3', '4', '5', '6', '7':
						end := i + 1
						for end < len(raw) && end < i+3 && raw[end] >= '0' && raw[end] <= '7' {
							end++
						}
						v, err := strconv.ParseUint(raw[i:end], 8, 8)
						if err != nil {
							return bad()
						}
						b.WriteByte(byte(v))
						i = end
					default:
						return bad()
					}
				}
				if !closed {
					return bad()
				}
				continue
			}
			b.WriteByte(raw[i])
			i++
		case '\\':
			if i+1 >= len(raw) {
				return bad()
			}
			b.WriteByte(raw[i+1])
			i += 2
		default:
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String(), nil
}

func restoreSystemdProxyEnv(ctx context.Context, prev map[string]string) {
	var setArgs, unsetArgs []string
	for _, name := range proxyVarNames {
		if val, ok := prev[name]; ok {
			setArgs = append(setArgs, name+"="+val)
		} else {
			unsetArgs = append(unsetArgs, name)
		}
	}
	if len(setArgs) > 0 {
		_ = command(ctx, "systemctl", append([]string{"set-environment"}, setArgs...)...)
	}
	if len(unsetArgs) > 0 {
		_ = command(ctx, "systemctl", append([]string{"unset-environment"}, unsetArgs...)...)
	}
}
