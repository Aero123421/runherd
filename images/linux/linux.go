// Package linux turns a Linux cloud image into one that Runherd starts jobs in.
//
// The cloud image boots once with a second disk that cloud-init understands. From
// there it starts provision.sh, which installs everything, cleans up, says on the
// console how it went, and switches the machine off.
package linux

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"runherd/internal/iso"
)

//go:embed provision.sh
var provision []byte

//go:embed user-data
var userData []byte

// SeedLabel is how cloud-init and provision.sh find the disk with the seed.
const SeedLabel = "cidata"

// Seed returns the files for the disk that prepares an image. id marks the result
// on the console. custom is a script that runs as root after everything else is
// installed; it may be empty.
func Seed(id, custom string) []iso.File {
	files := []iso.File{
		iso.Bytes("user-data", userData),
		iso.Bytes("meta-data", fmt.Appendf(nil, "instance-id: %s\nlocal-hostname: runherd\n", id)),
		iso.Bytes("provision.sh", provision),
	}
	if strings.TrimSpace(custom) != "" {
		files = append(files, iso.Bytes("custom", []byte(custom)))
	}
	return files
}

// Result looks for the line that says how the preparation went, and returns the
// versions of what was installed, by name. Without such a line it failed.
func Result(console []byte, id string) (map[string]string, error) {
	for line := range strings.Lines(string(console)) {
		// Something else may have written into the same line before.
		_, rest, ok := strings.Cut(line, "runherd-image "+id+" ")
		if !ok {
			continue
		}
		what, rest, _ := strings.Cut(strings.TrimSpace(rest), " ")
		if what != "ok" {
			return nil, errors.New("the installation failed " + rest)
		}
		versions := map[string]string{}
		for _, field := range strings.Fields(rest) {
			if name, version, ok := strings.Cut(field, "="); ok {
				versions[name] = version
			}
		}
		if versions["runner"] != "" && versions["done"] != "" { // the line is complete
			return versions, nil
		}
	}
	return nil, errors.New("the VM switched itself off before everything was installed")
}
