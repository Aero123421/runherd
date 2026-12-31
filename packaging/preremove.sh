#!/bin/sh
# Virtual machines must not go on without a program that ends them.
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
case "$1" in
remove | 0) ;;
*) exit 0 ;; # an update
esac
[ -d /run/systemd/system ] || exit 0
for part in agent server; do
	if systemctl cat "runherd-$part.service" >/dev/null 2>&1; then
		/usr/bin/runherd service remove "$part"
	fi
done
