#!/bin/bash
# Turns a cloud image of Ubuntu or Debian into one that Runherd starts jobs in. What
# such an image has to offer is written in docs/architecture.md, "What an image
# provides".
#
# This runs once, as root, in a VM whose disk becomes the image. The medium it comes
# from may also hold a script of the image's owner. In the end it says on the serial
# console how it went, and switches the VM off.
set -Eeuo pipefail

# What jobs find, after the model of GitHub's own machines
# (https://github.com/actions/runner-images). Go, Java, .NET and others are left out:
# actions/setup-* brings the version a project needs, and the cache makes that quick.
packages=(
	# Building
	autoconf automake bison build-essential cmake flex libtool ninja-build patchelf pkg-config
	default-libmysqlclient-dev libffi-dev libpq-dev libsqlite3-dev libssl-dev libyaml-dev zlib1g-dev
	pipx python-is-python3 python3 python3-dev python3-pip python3-venv python3-yaml
	# Getting, packing and changing files
	7zip acl aria2 brotli bzip2 curl file git git-lfs jq lz4 parallel pigz rsync tree unzip wget xxd xz-utils zip zstd
	# Talking to others
	bind9-dnsutils ca-certificates default-mysql-client gnupg iproute2 iputils-ping net-tools netcat-openbsd
	openssh-client postgresql-client sqlite3 sshpass
	# What scripts take for granted
	bc fakeroot locales lsb-release lsof shellcheck sudo time tzdata xauth xvfb
	# For Runherd: volumes, drivers for the start, GitLab jobs, names
	erofs-utils initramfs-tools openssh-server systemd-resolved
)

# What would only cost time in a VM that lives for one job: services that start with
# the machine, and hooks that slow down every apt-get.
unwanted=(
	amd64-microcode apport cloud-init cloud-init-base cloud-initramfs-growroot command-not-found intel-microcode
	lxd-agent-loader lxd-installer microcode-initrd needrestart networkd-dispatcher packagekit pollinate snapd
	ubuntu-pro-client unattended-upgrades update-notifier-common
)

medium=$(dirname "$(readlink -f "$0")")
build=$(sed -n 's/^instance-id: //p' "$medium/meta-data" | head -n 1)

# say PART starts a part of the installation. If something fails, this is what people
# are told, together with the last lines before it.
say() {
	part=$*
	printf '\n== %s\n' "$part"
}

# finish reports the result. images/linux/linux.go looks for this line.
result=
line=
finish() {
	trap - ERR EXIT
	set +e
	dmesg --console-level 1 # nothing else may write into the line
	for _ in 1 2 3; do
		printf '\nrunherd-image %s %s\n' "$build" "${result:-"failed at \"$part\"${line:+", line $line"}"}"
		sleep 1
	done
	sync
	# Not through the services, which would write logs and seeds into the image again.
	systemctl poweroff --force
}
trap 'line=$LINENO' ERR
trap finish EXIT

say "Finding the console"
# The host records one of these ports. A login prompt on it would cut us off, and
# writing to a port without hardware fails.
systemctl stop 'serial-getty@*' 'getty@*'
consoles=()
for port in /dev/ttyS0 /dev/ttyAMA0 /dev/hvc0; do
	if [ -c "$port" ] && timeout 5 tee "$port" <<< "" &> /dev/null; then
		consoles+=("$port")
	fi
done
exec > >(tee "${consoles[@]}") 2>&1

# again COMMAND... repeats what may fail because a connection breaks. apt itself only
# tries again when a server does not answer.
again() {
	local pause
	for pause in 5 30 60; do
		"$@" && return
		sleep "$pause"
	done
	"$@"
}

# fetch ADDRESS [FILE] gets a file, or prints it. It is not printed before it is
# complete, because another attempt would begin at the start again.
fetch() {
	local file=${2:-} rc=0
	if [ -z "$file" ]; then
		file=$(mktemp)
	fi
	if ! curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 20 --max-time 900 --retry 5 --retry-all-errors -o "$file" "$1"; then
		rm -f "$file"
		echo "$1 could not be downloaded" >&2
		return 1
	fi
	if [ -z "${2:-}" ]; then
		cat "$file" || rc=$?
		rm -f "$file"
	fi
	return "$rc"
}

