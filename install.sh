#!/bin/sh
# Installs or updates Runherd on Linux and macOS:
#
#   curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
#
# RUNHERD_VERSION=v1.2.3 picks a release, RUNHERD_DIR another directory than
# /usr/local/bin.
set -eu

# Keep temp paths at top level so EXIT/INT/TERM/HUP cleanup works in POSIX sh.
# recovery_dir is intentionally NOT removed by cleanup() so a failed or
# interrupted service restart keeps the previous binary and pending state.
tmp=
staged_dir=
sudo=
rm_bin=/bin/rm
recovery_dir=
recovery_backup=
pending_file=
prev_server=no
prev_agent=no
need_server=no
need_agent=no
pending_server=no
pending_agent=no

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
	case $1 in
	/*) ;;
	*) fail "RUNHERD_DIR must be an absolute path." ;;
	esac
	case $1 in
	*[[:cntrl:]]* | *\\*)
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

check_recovery_dir() {
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '
			[ ! -e "$1" ] && [ ! -L "$1" ] && exit 0
			[ -d "$1" ] && [ ! -L "$1" ]
		' _ "$recovery_dir"
	else
		{ [ ! -e "$recovery_dir" ] && [ ! -L "$recovery_dir" ]; } ||
			{ [ -d "$recovery_dir" ] && [ ! -L "$recovery_dir" ]; }
	fi
}

ensure_recovery_dir() {
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '
			umask 077
			mkdir_b=$1; chmod_b=$2; d=$3
			if [ -L "$d" ] || { [ -e "$d" ] && [ ! -d "$d" ]; }; then
				exit 1
			fi
			[ -d "$d" ] || "$mkdir_b" -- "$d" || exit 1
			"$chmod_b" 0700 -- "$d"
		' _ "$mkdir_bin" "$chmod_bin" "$recovery_dir"
	else
		if [ -L "$recovery_dir" ] || { [ -e "$recovery_dir" ] && [ ! -d "$recovery_dir" ]; }; then
			return 1
		fi
		if [ ! -d "$recovery_dir" ]; then
			(umask 077 && "$mkdir_bin" -- "$recovery_dir") || return 1
		fi
		"$chmod_bin" 0700 -- "$recovery_dir"
	fi
}

has_recovery_backup() {
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '[ -f "$1" ] && [ ! -L "$1" ]' _ "$recovery_backup"
	else
		[ -f "$recovery_backup" ] && [ ! -L "$recovery_backup" ]
	fi
}

save_recovery_backup() {
	src=$1
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '
			mv_b=$1; s=$2; dst=$3
			if [ -f "$dst" ] && [ ! -L "$dst" ]; then
				exit 0
			fi
			if [ -L "$dst" ] || [ -e "$dst" ]; then
				exit 1
			fi
			"$mv_b" -f -- "$s" "$dst"
		' _ "$mv_bin" "$src" "$recovery_backup"
	else
		if [ -f "$recovery_backup" ] && [ ! -L "$recovery_backup" ]; then
			return 0
		fi
		if [ -L "$recovery_backup" ] || [ -e "$recovery_backup" ]; then
			return 1
		fi
		"$mv_bin" -f -- "$src" "$recovery_backup"
	fi
}

read_pending() {
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '
			p=$1
			if [ -L "$p" ] || { [ -e "$p" ] && [ ! -f "$p" ]; }; then
				exit 1
			fi
			[ -f "$p" ] || exit 0
			while IFS= read -r line || [ -n "$line" ]; do
				printf "%s\n" "$line"
			done < "$p"
		' _ "$pending_file"
	else
		if [ -L "$pending_file" ] || { [ -e "$pending_file" ] && [ ! -f "$pending_file" ]; }; then
			return 1
		fi
		[ -f "$pending_file" ] || return 0
		while IFS= read -r line || [ -n "$line" ]; do
			printf '%s\n' "$line"
		done < "$pending_file"
	fi
}

write_pending() {
	if [ -n "$sudo" ]; then
		"$sudo" /bin/sh -c '
			umask 077
			mv_b=$1; p=$2; shift 2
			if [ -L "$p" ] || { [ -e "$p" ] && [ ! -f "$p" ]; }; then
				exit 1
			fi
			tmpf=$p.tmp.$$
			: > "$tmpf" || exit 1
			if [ "$#" -gt 0 ]; then
				for item in "$@"; do
					printf "%s\n" "$item" >> "$tmpf" || exit 1
				done
			fi
			"$mv_b" -f -- "$tmpf" "$p"
		' _ "$mv_bin" "$pending_file" "$@"
	else
		if [ -L "$pending_file" ] || { [ -e "$pending_file" ] && [ ! -f "$pending_file" ]; }; then
			return 1
		fi
		(
			umask 077
			tmpf=$pending_file.tmp.$$
			: > "$tmpf" || exit 1
			if [ "$#" -gt 0 ]; then
				for item in "$@"; do
					printf '%s\n' "$item" >> "$tmpf" || exit 1
				done
			fi
			"$mv_bin" -f -- "$tmpf" "$pending_file"
		)
	fi
}

persist_pending() {
	if [ "$pending_server" = yes ] && [ "$pending_agent" = yes ]; then
		write_pending server agent
	elif [ "$pending_server" = yes ]; then
		write_pending server
	elif [ "$pending_agent" = yes ]; then
		write_pending agent
	else
		write_pending
	fi
}

remove_recovery_dir() {
	if [ -n "$sudo" ]; then
		"$sudo" "$rm_bin" -rf -- "$recovery_dir"
	else
		"$rm_bin" -rf -- "$recovery_dir"
	fi
}

service_label() {
	if [ "$os" = Linux ]; then
		printf 'runherd-%s\n' "$1"
	else
		printf 'dev.runherd.%s\n' "$1"
	fi
}

report_recovery_state() {
	failed_part=$1
	reason=$2
	echo "$reason" >&2
	unrecovered=
	for p in server agent; do
		is_pend=no
		case $p in
		server) is_pend=$pending_server ;;
		agent) is_pend=$pending_agent ;;
		esac
		[ "$is_pend" = yes ] || continue
		lbl=$(service_label "$p")
		if [ "$p" = "$failed_part" ]; then
			note="$lbl (restart failed)"
		else
			note="$lbl (not restarted yet)"
		fi
		if [ -n "$unrecovered" ]; then
			unrecovered="$unrecovered, $note"
		else
			unrecovered=$note
		fi
	done
	if [ -n "$unrecovered" ]; then
		echo "Unrecovered service(s): $unrecovered." >&2
	fi
	if has_recovery_backup; then
		echo "The previous binary recovery copy was kept at $recovery_backup." >&2
		echo "Automatic downgrade was skipped because database compatibility with the previous version cannot be verified." >&2
		echo "Check the service logs and docs/ha.md before restoring manually, or fix the issue and re-run this installer to retry restarting the unrecovered service(s)." >&2
	else
		echo "No previous binary recovery copy is available at $recovery_backup." >&2
		echo "Check the service logs and re-run this installer to retry restarting the unrecovered service(s)." >&2
	fi
}

restart_service() {
	rpart=$1
	if [ "$os" = Linux ]; then
		if [ "$uid" = 0 ]; then
			"$systemctl_bin" restart "runherd-$rpart"
		else
			sudo_restart=$(find_bin /usr/bin/sudo /bin/sudo) || {
				echo "Restarting runherd-$rpart needs sudo." >&2
				return 1
			}
			"$sudo_restart" "$systemctl_bin" restart "runherd-$rpart"
		fi
	else
		"$launchctl_bin" kickstart -k "gui/$target_uid/dev.runherd.$rpart"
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

	recovery_dir=$dir/.runherd-recovery
	recovery_backup=$recovery_dir/runherd.old
	pending_file=$recovery_dir/pending
	check_recovery_dir || fail "$recovery_dir exists and is not a regular directory."

	# Validate any pending restart state from an earlier failed update before
	# modifying the installed binary.
	prev_server=no
	prev_agent=no
	pending_text=$(read_pending) || fail "Could not read pending restart state at $pending_file."
	if [ -n "$pending_text" ]; then
		old_ifs=$IFS
		IFS='
'
		for line in $pending_text; do
			case $line in
			server) prev_server=yes ;;
			agent) prev_agent=yes ;;
			"") ;;
			*) fail "Invalid service entry in $pending_file; inspect $recovery_dir before retrying." ;;
			esac
		done
		IFS=$old_ifs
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

	need_server=$prev_server
	need_agent=$prev_agent
	systemctl_bin=
	launchctl_bin=
	target_uid=$uid
	mgr_missing=no

	# Parts that run already go on with the new version. Running jobs do not notice.
	# Restart via the system's service manager instead of executing $dir/runherd as root.
	if [ "$os" = Linux ]; then
		systemctl_bin=$(find_bin /usr/bin/systemctl /bin/systemctl || true)
		if [ -n "$systemctl_bin" ]; then
			for part in server agent; do
				if "$systemctl_bin" is-active --quiet "runherd-$part" 2>/dev/null; then
					case $part in
					server) need_server=yes ;;
					agent) need_agent=yes ;;
					esac
				fi
			done
		elif [ "$prev_server" = yes ] || [ "$prev_agent" = yes ]; then
			mgr_missing=yes
		fi
	else
		launchctl_bin=$(find_bin /bin/launchctl /usr/bin/launchctl || true)
		if [ -n "$launchctl_bin" ]; then
			if [ "$uid" = 0 ] && [ -n "${SUDO_UID:-}" ]; then
				case $SUDO_UID in
				*[!0-9]*) fail "SUDO_UID must be numeric." ;;
				*) target_uid=$SUDO_UID ;;
				esac
			fi
			for part in server agent; do
				if "$launchctl_bin" print "gui/$target_uid/dev.runherd.$part" >/dev/null 2>&1; then
					case $part in
					server) need_server=yes ;;
					agent) need_agent=yes ;;
					esac
				fi
			done
		elif [ "$prev_server" = yes ] || [ "$prev_agent" = yes ]; then
			mgr_missing=yes
		fi
	fi

	if [ "$need_server" = yes ] || [ "$need_agent" = yes ]; then
		pending_server=$need_server
		pending_agent=$need_agent
		ensure_recovery_dir || fail "Could not prepare recovery directory $recovery_dir."
		if [ -n "$backup" ]; then
			save_recovery_backup "$backup" || fail "Could not preserve previous binary at $recovery_backup."
		fi
		persist_pending || fail "Could not record pending service restarts at $pending_file."

		# The recovery copy now lives in $recovery_dir, outside $staged_dir.
		if [ -n "$sudo" ]; then
			"$sudo" "$rm_bin" -rf -- "$staged_dir"
		else
			"$rm_bin" -rf -- "$staged_dir"
		fi
		staged_dir=

		if [ "$mgr_missing" = yes ]; then
			report_recovery_state "" "No service manager found to restart previously failed service(s)."
			exit 1
		fi

		for part in server agent; do
			is_need=no
			case $part in
			server) is_need=$need_server ;;
			agent) is_need=$need_agent ;;
			esac
			[ "$is_need" = yes ] || continue

			rc=0
			if restart_service "$part"; then
				case $part in
				server) pending_server=no ;;
				agent) pending_agent=no ;;
				esac
				persist_pending || fail "Could not update pending restart state at $pending_file."
				updated=yes
			else
				rc=$?
				[ "$rc" -ne 0 ] || rc=1
				lbl=$(service_label "$part")
				report_recovery_state "$part" "Restarting $lbl failed (exit $rc)."
				exit "$rc"
			fi
		done

		remove_recovery_dir || echo "Warning: services restarted, but could not remove $recovery_dir." >&2
	else
		if [ -n "$sudo" ]; then
			"$sudo" "$rm_bin" -rf -- "$staged_dir"
		else
			"$rm_bin" -rf -- "$staged_dir"
		fi
		staged_dir=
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
