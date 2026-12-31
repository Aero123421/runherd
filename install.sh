#!/bin/sh
# Installs or updates Runherd on Linux and macOS:
#
#   curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
#
# RUNHERD_VERSION=v1.2.3 picks a release, RUNHERD_DIR another directory than
# /usr/local/bin.
set -eu

# Keep temp paths at top level so EXIT/INT/TERM/HUP cleanup works in POSIX sh.
tmp=
staged_dir=
sudo=
rm_bin=/bin/rm

cleanup() {
	if [ -n "$staged_dir" ]; then
		if [ -n "$sudo" ]; then
			"$sudo" "$rm_bin" -rf -- "$staged_dir" 2>/dev/null || true
		else
			"$rm_bin" -rf -- "$staged_dir" 2>/dev/null || true
		fi
		staged_dir=
	fi
	if [ -n "$tmp" ]; then
		"$rm_bin" -rf -- "$tmp" 2>/dev/null || true
		tmp=
	fi
}

trap cleanup EXIT
trap 'cleanup; trap - EXIT; exit 1' INT TERM HUP

fail() {
	echo "$1" >&2
	exit 1
}

find_bin() {
	for p in "$@"; do
		if [ -x "$p" ]; then
			printf '%s\n' "$p"
			return 0
		fi
	done
	return 1
}

validate_version() {
	case $1 in
	-* | *[!0-9A-Za-z._-]* | *..*)
		fail "RUNHERD_VERSION must be a valid release tag such as v1.2.3."
		;;
	esac
}

