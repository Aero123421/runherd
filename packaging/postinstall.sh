#!/bin/sh
# Parts that run already go on with the new version. Running jobs do not notice.
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
[ -d /run/systemd/system ] || exit 0
for part in server agent; do
	if systemctl is-active --quiet "runherd-$part.service" 2>/dev/null; then
		/usr/bin/runherd service restart "$part"
	fi
done
