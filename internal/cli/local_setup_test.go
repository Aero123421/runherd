package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerCommandServiceRefusesMissingDB(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "unmounted")
	cfgFile := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(cfgFile, []byte("data_dir: "+dir+"\nui:\n  listen: \"off\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := (&cli{}).serverCommand()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--service", "--config", cfgFile})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "database is unavailable or uninitialized") {
		t.Fatalf("server --service with missing DB: err = %v", err)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("server --service created missing data_dir %s", dir)
	}
}
