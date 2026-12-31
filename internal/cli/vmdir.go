package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/private"
)

const vmDirFile = "vm_dir"

// validateServiceAgentPaths ensures agent service paths are absolute, matching
// the server service check in define.
func validateServiceAgentPaths(file string, cfg config.Agent) error {
	if !filepath.IsAbs(cfg.DataDir) || !filepath.IsAbs(cfg.VMDir) || (cfg.Log.File != "" && !filepath.IsAbs(cfg.Log.File)) {
		return fmt.Errorf("%s: data_dir, vm_dir and log.file must be absolute paths for a service", file)
	}
	return nil
}

func vmDirStateFile(dataDir string) string {
	return filepath.Join(dataDir, vmDirFile)
}

func readLastVMDir(dataDir string) (string, error) {
	b, err := os.ReadFile(vmDirStateFile(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(string(b))
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s: recorded vm_dir %q must be an absolute path", vmDirStateFile(dataDir), dir)
	}
	return filepath.Clean(dir), nil
}

func saveLastVMDir(dataDir, vmDir string) error {
	if err := private.Dir(dataDir); err != nil {
		return err
	}
	return private.Write(vmDirStateFile(dataDir), []byte(filepath.Clean(vmDir)+"\n"))
}

// hasVMEntries reports whether dir still holds agent or backend VM records.
// Empty backend scaffolding directories and reach.json are ignored.
func hasVMEntries(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() {
			if strings.HasSuffix(name, ".json") && name != "reach.json" {
				return true, nil
			}
			continue
		}
		// QEMU stores each VM record at <vm_dir>/<id>/vm.json.
		if _, err := os.Stat(filepath.Join(dir, name, "vm.json")); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return true, err
		}
	}
	// Tart uses <vm_dir>/guests and <vm_dir>/tart/vms; Hyper-V uses <vm_dir>/hyperv/vms.
	for _, sub := range []string{"guests", filepath.Join("tart", "vms"), filepath.Join("hyperv", "vms")} {
		subEntries, err := os.ReadDir(filepath.Join(dir, sub))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return true, err
		}
		if len(subEntries) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// effectiveVMDir returns the vm_dir the agent should use and persists it.
// If vm_dir changed while the previously recorded directory still holds VMs (or
// cannot be inspected), the previous directory is retained so running VMs are
// not orphaned.
func effectiveVMDir(cfg config.Agent, log *slog.Logger) (string, error) {
	want := cfg.VMDir
	if !filepath.IsAbs(want) {
		abs, err := filepath.Abs(want)
		if err != nil {
			return "", err
		}
		want = abs
	}
	want = filepath.Clean(want)
	last, err := readLastVMDir(cfg.DataDir)
	if err != nil {
		return "", err
	}
	if last != "" && last != want {
		busy, err := hasVMEntries(last)
		if err != nil {
			log.Warn("cannot inspect previous vm_dir; keeping it until it can be checked", "previous", last, "configured", want, "error", err)
			return last, nil
		}
		if busy {
			log.Warn("vm_dir changed while virtual machines remain in the previous directory; keeping it until they are gone", "previous", last, "configured", want)
			return last, nil
		}
	}
	if last == want {
		return want, nil
	}
	if err := saveLastVMDir(cfg.DataDir, want); err != nil {
		return "", err
	}
	return want, nil
}

// cleanAgentVMDirs cleans both the previously recorded vm_dir (if different)
// and cfg.VMDir so stop/remove do not orphan VMs after a vm_dir change.
// When forGood is true, backend network teardown runs only once on cfg.
func cleanAgentVMDirs(ctx context.Context, cfg config.Agent, forGood bool, cleanFn func(context.Context, config.Agent, bool) (int, error)) (int, error) {
	last, err := readLastVMDir(cfg.DataDir)
	if err != nil {
		return 0, fmt.Errorf("cannot read previous vm_dir state: %w", err)
	}
	cur := filepath.Clean(cfg.VMDir)
	total := 0
	different := last != "" && last != cur
	if different {
		oldCfg := cfg
		oldCfg.VMDir = last
		ran, err := cleanFn(ctx, oldCfg, false)
		total += ran
		if err != nil {
			return total, err
		}
	}
	ran, err := cleanFn(ctx, cfg, forGood)
	total += ran
	if err != nil {
		return total, err
	}
	if different && filepath.IsAbs(cfg.VMDir) {
		if busy, err := hasVMEntries(last); err == nil && !busy {
			_ = saveLastVMDir(cfg.DataDir, cur)
		}
	}
	return total, nil
}
