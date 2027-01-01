package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The examples describe Linux service paths, network defaults and VFIO
// devices even when these tests run on a Mac.
func finishExample(c interface{ Finish() error }) error {
	if a, ok := c.(*Agent); ok {
		return a.FinishForOS("linux")
	}
	return c.Finish()
}

// TestDocumentation keeps docs/configuration.md true: every option is in it, the
// examples are valid, and what is not marked as an example is the default.
func TestDocumentation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths are those of Linux")
	}
	text, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	// The defaults that are documented are those of a service on Linux.
	server, agent := Server{DataDir: "/var/lib/runherd/server"}, Agent{DataDir: "/var/lib/runherd/agent"}
	for name, c := range map[string]struct {
		documented, defaults interface{ Finish() error }
	}{
		"server.yaml": {&Server{}, &server},
		"agent.yaml":  {&Agent{}, &agent},
	} {
		var all strings.Builder
		for _, m := range regexp.MustCompile("(?s)```yaml "+name+"\n(.*?)```").FindAllSubmatch(text, -1) {
			all.Write(m[1])
		}
		if err := decode([]byte(all.String()), c.documented); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := finishExample(c.documented); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := finishExample(c.defaults); err != nil {
			t.Fatal(err)
		}

		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(all.String()), &doc); err != nil {
			t.Fatal(err)
		}
		documented := map[string]*yaml.Node{} // nil: only an example
		leaves(doc.Content[0], "", false, documented)
		for _, option := range options(reflect.TypeOf(c.documented).Elem(), "") {
			// The command that prints the master key excludes the file.
			if _, ok := documented[option]; !ok && option != "master_key.command" {
				t.Errorf("%s: %s is not documented", name, option)
			}
		}

		var defaults yaml.Node
		b, _ := yaml.Marshal(c.defaults)
		if err := yaml.Unmarshal(b, &defaults); err != nil {
			t.Fatal(err)
		}
		want := map[string]*yaml.Node{}
		leaves(defaults.Content[0], "", false, want)
		for option, node := range documented {
			if node == nil {
				continue
			}
			got, def := value(node), "" // empty values are left out
			if w := want[option]; w != nil {
				def = value(w)
			}
			if got != def && !(def == "" && got == "false") {
				t.Errorf("%s: %s is %s in the documentation, but the default is %s", name, option, got, def)
			}
		}
	}
}

// TestExamples checks everything in the guides that says which file it belongs to.
func TestExamples(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths are those of Linux")
	}
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile("(?ms)^ *```yaml\n *# (server|agent)\\.yaml.*?\n(.*?)^ *```").FindAllSubmatch(text, -1) {
			found++
			var c interface{ Finish() error } = &Server{}
			if string(m[1]) == "agent" {
				c = &Agent{}
			}
			if err := errors.Join(decode(m[2], c), finishExample(c)); err != nil {
				t.Errorf("%s: %v in\n%s", filepath.Base(file), err, m[2])
			}
		}
	}
	if found < 10 {
		t.Errorf("found only %d examples", found)
	}
}

// leaves collects the options below a mapping. An option whose comment starts
// with "example" gets no value, nor does anything below it.
func leaves(n *yaml.Node, prefix string, example bool, out map[string]*yaml.Node) {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			comment := strings.TrimLeft(k.LineComment+v.LineComment, "# ")
			ex := example || strings.HasPrefix(comment, "example")
			at := prefix + k.Value
			if out[at] = v; ex || v.Kind == yaml.MappingNode {
				out[at] = nil
			}
			if v.Kind != yaml.ScalarNode {
				leaves(v, at+".", ex, out)
			}
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			if c.Kind == yaml.MappingNode {
				leaves(c, prefix, true, out)
			}
		}
	}
}

func value(n *yaml.Node) string {
	if n.Kind == yaml.ScalarNode {
		return n.Value
	}
	var out []string
	for _, c := range n.Content {
		out = append(out, value(c))
	}
	return fmt.Sprint(out)
}

// options lists every key that a configuration can have. The names in maps are up
// to people and appear as they are in the documentation, so what is below them is
// looked up by its last part only.
func options(t reflect.Type, prefix string) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if f.Anonymous {
			out = append(out, options(f.Type, prefix)...)
			continue
		}
		at, ft := prefix+tag, f.Type
		out = append(out, at)
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice {
			ft = ft.Elem()
		}
		example := map[string]string{"sizes": "build-server", "warm": "runherd-linux", "images": "linux-x64"}[at]
		if ft.Kind() == reflect.Map && example != "" {
			ft, at = ft.Elem(), at+"."+example
		}
		if ft.Kind() == reflect.Struct && !ft.Implements(reflect.TypeFor[yaml.Marshaler]()) { // such as Hours
			out = append(out, options(ft, at+".")...)
		}
	}
	return out
}

func TestAgentPlatformDefaultsAndGPU(t *testing.T) {
	for _, osName := range []string{"linux", "darwin", "windows"} {
		t.Run(osName, func(t *testing.T) {
			a := Agent{Name: "example", DataDir: t.TempDir()}
			if err := a.FinishForOS(osName); err != nil {
				t.Fatal(err)
			}
			if (a.Network.Subnet == "") != (osName == "darwin") {
				t.Fatalf("unexpected subnet %q", a.Network.Subnet)
			}
			a.GPUs = []GPU{{ID: "gpu0", Class: "rtx", Devices: []string{"0000:01:00.0"}}}
			err := a.FinishForOS(osName)
			if osName == "linux" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
				t.Fatalf("expected unsupported GPU error, got %v", err)
			}
		})
	}
}
