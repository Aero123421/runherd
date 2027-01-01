#!/bin/sh
# Isolated POSIX sh regression tests for install.sh.
# Uses only temporary directories and fake OS/service/download adapters.
set -eu

repo_root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
src_installer=$repo_root/install.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/runherd-install-test.XXXXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

pass=0
fail_test() {
	echo "FAIL: $1" >&2
	if [ -n "${case_dir:-}" ] && [ -f "$case_dir/state/stderr" ]; then
		echo "--- stderr ---" >&2
		cat "$case_dir/state/stderr" >&2
		echo "--- end stderr ---" >&2
	fi
	exit 1
}

assert_eq() {
	[ "$1" = "$2" ] || fail_test "$3: got '$1', want '$2'"
}

assert_file_contains() {
	grep -F -- "$2" "$1" >/dev/null 2>&1 || fail_test "$3: '$1' does not contain '$2'"
}

assert_file_not_contains() {
	if grep -F -- "$2" "$1" >/dev/null 2>&1; then
		fail_test "$3: '$1' unexpectedly contains '$2'"
	fi
}

make_fixture() {
	case_dir=$work/$1
	os_name=$2
	arch_name=$3
	fake_uid=$4
	rm -rf -- "$case_dir"
	mkdir -p "$case_dir/bin" "$case_dir/install" "$case_dir/release" "$case_dir/state" "$case_dir/tmp"

	case $os_name/$arch_name in
	Linux/x86_64) bin_name=runherd-linux-x64 ;;
	Linux/aarch64) bin_name=runherd-linux-arm64 ;;
	Darwin/arm64) bin_name=runherd-macos-arm64 ;;
	esac

	cat >"$case_dir/bin/uname" <<EOF
#!/bin/sh
case "\${1:-}" in
-s) printf '%s\n' '$os_name' ;;
-m) printf '%s\n' '$arch_name' ;;
*) exit 1 ;;
esac
EOF
	chmod +x "$case_dir/bin/uname"

	cat >"$case_dir/bin/id" <<EOF
#!/bin/sh
printf '%s\n' '$fake_uid'
EOF
	chmod +x "$case_dir/bin/id"

	cat >"$case_dir/bin/curl" <<EOF
#!/bin/sh
set -eu
out=
while [ "\$#" -gt 0 ]; do
	if [ "\$1" = -o ]; then
		out=\$2
		shift 2
		continue
	fi
	url=\$1
	shift
done
cp "$case_dir/release/\${url##*/}" "\$out"
EOF
	chmod +x "$case_dir/bin/curl"

	cat >"$case_dir/bin/install" <<'EOF'
#!/bin/sh
set -eu
real_install=/usr/bin/install
[ -x "$real_install" ] || real_install=/bin/install
n=$#
i=0
while [ "$i" -lt "$n" ]; do
	a=$1
	shift
	i=$((i + 1))
	case $a in
	-o | -g)
		if [ "$i" -lt "$n" ]; then
			shift
			i=$((i + 1))
		fi
		continue
		;;
	esac
	set -- "$@" "$a"
done
exec "$real_install" "$@"
EOF
	chmod +x "$case_dir/bin/install"

	cat >"$case_dir/bin/sudo" <<EOF
#!/bin/sh
set -eu
printf 'sudo %s\n' "\$*" >>"$case_dir/state/sudo.log"
target_dir="$case_dir/install"
restore=no
if [ -d "\$target_dir" ] && [ ! -w "\$target_dir" ]; then
	chmod u+w "\$target_dir"
	restore=yes
fi
rc=0
"\$@" || rc=\$?
if [ "\$restore" = yes ] && [ -d "\$target_dir" ]; then
	chmod u-w "\$target_dir"
fi
exit "\$rc"
EOF
	chmod +x "$case_dir/bin/sudo"

	cat >"$case_dir/bin/systemctl" <<EOF
#!/bin/sh
set -eu
state_dir="$case_dir/state"
install_dir="$case_dir/install"
printf 'systemctl %s\n' "\$*" >>"\$state_dir/svc.log"
cmd=\$1
case "\$cmd" in
is-active)
	svc=\$3
	[ -f "\$state_dir/\$svc.active" ]
	;;
