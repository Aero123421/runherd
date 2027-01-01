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
dir=
staged_dir=
backup=
restore_on_signal=no
sudo=
rm_bin=/bin/rm
recovery_dir=
recovery_backup=
pending_file=
need_server=no
need_agent=no
pending_server=no
pending_agent=no

as_target() {
	if [ -n "$sudo" ]; then
		"$sudo" "$@"
	else
		"$@"
	fi
}

cleanup() {
	if [ "$restore_on_signal" = yes ] && [ -n "$backup" ]; then
		as_target "$mv_bin" -f -- "$backup" "$dir/runherd" 2>/dev/null || true
		restore_on_signal=no
	fi
	if [ -n "$staged_dir" ]; then
		as_target "$rm_bin" -rf -- "$staged_dir" 2>/dev/null || true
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
	if [ "$1" = target ]; then
		if [ -n "$sha256sum_bin" ]; then
			as_target "$sha256sum_bin" -- "$2"
		else
			as_target "$shasum_bin" -a 256 -- "$2"
		fi
	elif [ -n "$sha256sum_bin" ]; then
		"$sha256sum_bin" -- "$2"
	else
		"$shasum_bin" -a 256 -- "$2"
	fi
}

# Validates recovery_dir, runherd.old, and pending early without globbing.
# Prints zero or more of: server, agent, stale.
read_and_validate_recovery() {
	as_target /bin/sh -c '
		d=$1; b=$2; p=$3
		if [ -L "$d" ] || { [ -e "$d" ] && [ ! -d "$d" ]; }; then
			echo "$d exists and is not a regular directory." >&2
			exit 1
		fi
		if [ -d "$d" ] && { [ ! -r "$d" ] || [ ! -w "$d" ] || [ ! -x "$d" ]; }; then
			echo "$d is not accessible." >&2
			exit 1
		fi
		if [ -L "$b" ] || { [ -e "$b" ] && [ ! -f "$b" ]; }; then
			echo "$b exists and is not a regular file." >&2
			exit 1
		fi
		if [ -f "$b" ] && [ ! -r "$b" ]; then
			echo "$b is not readable." >&2
			exit 1
		fi
		if [ -L "$p" ] || { [ -e "$p" ] && [ ! -f "$p" ]; }; then
			echo "$p exists and is not a regular file." >&2
			exit 1
		fi
		sv=no
		ag=no
		if [ -f "$p" ]; then
			if [ ! -r "$p" ]; then
				echo "$p is not readable." >&2
				exit 1
			fi
			while IFS= read -r line || [ -n "$line" ]; do
				case $line in
				server) sv=yes ;;
				agent) ag=yes ;;
				"") ;;
				*)
					echo "Invalid service entry in $p; inspect $d before retrying." >&2
					exit 1
					;;
				esac
			done <"$p"
		fi
		if [ "$sv" = yes ] || [ "$ag" = yes ]; then
			[ "$sv" = no ] || printf "server\n"
			[ "$ag" = no ] || printf "agent\n"
		elif [ -f "$b" ] || [ -f "$p" ]; then
			printf "stale\n"
		fi
	' _ "$recovery_dir" "$recovery_backup" "$pending_file"
}

ensure_recovery_dir() {
	as_target /bin/sh -c '
		umask 077
		mkdir_b=$1; chmod_b=$2; d=$3
		if [ -L "$d" ] || { [ -e "$d" ] && [ ! -d "$d" ]; }; then
			exit 1
		fi
		if [ ! -d "$d" ]; then
			"$mkdir_b" -- "$d" || exit 1
			"$chmod_b" 0700 -- "$d" || exit 1
		elif [ ! -r "$d" ] || [ ! -w "$d" ] || [ ! -x "$d" ]; then
			exit 1
		fi
	' _ "$mkdir_bin" "$chmod_bin" "$recovery_dir"
}

has_recovery_backup() {
	as_target /bin/sh -c '[ -f "$1" ] && [ ! -L "$1" ]' _ "$recovery_backup"
}