# download ADDRESS SHA256 FILE
download() {
	local sum
	if ! [[ "$2" =~ ^[0-9a-fA-F]{64}$ ]]; then
		echo "$1 has no valid SHA-256 checksum (${2:-missing})" >&2
		return 1
	fi
	fetch "$1" "$3"
	sum=$(printf '%s\n' "$2" | LC_ALL=C tr '[:upper:]' '[:lower:]')
	if ! sha256sum --check --quiet <<< "$sum  $3"; then
		rm -f "$3"
		echo "$1 is not what its publisher's checksum says ($2)" >&2
		return 1
	fi
}

# installed NAME... prints which of the packages are there.
installed() {
	dpkg-query --show --showformat '${db:Status-Status} ${Package}\n' "$@" 2> /dev/null | sed -n 's/^installed //p'
}

# verify_key FILE FINGERPRINT... checks that FILE contains at least one primary
# OpenPGP key and that every primary key fingerprint is in the allowlist.
verify_key() {
	local file=$1 gnupghome out count=0 in_pub=0 fpr allowed allowed_upper ok
	shift
	gnupghome=$(mktemp -d)
	chmod 700 "$gnupghome"
	if ! out=$(GNUPGHOME="$gnupghome" gpg --batch --no-options --show-keys --with-colons "$file"); then
		rm -rf "$gnupghome"
		return 1
	fi
	rm -rf "$gnupghome"
	while IFS=: read -r type _ _ _ _ _ _ _ _ field _; do
		case $type in
			pub) in_pub=1 ;;
			sub) in_pub=0 ;;
			fpr)
				[ "$in_pub" -eq 1 ] || continue
				in_pub=0
				fpr=$(printf '%s\n' "$field" | LC_ALL=C tr '[:lower:]' '[:upper:]')
				[[ "$fpr" =~ ^[0-9A-F]{40}$ ]] || return 1
				ok=0
				for allowed in "$@"; do
					allowed_upper=$(printf '%s\n' "$allowed" | LC_ALL=C tr '[:lower:]' '[:upper:]')
					if [ "$fpr" = "$allowed_upper" ]; then
						ok=1
						break
					fi
				done
				if [ "$ok" -ne 1 ]; then
					echo "unexpected GPG key fingerprint: $fpr" >&2
					return 1
				fi
				count=$((count + 1))
				;;
		esac
	done <<< "$out"
	[ "$count" -gt 0 ]
}

# repository NAME KEY ADDRESS SUITE COMPONENT FINGERPRINT...
repository() {
	local name=$1 key=$2 address=$3 suite=$4 component=$5 tmp keyring="/etc/apt/keyrings/$1"
	shift 5
	tmp=$(mktemp)
	if ! fetch "$key" "$tmp"; then
		rm -f "$tmp"
		return 1
	fi
	if ! verify_key "$tmp" "$@"; then
		rm -f "$tmp"
		echo "$key does not match the expected GPG fingerprint(s)" >&2
		return 1
	fi
	install -m 644 "$tmp" "$keyring"
	rm -f "$tmp"
	printf 'Types: deb\nURIs: %s\nSuites: %s\nComponents: %s\nSigned-By: %s\n' "$address" "$suite" "$component" "$keyring" \
		> "/etc/apt/sources.list.d/runherd-${name%.*}.sources"
}

if [ -e "$medium/ca" ]; then
	say "Trusting the certificates in ca_file"
	# Some programs want each of them in a file of its own.
	awk '/-----BEGIN CERTIFICATE-----/ { file = "/usr/local/share/ca-certificates/runherd-" ++n ".crt" }
		file { print > file }' "$medium/ca"
	update-ca-certificates
	# Node.js brings its own list and has to be told.
	install -m 644 "$medium/ca" /etc/ssl/runherd.pem
	export NODE_EXTRA_CA_CERTS=/etc/ssl/runherd.pem
fi
if [ -e "$medium/proxy" ]; then
	# Only until this VM ends. Jobs are told about their proxy when they start.
	while read -r variable; do
		export "${variable?}"
		systemctl set-environment "$variable" # for Docker
	done < "$medium/proxy"
fi

