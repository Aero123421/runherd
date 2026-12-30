// Package id makes identifiers and secrets.
package id

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
)

var enc = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// New returns prefix-xxxxxxxxxxxxxxxx with 80 random bits. It is lower case and
// safe as a host name, a file name and a runner name.
func New(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return prefix + "-" + enc.EncodeToString(b[:])
}

// Secret returns 256 random bits, URL safe.
func Secret() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
