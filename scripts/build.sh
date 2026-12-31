#!/bin/sh
# Builds Runherd for one system: build.sh GOOS GOARCH DIRECTORY
#
# An agent puts a small helper into its virtual machines. The program carries the
# helpers for the guests that its system can run, so they are built first.
set -eu
cd "$(dirname "$0")/.."

os=$1 arch=$2
mkdir -p "$3"
out=$(cd "$3" && pwd)
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}

case $os/$arch in
linux/amd64) guests=linux/amd64 ;;
linux/arm64) guests=linux/arm64 ;;
darwin/arm64) guests="darwin/arm64 linux/arm64" ;;
windows/amd64) guests="windows/amd64 linux/amd64" ;;
*)
	echo "Runherd does not run on $os/$arch." >&2
	exit 1
	;;
esac

compile() { # GOOS GOARCH OUTPUT PACKAGE [FLAGS]
	system=$1 processor=$2 output=$3 package=$4
	shift 4
	CGO_ENABLED=0 GOOS=$system GOARCH=$processor go build -trimpath \
		-ldflags "-s -w -X github.com/Aero123421/runherd/internal/version.Version=$version" -o "$output" "$@" "$package"
}

# The helpers appear in the source tree only for the compiler.
overlay=$out/helpers.json
{
	printf '{"Replace": {'
	comma=
	for guest in $guests; do
		name=runherd-guest-$(echo "$guest" | sed 's/darwin/macos/; s/amd64/x64/; s,/,-,')
		compile "${guest%/*}" "${guest#*/}" "$out/helpers/$name" ./cmd/runherd-guest >&2
		printf '%s"%s": "%s"' "$comma" "$PWD/internal/guestbin/bin/$name" "$out/helpers/$name"
		comma=', '
	done
	printf '}}\n'
} >"$overlay"

suffix=
[ "$os" != windows ] || suffix=.exe
# In a container there are no time zones but its own.
compile "$os" "$arch" "$out/runherd$suffix" ./cmd/runherd -tags timetzdata -overlay "$overlay"
compile "$os" "$arch" "$out/fleeting-plugin-runherd$suffix" ./cmd/fleeting-plugin-runherd
