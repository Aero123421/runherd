package github

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/github/githubtest"
)

func TestCommandSigner(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"sh", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs ", tool)
		}
	}
	g := githubtest.New(t)
	key := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(key, g.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(script string) error {
		signer := CommandSigner(githubtest.ClientID, []string{"sh", "-c", script, key})
		_, err := newREST(App{URL: g.URL, Signer: signer}, g.HTTP()).installations(t.Context())
		return err
	}
	if err := check(`openssl dgst -sha256 -sign "$0" | openssl base64`); err != nil {
		t.Error(err)
	}
	if err := check(`echo "no access to the key" >&2; exit 3`); err == nil || !strings.Contains(err.Error(), "sign_command: exit status 3") || strings.Contains(err.Error(), "no access to the key") {
		t.Fatalf("unexpected error: %v", err)
	}
}