restart)
	svc=\$2
	if [ -f "\$install_dir/.runherd-recovery/runherd.old" ]; then
		printf 'YES\n' >>"\$state_dir/\$svc.had_recovery"
	else
		printf 'NO\n' >>"\$state_dir/\$svc.had_recovery"
	fi
	if [ -f "\$state_dir/\$svc.db_migrate" ] && [ -f "\$state_dir/db.version" ]; then
		cat "\$state_dir/\$svc.db_migrate" >"\$state_dir/db.version"
	fi
	if [ -f "\$state_dir/\$svc.signal_term" ]; then
		rm -f -- "\$state_dir/\$svc.signal_term"
		kill -TERM "\$PPID" 2>/dev/null || true
		sleep 2
		exit 143
	fi
	if [ -f "\$state_dir/\$svc.fail_rc" ]; then
		rc=\$(cat "\$state_dir/\$svc.fail_rc")
		rm -f -- "\$state_dir/\$svc.active"
		exit "\$rc"
	fi
	: >"\$state_dir/\$svc.active"
	exit 0
	;;
*)
	exit 1
	;;
esac
EOF
	chmod +x "$case_dir/bin/systemctl"

	cat >"$case_dir/bin/launchctl" <<EOF
#!/bin/sh
set -eu
state_dir="$case_dir/state"
install_dir="$case_dir/install"
printf 'launchctl %s\n' "\$*" >>"\$state_dir/svc.log"
cmd=\$1
label=\$2
if [ "\$cmd" = kickstart ]; then
	label=\$3
fi
part=\${label##*.}
case "\$cmd" in
print)
	[ -f "\$state_dir/launchd.\$part.loaded" ]
	;;
kickstart)
	if [ -f "\$install_dir/.runherd-recovery/runherd.old" ]; then
		printf 'YES\n' >>"\$state_dir/launchd.\$part.had_recovery"
	else
		printf 'NO\n' >>"\$state_dir/launchd.\$part.had_recovery"
	fi
	if [ -f "\$state_dir/launchd.\$part.fail_rc" ]; then
		rc=\$(cat "\$state_dir/launchd.\$part.fail_rc")
		exit "\$rc"
	fi
	: >"\$state_dir/launchd.\$part.loaded"
	exit 0
	;;
*)
	exit 1
	;;
esac
EOF
	chmod +x "$case_dir/bin/launchctl"

	# Patch only find_bin command paths so the real installer body executes in POSIX sh.
	awk -v fbin="$case_dir/bin" '
	/find_bin \/usr\/bin\/uname / { print "\tuname_bin=" fbin "/uname"; next }
	/find_bin \/usr\/bin\/id / { print "\tid_bin=" fbin "/id"; next }
	/find_bin \/usr\/bin\/curl / { print "\tcurl_bin=" fbin "/curl"; next }
	/find_bin \/usr\/bin\/install / { print "\tinstall_bin=" fbin "/install"; next }
	/find_bin \/usr\/bin\/systemctl / { print "\t\tsystemctl_bin=" fbin "/systemctl"; next }
	/find_bin \/bin\/launchctl / { print "\t\tlaunchctl_bin=" fbin "/launchctl"; next }
	/find_bin \/usr\/bin\/sudo / {
		sub(/\$\(find_bin \/usr\/bin\/sudo \/bin\/sudo( \|\| true)?\)/, fbin "/sudo")
		print
		next
	}
	{ print }
	' "$src_installer" >"$case_dir/install.sh"
	chmod +x "$case_dir/install.sh"
}

stage_release() {
	case_dir=$1
	bin_name=$2
	ver=$3
	exit_code=${4:-0}
	cat >"$case_dir/release/$bin_name" <<EOF
#!/bin/sh
echo "runherd $ver"
exit $exit_code
EOF
	chmod 0755 "$case_dir/release/$bin_name"
	if command -v sha256sum >/dev/null 2>&1; then
		sum=$(sha256sum "$case_dir/release/$bin_name" | awk '{print $1}')
	else
		sum=$(shasum -a 256 "$case_dir/release/$bin_name" | awk '{print $1}')
	fi
	printf '%s  %s\n' "$sum" "$bin_name" >"$case_dir/release/SHA256SUMS"
}

