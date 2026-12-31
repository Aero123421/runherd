#!/usr/bin/env bash
# Prints the licences of all modules and subpackages that end up in the programs.
set -euo pipefail
cd "$(dirname "$0")/.."

packages=$(
	for target in linux/amd64 linux/arm64 darwin/arm64 windows/amd64; do
		CGO_ENABLED=0 GOOS=${target%/*} GOARCH=${target#*/} go list -deps \
			-f '{{if and .Module (not .Module.Main)}}{{.Module.Path}} {{.Module.Version}} {{.ImportPath}} {{.Module.Dir}}{{end}}' ./cmd/... || exit 1
	done
)

echo "Runherd contains the following software. Go itself and its standard library:"
echo
cat "$(go env GOROOT)/LICENSE"

# Some dependencies carry another project's licence between the module root
# and an imported package. Include each such directory once.
printf '%s\n' "$packages" | while read -r module version pkg dir; do
	printf '%s %s %s %s\n' "$module" "$version" "$module" "$dir"
	while [ "${pkg#"$module"/}" != "$pkg" ]; do
		printf '%s %s %s %s/%s\n' "$pkg" "$version" "$module" "$dir" "${pkg#"$module"/}"
		pkg=${pkg%/*}
	done
done | LC_ALL=C sort -u | while read -r path version module dir; do
	found=
	for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE*; do
		[ -f "$file" ] || continue
		if [ -z "$found" ]; then
			printf '\n%s\n%s %s\n\n' "--------------------------------------------------------------------------------" "$path" "$version"
			found=yes
		fi
		cat "$file"
	done
	if [ -z "$found" ] && [ "$path" = "$module" ]; then
		echo "$path has no licence file" >&2
		exit 1
	fi
done
