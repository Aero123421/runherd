#!/bin/sh
# Prints the licences of all modules that end up in the programs.
set -eu
cd "$(dirname "$0")/.."

modules=$(
	for os in linux darwin windows; do
		GOOS=$os go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/...
	done
)

echo "Runherd contains the following software. Go itself and its standard library:"
echo
cat "$(go env GOROOT)/LICENSE"

echo "$modules" | sort -u | while read -r path version dir; do
	printf '\n%s\n%s %s\n\n' "--------------------------------------------------------------------------------" "$path" "$version"
	found=
	for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE*; do
		[ -f "$file" ] || continue
		found=yes
		cat "$file"
	done
	if [ -z "$found" ]; then
		echo "$path has no licence file" >&2
		exit 1
	fi
done