seed_installed() {
	case_dir=$1
	ver=$2
	cat >"$case_dir/install/runherd" <<EOF
#!/bin/sh
echo "runherd $ver"
exit 0
EOF
	chmod 0755 "$case_dir/install/runherd"
}

run_inst() {
	case_dir=$1
	rc=0
	TMPDIR="$case_dir/tmp" RUNHERD_DIR="$case_dir/install" sh "$case_dir/install.sh" >"$case_dir/state/stdout" 2>"$case_dir/state/stderr" || rc=$?
	return "$rc"
}

ok() {
	pass=$((pass + 1))
	echo "ok: $1"
}

# 1. Linux fresh install
make_fixture linux_fresh Linux x86_64 0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
run_inst "$case_dir" || fail_test "linux_fresh failed"
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "linux_fresh version"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "linux_fresh left recovery dir"
assert_file_contains "$case_dir/state/stdout" "runherd setup" "linux_fresh next steps"
ok "linux fresh install"

# 2. Linux fresh install with version failure removes bad binary
make_fixture linux_fresh_bad Linux x86_64 0
stage_release "$case_dir" runherd-linux-x64 v2.0.0 2
if run_inst "$case_dir"; then fail_test "linux_fresh_bad should fail"; fi
[ ! -e "$case_dir/install/runherd" ] || fail_test "linux_fresh_bad kept bad binary"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "linux_fresh_bad left recovery dir"
ok "linux fresh install version failure removes new binary"

# 3. Linux normal upgrade keeps recovery copy during restart, cleans up after success
make_fixture linux_normal Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-agent.active"
run_inst "$case_dir" || fail_test "linux_normal failed"
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "linux_normal version"
assert_eq "$(cat "$case_dir/state/runherd-server.had_recovery")" "YES" "server restart saw recovery copy"
assert_eq "$(cat "$case_dir/state/runherd-agent.had_recovery")" "YES" "agent restart saw recovery copy"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "linux_normal left recovery dir"
ok "linux normal upgrade keeps recovery copy until restart succeeds"

# 4. Linux upgrade with version failure restores old binary and skips restart
make_fixture linux_ver_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0 42
: >"$case_dir/state/runherd-server.active"
if run_inst "$case_dir"; then fail_test "linux_ver_fail should fail"; fi
assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "linux_ver_fail restored v1"
assert_file_not_contains "$case_dir/state/svc.log" "restart" "linux_ver_fail must not restart" 2>/dev/null || [ ! -f "$case_dir/state/svc.log" ] || assert_file_not_contains "$case_dir/state/svc.log" "restart" "linux_ver_fail must not restart"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "linux_ver_fail left recovery dir"
ok "linux upgrade version failure restores previous binary"

# 5. Linux intentionally stopped services are never started
make_fixture linux_stopped Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
run_inst "$case_dir" || fail_test "linux_stopped failed"
[ ! -f "$case_dir/state/runherd-server.active" ] || fail_test "stopped server was started"
[ ! -f "$case_dir/state/runherd-agent.active" ] || fail_test "stopped agent was started"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "linux_stopped left recovery dir"
ok "linux intentionally stopped services stay stopped"

# 6. Linux server restart failure (agent intentionally stopped) + retry + DB compatibility
make_fixture linux_server_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
printf '1\n' >"$case_dir/state/db.version"
printf '2\n' >"$case_dir/state/runherd-server.db_migrate"
rc=0
run_inst "$case_dir" || rc=$?
assert_eq "$rc" "35" "linux_server_fail exit code"
assert_eq "$(cat "$case_dir/state/runherd-server.had_recovery")" "YES" "server had recovery copy during restart"
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "no auto-downgrade on server restart failure"
assert_eq "$(cat "$case_dir/state/db.version")" "2" "DB untouched by installer"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "recovery copy holds v1"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "pending records only server"
assert_file_contains "$case_dir/state/stderr" "runherd-server (restart failed)" "stderr names failed server"
assert_file_not_contains "$case_dir/state/stderr" "runherd-agent" "stderr does not mislabel stopped agent"
assert_file_contains "$case_dir/state/stderr" ".runherd-recovery/runherd.old" "stderr prints recovery copy path"
assert_file_contains "$case_dir/state/stderr" "database compatibility" "stderr warns about DB compatibility"
[ ! -f "$case_dir/state/runherd-agent.active" ] || fail_test "stopped agent started on server failure"

