#!/bin/sh
# Installs or updates Runherd on Linux and macOS:
#
#   curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
#
# RUNHERD_VERSION=v1.2.3 picks a release, RUNHERD_DIR another directory than
# /usr/local/bin.
set -eu

fail() {
	echo "$1" >&2
	exit 1
}

# Everything is in here, so that a download that breaks off does nothing.
main() {
	umask 022 # what this makes is for everybody
	case $(uname -s)/$(uname -m) in
	Linux/x86_64) file=runherd-linux-x64 ;;
	Linux/aarch64) file=runherd-linux-arm64 ;;
	Darwin/arm64) file=runherd-macos-arm64 ;;
	*) fail "There is no Runherd for $(uname -s) on $(uname -m)." ;;
	esac

	releases=https://github.com/Aero123421/runherd/releases
	if [ -n "${RUNHERD_VERSION:-}" ]; then
		from=$releases/download/$RUNHERD_VERSION
	else
		from=$releases/latest/download
	fi

	dir=${RUNHERD_DIR:-/usr/local/bin}
	sudo=
	if ! mkdir -p "$dir" 2>/dev/null || ! [ -w "$dir" ]; then
		echo "Writing to $dir needs administrator rights."
		sudo=sudo
	fi

	want=$(curl -fsSL "$from/SHA256SUMS" | awk -v file="$file" '$2 == file { print $1 }')
	[ -n "$want" ] || fail "This release has no $file."

	$sudo mkdir -p "$dir"
	$sudo curl -fL --progress-bar -o "$dir/runherd.new" "$from/$file"
	if command -v sha256sum >/dev/null; then
		have=$($sudo sha256sum "$dir/runherd.new") # with a strict umask, only root can read it
	else
		have=$($sudo shasum -a 256 "$dir/runherd.new")
	fi
	[ "${have%% *}" = "$want" ] || fail "The download is damaged: $dir/runherd.new does not have the expected checksum."

	updated=
	[ ! -e "$dir/runherd" ] || updated=yes # who has it knows the first steps
	$sudo chmod 0755 "$dir/runherd.new"
	$sudo mv "$dir/runherd.new" "$dir/runherd"
	"$dir/runherd" version

	# Red Hat's sudo does not look into /usr/local/bin.
	if [ "$(uname -s)" = Linux ] && [ "$dir" = /usr/local/bin ] && command -v sudo >/dev/null &&
		! sudo sh -c 'command -v runherd' >/dev/null; then
		sudo ln -sf "$dir/runherd" /usr/bin/runherd || echo "With sudo, write $dir/runherd instead of runherd."
	fi

	# Parts that run already go on with the new version. Running jobs do not notice.
	for part in server agent; do
		if [ "$(uname -s)" = Linux ]; then
			if systemctl is-active --quiet "runherd-$part" 2>/dev/null; then
				[ "$(id -u)" = 0 ] || sudo=sudo
				$sudo "$dir/runherd" service restart $part
				updated=yes
			fi
		elif launchctl print "gui/${SUDO_UID:-$(id -u)}/dev.runherd.$part" >/dev/null 2>&1; then
			${SUDO_UID:+sudo -H -u "#$SUDO_UID"} "$dir/runherd" service restart $part
			updated=yes
		fi
	done
	[ -z "$updated" ] || return 0

	cat <<END

Next:
  runherd setup          on the first machine
  runherd join TOKEN     on every other one
On Linux both need sudo.
END
}

main
