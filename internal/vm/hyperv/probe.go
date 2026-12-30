package hyperv

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"runherd/internal/api"
)

// facts are what the script finds out about this machine.
type facts struct {
	Administrator bool   `json:"administrator"`
	Server        bool   `json:"server"`
	Home          bool   `json:"home"`
	Service       string `json:"service"`    // state of the Hyper-V service, empty when it is not installed
	Module        bool   `json:"module"`     // the cmdlets are installed
	Hypervisor    bool   `json:"hypervisor"` // it runs
	Feature       string `json:"feature"`    // state of the Windows feature, only if one of these is missing
	Firmware      bool   `json:"firmware"`   // allows virtualization, only known without a hypervisor
	NATs          []nat  `json:"nats"`
}

// problem says what keeps this machine from running VMs, and what helps.
func (f facts) problem() error {
	install := "`Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All`"
	if f.Server {
		install = "`Install-WindowsFeature -Name Hyper-V -IncludeManagementTools`"
	}
	switch {
	case !f.Administrator:
		return errors.New("using Hyper-V needs administrator rights: run the agent as a service or from an elevated prompt")
	case f.Service == "" && f.Home:
		return errors.New("Windows Home has no Hyper-V: use Windows Pro, Enterprise or Server")
	case f.Feature == "EnablePending":
		return errors.New("Hyper-V is installed but not active yet: restart this machine")
	case f.Service == "" || !f.Module:
		return fmt.Errorf("Hyper-V is not completely installed: run %s in an elevated PowerShell and restart this machine", install)
	case !f.Hypervisor && !f.Firmware:
		return errors.New("virtualization is turned off: enable it in the firmware settings of this machine (Intel VT-x, AMD-V or SVM)")
	case !f.Hypervisor:
		return errors.New("Hyper-V is installed but its hypervisor does not run: run `bcdedit /set hypervisorlaunchtype auto` in an elevated prompt and restart this machine")
	case f.Service != "Running":
		return errors.New("the service of Hyper-V does not run: start it with `Start-Service vmms`")
	}
	return nil
}

// Probe implements vm.Backend. It is asked often, so what the script found holds
// for a minute.
func (b *Backend) Probe(ctx context.Context) (api.BackendFacts, error) {
	none := api.BackendFacts{Name: b.Name()}
	if runtime.GOARCH != "amd64" {
		return none, errors.New("Windows on ARM is not supported yet")
	}
	b.probing.Lock()
	defer b.probing.Unlock()
	if b.probed.IsZero() || time.Since(b.probed) > time.Minute {
		var f facts
		if err := b.shell.call(ctx, time.Minute, "probe", nil, &f); err != nil {
			return none, fmt.Errorf("cannot ask Windows about Hyper-V: %w", err)
		}
		b.facts, b.probed = f, time.Now()
	}
	s, err := b.look()
	b.mu.Lock()
	noNAT := b.noNAT
	b.mu.Unlock()
	if err = errors.Join(err, b.facts.problem()); err == nil {
		if err = overlap(b.subnet, s.adapters); err == nil {
			if _, err = planNAT(b.subnet, b.facts.NATs); err == nil {
				err = noNAT
			}
		}
	}
	if err != nil {
		return none, err
	}
	return api.BackendFacts{Name: b.Name(), Guests: []api.Platform{{OS: api.Windows, Arch: api.X64}, {OS: api.Linux, Arch: api.X64}}}, nil
}

// explain replaces an error by the reason that Probe finds for it.
func (b *Backend) explain(ctx context.Context, err error) error {
	if _, why := b.Probe(ctx); why != nil {
		return why
	}
	return err
}
