#!/bin/sh
# Virtual machines must not go on without a program that ends them.
case "$1" in
remove | 0) ;;
*) exit 0 ;; # an update
esac
for part in agent server; do
	if systemctl cat runherd-$part.service >/dev/null 2>&1; then
		/usr/bin/runherd service remove $part || true
	fi
done
