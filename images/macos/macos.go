// Package macos holds the script that turns a macOS image for Tart into one that
// runs jobs.
package macos

import _ "embed"

// Provision runs as root in a VM, once per image.
//
//go:embed provision.sh
var Provision string
