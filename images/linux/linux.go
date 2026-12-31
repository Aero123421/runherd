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
	"regexp"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/iso"
)

//go:embed provision.sh
var provision []byte

//go:embed user-data
var userData []byte

// SeedLabel is how cloud-init and provision.sh find the disk with the seed.
const SeedLabel = "cidata"

var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidID reports whether id is safe to embed in cloud-init meta-data and match
// on the build console.
func ValidID(id string) bool {
	return validID.MatchString(id)
}

func cleanID(id string) string {
	if ValidID(id) {
		return id
	}
	return ""
}

// Seed returns the files for the disk that prepares an image. The ID of the build
// marks the result on the console.
func Seed(b api.ImageBuild) []iso.File {
	files := []iso.File{
		iso.Bytes("user-data", userData),
		iso.Bytes("meta-data", fmt.Appendf(nil, "instance-id: %s\nlocal-hostname: runherd\n", cleanID(b.ID))),
		iso.Bytes("provision.sh", provision),
	}
	if strings.TrimSpace(b.Provision) != "" {
		files = append(files, iso.Bytes("custom", []byte(b.Provision)))
	}
	if b.CA != "" {
		files = append(files, iso.Bytes("ca", []byte(b.CA)))
	}
	if b.Proxy != nil {
		files = append(files, iso.Bytes("proxy", []byte(strings.Join(b.Proxy.Environment(), "\n")+"\n")))
	}
	return files
}

// Result looks for the line that says how the preparation went, and returns the
// versions of what was installed, by name. Without such a line it failed.
func Result(console []byte, id string) (map[string]string, error) {
	if !ValidID(id) {
		return nil, errors.New("the build has an invalid ID")
	}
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
