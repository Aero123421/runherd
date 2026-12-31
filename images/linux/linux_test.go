package linux

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	// Unsafe build IDs cannot inject extra meta-data YAML keys.
	bad := read(api.ImageBuild{ID: "img-1\nruncmd: [evil]\n#comment"})
	meta := bad["meta-data"]
	if strings.Count(meta, "\n") != 2 || strings.Contains(meta, "runcmd") {
		t.Errorf("meta-data was not sanitized: %q", meta)
	}
}

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"img-1":                    true,
		"img_01.test-2":            true,
		"":                         false,
		"-bad":                     false,
		"img 1":                    false,
		"img-1\nlocal-hostname: x": false,
		"img:1":                    false,
		strings.Repeat("a", 129):   false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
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
	if _, err := Result([]byte("runherd-image  ok runner=1 done=1\n"), ""); err == nil || !strings.Contains(err.Error(), "invalid ID") {
		t.Errorf("empty ID should be rejected, got %v", err)
	}
}

func TestProvisionHardening(t *testing.T) {
	src := string(provision)
	for _, want := range []string{
		"--proto '=https' --proto-redir '=https'",
		"bash -eo pipefail /tmp/custom",
		"9DC858229FC7DD38854AE2D88D81803C0EBFCD88",
		"2C6106201985B60E6C7AC87323F3D4EA75716059",
		"7F38BBB59D064DBCB3D84D725612B36462313325",
		"yarn_version=1.22.22",
		"yarn_integrity=sha512-prL3kGtyG7o9Z9Sv8IPfBNrWTDmXB4Qbes8A9rEzt6wkJV8mUvoirjU0Mp3GGAU06Y0XQyA3/2/RQFVuK7MTfg==",
		"--ignore-scripts /tmp/yarn.tgz",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("provision.sh missing %q", want)
		}
	}
	if strings.Contains(src, "bash -e /tmp/custom") {
		t.Error("custom provision still runs without pipefail")
	}
}

func TestProvisionFunctions(t *testing.T) {
	extractFunc := func(name string) string {
		t.Helper()
		lines := strings.Split(string(provision), "\n")
		start := -1
		for i, l := range lines {
			if l == name+"() {" {
				start = i
				break
			}
		}
		if start < 0 {
			t.Fatalf("function %s not found in provision.sh", name)
		}
		for i := start + 1; i < len(lines); i++ {
			if lines[i] == "}" {
				return strings.Join(lines[start:i+1], "\n")
			}
		}
		t.Fatalf("end of function %s not found", name)
		return ""
	}
	dir := t.TempDir()
	// Verify download rejects invalid/missing checksums without calling fetch.
	script := "set -euo pipefail\n" +
		"fetch() { echo FETCH_CALLED >&2; return 99; }\n" +
		extractFunc("download") + "\n" +
		"download https://example.invalid/f '' " + filepath.Join(dir, "out") + "\n"
	if out, err := exec.Command("bash", "-c", script).CombinedOutput(); err == nil || strings.Contains(string(out), "FETCH_CALLED") || !strings.Contains(string(out), "no valid SHA-256 checksum") {
		t.Errorf("download should reject empty checksum before fetch: err=%v out=%s", err, out)
	}
	script = "set -euo pipefail\n" +
		"fetch() { echo FETCH_CALLED >&2; return 99; }\n" +
		extractFunc("download") + "\n" +
		"download https://example.invalid/f " + strings.Repeat("z", 64) + " " + filepath.Join(dir, "out") + "\n"
	if out, err := exec.Command("bash", "-c", script).CombinedOutput(); err == nil || strings.Contains(string(out), "FETCH_CALLED") || !strings.Contains(string(out), "no valid SHA-256 checksum") {
		t.Errorf("download should reject non-hex checksum before fetch: err=%v out=%s", err, out)
	}

	// Verify verify_key logic with a stub gpg outputting --with-colons lines.
	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	const (
		good1 = "9DC858229FC7DD38854AE2D88D81803C0EBFCD88"
		good2 = "7F38BBB59D064DBCB3D84D725612B36462313325"
		sub1  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		evil  = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	)
	fakeGPG := filepath.Join(fakeBin, "gpg")
	// gpg is called as `gpg --batch --no-options --show-keys --with-colons "$file"`, so file is $5.
	if err := os.WriteFile(fakeGPG, []byte("#!/bin/sh\ncat \"$5\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	verify := func(colons string, allow ...string) (string, error) {
		f := filepath.Join(dir, "keys")
		if err := os.WriteFile(f, []byte(colons), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{f}
		args = append(args, allow...)
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+extractFunc("verify_key")+"\nverify_key \"$@\"", "--")
		cmd.Args = append(cmd.Args, args...)
		cmd.Env = append(os.Environ(), "PATH="+fakeBin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	pubLine := func(fpr string) string { return "pub::::::::::::\nfpr:::::::::" + fpr + ":\n" }
	subLine := func(fpr string) string { return "sub::::::::::::\nfpr:::::::::" + fpr + ":\n" }
	if out, err := verify(pubLine(good1)+subLine(sub1), good1); err != nil {
		t.Errorf("valid primary key with subkey should pass: %v\n%s", err, out)
	}
	if out, err := verify(pubLine(strings.ToLower(good1)), good1); err != nil {
		t.Errorf("lowercase primary key fingerprint should match uppercase allowlist: %v\n%s", err, out)
	}
	if out, err := verify(pubLine(good1)+pubLine(good2), good1, strings.ToLower(good2)); err != nil {
		t.Errorf("multiple allowed primary keys should pass: %v\n%s", err, out)
	}
	if out, err := verify(pubLine(good1)+pubLine(evil), good1, good2); err == nil || !strings.Contains(out, "unexpected GPG key fingerprint: "+evil) {
		t.Errorf("keyring containing an unpinned primary key must fail with unexpected fingerprint error: err=%v out=%s", err, out)
	}
	if out, err := verify(subLine(good1), good1); err == nil || strings.Contains(out, "bad substitution") {
		t.Errorf("keyring with no primary key must fail cleanly: err=%v out=%s", err, out)
	}
	if out, err := verify("", good1); err == nil || strings.Contains(out, "bad substitution") {
		t.Errorf("empty keyring must fail cleanly: err=%v out=%s", err, out)
	}

	// Verify bash -eo pipefail fails when first command in pipeline fails.
	custom := filepath.Join(dir, "custom")
	if err := os.WriteFile(custom, []byte("false | true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("bash", "-eo", "pipefail", custom).Run(); err == nil {
		t.Error("expected bash -eo pipefail to fail on `false | true`")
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