# Stages runherd.old atomically via a private mktemp file. Preserves an
# existing backup only when valid pending restart state existed before this run.
save_recovery_backup() {
	as_target /bin/sh -c '
		umask 077
		ln_b=$1; cp_b=$2; mv_b=$3; rm_b=$4; mktemp_b=$5
		d=$6; s=$7; dst=$8; keep=$9
		if [ -L "$d" ] || [ ! -d "$d" ]; then
			exit 1
		fi
		if [ -L "$dst" ] || { [ -e "$dst" ] && [ ! -f "$dst" ]; }; then
			exit 1
		fi
		if [ "$keep" = yes ] && [ -f "$dst" ] && [ ! -L "$dst" ]; then
			exit 0
		fi
		tmpf=$("$mktemp_b" "$d/.runherd-old.XXXXXXXXXX") || exit 1
		trap '\''"$rm_b" -f -- "$tmpf" 2>/dev/null || true'\'' EXIT
		trap '\''"$rm_b" -f -- "$tmpf" 2>/dev/null || true; trap - EXIT; exit 1'\'' INT TERM HUP
		if ! "$ln_b" -f -- "$s" "$tmpf" 2>/dev/null; then
			"$cp_b" -p -- "$s" "$tmpf" || exit 1
		fi
		"$mv_b" -f -- "$tmpf" "$dst" || exit 1
		trap - EXIT INT TERM HUP
	' _ "$ln_bin" "$cp_bin" "$mv_bin" "$rm_bin" "$mktemp_bin" "$recovery_dir" "$1" "$recovery_backup" "$2"
}

write_pending() {
	as_target /bin/sh -c '
		umask 077
		mv_b=$1; rm_b=$2; mktemp_b=$3; d=$4; p=$5
		shift 5
		if [ -L "$d" ] || [ ! -d "$d" ]; then
			exit 1
		fi
		if [ -L "$p" ] || { [ -e "$p" ] && [ ! -f "$p" ]; }; then
			exit 1
		fi
		tmpf=$("$mktemp_b" "$d/.runherd-pending.XXXXXXXXXX") || exit 1
		trap '\''"$rm_b" -f -- "$tmpf" 2>/dev/null || true'\'' EXIT
		trap '\''"$rm_b" -f -- "$tmpf" 2>/dev/null || true; trap - EXIT; exit 1'\'' INT TERM HUP
		for item in "$@"; do
			printf "%s\n" "$item" >>"$tmpf" || exit 1
		done
		"$mv_b" -f -- "$tmpf" "$p" || exit 1
		trap - EXIT INT TERM HUP
	' _ "$mv_bin" "$rm_bin" "$mktemp_bin" "$recovery_dir" "$pending_file" "$@"
}

persist_pending() {
	set --
	[ "$pending_server" = no ] || set -- "$@" server
	[ "$pending_agent" = no ] || set -- "$@" agent
	write_pending "$@"
}

# Removes only installer-owned regular files and rmdirs recovery_dir if empty,
# never deleting unrelated entries recursively.
remove_recovery_artifacts() {
	as_target /bin/sh -c '
		rm_b=$1; rmdir_b=$2; d=$3; b=$4; p=$5
		if [ ! -e "$d" ] && [ ! -L "$d" ]; then
			exit 0
		fi
		if [ -L "$d" ] || [ ! -d "$d" ]; then
			exit 1
		fi
		rc=0
		for f in "$b" "$p"; do
			if [ -L "$f" ] || { [ -e "$f" ] && [ ! -f "$f" ]; }; then
				rc=1
			elif [ -f "$f" ]; then
				"$rm_b" -f -- "$f" || rc=1
			fi
		done
		if [ "$rc" -eq 0 ]; then
			if ! "$rmdir_b" -- "$d" 2>/dev/null && [ -e "$d" ]; then
				echo "Note: kept non-empty $d (unrelated files preserved)." >&2
			fi
		fi
		exit "$rc"
	' _ "$rm_bin" "$rmdir_bin" "$recovery_dir" "$recovery_backup" "$pending_file"
}