# Retry with new v2.1.0 failing version check must preserve v1 recovery copy and pending=server
stage_release "$case_dir" runherd-linux-x64 v2.1.0 9
if run_inst "$case_dir"; then fail_test "retry bad version should fail"; fi
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "retry bad version restored v2.0.0"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "retry bad version kept v1 recovery copy"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "retry bad version kept pending server"

# Retry with working v2.0.0 after fixing service restarts stopped server and preserves v1 until success
stage_release "$case_dir" runherd-linux-x64 v2.0.0
rm -f -- "$case_dir/state/runherd-server.fail_rc" "$case_dir/state/runherd-server.db_migrate" "$case_dir/state/runherd-server.had_recovery"
run_inst "$case_dir" || fail_test "linux_server_fail retry failed"
assert_eq "$(cat "$case_dir/state/runherd-server.had_recovery")" "YES" "retry still had recovery copy during restart"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "retry did not restart failed server"
[ ! -f "$case_dir/state/runherd-agent.active" ] || fail_test "retry started intentionally stopped agent"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "retry did not clean recovery dir"
ok "linux server restart failure, no auto-downgrade, retry keeps v1 and skips stopped agent"

# 7. Linux retry preserves original v1 recovery copy even when retry installs v2.1.0 and fails again
make_fixture linux_double_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
if run_inst "$case_dir"; then fail_test "first fail expected"; fi
stage_release "$case_dir" runherd-linux-x64 v2.1.0
if run_inst "$case_dir"; then fail_test "second fail expected"; fi
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.1.0" "second attempt installed v2.1.0"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "original v1 recovery copy preserved across retry"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "pending still server"
rm -f -- "$case_dir/state/runherd-server.fail_rc"
run_inst "$case_dir" || fail_test "third attempt failed"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "third attempt did not restart server"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "third attempt left recovery dir"
ok "linux repeated retry keeps original pre-upgrade recovery copy"

# 8. Linux agent restart failure (server intentionally stopped) + retry
make_fixture linux_agent_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-agent.active"
printf '35\n' >"$case_dir/state/runherd-agent.fail_rc"
rc=0
run_inst "$case_dir" || rc=$?
assert_eq "$rc" "35" "linux_agent_fail exit code"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "agent" "pending records only agent"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "agent fail kept v1 recovery copy"
assert_file_contains "$case_dir/state/stderr" "runherd-agent (restart failed)" "stderr names failed agent"
assert_file_not_contains "$case_dir/state/stderr" "runherd-server" "stderr does not mention stopped server"
rm -f -- "$case_dir/state/runherd-agent.fail_rc"
run_inst "$case_dir" || fail_test "linux_agent_fail retry failed"
[ -f "$case_dir/state/runherd-agent.active" ] || fail_test "retry did not restart agent"
[ ! -f "$case_dir/state/runherd-server.active" ] || fail_test "retry started stopped server"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "retry left recovery dir"
ok "linux agent restart failure and retry preserve stopped server"

# 9. Linux both active: server succeeds, agent fails -> recovery kept with pending=agent, retry succeeds
make_fixture linux_partial_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-agent.active"
printf '35\n' >"$case_dir/state/runherd-agent.fail_rc"
if run_inst "$case_dir"; then fail_test "partial fail should fail"; fi
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "server should remain active"
[ ! -f "$case_dir/state/runherd-agent.active" ] || fail_test "agent should be stopped"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "agent" "only agent remains pending"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "v1 recovery copy kept until agent recovers"
assert_file_contains "$case_dir/state/stderr" "runherd-agent (restart failed)" "stderr names agent"
assert_file_not_contains "$case_dir/state/stderr" "runherd-server (not restarted yet)" "server already restarted"
rm -f -- "$case_dir/state/runherd-agent.fail_rc"
run_inst "$case_dir" || fail_test "partial retry failed"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "server missing after retry"
[ -f "$case_dir/state/runherd-agent.active" ] || fail_test "agent missing after retry"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "recovery dir left after partial retry"
ok "linux server succeeds then agent fails keeps recovery copy and retries agent"

