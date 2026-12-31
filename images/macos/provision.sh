#!/bin/sh
# Turns a macOS image for Tart into one that runs jobs. The agent runs this as root
# in a VM, once per image; README.md says what the image has to bring along.
set -eu
export PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin

step() { echo "==> $*"; }

fail() {
	echo "$*" >&2
	exit 1
}

# tune COMMAND... changes something that most jobs can do without.
tune() {
	"$@" || echo "this did not work: $*" >&2
}

# fetch FILE URL
fetch() {
	curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
		--connect-timeout 20 --max-time 1800 --retry 5 --retry-all-errors --output "$1" "$2"
}

# verify FILE SHA256
verify() {
	[ "$(shasum -a 256 "$1" | cut -d ' ' -f 1)" = "$2" ] || fail "$1 does not have the published checksum"
}

[ "$(id -u)" = 0 ] || fail "this has to run as root"
user=$(defaults read /Library/Preferences/com.apple.loginwindow autoLoginUser) ||
	fail "no user logs in automatically in this image, so nothing would start jobs"
command -v jq >/dev/null || fail "this image has no jq; the ones based on ghcr.io/cirruslabs/macos-*-base do"

root=/opt/runherd
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Trust enterprise CA certificates before making any HTTPS requests.
ca_file=${RUNHERD_CA_FILE:-/Volumes/My Shared Files/runherd-build/ca.pem}
ca_env_plist=""
ca_zshenv=""
if [ -f "$ca_file" ]; then
	step "Trusting the certificates in ca_file"
	ca_dir="$tmp/ca"
	mkdir -p "$ca_dir"
	awk -v dir="$ca_dir" '
		/-----BEGIN CERTIFICATE-----/ { in_cert = 1; file = sprintf("%s/runherd-%03d.crt", dir, ++n) }
		in_cert { print > file }
		/-----END CERTIFICATE-----/ { if (in_cert) { close(file); in_cert = 0; done++ } }
		END { exit (done > 0 && !in_cert) ? 0 : 1 }
	' "$ca_file" || fail "ca_file has no complete PEM certificate"
	for cert in "$ca_dir"/*.crt; do
		security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain "$cert" ||
			fail "could not trust certificate $cert"
	done
	install -m 644 "$ca_file" /etc/ssl/runherd.pem
	export NODE_EXTRA_CA_CERTS=/etc/ssl/runherd.pem
	ca_env_plist="		<key>NODE_EXTRA_CA_CERTS</key>
		<string>/etc/ssl/runherd.pem</string>
"
	ca_zshenv="export NODE_EXTRA_CA_CERTS=/etc/ssl/runherd.pem
"
	if [ -s /etc/ssl/cert.pem ]; then
		{ cat /etc/ssl/cert.pem; printf '\n'; cat "$ca_file"; } >"$tmp/ca-bundle.pem"
		install -m 644 "$tmp/ca-bundle.pem" /etc/ssl/runherd-bundle.pem
		export SSL_CERT_FILE=/etc/ssl/runherd-bundle.pem
		export CURL_CA_BUNDLE=/etc/ssl/runherd-bundle.pem
		ca_env_plist="${ca_env_plist}		<key>SSL_CERT_FILE</key>
		<string>/etc/ssl/runherd-bundle.pem</string>
		<key>CURL_CA_BUNDLE</key>
		<string>/etc/ssl/runherd-bundle.pem</string>
"
		ca_zshenv="${ca_zshenv}export SSL_CERT_FILE=/etc/ssl/runherd-bundle.pem
export CURL_CA_BUNDLE=/etc/ssl/runherd-bundle.pem
"
	else
		fail "missing system CA bundle /etc/ssl/cert.pem"
	fi
	# Persist CA env vars for login and non-login zsh job shells (including GitLab SSH).
	if [ -f /etc/zshenv ]; then
		awk '
			/^# >>> runherd-ca >>>$/ { skip = 1; next }
			/^# <<< runherd-ca <<<$/ { skip = 0; next }
			!skip { print }
		' /etc/zshenv >"$tmp/zshenv"
	else
		: >"$tmp/zshenv"
	fi
	if [ -s "$tmp/zshenv" ] && [ -n "$(tail -c 1 "$tmp/zshenv")" ]; then
		printf '\n' >>"$tmp/zshenv"
	fi
	printf '# >>> runherd-ca >>>\n%s# <<< runherd-ca <<<\n' "$ca_zshenv" >>"$tmp/zshenv"
	install -m 644 "$tmp/zshenv" /etc/zshenv
fi

step "GitHub's runner"
fetch "$tmp/release.json" https://api.github.com/repos/actions/runner/releases/latest
version=$(jq -r '.tag_name | ltrimstr("v")' "$tmp/release.json")
file=actions-runner-osx-arm64-$version.tar.gz
asset() { jq -r --arg file "$file" ".assets[] | select(.name == \$file) | .$1" "$tmp/release.json"; }
fetch "$tmp/runner.tar.gz" "$(asset browser_download_url)"
sum=$(asset digest)
verify "$tmp/runner.tar.gz" "${sum#sha256:}"
rm -rf "$root"
mkdir -p "$root/runner" "$root/state"
tar -xzf "$tmp/runner.tar.gz" -C "$root/runner"
echo "$version" >"$root/runner/runherd-version"

if ! command -v gitlab-runner >/dev/null; then
	step "GitLab's runner"
	site=https://gitlab-runner-downloads.s3.amazonaws.com/latest
	file=binaries/gitlab-runner-darwin-arm64
	fetch "$tmp/gitlab-runner" "$site/$file"
	fetch "$tmp/release.sha256" "$site/release.sha256"
	verify "$tmp/gitlab-runner" "$(awk -v file="$file" '$2 == file { print $1 }' "$tmp/release.sha256")"
	mkdir -p /usr/local/bin
	install -m 755 "$tmp/gitlab-runner" /usr/local/bin/gitlab-runner
fi

step "Start of jobs"
# The agent shares this folder with every VM. It has the program that runs the job
# and what that needs to know.
medium="/Volumes/My Shared Files/runherd"
cat >"$root/start" <<END
until [ -f "$medium/bootstrap.json" ]; do sleep 0.1; done
exec "$medium/runherd-guest" run --bootstrap "$medium/bootstrap.json" --runner $root/runner --state $root/state
END
# Jobs see what ~/.zprofile sets, as in a terminal, because this is a login shell.
{
	cat <<END
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>dev.runherd.guest</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/zsh</string>
		<string>-l</string>
		<string>$root/start</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>$root/state/guest.log</string>
	<key>StandardErrorPath</key>
	<string>$root/state/guest.log</string>
END
	if [ -n "$ca_env_plist" ]; then
		printf '\t<key>EnvironmentVariables</key>\n\t<dict>\n%s\t</dict>\n' "$ca_env_plist"
	fi
	printf '</dict>\n</plist>\n'
} >/Library/LaunchAgents/dev.runherd.guest.plist
chown -R "$user" "$root"
# Fails here and not in the first job if the runner lacks anything.
[ "$(sudo -H -u "$user" "$root/runner/bin/Runner.Listener" --version)" = "$version" ] || fail "GitHub's runner does not start"

step "Permissions"
# Jobs may become root, as on GitHub's own machines, and need the proxy then as well.
cat >"$tmp/sudoers" <<END
$user ALL=(ALL) NOPASSWD: ALL
Defaults env_keep += "http_proxy https_proxy no_proxy HTTP_PROXY HTTPS_PROXY NO_PROXY"
END
visudo -cf "$tmp/sudoers" >/dev/null || fail "sudo does not take a rule for the user $user"
mkdir -p /etc/sudoers.d
install -m 440 "$tmp/sudoers" /etc/sudoers.d/runherd
# Nobody is there to click on "Allow". Without this, macOS would keep all that a
# launch agent starts from connecting to private addresses, such as the one of the
# agent outside. It takes effect at the next start.
defaults write com.apple.network.local-network AllowedEthernetLocalNetworkAddresses \
	-array 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16
# These are the programs that macOS holds responsible for what jobs do. It guards this
# list itself, unless system integrity protection is off as in the usual images.
rights=
for program in /bin/zsh "$medium/runherd-guest" /usr/libexec/sshd-keygen-wrapper; do
	for right in Accessibility ListenEvent PostEvent ScreenCapture SystemPolicyAllFiles; do
		rights="$rights${rights:+, }('kTCCService$right', 1, '$program', 2, 0, 1, 'UNUSED')"
	done
done
tune sqlite3 "/Library/Application Support/com.apple.TCC/TCC.db" "INSERT OR REPLACE INTO access
	(service, client_type, client, auth_value, auth_reason, auth_version, indirect_object_identifier) VALUES $rights"

step "SSH"
# Jobs of GitLab come over SSH, and the server is started only for them. Everybody
# knows the password of the user and the host keys of a public image. Commands get no
# login shell from SSH, and would miss what ~/.zprofile sets.
mkdir -p /etc/ssh/sshd_config.d
cat >/etc/ssh/sshd_config.d/000-runherd.conf <<'END'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
ForceCommand exec /bin/zsh -l -c "$SSH_ORIGINAL_COMMAND"
END
# Verify effective sshd settings before removing host keys so a base image that
# omits Include or overrides directives with Match fails the build.
ssh_check_key="$tmp/sshd-check-key"
ssh-keygen -q -t ed25519 -N '' -f "$ssh_check_key" ||
	fail "could not generate temporary host key to validate sshd configuration"
sshd -t -h "$ssh_check_key" || fail "sshd configuration is invalid"
check_sshd() {
	ssh_ctx="user=$1,host=localhost,addr=127.0.0.1"
	ssh_effective=$(sshd -T -h "$ssh_check_key" -C "$ssh_ctx") ||
		fail "could not inspect effective sshd configuration for $1"
	while IFS= read -r setting; do
		printf '%s\n' "$ssh_effective" | grep -Fqx -- "$setting" ||
			fail "effective sshd configuration for $1 is missing: $setting"
	done <<'END'
passwordauthentication no
kbdinteractiveauthentication no
permitrootlogin no
forcecommand exec /bin/zsh -l -c "$SSH_ORIGINAL_COMMAND"
END
}
check_sshd "$user"
check_sshd root
for service in com.openssh.sshd com.apple.screensharing; do
	launchctl disable "system/$service"
	launchctl bootout "system/$service" 2>/dev/null || true # it may not run
done
rm -f /etc/ssh/ssh_host_*

step "Settings"
# Nothing may lock the screen, which tests of user interfaces need, or take time
# away from jobs.
tune pmset -a sleep 0 displaysleep 0 disksleep 0
tune sudo -H -u "$user" defaults -currentHost write com.apple.screensaver idleTime -int 0
tune softwareupdate --schedule off
for key in AutomaticCheckEnabled AutomaticDownload AutomaticallyInstallMacOSUpdates ConfigDataInstall CriticalUpdateInstall; do
	tune defaults write /Library/Preferences/com.apple.SoftwareUpdate "$key" -bool false
done
tune defaults write /Library/Preferences/com.apple.commerce AutoUpdate -bool false
tune mdutil -a -i off