say "Preparing"
export DEBIAN_FRONTEND=noninteractive HOME=/root LANG=C.UTF-8
# shellcheck source=/dev/null
. /etc/os-release
deb=$(dpkg --print-architecture)
case $deb in
	amd64) arch=x64 serial="console=ttyS0" ;;                  # QEMU and Hyper-V
	arm64) arch=arm64 serial="console=ttyAMA0 console=hvc0" ;; # QEMU, and Apple's hypervisor
esac
# What is deleted later would still take up space in the image, so it stays in memory.
for dir in /tmp /var/tmp /var/cache/apt /var/lib/apt/lists; do
	mount -t tmpfs -o mode=1777 tmpfs "$dir"
done
systemctl stop apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service
cat > /etc/apt/apt.conf.d/90runherd <<- 'END'
	// Never ask, try again, keep the log short, and do not wait for a disk that is
	// thrown away anyway.
	APT::Get::Assume-Yes "true";
	Acquire::Retries "3";
	Acquire::Languages "none";
	DPkg::Lock::Timeout "300";
	DPkg::Use-Pty "false";
	DPkg::Options { "--force-confdef"; "--force-confold"; "--force-unsafe-io"; };
END

say "Removing what a throwaway VM does not need"
mapfile -t remove < <(installed "${unwanted[@]}")
apt-get -qq purge --autoremove "${remove[@]}"

say "Updating"
# The kernel stays as it came, because a second one would only take up space.
mapfile -t kernels < <(installed 'linux-image*' 'linux-modules*' 'linux-main-modules*' 'linux-headers*')
apt-mark hold "${kernels[@]}"
again apt-get -qq update --error-on=any
again apt-get -qq dist-upgrade

say "Installing packages"
# Nothing that is installed from here on should start here.
printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d
chmod +x /usr/sbin/policy-rc.d
if [ "$ID" = ubuntu ]; then
	packages+=(software-properties-common) # add-apt-repository
fi
again apt-get -qq install --no-install-recommends "${packages[@]}"
apt-get clean

say "Installing Docker and GitHub's command line"
# Primary key fingerprints published by each vendor:
# - Docker CE deb (Ubuntu/Debian): 9DC8 5822 9FC7 DD38 854A E2D8 8D81 803C 0EBF CD88
# - GitHub CLI APT keyring: 2C61 0620 1985 B60E 6C7A C873 23F3 D4EA 7571 6059 (previous)
#   and 7F38 BBB5 9D06 4DBC B3D8 4D72 5612 B364 6231 3325 (rotated 2026)
repository docker.asc "https://download.docker.com/linux/$ID/gpg" "https://download.docker.com/linux/$ID" "$VERSION_CODENAME" stable \
	9DC858229FC7DD38854AE2D88D81803C0EBFCD88
repository gh.gpg https://cli.github.com/packages/githubcli-archive-keyring.gpg https://cli.github.com/packages stable main \
	2C6106201985B60E6C7AC87323F3D4EA75716059 7F38BBB59D064DBCB3D84D725612B36462313325
again apt-get -qq update --error-on=any
again apt-get -qq install --no-install-recommends \
	containerd.io docker-buildx-plugin docker-ce docker-ce-cli docker-compose-plugin gh
apt-get clean

say "Installing Node.js and yq"
node=$(fetch https://nodejs.org/dist/index.json |
	jq -r 'map(select(.lts)) | max_by(.version[1:] | split(".") | map(tonumber)) | .version')
