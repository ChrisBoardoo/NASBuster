#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — does Samba serve a share of a pool that is not mounted?
# R27: the share is kept in smb.conf while its pool is down; if its folder
# appeared under the empty mount point (on the SD card), smbd would serve it.
# This probe records what a "root preexec" mount check really does, case by
# case, with its own smbd on port 4455 (the lab's Samba is left alone).
#   wsl -d cwnsb-lab -- bash /mnt/h/Work/repos/NASBuster/tools/lab/probe-smbmount.sh
set -u
[ "$(hostname)" = "cwnsb-lab" ] && [ "$(id -u)" -eq 0 ] || { echo "lab only" >&2; exit 1; }
export COLUMNS=512 LINES=50

# Globals only: the EXIT trap reads them (a local is gone by then).
BASE="" IMG="" LOOP="" CONF=""
cleanup() {
	[ -n "$CONF" ] && pkill -f "smbd -s $CONF" 2>/dev/null
	sleep 0.5
	if [ -n "$BASE" ]; then
		umount "$BASE/pool" 2>/dev/null
		umount "$BASE/pool" 2>/dev/null
	fi
	[ -n "$LOOP" ] && losetup -d "$LOOP" 2>/dev/null
	smbpasswd -x probeuser >/dev/null 2>&1
	userdel probeuser 2>/dev/null
	[ -n "$BASE" ] && rm -rf "$BASE"
	[ -n "$IMG" ] && rm -f "$IMG"
	[ -n "$CONF" ] && rm -f "$CONF"
}
trap cleanup EXIT

try() { # share -> one line: OK, or the NT status
	local out
	if out=$(smbclient "//127.0.0.1/$1" -p 4455 -U probeuser%probe-pass-123 -m SMB3 -c ls 2>&1); then
		echo "$1: OK (listed)"
	else
		echo "$1: $(echo "$out" | grep -o 'NT_STATUS_[A-Z_]*' | head -1)"
	fi
}

main() {
	echo "### tools"
	command -v findmnt mountpoint smbd smbclient testparm
	smbd --version
	echo "### the real smbd unit: anything that would hide mounts from it?"
	systemctl show smbd -p PrivateMounts,PrivateTmp,ProtectSystem,ProtectHome,MountFlags 2>/dev/null

	BASE=$(mktemp -d /srv/cwnsb-probe.XXXX)
	mkdir -p "$BASE/pool" "$BASE/logs"
	chmod 0755 "$BASE" "$BASE/pool" # mktemp -d makes 0700: probeuser could not reach the shares
	IMG=$(mktemp /var/tmp/cwnsb-probe-img.XXXX)
	truncate -s 300M "$IMG"
	LOOP=$(losetup -f --show "$IMG")
	mkfs.btrfs -q "$LOOP"
	CONF=$(mktemp /tmp/cwnsb-probe-smb.XXXX)

	useradd --no-create-home --shell /usr/sbin/nologin probeuser 2>/dev/null
	printf 'probe-pass-123\nprobe-pass-123\n' | smbpasswd -s -a probeuser >/dev/null

	local mnt="$BASE/pool"
	cat >"$CONF" <<EOF
[global]
   server min protocol = SMB2_10
   map to guest = never
   smb ports = 4455
   disable netbios = yes
   lock directory = $BASE/logs
   state directory = $BASE/logs
   cache directory = $BASE/logs
   pid directory = $BASE/logs
   log file = $BASE/logs/log.%m
[checked]
   path = $mnt/checked
   valid users = probeuser
   read only = no
   root preexec = /usr/bin/findmnt -n -t btrfs --mountpoint $mnt
   root preexec close = yes
[plain]
   path = $mnt/plain
   valid users = probeuser
   read only = no
EOF
	echo "### testparm accepts the check (and shows it back)"
	testparm -s "$CONF" 2>&1 | grep -E "Loaded services|root preexec|^\["
	echo "testparm exit: ${PIPESTATUS[0]}"

	smbd -s "$CONF" -D --no-process-group -l "$BASE/logs" || { echo "smbd failed"; exit 1; }
	sleep 1.5

	echo "### 1. pool not mounted, no folder"
	findmnt -n --mountpoint "$mnt"; echo "findmnt exit: $?"
	try checked; try plain

	echo "### 2. pool not mounted, folders created under the empty mount point (SD card)"
	mkdir -p "$mnt/checked" "$mnt/plain"
	chmod 0777 "$mnt/checked" "$mnt/plain"
	try checked; try plain
	rm -rf "$mnt/checked" "$mnt/plain"

	echo "### 3. another file system mounted there (tmpfs), with the folders"
	mount -t tmpfs -o size=8m tmpfs "$mnt"
	mkdir -p "$mnt/checked" "$mnt/plain"
	chmod 0777 "$mnt/checked" "$mnt/plain"
	findmnt -n -t btrfs --mountpoint "$mnt"; echo "findmnt -t btrfs exit: $?"
	try checked; try plain
	umount "$mnt"

	echo "### 4. the pool's Btrfs mounted, subvolumes for the shares"
	mount "$LOOP" "$mnt"
	btrfs -q subvolume create "$mnt/checked"
	btrfs -q subvolume create "$mnt/plain"
	chmod 0777 "$mnt/checked" "$mnt/plain"
	findmnt -n -t btrfs --mountpoint "$mnt" >/dev/null; echo "findmnt -t btrfs exit: $?"
	try checked; try plain

	echo "### 5. pool unmounted while smbd runs, folder on the SD card: a NEW connection"
	umount "$mnt"
	mkdir -p "$mnt/checked"
	chmod 0777 "$mnt/checked"
	try checked
	rmdir "$mnt/checked"

	echo "### what smbd logged for the refusals"
	grep -h -i -E "preexec|failed to" "$BASE"/logs/log.* 2>/dev/null | sort -u | head -10
	exit 0
}

main </dev/null
exit 0
