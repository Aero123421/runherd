#!/bin/sh
# Builds everything that a release consists of into dist/release.
# VERSION=v1.2.3 names it.
set -eu
cd "$(dirname "$0")/.."

VERSION=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
case "$VERSION" in
"" | *[!A-Za-z0-9._+-]*)
	echo "invalid VERSION: $VERSION" >&2
	exit 1
	;;
esac
export VERSION
if command -v sha256sum >/dev/null; then
	checksum() { sha256sum "$@"; }
elif command -v shasum >/dev/null; then
	checksum() { shasum -a 256 "$@"; }
else
	echo 'Install sha256sum or shasum to build a release.' >&2
	exit 1
fi
out=dist/release
rm -rf "$out"
mkdir -p "$out"

for target in linux/amd64 linux/arm64 darwin/arm64 windows/amd64; do
	os=${target%/*} arch=${target#*/}
	name=$(echo "$os-$arch" | sed 's/darwin/macos/; s/amd64/x64/')
	suffix=
	[ "$os" != windows ] || suffix=.exe
	echo "Building $name"
	scripts/build.sh "$os" "$arch" "dist/build/$os-$arch"
	for program in runherd fleeting-plugin-runherd; do
		cp "dist/build/$os-$arch/$program$suffix" "$out/$program-$name$suffix"
	done
done

scripts/notices.sh >"$out/THIRD-PARTY-NOTICES.txt"
cp LICENSE "$out/LICENSE.txt"

# Packages for Linux distributions. Their versions start with a digit.
number=$(echo "$VERSION" | sed 's/^v//')
case $number in [0-9]*) ;; *) number=0.0.0-$number ;; esac
for arch in amd64 arm64; do
	name=linux-$(echo "$arch" | sed 's/amd64/x64/')
	qemu='qemu-system-x86' # as Debian calls it
	rpm_firmware=
	if [ "$arch" = arm64 ]; then
		qemu='qemu-system-arm, qemu-efi-aarch64'
		rpm_firmware=edk2-aarch64
	fi
	for kind in deb rpm; do
		PROGRAMS=dist/build/linux-$arch ARCH=$arch QEMU=$qemu RPM_FIRMWARE=$rpm_firmware NUMBER=$number \
			go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2 package \
			--config packaging/nfpm.yaml --packager "$kind" --target "$out/runherd-$name.$kind"
	done
done

(cd "$out" && checksum -- runherd-* fleeting-plugin-runherd-* *.txt >SHA256SUMS && checksum -c SHA256SUMS >/dev/null)
ls -l "$out"