service_label() {
	if [ "$os" = Linux ]; then
		printf 'runherd-%s\n' "$1"
	else
		printf 'dev.runherd.%s\n' "$1"
	fi
}

append_list() {
	if [ -n "$1" ]; then
		printf '%s, %s\n' "$1" "$2"
	else
		printf '%s\n' "$2"
	fi
}

report_recovery_state() {
	failed_part=$1
	echo "$2" >&2
	unrecovered=
	deferred=
	for p in server agent; do
		is_pend=no
		is_need=no
		case $p in
		server) is_pend=$pending_server; is_need=$need_server ;;
		agent) is_pend=$pending_agent; is_need=$need_agent ;;
		esac
		lbl=$(service_label "$p")
		if [ "$p" = "$failed_part" ]; then
			unrecovered=$(append_list "$unrecovered" "$lbl (restart failed)")
		elif [ "$is_pend" = yes ]; then
			unrecovered=$(append_list "$unrecovered" "$lbl (not restarted yet)")
		elif [ "$is_need" = yes ]; then
			unrecovered=$(append_list "$unrecovered" "$lbl (not restarted yet)")
			deferred=$(append_list "$deferred" "$lbl")
		fi
	done
	[ -z "$unrecovered" ] || echo "Unrecovered service(s): $unrecovered." >&2
	if [ -n "$deferred" ]; then
		echo "Deferred service(s) were not marked pending: $deferred. Stopping them intentionally before retrying leaves them stopped." >&2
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
	rmdir_bin=$(find_bin /bin/rmdir /usr/bin/rmdir) || fail "rmdir is not installed."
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
	have=$(sha256_file user "$tmp/$file")
	[ "${have%% *}" = "$want" ] || fail "The download is damaged: it does not have the expected checksum."

	if [ -d "$dir/runherd" ]; then
		fail "$dir/runherd exists and is a directory."
	fi

	recovery_dir=$dir/.runherd-recovery
	recovery_backup=$recovery_dir/runherd.old
	pending_file=$recovery_dir/pending

	# Validate existing recovery directory, backup, and pending state early
	# before staging or replacing the installed binary.
	recovery_state=$(read_and_validate_recovery) || exit 1
	prev_server=no
	prev_agent=no
	has_stale_recovery=no
	while IFS= read -r line; do
		case $line in
		server) prev_server=yes ;;
		agent) prev_agent=yes ;;
		stale) has_stale_recovery=yes ;;
		"") ;;
		esac
	done <<EOF