# 10. Linux both active: server fails -> stops before restarting agent, pending=server only, retry restarts in order
make_fixture linux_both_server_fail Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-agent.active"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
if run_inst "$case_dir"; then fail_test "server fail expected"; fi
assert_file_not_contains "$case_dir/state/svc.log" "restart runherd-agent" "agent not restarted after server failure"
assert_file_contains "$case_dir/state/stderr" "runherd-server (restart failed)" "stderr names failed server"
assert_file_contains "$case_dir/state/stderr" "runherd-agent (not restarted yet)" "stderr names deferred agent"
assert_file_contains "$case_dir/state/stderr" "not marked pending: runherd-agent" "stderr explains deferred agent is not forced"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "only attempted server is recorded as pending"
rm -f -- "$case_dir/state/runherd-server.fail_rc" "$case_dir/state/svc.log"
run_inst "$case_dir" || fail_test "retry after server fail failed"
assert_eq "$(grep 'restart ' "$case_dir/state/svc.log" | tr '\n' '|')" "systemctl restart runherd-server|systemctl restart runherd-agent|" "retry order server then agent"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "recovery dir left"
ok "linux server failure defers agent, marks only server pending, and retries in order"

# 11. Signal TERM during restart keeps recovery copy and pending state
make_fixture linux_term Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-server.signal_term"
if run_inst "$case_dir"; then fail_test "term should fail"; fi
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "TERM preserved recovery copy"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "TERM preserved pending"
ok "linux SIGTERM during restart keeps recovery copy and pending state"

# 12. Symlink at .runherd-recovery is refused before touching binary
make_fixture linux_symlink Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
mkdir -p "$case_dir/outside"
ln -s "$case_dir/outside" "$case_dir/install/.runherd-recovery"
if run_inst "$case_dir"; then fail_test "symlink recovery dir should fail"; fi
assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "symlink refusal left v1 intact"
ok "linux refuses symlink recovery directory"

# 13. Non-root Linux with fake sudo uses sudo for recovery dir and restart
make_fixture linux_sudo Linux x86_64 1000
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
chmod 0555 "$case_dir/install"
: >"$case_dir/state/runherd-server.active"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
if run_inst "$case_dir"; then fail_test "sudo fail expected"; fi
chmod 0755 "$case_dir/install"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "sudo failure kept v1 recovery copy"
assert_file_contains "$case_dir/state/sudo.log" "systemctl restart runherd-server" "sudo invoked systemctl restart"
chmod 0555 "$case_dir/install"
rm -f -- "$case_dir/state/runherd-server.fail_rc"
run_inst "$case_dir" || fail_test "sudo retry failed"
chmod 0755 "$case_dir/install"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "sudo retry did not restart server"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "sudo retry left recovery dir"
ok "linux non-root sudo path preserves recovery copy and retries"

# 14. macOS restart failure keeps recovery copy and retry succeeds; unloaded service stays unloaded
make_fixture darwin_fail Darwin arm64 501
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-macos-arm64 v2.0.0
: >"$case_dir/state/launchd.server.loaded"
printf '35\n' >"$case_dir/state/launchd.server.fail_rc"
rc=0
run_inst "$case_dir" || rc=$?
assert_eq "$rc" "35" "darwin_fail exit code"
assert_eq "$(cat "$case_dir/state/launchd.server.had_recovery")" "YES" "darwin kickstart saw recovery copy"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "darwin failure kept v1 recovery copy"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "darwin pending records only server"
assert_file_contains "$case_dir/state/stderr" "dev.runherd.server (restart failed)" "darwin stderr names failed label"
assert_file_contains "$case_dir/state/stderr" "database compatibility" "darwin stderr warns about DB compatibility"
rm -f -- "$case_dir/state/launchd.server.fail_rc"
run_inst "$case_dir" || fail_test "darwin retry failed"
[ ! -f "$case_dir/state/launchd.agent.loaded" ] || fail_test "darwin retry started unloaded agent"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "darwin retry left recovery dir"
ok "macOS restart failure preserves recovery copy and retry cleans up"

