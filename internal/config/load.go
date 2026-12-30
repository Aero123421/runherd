// Package config reads the two configuration files, server.yaml and agent.yaml.
//
// Every option has a working default, unknown options are errors, and secrets
// are never written into the file itself: options that need one name a file or a
// command.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"go.yaml.in/yaml/v3"
)

// Log chooses how much is logged and in which form.
type Log struct {
	Level  string `yaml:"level,omitempty"`  // debug, info, warn, error
	Format string `yaml:"format,omitempty"` // text, json
	// File gets the log instead of standard error. It is replaced when it has
	// 20 MiB; the old one stays next to it with the ending .old.
	File string `yaml:"file,omitempty"`
}

func (l *Log) setDefaults() {
	if l.Level == "" {
		l.Level = "info"
	}
	if l.Format == "" {
		l.Format = "text"
	}
}

func (l Log) validate() error {
	return errors.Join(
		oneOf("log.level", l.Level, "debug", "info", "warn", "error"),
		oneOf("log.format", l.Format, "text", "json"),
	)
}

// decode reads YAML strictly. Empty input leaves v as it is.
func decode(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return errors.New("only one YAML document is allowed")
	}
	return nil
}

func load(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := decode(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func oneOf(name, got string, allowed ...string) error {
	for _, a := range allowed {
		if got == a {
			return nil
		}
	}
	return fmt.Errorf("%s: %q is not one of %v", name, got, allowed)
}

// DefaultDir is where a component keeps its data: a directory of the system when
// it runs as a service or as root, and a personal one otherwise.
func DefaultDir(component string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramData"), "Runherd", component)
	}
	// systemd sets this, also for a service without root's rights.
	if dir := os.Getenv("STATE_DIRECTORY"); filepath.Base(dir) == component {
		return dir
	}
	if os.Geteuid() == 0 {
		if runtime.GOOS == "darwin" {
			return filepath.Join("/Library/Application Support/Runherd", component)
		}
		return filepath.Join("/var/lib/runherd", component)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "runherd", component)
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library/Application Support/Runherd", component)
	}
	return filepath.Join(home, ".local/share/runherd", component)
}

// DefaultFile is where a component looks for its configuration.
func DefaultFile(component string) string {
	switch runtime.GOOS {
	case "windows", "darwin":
		return DefaultDir(component) + ".yaml"
	default:
		return filepath.Join("/etc/runherd", component+".yaml")
	}
}