[[ "$node" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
	echo "unexpected Node.js version: $node" >&2
	exit 1
}
file=node-$node-linux-$arch.tar.xz
sum=$(fetch "https://nodejs.org/dist/$node/SHASUMS256.txt" | awk -v file="$file" '$2 == file { print $1 }')
download "https://nodejs.org/dist/$node/$file" "$sum" /tmp/node.tar.xz
tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --no-same-owner --exclude='*.md' --exclude=LICENSE
rm -f /tmp/node.tar.xz
# yarn 1.22.22 tarball pinned to npm registry dist.integrity
yarn_version=1.22.22
yarn_integrity=sha512-prL3kGtyG7o9Z9Sv8IPfBNrWTDmXB4Qbes8A9rEzt6wkJV8mUvoirjU0Mp3GGAU06Y0XQyA3/2/RQFVuK7MTfg==
fetch "https://registry.npmjs.org/yarn/-/yarn-$yarn_version.tgz" /tmp/yarn.tgz
if ! node -e '
const fs = require("fs"), crypto = require("crypto");
const got = "sha512-" + crypto.createHash("sha512").update(fs.readFileSync(process.argv[1])).digest("base64");
if (got !== process.argv[2]) {
	console.error("yarn integrity mismatch: " + got);
	process.exit(1);
}
' /tmp/yarn.tgz "$yarn_integrity"; then
	rm -f /tmp/yarn.tgz
	exit 1
fi
npm install --global --cache /tmp/npm --no-fund --no-audit --no-update-notifier --ignore-scripts /tmp/yarn.tgz
rm -f /tmp/yarn.tgz
yq=https://github.com/mikefarah/yq/releases/latest/download
sum=$(fetch "$yq/checksums-bsd" | sed -n "s/^SHA256 (yq_linux_$deb) = //p")
download "$yq/yq_linux_$deb" "$sum" /tmp/yq
install -m 755 /tmp/yq /usr/local/bin/yq
rm -f /tmp/yq

say "Making the user that jobs run as"
# The number is the one on GitHub's machines. Some containers rely on it.
useradd --uid 1001 --create-home --shell /bin/bash --groups adm,docker,sudo runner
cat > /etc/sudoers.d/runner <<- 'END'
	runner ALL=(ALL) NOPASSWD: ALL
	Defaults env_keep += "http_proxy https_proxy no_proxy HTTP_PROXY HTTPS_PROXY NO_PROXY"
END
chmod 440 /etc/sudoers.d/runner
# npm install --global and the like need no sudo, as on GitHub's machines, and many
# tools for setup-* only work in /opt/hostedtoolcache.
chown -R runner:runner /usr/local
install -d -o runner -g runner /opt/hostedtoolcache /opt/runherd /opt/runherd/runner
cat > /etc/environment <<- END
	PATH=/home/runner/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
	LANG=C.UTF-8
	DEBIAN_FRONTEND=noninteractive
	ImageOS=$ID${VERSION_ID%%.*}
	AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
	RUNNER_TOOL_CACHE=/opt/hostedtoolcache
	${NODE_EXTRA_CA_CERTS:+NODE_EXTRA_CA_CERTS=$NODE_EXTRA_CA_CERTS}
END
printf '[global]\nbreak-system-packages = true\n' > /etc/pip.conf
git config --system --add safe.directory '*'

say "Installing GitHub's runner"
release=$(fetch https://api.github.com/repos/actions/runner/releases/latest)
runner=$(jq -r '.tag_name | ltrimstr("v")' <<< "$release")
[[ "$runner" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
	echo "unexpected actions/runner version: $runner" >&2
	exit 1
}
file=actions-runner-linux-$arch-$runner.tar.gz
sum=$(jq -r --arg file "$file" '.assets[] | select(.name == $file) | .digest // "" | ltrimstr("sha256:")' <<< "$release")
download "https://github.com/actions/runner/releases/download/v$runner/$file" "$sum" /tmp/runner.tar.gz
sudo -u runner tar -xzf /tmp/runner.tar.gz -C /opt/runherd/runner
rm -f /tmp/runner.tar.gz
again /opt/runherd/runner/bin/installdependencies.sh
sudo -u runner cp /etc/environment /opt/runherd/runner/.env
sudo -u runner tee /opt/runherd/runner/runherd-version <<< "$runner"

say "Installing gitlab-runner"
gitlab=https://gitlab-runner-downloads.s3.amazonaws.com/latest
sum=$(fetch "$gitlab/release.sha256" | awk -v file="binaries/gitlab-runner-linux-$deb" '$2 == file { print $1 }')
download "$gitlab/binaries/gitlab-runner-linux-$deb" "$sum" /tmp/gitlab-runner
install -m 755 /tmp/gitlab-runner /usr/local/bin/gitlab-runner
rm -f /tmp/gitlab-runner

say "Setting up what happens at boot"
# Nothing starts by itself but what is listed here. Docker starts when somebody uses
# it, and SSH when the guest helper wants it.
rm -rf /etc/systemd/system/*.wants /etc/systemd/system/*.requires
# The medium announces itself when udev has found its label. udev has hundreds of
# things to look at, so it begins with what everything waits for: disks and the
# network. On a busy host it may still take longer than systemd is willing to wait.
trigger=/etc/systemd/system/systemd-udev-trigger.service.d
medium_unit='/etc/systemd/system/dev-disk-by\x2dlabel-RUNHERD.device.d'
mkdir -p "$trigger" "$medium_unit"
printf '[Service]\nExecStartPre=-udevadm trigger --action=add --subsystem-match=block --subsystem-match=net\n' > "$trigger/runherd.conf"
printf '[Unit]\nJobRunningTimeoutSec=infinity\n' > "$medium_unit/runherd.conf"
cat > /etc/systemd/system/runherd.service <<- 'END'
	[Unit]
	Description=Runherd, which runs the job that this machine is for
	Requires=dev-disk-by\x2dlabel-RUNHERD.device
	After=dev-disk-by\x2dlabel-RUNHERD.device

	[Service]
	ExecStartPre=/usr/bin/mount --mkdir -t iso9660 -o ro /dev/disk/by-label/RUNHERD /run/runherd-medium
	ExecStart=/run/runherd-medium/runherd-guest run --bootstrap /run/runherd-medium/bootstrap.json --user runner
	StandardOutput=journal+console
	# A job that runs out of memory must not take everything else with it.
	OOMPolicy=continue
	TasksMax=infinity
	LimitNOFILE=65536:1048576
	LimitSTACK=16M:infinity

	[Install]
	WantedBy=multi-user.target
END
systemctl enable runherd.service docker.socket systemd-networkd.service systemd-resolved.service
systemctl mask apt-daily.timer apt-daily-upgrade.timer systemd-journal-flush.service \
	systemd-machine-id-commit.service systemd-network-generator.service \
	systemd-networkd-wait-online.service systemd-random-seed.service tmp.mount
mkdir -p /etc/systemd/{journald,networkd}.conf.d /etc/systemd/system-generators
for generator in systemd-getty-generator systemd-ssh-generator; do # no login by themselves
	ln -s /dev/null "/etc/systemd/system-generators/$generator"
done
printf '[Journal]\nStorage=volatile\nRuntimeMaxUse=64M\n' > /etc/systemd/journald.conf.d/runherd.conf

# DHCP, unless the guest helper sets an address. That one has to stay.
cat > /etc/systemd/network/50-runherd.network <<- 'END'
	[Match]
	Type=ether
	Kind=!*

	[Network]
	DHCP=yes
	KeepConfiguration=static

	# Tart finds a VM by the MAC address in the lease.
	[DHCPv4]
	ClientIdentifier=mac
END
printf '[Network]\nManageForeignRoutes=no\nManageForeignRoutingPolicyRules=no\n' > /etc/systemd/networkd.conf.d/runherd.conf
echo runherd > /etc/hostname
sed -i 's/^::1 .*/::1 localhost ip6-localhost ip6-loopback/' /etc/hosts
echo '127.0.1.1 runherd' >> /etc/hosts

# Every VM makes its own host key when, and only when, somebody starts SSH.
mkdir -p /etc/systemd/system/ssh.service.d
cat > /etc/systemd/system/ssh.service.d/runherd.conf <<- 'END'
	[Service]
	ExecStartPre=
	ExecStartPre=/bin/sh -c 'test -e /etc/ssh/ssh_host_ed25519_key || ssh-keygen -q -t ed25519 -N "" -f /etc/ssh/ssh_host_ed25519_key'
END
cat > /etc/ssh/sshd_config.d/00-runherd.conf <<- 'END'
	HostKey /etc/ssh/ssh_host_ed25519_key
	PasswordAuthentication no
	KbdInteractiveAuthentication no
	PermitRootLogin no
END
rm -f /etc/update-motd.d/*

cat > /etc/sysctl.d/60-runherd.conf <<- 'END'
	# As on GitHub's machines: enough for file watchers, and what sanitizers can bear.
	fs.inotify.max_user_instances = 1280
	fs.inotify.max_user_watches = 655360
	vm.mmap_rnd_bits = 28
	# The profiles that would allow it to browsers are not loaded at boot.
	kernel.apparmor_restrict_unprivileged_userns = 0
END

# No file system check, no access times, nothing written in the background after the
# disk has grown, and /boot only when somebody looks.
fstab=$(awk '$2 == "/" { $4 = "noatime,commit=30,noinit_itable,errors=remount-ro"; $6 = 0 }
	$2 == "/boot" { $4 = "noauto,x-systemd.automount"; $6 = 0 }
	$2 == "/boot/efi" { $4 = $4 ",noauto"; $6 = 0 }
	{ print }' /etc/fstab)
echo "$fstab" > /etc/fstab
# If the machine crashes, its disk is thrown away.
tune2fs -m 0 -o journal_data_writeback,nobarrier "$(findmnt -no SOURCE /)"

say "Making the initial RAM disk"
# QEMU and Apple's hypervisor get by with what is in Ubuntu's kernel. Hyper-V needs
# drivers before the root file system can be read, and Debian always does.
echo MODULES=list > /etc/initramfs-tools/conf.d/runherd
printf '%s\n' ahci ext4 hv_storvsc hv_vmbus nvme sd_mod virtio_blk virtio_pci virtio_scsi >> /etc/initramfs-tools/modules
kernel=$(linux-version list | linux-version sort | tail -n 1)
rm -f "/boot/initrd.img-$kernel"
update-initramfs -c -k "$kernel"
# The network card stays eth0, as on GitHub's machines: udev would give it the other
# name at the very end, and only then the network could start.
cat > /etc/default/grub.d/99-runherd.cfg <<- END
	GRUB_CMDLINE_LINUX=
	GRUB_CMDLINE_LINUX_DEFAULT="quiet fsck.mode=skip net.ifnames=0 console=tty1 $serial"
	GRUB_TIMEOUT=0
	GRUB_RECORDFAIL_TIMEOUT=0
	GRUB_DISABLE_OS_PROBER=true
END
cat > /etc/grub.d/09_runherd <<- 'END'
	#!/bin/sh
	# Ubuntu starts without an initial RAM disk, and takes it at the second attempt.
	# On Hyper-V the first one is bound to fail. A PC with EFI is Hyper-V here: QEMU
	# has a BIOS.
	cat << 'EOF'
	if [ "${grub_cpu}-${grub_platform}" = "x86_64-efi" ]; then
	  set initrdfail=1
	fi
	EOF
END
chmod +x /etc/grub.d/09_runherd
update-grub

if [ -e "$medium/custom" ]; then
	say "Running the provision script from the configuration"
	cp "$medium/custom" /tmp/custom
	chmod +x /tmp/custom
	systemctl daemon-reload
	systemctl start docker.socket # for docker pull
	if [ "$(head -c 2 /tmp/custom)" = '#!' ]; then
		/tmp/custom
	else
		bash -eo pipefail /tmp/custom # like a step of a workflow
	fi
	systemctl stop docker.socket docker.service containerd.service
fi

say "Checking"
grep -q "vmlinuz-$kernel" /boot/grub/grub.cfg
for module in erofs isofs overlay; do
	modinfo -k "$kernel" "$module" > /dev/null
done
mkfs.erofs --quiet -zlz4 /tmp/erofs /etc/default
gitlab-runner --version
sudo -u runner sudo -n true
docker=$(docker --version | tr -d , | awk '{ print $3 }')

say "Cleaning up"
apt-mark unhold "${kernels[@]}"
rm -rf /usr/sbin/policy-rc.d /etc/apt/sources.list.d/runherd-*.sources /etc/apt/keyrings/{docker.asc,gh.gpg} \
	/etc/apt/apt.conf.d/20packagekit /etc/cloud /etc/netplan/* /etc/ssh/ssh_host_* /root/.{cache,npm,ssh} \
	/var/lib/{cloud,dbus/machine-id,systemd/random-seed} /var/log/journal
grub-editenv - unset initrdfail
grub-editenv - unset prev_entry
mount --bind / /mnt # without what is mounted over it
truncate -s 0 /mnt/etc/machine-id
find /mnt/tmp /mnt/var/tmp /mnt/var/cache/apt /mnt/var/lib/apt/lists -mindepth 1 -delete
find /mnt/var/log -type f -delete
umount /mnt
# Otherwise every start would look for what has changed since the last one.
/usr/lib/systemd/systemd-update-done
sync
fstrim / || echo "The disk of this VM cannot be trimmed, so the image is larger than it has to be."

result="ok runner=$runner node=$node docker=$docker kernel=$kernel done=1"