# 15. Both active, server fails before trying agent; operator stops agent intentionally -> retry leaves agent stopped
make_fixture linux_operator_stops_agent Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-agent.active"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
if run_inst "$case_dir"; then fail_test "operator_stops_agent first run should fail"; fi
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "only server pending before agent tried"
assert_file_contains "$case_dir/state/stderr" "runherd-agent (not restarted yet)" "stderr warns on deferred agent"
rm -f -- "$case_dir/state/runherd-agent.active" "$case_dir/state/runherd-server.fail_rc" "$case_dir/state/svc.log"
run_inst "$case_dir" || fail_test "operator_stops_agent retry failed"
assert_eq "$(grep 'restart ' "$case_dir/state/svc.log" | tr '\n' '|')" "systemctl restart runherd-server|" "retry restarted only server"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "server not active after retry"
[ ! -f "$case_dir/state/runherd-agent.active" ] || fail_test "intentionally stopped agent was restarted"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "recovery dir left after retry"
ok "linux operator stopping deferred agent is respected on retry"

# 16. Already pending server+agent are both preserved across retry failures and SIGTERM
make_fixture linux_both_already_pending Linux x86_64 0
seed_installed "$case_dir" v2.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
mkdir -p "$case_dir/install/.runherd-recovery"
cat >"$case_dir/install/.runherd-recovery/runherd.old" <<'EOF'
#!/bin/sh
echo "runherd v1.0.0"
exit 0
EOF
chmod 0755 "$case_dir/install/.runherd-recovery/runherd.old"
printf 'server\nagent\n' >"$case_dir/install/.runherd-recovery/pending"
printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
if run_inst "$case_dir"; then fail_test "already_pending server fail expected"; fi
assert_eq "$(tr '\n' ' ' <"$case_dir/install/.runherd-recovery/pending")" "server agent " "both genuinely pending services preserved on fail"
assert_file_not_contains "$case_dir/state/stderr" "not marked pending" "genuinely pending agent is not described as unrecorded"
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "v1 recovery copy preserved"
rm -f -- "$case_dir/state/runherd-server.fail_rc"
: >"$case_dir/state/runherd-server.signal_term"
if run_inst "$case_dir"; then fail_test "already_pending TERM expected"; fi
assert_eq "$(tr '\n' ' ' <"$case_dir/install/.runherd-recovery/pending")" "server agent " "both genuinely pending services preserved on TERM"
printf '35\n' >"$case_dir/state/runherd-agent.fail_rc"
if run_inst "$case_dir"; then fail_test "already_pending agent fail expected"; fi
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "agent" "server cleared while agent remains pending"
rm -f -- "$case_dir/state/runherd-agent.fail_rc"
run_inst "$case_dir" || fail_test "already_pending final retry failed"
[ -f "$case_dir/state/runherd-server.active" ] || fail_test "server not active"
[ -f "$case_dir/state/runherd-agent.active" ] || fail_test "agent not active"
[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "recovery dir left"
ok "linux genuinely pending server and agent preserved across failure and SIGTERM"

# 17. Extra unrelated files and subdirectories in .runherd-recovery are preserved
make_fixture linux_extra_file Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
mkdir -p "$case_dir/install/.runherd-recovery/sub"
printf 'keep me\n' >"$case_dir/install/.runherd-recovery/keep.txt"
printf 'nested\n' >"$case_dir/install/.runherd-recovery/sub/nested.txt"
: >"$case_dir/state/runherd-server.active"
run_inst "$case_dir" || fail_test "linux_extra_file failed"
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "linux_extra_file version"
assert_eq "$(cat "$case_dir/state/runherd-server.had_recovery")" "YES" "server restart saw recovery copy"
[ ! -e "$case_dir/install/.runherd-recovery/runherd.old" ] || fail_test "runherd.old not removed"
[ ! -e "$case_dir/install/.runherd-recovery/pending" ] || fail_test "pending not removed"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/keep.txt")" "keep me" "extra file preserved"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/sub/nested.txt")" "nested" "extra subdir file preserved"
assert_file_contains "$case_dir/state/stderr" "unrelated files preserved" "stderr notes kept dir"
ok "linux cleanup removes only installer files and preserves unrelated entries"

# 18. Stale runherd.old with no valid pending state is replaced with freshly replaced version
for mode in no_pending empty_pending; do
	make_fixture "linux_stale_$mode" Linux x86_64 0
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery"
	cat >"$case_dir/install/.runherd-recovery/runherd.old" <<'EOF'
#!/bin/sh
echo "runherd v0.9.0"
exit 0
EOF
	chmod 0755 "$case_dir/install/.runherd-recovery/runherd.old"
	[ "$mode" = no_pending ] || : >"$case_dir/install/.runherd-recovery/pending"
	: >"$case_dir/state/runherd-server.active"
	printf '35\n' >"$case_dir/state/runherd-server.fail_rc"
	if run_inst "$case_dir"; then fail_test "stale_$mode restart fail expected"; fi
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "stale_$mode no auto-downgrade"
	assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "stale_$mode replaced stale v0.9.0 with v1.0.0"
	assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "stale_$mode recorded pending server"
	rm -f -- "$case_dir/state/runherd-server.fail_rc"
	run_inst "$case_dir" || fail_test "stale_$mode retry failed"
	[ ! -e "$case_dir/install/.runherd-recovery" ] || fail_test "stale_$mode recovery dir left"
done
ok "linux stale runherd.old without valid pending is replaced by current version"

# 19. Stale runherd.old with stopped services is cleaned up without touching extra files
make_fixture linux_stale_stopped Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
mkdir -p "$case_dir/install/.runherd-recovery"
cp "$case_dir/install/runherd" "$case_dir/install/.runherd-recovery/runherd.old"
printf 'stay\n' >"$case_dir/install/.runherd-recovery/notes.txt"
run_inst "$case_dir" || fail_test "linux_stale_stopped failed"
assert_eq "$("$case_dir/install/runherd" version)" "runherd v2.0.0" "linux_stale_stopped version"
[ ! -e "$case_dir/install/.runherd-recovery/runherd.old" ] || fail_test "stale runherd.old left"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/notes.txt")" "stay" "unrelated file preserved on stale cleanup"
ok "linux stale runherd.old cleaned up when services stopped"

# 20. Symlink (valid target or dangling) at runherd.old is refused before replacing binary
for kind in target dangling; do
	make_fixture "linux_symlink_backup_$kind" Linux x86_64 0
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery" "$case_dir/outside"
	if [ "$kind" = target ]; then
		printf 'outside\n' >"$case_dir/outside/orig"
		ln -s "$case_dir/outside/orig" "$case_dir/install/.runherd-recovery/runherd.old"
	else
		ln -s "$case_dir/outside/missing" "$case_dir/install/.runherd-recovery/runherd.old"
	fi
	: >"$case_dir/state/runherd-server.active"
	if run_inst "$case_dir"; then fail_test "symlink_backup_$kind should fail"; fi
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "symlink_backup_$kind kept v1 intact"
	[ ! -f "$case_dir/state/svc.log" ] || assert_file_not_contains "$case_dir/state/svc.log" "restart" "symlink_backup_$kind did not restart"
	[ "$kind" != target ] || assert_eq "$(cat "$case_dir/outside/orig")" "outside" "symlink target untouched"
done
ok "linux refuses symlink recovery backup (target and dangling)"

# 21. Symlink (valid target or dangling) at pending is refused before replacing binary
for kind in target dangling; do
	make_fixture "linux_symlink_pending_$kind" Linux x86_64 0
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery" "$case_dir/outside"
	if [ "$kind" = target ]; then
		printf 'server\n' >"$case_dir/outside/pending"
		ln -s "$case_dir/outside/pending" "$case_dir/install/.runherd-recovery/pending"
	else
		ln -s "$case_dir/outside/missing" "$case_dir/install/.runherd-recovery/pending"
	fi
	if run_inst "$case_dir"; then fail_test "symlink_pending_$kind should fail"; fi
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "symlink_pending_$kind kept v1 intact"
done
ok "linux refuses symlink pending file (target and dangling)"

# 22. Glob patterns in pending are rejected literally without pathname expansion
for pat in '*' 'server*'; do
	make_fixture linux_glob_pending Linux x86_64 0
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery" "$case_dir/cwd"
	: >"$case_dir/cwd/server"
	printf '%s\n' "$pat" >"$case_dir/install/.runherd-recovery/pending"
	rc=0
	(cd "$case_dir/cwd" && TMPDIR="$case_dir/tmp" RUNHERD_DIR="$case_dir/install" sh "$case_dir/install.sh") >"$case_dir/state/stdout" 2>"$case_dir/state/stderr" || rc=$?
	[ "$rc" -ne 0 ] || fail_test "glob pending '$pat' should fail"
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "glob pending kept v1 intact"
	assert_file_contains "$case_dir/state/stderr" "Invalid service entry" "glob pending reported invalid entry"
done
ok "linux rejects glob patterns in pending without pathname expansion"

# 23. Invalid or inaccessible recovery directory/backup fails before replacing binary
make_fixture linux_dir_at_backup Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
mkdir -p "$case_dir/install/.runherd-recovery/runherd.old"
: >"$case_dir/state/runherd-server.active"
if run_inst "$case_dir"; then fail_test "dir at runherd.old should fail"; fi
assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "dir at runherd.old kept v1 intact"

if [ "$(id -u)" -ne 0 ]; then
	make_fixture linux_unwritable_recovery Linux x86_64 1000
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery"
	chmod 0555 "$case_dir/install/.runherd-recovery"
	: >"$case_dir/state/runherd-server.active"
	rc=0
	run_inst "$case_dir" || rc=$?
	chmod 0700 "$case_dir/install/.runherd-recovery"
	[ "$rc" -ne 0 ] || fail_test "unwritable recovery dir should fail"
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "unwritable recovery dir kept v1 intact"

	make_fixture linux_unreadable_backup Linux x86_64 1000
	seed_installed "$case_dir" v1.0.0
	stage_release "$case_dir" runherd-linux-x64 v2.0.0
	mkdir -p "$case_dir/install/.runherd-recovery"
	: >"$case_dir/install/.runherd-recovery/runherd.old"
	chmod 0000 "$case_dir/install/.runherd-recovery/runherd.old"
	rc=0
	run_inst "$case_dir" || rc=$?
	chmod 0600 "$case_dir/install/.runherd-recovery/runherd.old"
	[ "$rc" -ne 0 ] || fail_test "unreadable backup should fail"
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "unreadable backup kept v1 intact"
fi
ok "linux refuses invalid or inaccessible recovery dir and backup before replacing binary"

# 24. SIGTERM during server restart when both active records only server pending
make_fixture linux_term_both Linux x86_64 0
seed_installed "$case_dir" v1.0.0
stage_release "$case_dir" runherd-linux-x64 v2.0.0
: >"$case_dir/state/runherd-server.active"
: >"$case_dir/state/runherd-agent.active"
: >"$case_dir/state/runherd-server.signal_term"
if run_inst "$case_dir"; then fail_test "term_both should fail"; fi
assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "term_both preserved recovery copy"
assert_eq "$(cat "$case_dir/install/.runherd-recovery/pending")" "server" "term_both recorded only attempted server"
ok "linux SIGTERM during server restart with both active keeps only server pending"

# 25. SIGTERM during version check restores previous binary and keeps recovery copy when active
for mode in active inactive; do
	make_fixture "linux_term_version_$mode" Linux x86_64 0
	seed_installed "$case_dir" v1.0.0
	cat >"$case_dir/release/runherd-linux-x64" <<'EOF'
#!/bin/sh
kill -TERM "$PPID" 2>/dev/null || true
sleep 2
echo "runherd v2.0.0"
exit 0
EOF
	chmod 0755 "$case_dir/release/runherd-linux-x64"
	if command -v sha256sum >/dev/null 2>&1; then
		sha=$(sha256sum "$case_dir/release/runherd-linux-x64" | awk '{print $1}')
	else
		sha=$(shasum -a 256 "$case_dir/release/runherd-linux-x64" | awk '{print $1}')
	fi
	printf '%s  %s\n' "$sha" "runherd-linux-x64" >"$case_dir/release/SHA256SUMS"
	[ "$mode" = inactive ] || : >"$case_dir/state/runherd-server.active"
	if run_inst "$case_dir"; then fail_test "term_version_$mode should fail"; fi
	assert_eq "$("$case_dir/install/runherd" version)" "runherd v1.0.0" "term_version_$mode restored v1 binary"
	if [ "$mode" = active ]; then
		assert_eq "$("$case_dir/install/.runherd-recovery/runherd.old" version)" "runherd v1.0.0" "term_version_active kept recovery copy"
	fi
done
ok "linux SIGTERM during version check restores previous binary and preserves recovery copy"

echo "PASS: $pass installer regression tests passed"
