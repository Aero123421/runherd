#!/usr/bin/env bash
# Verify the local release without installing packages or contacting GitHub.
set -euo pipefail
cd "$(dirname "$0")/.."
export release="$PWD/dist/release"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
(cd "$release" && sha256sum --check --strict SHA256SUMS)

for target in x64 arm64; do
	case $target in
		x64) deb_arch=amd64 rpm_arch=x86_64 ;;
		arm64) deb_arch=arm64 rpm_arch=aarch64 ;;
	esac
	base="$release/runherd-linux-$target"
	test "$(dpkg-deb -f "$base.deb" Architecture)" = "$deb_arch"
	test "$(rpm -qp --qf '%{ARCH}' "$base.rpm")" = "$rpm_arch"
	dpkg-deb -x "$base.deb" "$work/deb-$target"
	mkdir "$work/rpm-$target"
	(cd "$work/rpm-$target" && rpm2cpio "$base.rpm" | cpio -idm --quiet --no-absolute-filenames)
	for pkg in deb rpm; do
		root="$work/$pkg-$target/usr"
		for program in runherd fleeting-plugin-runherd; do
			test -x "$root/bin/$program"
			cmp "$root/bin/$program" "$release/$program-linux-$target"
		done
		for doc in LICENSE.txt THIRD-PARTY-NOTICES.txt; do
			cmp "$root/share/doc/runherd/$doc" "$release/$doc"
		done
	done
done

# Substitute local downloads in a disposable copy. Leave installed services alone.
cat >"$work/download" <<'EOF'
#!/bin/sh
set -eu
while [ "$1" != -o ]; do shift; done
cp "$release/${3##*/}" "$2"
EOF
chmod +x "$work/download"
export RUNHERD_DIR="$work/bin" downloader="$work/download"
# shellcheck disable=SC2016 # The test installer expands $downloader at runtime.
sed -e 's/^[[:space:]]*curl_bin=.*/curl_bin=$downloader/' \
    -e 's/^[[:space:]]*systemctl_bin=.*/systemctl_bin=/' install.sh >"$work/install.sh"
sh "$work/install.sh"
cmp "$RUNHERD_DIR/runherd" "$release/runherd-linux-x64"
for ch in $'\a' $'\e' $'\177' $'\n' $'\t'; do
	if RUNHERD_DIR="$work/bin$ch" sh "$work/install.sh" >"$work/output" 2>&1; then
		echo 'Installer accepted a control character in the destination' >&2
		exit 1
	fi
	grep -q 'control characters' "$work/output"
done