$recovery_state
EOF
	has_prev_pending=no
	if [ "$prev_server" = yes ] || [ "$prev_agent" = yes ]; then
		has_prev_pending=yes
	fi

	# Determine active/pending services before replacing the binary so recovery
	# backup and writable pending bookkeeping are in place first.
	need_server=$prev_server
	need_agent=$prev_agent
	pending_server=$prev_server
	pending_agent=$prev_agent
	systemctl_bin=
	launchctl_bin=
	target_uid=$uid
	mgr_missing=no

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
		elif [ "$has_prev_pending" = yes ]; then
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
		elif [ "$has_prev_pending" = yes ]; then
			mgr_missing=yes
		fi
	fi

	as_target "$mkdir_bin" -p -- "$dir"
	staged_dir=$(as_target "$mktemp_bin" -d "$dir/.runherd-stage.XXXXXXXXXX") || fail "Could not create a staging directory in $dir."
	as_target "$chmod_bin" 0700 -- "$staged_dir"
	staged=$staged_dir/runherd

	if [ "$uid" = 0 ] || [ -n "$sudo" ]; then
		if [ "$os" = Darwin ]; then
			owner=0
			group=0
		else
			owner=root
			group=root
		fi
		as_target "$install_bin" -o "$owner" -g "$group" -m 0755 -- "$tmp/$file" "$staged"
		have_staged=$(sha256_file target "$staged")
	else
		"$install_bin" -m 0755 -- "$tmp/$file" "$staged"
		have_staged=$(sha256_file user "$staged")
	fi
	[ "${have_staged%% *}" = "$want" ] || fail "The staged binary does not have the expected checksum."

	updated=
	backup=
	[ ! -e "$dir/runherd" ] || updated=yes # who has it knows the first steps
	if [ -f "$dir/runherd" ] && [ ! -L "$dir/runherd" ]; then
		backup=$staged_dir/runherd.old
		as_target "$ln_bin" -- "$dir/runherd" "$backup" 2>/dev/null || as_target "$cp_bin" -p -- "$dir/runherd" "$backup"
	fi

	# Ensure recovery backup staging and writable bookkeeping succeed BEFORE
	# replacing the installed binary.
	prepared_recovery=no
	if [ "$need_server" = yes ] || [ "$need_agent" = yes ]; then
		ensure_recovery_dir || fail "Could not prepare recovery directory $recovery_dir."
		if [ -n "$backup" ]; then
			save_recovery_backup "$dir/runherd" "$has_prev_pending" || fail "Could not preserve previous binary at $recovery_backup."
		fi
		persist_pending || fail "Could not record pending service restarts at $pending_file."
		prepared_recovery=yes
	fi

	if [ -n "$backup" ]; then
		restore_on_signal=yes
	fi
	as_target "$mv_bin" -f -- "$staged" "$dir/runherd"

	if ! "$dir/runherd" version; then
		restore_on_signal=no
		if [ -n "$backup" ]; then
			as_target "$mv_bin" -f -- "$backup" "$dir/runherd" || fail "The downloaded binary failed to run and restoring the previous version failed."
			if [ "$prepared_recovery" = yes ] && [ "$has_prev_pending" = no ]; then
				remove_recovery_artifacts >/dev/null 2>&1 || true
			fi
			fail "The downloaded binary failed to run; the previous version was kept."
		fi
		as_target "$rm_bin" -f -- "$dir/runherd" || true
		if [ "$prepared_recovery" = yes ] && [ "$has_prev_pending" = no ]; then
			remove_recovery_artifacts >/dev/null 2>&1 || true
		fi
		fail "The downloaded binary failed to run; it was removed."
	fi
	restore_on_signal=no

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

	if [ "$need_server" = yes ] || [ "$need_agent" = yes ]; then
		# The recovery copy now lives in $recovery_dir; drop $staged_dir before restarting.
		as_target "$rm_bin" -rf -- "$staged_dir"
		staged_dir=

		if [ "$mgr_missing" = yes ]; then
			report_recovery_state "" "No service manager found to restart previously failed service(s)."
			exit 1
		fi

		# Parts that run already go on with the new version. Running jobs do not notice.
		# Restart via the system's service manager instead of executing $dir/runherd as root.
		for part in server agent; do
			is_need=no
			case $part in
			server) is_need=$need_server ;;
			agent) is_need=$need_agent ;;
			esac
			[ "$is_need" = yes ] || continue

			case $part in
			server) pending_server=yes ;;
			agent) pending_agent=yes ;;
			esac
			persist_pending || {
				lbl=$(service_label "$part")
				report_recovery_state "" "Could not record pending restart for $lbl at $pending_file."
				exit 1
			}

			rc=0
			if restart_service "$part"; then
				case $part in
				server)
					pending_server=no
					need_server=no
					;;
				agent)
					pending_agent=no
					need_agent=no
					;;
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

		remove_recovery_artifacts || echo "Warning: services restarted, but could not clean up $recovery_dir." >&2
	elif [ "$has_stale_recovery" = yes ]; then
		remove_recovery_artifacts || echo "Warning: could not clean up stale recovery files in $recovery_dir." >&2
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
