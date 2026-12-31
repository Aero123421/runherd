package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func (h *Helper) existingGuestNoProxy() []string {
	existing := noProxyFromEnv(os.Environ())
	return append(existing, readHKCUNoProxy()...)
}

func readHKCUNoProxy() []string {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	var out []string
	// Windows registry value names are case-insensitive; read once.
	if val, _, err := k.GetStringValue("NO_PROXY"); err == nil && val != "" {
		out = append(out, val)
	}
	return out
}

// applyGitLabProxy sets proxy variables in the current process and in the job
// user's HKCU\Environment registry key (never machine-wide HKLM), restoring
// prior values when the GitLab session ends.
func (h *Helper) applyGitLabProxy(_ context.Context, env []string) (func(), error) {
	if err := setProcessEnv(env); err != nil {
		return nil, err
	}
	return setHKCUProxyEnv(env)
}

type savedRegValue struct {
	name    string
	existed bool
	val     string
	valType uint32
}

func setHKCUProxyEnv(env []string) (func(), error) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return nil, fmt.Errorf("open user Environment registry key: %w", err)
	}
	defer k.Close()

	// Windows registry names are case-insensitive, so deduplicate before saving
	// prior values and applying updates.
	var saved []savedRegValue
	seen := map[string]bool{}
	var ordered []struct{ name, value string }
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		ordered = append(ordered, struct{ name, value string }{name: name, value: value})
	}
	for _, kv := range ordered {
		val, valType, err := k.GetStringValue(kv.name)
		switch {
		case err == nil:
			saved = append(saved, savedRegValue{name: kv.name, existed: true, val: val, valType: valType})
		case errors.Is(err, registry.ErrNotExist):
			saved = append(saved, savedRegValue{name: kv.name, existed: false})
		default:
			return nil, fmt.Errorf("read user environment variable %s: %w", kv.name, err)
		}
	}

	restore := func() {
		rk, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.SET_VALUE)
		if err != nil {
			return
		}
		defer rk.Close()
		for _, s := range saved {
			if !s.existed {
				_ = rk.DeleteValue(s.name)
				continue
			}
			if s.valType == registry.EXPAND_SZ {
				_ = rk.SetExpandStringValue(s.name, s.val)
			} else {
				_ = rk.SetStringValue(s.name, s.val)
			}
		}
	}

	for _, kv := range ordered {
		// REG_SZ avoids expanding '%' sequences such as URL-encoded credentials.
		if err := k.SetStringValue(kv.name, kv.value); err != nil {
			restore()
			return nil, fmt.Errorf("set user environment variable %s: %w", kv.name, err)
		}
	}
	return restore, nil
}