validate_dir() {
	nl='
'
	cr=$(printf '\r')
	tab=$(printf '\t')
	case $1 in
	/*) ;;
	*) fail "RUNHERD_DIR must be an absolute path." ;;
	esac
	case $1 in
	*"$nl"* | *"$cr"* | *"$tab"* | *\\*)
		fail "RUNHERD_DIR must not contain control characters or backslashes."
		;;
	esac
	case $1 in
	.. | */.. | ../* | */../*)
		fail "RUNHERD_DIR must not contain '..' path segments."
		;;
	esac
}

normalize_dir() {
	d=$1
	while [ "$d" != / ] && [ "${d%/}" != "$d" ]; do
		d=${d%/}
	done
	[ "$d" != / ] || fail "RUNHERD_DIR must not be '/'."
	printf '%s\n' "$d"
}

is_sha256() {
	[ "${#1}" -eq 64 ] || return 1
	case $1 in
	*[!0-9a-f]*) return 1 ;;
	esac
	return 0
}

sha256_file() {
	if [ -n "$1" ]; then
		if [ -n "$sha256sum_bin" ]; then
			"$1" "$sha256sum_bin" -- "$2"
		else
			"$1" "$shasum_bin" -a 256 -- "$2"
		fi
	else
		if [ -n "$sha256sum_bin" ]; then
			"$sha256sum_bin" -- "$2"
		else
			"$shasum_bin" -a 256 -- "$2"
		fi
	fi
}

# Everything is in here, so that a download that breaks off does nothing.
main() {
	PATH=/usr/bin:/bin:/usr/sbin:/sbin
	export PATH
	umask 022 # what this makes is for everybody

	rm_bin=$(find_bin /bin/rm /usr/bin/rm) || fail "rm is not installed."
	uname_bin=$(find_bin /usr/bin/uname /bin/uname) || fail "uname is not installed."
	id_bin=$(find_bin /usr/bin/id /bin/id) || fail "id is not installed."
	dirname_bin=$(find_bin /usr/bin/dirname /bin/dirname) || fail "dirname is not installed."
	mkdir_bin=$(find_bin /bin/mkdir /usr/bin/mkdir) || fail "mkdir is not installed."
	chmod_bin=$(find_bin /bin/chmod /usr/bin/chmod) || fail "chmod is not installed."
	mv_bin=$(find_bin /bin/mv /usr/bin/mv) || fail "mv is not installed."
	cp_bin=$(find_bin /bin/cp /usr/bin/cp) || fail "cp is not installed."
	ln_bin=$(find_bin /bin/ln /usr/bin/ln) || fail "ln is not installed."
	mktemp_bin=$(find_bin /usr/bin/mktemp /bin/mktemp) || fail "mktemp is not installed."
	install_bin=$(find_bin /usr/bin/install /bin/install) || fail "install is not installed."
	curl_bin=$(find_bin /usr/bin/curl /bin/curl) || fail "curl is not installed."
	awk_bin=$(find_bin /usr/bin/awk /bin/awk) || fail "awk is not installed."
	sha256sum_bin=$(find_bin /usr/bin/sha256sum /bin/sha256sum || true)
	shasum_bin=$(find_bin /usr/bin/shasum /bin/shasum || true)
	[ -n "$sha256sum_bin" ] || [ -n "$shasum_bin" ] || fail "sha256sum or shasum is required."

	os=$("$uname_bin" -s)
	arch=$("$uname_bin" -m)
	case $os/$arch in
	Linux/x86_64) file=runherd-linux-x64 ;;
	Linux/aarch64) file=runherd-linux-arm64 ;;
	Darwin/arm64) file=runherd-macos-arm64 ;;
	*) fail "There is no Runherd for $os on $arch." ;;
	esac

	releases=https://github.com/Aero123421/runherd/releases
	if [ -n "${RUNHERD_VERSION:-}" ]; then
		validate_version "$RUNHERD_VERSION"
		from=$releases/download/$RUNHERD_VERSION
	else
		from=$releases/latest/download
	fi

	raw_dir=${RUNHERD_DIR:-/usr/local/bin}
	validate_dir "$raw_dir"
	dir=$(normalize_dir "$raw_dir")

	if [ -e "$dir" ] && [ ! -d "$dir" ]; then
		fail "$dir exists and is not a directory."
	fi

	# Decide whether elevation is needed without mutating the target first.
	uid=$("$id_bin" -u)
	check=$dir
	while [ ! -e "$check" ] && [ "$check" != / ]; do
		check=$("$dirname_bin" -- "$check")
	done
	sudo=
	if [ "$uid" != 0 ]; then
		if [ ! -d "$check" ] || [ ! -w "$check" ] || { [ -e "$dir" ] && [ ! -w "$dir" ]; }; then
			echo "Writing to $dir needs administrator rights."
			sudo=$(find_bin /usr/bin/sudo /bin/sudo) || fail "Writing to $dir needs sudo, which is not installed."
		fi
	fi
	if { [ "$uid" = 0 ] || [ -n "$sudo" ]; } && [ -L "$dir" ]; then
		fail "$dir is a symlink; refusing to install there with administrator rights."
	fi

	# Download and verify as the invoking user in a private temp directory so
	# proxy/CA environment variables are preserved and no download runs as root.
	tmp=$("$mktemp_bin" -d "${TMPDIR:-/tmp}/runherd-install.XXXXXXXXXX") || fail "Could not create a temporary directory."
	"$chmod_bin" 0700 -- "$tmp"

	"$curl_bin" -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$tmp/SHA256SUMS" "$from/SHA256SUMS"
	# shellcheck disable=SC2016 # $1/$2 are awk fields, not shell variables
	matches=$("$awk_bin" -v file="$file" '{ sub(/\r$/, "") } NF == 2 && $2 == file { print $1 }' "$tmp/SHA256SUMS")
	case $matches in
	*'
'*) fail "This release lists $file more than once in SHA256SUMS." ;;
	esac
	want=$matches
	[ -n "$want" ] || fail "This release has no $file."
	is_sha256 "$want" || fail "This release has an invalid checksum for $file."

	"$curl_bin" -fL --proto '=https' --proto-redir '=https' --tlsv1.2 --progress-bar -o "$tmp/$file" "$from/$file"
	if [ ! -f "$tmp/$file" ] || [ -L "$tmp/$file" ] || [ ! -s "$tmp/$file" ]; then
		fail "The download did not produce a regular non-empty file."
	fi
	have=$(sha256_file "" "$tmp/$file")
	[ "${have%% *}" = "$want" ] || fail "The download is damaged: it does not have the expected checksum."

	if [ -d "$dir/runherd" ]; then
		fail "$dir/runherd exists and is a directory."
	fi

	if [ -n "$sudo" ]; then
		"$sudo" "$mkdir_bin" -p -- "$dir"
		staged_dir=$("$sudo" "$mktemp_bin" -d "$dir/.runherd-stage.XXXXXXXXXX") || fail "Could not create a staging directory in $dir."
		"$sudo" "$chmod_bin" 0700 -- "$staged_dir"
	else
		"$mkdir_bin" -p -- "$dir"
		staged_dir=$("$mktemp_bin" -d "$dir/.runherd-stage.XXXXXXXXXX") || fail "Could not create a staging directory in $dir."
		"$chmod_bin" 0700 -- "$staged_dir"
	fi
	staged=$staged_dir/runherd

	if [ "$uid" = 0 ] || [ -n "$sudo" ]; then
		if [ "$os" = Darwin ]; then
			owner=0
			group=0
		else
			owner=root
			group=root
		fi
		if [ -n "$sudo" ]; then
			"$sudo" "$install_bin" -o "$owner" -g "$group" -m 0755 -- "$tmp/$file" "$staged"
			have_staged=$(sha256_file "$sudo" "$staged")
		else
			"$install_bin" -o "$owner" -g "$group" -m 0755 -- "$tmp/$file" "$staged"
			have_staged=$(sha256_file "" "$staged")
		fi
	else
		"$install_bin" -m 0755 -- "$tmp/$file" "$staged"
		have_staged=$(sha256_file "" "$staged")
	fi
	[ "${have_staged%% *}" = "$want" ] || fail "The staged binary does not have the expected checksum."

	updated=
	backup=
	[ ! -e "$dir/runherd" ] || updated=yes # who has it knows the first steps
	if [ -f "$dir/runherd" ] && [ ! -L "$dir/runherd" ]; then
		backup=$staged_dir/runherd.old
		if [ -n "$sudo" ]; then
			"$sudo" "$ln_bin" -- "$dir/runherd" "$backup" 2>/dev/null || "$sudo" "$cp_bin" -p -- "$dir/runherd" "$backup"
		else
			"$ln_bin" -- "$dir/runherd" "$backup" 2>/dev/null || "$cp_bin" -p -- "$dir/runherd" "$backup"
		fi
	fi
	if [ -n "$sudo" ]; then
		"$sudo" "$mv_bin" -f -- "$staged" "$dir/runherd"
	else
		"$mv_bin" -f -- "$staged" "$dir/runherd"
	fi

	if ! "$dir/runherd" version; then
		if [ -n "$backup" ]; then
			if [ -n "$sudo" ]; then
				"$sudo" "$mv_bin" -f -- "$backup" "$dir/runherd" || fail "The downloaded binary failed to run and restoring the previous version failed."
			else
				"$mv_bin" -f -- "$backup" "$dir/runherd" || fail "The downloaded binary failed to run and restoring the previous version failed."
			fi
			fail "The downloaded binary failed to run; the previous version was kept."
		fi
		if [ -n "$sudo" ]; then
			"$sudo" "$rm_bin" -f -- "$dir/runherd" || true
		else
			"$rm_bin" -f -- "$dir/runherd" || true
		fi
		fail "The downloaded binary failed to run; it was removed."
	fi

	if [ -n "$sudo" ]; then
		"$sudo" "$rm_bin" -rf -- "$staged_dir"
	else
		"$rm_bin" -rf -- "$staged_dir"
	fi
	staged_dir=

	# Red Hat's sudo does not look into /usr/local/bin.
	if [ "$os" = Linux ] && [ "$dir" = /usr/local/bin ]; then
		sudo_bin=$(find_bin /usr/bin/sudo /bin/sudo || true)
		if [ -n "$sudo_bin" ] && ! "$sudo_bin" /bin/sh -c 'command -v runherd' >/dev/null; then
			if [ "$uid" = 0 ]; then
				"$ln_bin" -sf -- "$dir/runherd" /usr/bin/runherd || echo "With sudo, write $dir/runherd instead of runherd."
			else
				"$sudo_bin" "$ln_bin" -sf -- "$dir/runherd" /usr/bin/runherd || echo "With sudo, write $dir/runherd instead of runherd."
			fi
		fi
	fi

	# Parts that run already go on with the new version. Running jobs do not notice.
	# Restart via the system's service manager instead of executing $dir/runherd as root.
	if [ "$os" = Linux ]; then
		systemctl_bin=$(find_bin /usr/bin/systemctl /bin/systemctl || true)
		if [ -n "$systemctl_bin" ]; then
			for part in server agent; do
				if "$systemctl_bin" is-active --quiet "runherd-$part" 2>/dev/null; then
					if [ "$uid" = 0 ]; then
						"$systemctl_bin" restart "runherd-$part"
					else
						sudo_restart=$(find_bin /usr/bin/sudo /bin/sudo) || fail "Restarting runherd-$part needs sudo."
						"$sudo_restart" "$systemctl_bin" restart "runherd-$part"
					fi
					updated=yes
				fi
			done
		fi
	else
		launchctl_bin=$(find_bin /bin/launchctl /usr/bin/launchctl || true)
		if [ -n "$launchctl_bin" ]; then
			target_uid=$uid
			if [ "$uid" = 0 ] && [ -n "${SUDO_UID:-}" ]; then
				case $SUDO_UID in
				*[!0-9]*) fail "SUDO_UID must be numeric." ;;
				*) target_uid=$SUDO_UID ;;
				esac
			fi
			for part in server agent; do
				if "$launchctl_bin" print "gui/$target_uid/dev.runherd.$part" >/dev/null 2>&1; then
					"$launchctl_bin" kickstart -k "gui/$target_uid/dev.runherd.$part"
					updated=yes
				fi
			done
		fi
	fi
	[ -z "$updated" ] || return 0

	cat <<END

Next:
  runherd setup          on the first machine
  runherd join -         on every other one, then paste the join token
On Linux both need sudo.
END
}

main
