package linux

import (
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestSeed(t *testing.T) {
	read := func(b api.ImageBuild) map[string]string {
		got := map[string]string{}
		for _, f := range Seed(b) {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			got[f.Name] = string(data)
		}
		return got
	}
	files := read(api.ImageBuild{
		ID: "img-1", Provision: "apt-get install -y cowsay\n", CA: "a certificate",
		Proxy: &api.Proxy{URL: "http://10.0.0.9:3128", Direct: []string{".lan"}},
	})
	if files["custom"] != "apt-get install -y cowsay\n" {
		t.Errorf("the owner's script is %q", files["custom"])
	}
	// cloud-init ignores user data without this first line.
	if !strings.HasPrefix(files["user-data"], "#cloud-config\n") || !strings.Contains(files["user-data"], SeedLabel) {
		t.Errorf("user-data is %q", files["user-data"])
	}
	// provision.sh reads the ID from here.
	if !strings.HasPrefix(files["meta-data"], "instance-id: img-1\n") {
		t.Errorf("meta-data is %q", files["meta-data"])
	}
	if !strings.HasPrefix(files["provision.sh"], "#!/bin/bash\n") {
		t.Error("there is no script")
	}
	if files["ca"] != "a certificate" {
		t.Errorf("the certificates are %q", files["ca"])
	}
	// provision.sh reads the last line only if it ends like the others.
	if p := files["proxy"]; !strings.Contains(p, "https_proxy=http://10.0.0.9:3128\n") || !strings.HasSuffix(p, ",.lan\n") {
		t.Errorf("the variables for the proxy are %q", p)
	}
	for name := range read(api.ImageBuild{Provision: " \n"}) {
		if name == "custom" || name == "ca" || name == "proxy" {
			t.Errorf("there is a file %s without a reason", name)
		}
	}
}

func TestResult(t *testing.T) {
	const ok = "runherd-image img-1 ok runner=2.339.0 node=v26.15.1 done=1"
	for name, c := range map[string]struct{ console, runner, err string }{
		"ok":              {"boot\n\n" + ok + "\n", "2.339.0", ""},
		"serial line":     {"boot\r\n\r\n" + ok + "\r\n[   99.1] reboot: Power down\r\n", "2.339.0", ""},
		"mixed up":        {"[  12.3] eth0: up" + ok + "\n", "2.339.0", ""},
		"cut, then whole": {"runherd-image img-1 ok runner=2.33\n" + ok + "\n", "2.339.0", ""},
		"cut":             {"runherd-image img-1 ok runner=2.339.0 node=v2", "", "switched itself off"},
		"failed": {"E: no space\nrunherd-image img-1 failed at \"Updating\", line 7\r\n", "",
			`the installation failed at "Updating", line 7`},
		"another build": {"runherd-image img-10 ok runner=1 done=1\nrunherd-image img-0 ok runner=1 done=1\n", "", "switched itself off"},
		"nothing":       {"", "", "switched itself off"},
	} {
		t.Run(name, func(t *testing.T) {
			installed, err := Result([]byte(c.console), "img-1")
			if installed["runner"] != c.runner {
				t.Errorf("runner %q, want %q", installed["runner"], c.runner)
			}
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("error %v, want %q", err, c.err)
			}
		})
	}
}

func TestShellcheck(t *testing.T) {
	shellcheck, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not installed")
	}
	if out, err := exec.Command(shellcheck, "provision.sh").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
