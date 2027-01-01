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
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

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
	var doc yaml.Node
	nd := yaml.NewDecoder(bytes.NewReader(data))
	if err := nd.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := nd.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return errors.New("only one YAML document is allowed")
	}
	if len(doc.Content) > 0 {
		if err := checkYAMLNode(doc.Content[0], reflect.TypeOf(v), 0); err != nil {
			return err
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

var yamlUnmarshalerType = reflect.TypeFor[yaml.Unmarshaler]()

// checkYAMLNode prevents silent coercions that yaml/v3 allows when decoding
// into Go structs, such as truncating floats into integers (0.5 -> 0) or
// accepting .nan / .inf for finite float fields.
func checkYAMLNode(n *yaml.Node, t reflect.Type, depth int) error {
	if depth > 64 {
		return at(n, errors.New("YAML nesting is too deep"))
	}
	for n.Kind == yaml.AliasNode {
		if n.Alias == nil || depth > 64 {
			return at(n, errors.New("invalid YAML alias"))
		}
		n = n.Alias
		depth++
	}
	for t.Kind() == reflect.Pointer {
		if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			return nil
		}
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(yamlUnmarshalerType) || t.Implements(yamlUnmarshalerType) {
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			return nil
		}
		if n.Kind != yaml.MappingNode {
			return at(n, errors.New("must be a mapping"))
		}
		fields := structYAMLFields(t)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, val := n.Content[i], n.Content[i+1]
			if k.Tag == "!!merge" {
				if val.Kind == yaml.SequenceNode {
					for _, elem := range val.Content {
						if err := checkYAMLNode(elem, t, depth+1); err != nil {
							return err
						}
					}
				} else if err := checkYAMLNode(val, t, depth+1); err != nil {
					return err
				}
				continue
			}
			if ft, ok := fields[k.Value]; ok {
				if err := checkYAMLNode(val, ft, depth+1); err != nil {
					return err
				}
			}
		}
	case reflect.Map:
		if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			return nil
		}
		if n.Kind != yaml.MappingNode {
			return at(n, errors.New("must be a mapping"))
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := checkYAMLNode(n.Content[i], t.Key(), depth+1); err != nil {
				return err
			}
			if err := checkYAMLNode(n.Content[i+1], t.Elem(), depth+1); err != nil {
				return err
			}
		}
	case reflect.Slice:
		if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			return nil
		}
		if n.Kind != yaml.SequenceNode {
			return at(n, errors.New("must be a list"))
		}
		for _, elem := range n.Content {
			if err := checkYAMLNode(elem, t.Elem(), depth+1); err != nil {
				return err
			}
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!int" {
			return at(n, fmt.Errorf("must be a whole number, got %q", n.Value))
		}
	case reflect.Float32, reflect.Float64:
		if n.Kind != yaml.ScalarNode || (n.Tag != "!!int" && n.Tag != "!!float") {
			return at(n, fmt.Errorf("must be a finite number, got %q", n.Value))
		}
		var f float64
		if err := n.Decode(&f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return at(n, fmt.Errorf("must be a finite number, got %q", n.Value))
		}
	case reflect.Bool:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
			return at(n, fmt.Errorf("must be true or false, got %q", n.Value))
		}
	case reflect.String:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
			return at(n, errors.New("must be a string"))
		}
	}
	return nil
}

func structYAMLFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	var walk func(reflect.Type)
	walk = func(st reflect.Type) {
		for i := range st.NumField() {
			f := st.Field(i)
			if f.PkgPath != "" && !f.Anonymous {
				continue
			}
			tag := f.Tag.Get("yaml")
			if tag == "-" {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			if strings.Contains(opts, "inline") {
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					walk(ft)
					continue
				}
			}
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			out[name] = f.Type
		}
	}
	walk(t)
	return out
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
