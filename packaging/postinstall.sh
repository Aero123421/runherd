#!/bin/sh
# Parts that run already go on with the new version. Running jobs do not notice.
for part in server agent; do
	systemctl try-restart runherd-$part.service 2>/dev/null || true
done
