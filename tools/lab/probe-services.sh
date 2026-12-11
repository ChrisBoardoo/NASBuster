#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — capture what systemd really answers about a service that
# needs a pool's mount, as Docker does with its data on the pool
# (RequiresMountsFor): RequiredBy, is-active and is-enabled in every state, a
# start refused because the mount fails, a mount made by hand (the explicit
# degraded mount of a mirror), a service that fails by itself, one that is
# slow to start, the mounts a service requires as systemd tells them, the start
# limit, the journal of a job unit started again under the same name. The
# demo's fake systemctl and journalctl copy these outputs.
# Lab only; cleans up after itself.
#   wsl -d cwnsb-lab -u root -- bash /mnt/h/Work/repos/NASBuster/tools/lab/probe-services.sh
set -uo pipefail
[ "$(hostname)" = "cwnsb-lab" ] && [ "$(id -u)" -eq 0 ] || { echo "lab only" >&2; exit 1; }
export COLUMNS=512 LINES=50

dir=/var/lib/cwnsb-lab/probe-services
mnt=/mnt/cwnsbprobesvc
unit=mnt-cwnsbprobesvc.mount
svc=cwnsb-probe-svc.service
bad=cwnsb-probe-bad.service
slow=cwnsb-probe-slow.service
lim=cwnsb-probe-lim.service
nodev=mnt-cwnsbprobenodev.mount
etc=/etc/systemd/system
mkdir -p "$dir" "$mnt"
# Globals: the EXIT trap reads them after every function has returned.
loops=()
cleanup() {
  systemctl disable --now "$svc" "$bad" "$slow" "$lim" >/dev/null 2>&1
  systemctl stop "$unit" "$nodev" >/dev/null 2>&1
  umount "$mnt" 2>/dev/null
  rm -f "$etc/$unit" "$etc/$nodev" "$etc/$svc" "$etc/$bad" "$etc/$slow" "$etc/$lim" "$etc/$lim.d/cwnsb-probe.conf"
  rmdir "$etc/$lim.d" /mnt/cwnsbprobenodev 2>/dev/null
  systemctl daemon-reload
  systemctl reset-failed "$unit" "$nodev" "$svc" "$bad" "$slow" "$lim" >/dev/null 2>&1
  for l in "${loops[@]}"; do losetup -d "$l" 2>/dev/null; done
  rm -rf "$dir" "$mnt"
}
trap cleanup EXIT

run() { echo "\$ $*"; "$@"; echo "[exit $?]"; }
# newloop NAME: attaches an image and sets $LOOP. Not "$(newloop …)": a
# command substitution is a subshell, and loops+= would be lost for cleanup.
newloop() {
  truncate -s 1G "$dir/$1.img"
  LOOP=$(losetup --find --show "$dir/$1.img")
  loops+=("$LOOP")
}
states() {
  for u in "$@"; do
    echo "$u: is-active=$(systemctl is-active "$u"; echo " [exit $?]" ) is-enabled=$(systemctl is-enabled "$u" 2>&1; echo " [exit $?]")" | tr '\n' ' '
    echo
  done
}
service() { # NAME TYPE EXECSTART
  printf '[Unit]\nDescription=NasBuster probe: a service that needs the pool\nRequiresMountsFor=%s\n\n[Service]\nType=%s\nExecStart=%s\n\n[Install]\nWantedBy=multi-user.target\n' \
    "$mnt" "$2" "$3" >"$etc/$1"
}

echo "systemd $(systemctl --version | head -1)"
newloop a; a=$LOOP
newloop b; b=$LOOP
mkfs.btrfs -q -f -d raid1 -m raid1 "$a" "$b"
udevadm settle
uuid=$(blkid -p -s UUID -o value "$a")
# The shape of the product's unit (storage.MountUnit): it mounts without "degraded".
printf '[Unit]\nDescription=NasBuster probe pool\nDefaultDependencies=no\nAfter=local-fs-pre.target\nConflicts=umount.target\nBefore=umount.target\n\n[Mount]\nWhat=/dev/disk/by-uuid/%s\nWhere=%s\nType=btrfs\nOptions=noatime,compress=zstd:1,nofail\n\n[Install]\nWantedBy=multi-user.target\n' \
  "$uuid" "$mnt" >"$etc/$unit"
service "$svc" simple "/usr/bin/sleep infinity"
systemctl daemon-reload

echo "================ 1. pool mounted, service running ================"
run systemctl enable --now "$unit"
run systemctl enable --now "$svc"
run systemctl show "$unit" -p RequiredBy --value
states "$unit" "$svc"
echo "--- units systemd does not know"
run systemctl show mnt-nosuchpool.mount -p RequiredBy --value
run systemctl is-enabled cwnsb-no-such.service
run systemctl is-active cwnsb-no-such.service

echo "================ 2. stopping the mount stops the service ================"
run systemctl stop "$unit"
states "$unit" "$svc"
run systemctl show "$unit" -p RequiredBy --value

echo "================ 3. a disk is gone: the unit cannot mount, the service cannot start ================"
losetup -d "$b"
btrfs device scan --forget >/dev/null 2>&1
udevadm settle
run systemctl start "$unit"
states "$unit" "$svc"
run systemctl start "$svc"
states "$unit" "$svc"
echo "--- Result of the service whose mount failed, and of the mount"
run systemctl show "$svc" -p Result --value
run systemctl show "$unit" -p Result --value
run systemctl show "$unit" -p RequiredBy --value

echo "================ 4. mounted by hand, degraded: what systemd sees ================"
run mount -t btrfs -o noatime,compress=zstd:1,degraded "/dev/disk/by-uuid/$uuid" "$mnt"
for i in 1 2 3 4 5 6; do
  echo "after $(( (i - 1) * 250 )) ms: $(systemctl is-active "$unit") / $(systemctl is-active "$svc")"
  sleep 0.25
done
states "$unit" "$svc"
run systemctl start "$svc"
states "$unit" "$svc"
echo "mounts on $mnt: $(findmnt -rn -o TARGET --mountpoint "$mnt" | wc -l)"

echo "================ 5. a service that fails by itself (the pool is mounted) ================"
service "$bad" notify /bin/false
systemctl daemon-reload
run systemctl enable "$bad"
run systemctl start "$bad"
states "$bad"
run systemctl show "$bad" -p Result --value
run systemctl show "$unit" -p RequiredBy --value

echo "================ 6. a service slow to start: the client gives up, not systemd ================"
service "$slow" notify "/usr/bin/sleep 20"
systemctl daemon-reload
run systemctl enable "$slow"
run timeout 3 systemctl start "$slow"
states "$slow"
run systemctl show "$slow" -p Result --value
run systemctl stop "$slow"
states "$slow"

echo "================ 7. stopping the hand-made mount through its unit ================"
run systemctl stop "$unit"
states "$unit" "$svc"
echo "mounts on $mnt: $(findmnt -rn -o TARGET --mountpoint "$mnt" | wc -l)"

echo "================ 8. what systemd says of the mounts a service requires ================"
run systemctl show "$svc" -p RequiresMountsFor --value
echo "--- the same requirement, set by a drop-in (the way NasBuster ties Docker to its pool)"
printf '[Unit]\nDescription=NasBuster probe: tied to the pool by a drop-in\n\n[Service]\nType=simple\nExecStart=/usr/bin/sleep infinity\n' >"$etc/$lim"
mkdir -p "$etc/$lim.d"
printf '[Unit]\nRequiresMountsFor=%s\n' "$mnt" >"$etc/$lim.d/cwnsb-probe.conf"
systemctl daemon-reload
run systemctl show "$lim" -p RequiresMountsFor --value
run systemctl show "$lim" -p LoadState -p ActiveState -p UnitFileState
echo "--- two paths, one under the other and with a trailing slash: how systemd prints them"
printf '[Unit]\nRequiresMountsFor=%s/sub/ /var/lib/cwnsb-probe-other\n' "$mnt" >"$etc/$lim.d/cwnsb-probe.conf"
systemctl daemon-reload
run systemctl show "$lim" -p RequiresMountsFor --value
echo "--- the drop-in removed: no requirement left"
rm -f "$etc/$lim.d/cwnsb-probe.conf"
systemctl daemon-reload
run systemctl show "$lim" -p RequiresMountsFor --value
echo "--- a unit systemd does not know"
run systemctl show cwnsb-no-such.service -p RequiresMountsFor --value
run systemctl show cwnsb-no-such.service -p Result --value
run systemctl show cwnsb-no-such.service -p LoadState --value

echo "================ 9. the start limit: Debian's docker.service allows 3 starts a minute ================"
# The limit counts every start, the ones that succeed too. systemd keeps the
# count with the loaded unit: a unit nothing refers to is unloaded once
# stopped, and its count is lost. Docker is enabled (multi-user.target and
# docker.socket refer to it), so its count stays.
limited() { # WITH_INSTALL
  printf '[Unit]\nDescription=NasBuster probe: a service with a start limit\nStartLimitBurst=3\nStartLimitIntervalSec=60\n\n[Service]\nType=simple\nExecStart=/usr/bin/sleep infinity\n%b' "$1" >"$etc/$lim"
  systemctl daemon-reload
}
starts() {
  for i in 1 2 3 4; do
    echo "--- start $i"
    run systemctl start "$lim"
    states "$lim"
    run systemctl show "$lim" -p Result --value
    systemctl stop "$lim"
  done
}
echo "--- a unit nothing refers to: unloaded once stopped, the limit never bites"
limited ''
run systemctl show "$lim" -p StartLimitBurst -p StartLimitIntervalUSec
starts
echo "--- the same unit, enabled: the fourth start of the minute is refused"
limited '\n[Install]\nWantedBy=multi-user.target\n'
run systemctl enable "$lim"
starts
echo "--- once refused: the next start, then after reset-failed"
run systemctl start "$lim"
states "$lim"
run systemctl reset-failed "$lim"
run systemctl start "$lim"
states "$lim"
systemctl disable --now "$lim" >/dev/null 2>&1

echo "================ 10. tied by a folder of the pool, or by a path that only looks like one ================"
# An admin may tie a service to the pool by one of its folders. Does it stop
# with the pool's mount, and how does systemd print the path? The pool lacks a
# disk since section 3: it is mounted by hand, as in section 4.
tied() { # PATH
  printf '[Unit]\nDescription=NasBuster probe: tied by %s\n\n[Service]\nType=simple\nExecStart=/usr/bin/sleep infinity\n' "$1" >"$etc/$lim"
  mkdir -p "$etc/$lim.d"
  printf '[Unit]\nRequiresMountsFor=%s\n' "$1" >"$etc/$lim.d/cwnsb-probe.conf"
  systemctl daemon-reload
  systemctl reset-failed "$lim" >/dev/null 2>&1
  mount -t btrfs -o noatime,compress=zstd:1,degraded "/dev/disk/by-uuid/$uuid" "$mnt"
  sleep 1
  run systemctl show "$lim" -p RequiresMountsFor --value
  run systemctl show "$lim" -p Requires --value
  run systemctl start "$lim"
  states "$unit" "$lim"
  echo "--- the pool's mount is stopped"
  run systemctl stop "$unit"
  states "$unit" "$lim"
  systemctl stop "$lim" >/dev/null 2>&1
  umount "$mnt" 2>/dev/null
}
echo "--- a folder of the pool"
tied "$mnt/sub"
echo "--- a path outside the pool that starts with the same letters"
tied "${mnt}2/sub"
echo "--- a path that is not normalized"
tied "$mnt/../cwnsbprobesvc2"
rm -f "$etc/$lim.d/cwnsb-probe.conf"

echo "================ 11. stopping a unit that failed ================"
echo "--- a service that failed by itself"
printf '[Unit]\nDescription=NasBuster probe: fails by itself\n\n[Service]\nType=notify\nExecStart=/bin/false\n\n[Install]\nWantedBy=multi-user.target\n' >"$etc/$bad"
systemctl daemon-reload
systemctl reset-failed "$bad" >/dev/null 2>&1
run systemctl enable "$bad"
run systemctl start "$bad"
states "$bad"
run systemctl show "$bad" -p Result --value
run systemctl stop "$bad"
states "$bad"
run systemctl show "$bad" -p Result --value
echo "--- a service whose start the limit refused"
limited '\n[Install]\nWantedBy=multi-user.target\n'
systemctl reset-failed "$lim" >/dev/null 2>&1
run systemctl enable "$lim"
for i in 1 2 3; do systemctl start "$lim"; systemctl stop "$lim"; done
run systemctl start "$lim"
states "$lim"
run systemctl show "$lim" -p Result --value
run systemctl stop "$lim"
states "$lim"
run systemctl show "$lim" -p Result --value
echo "--- a minute later the count is gone: does a start that works clear the result?"
sleep 61
run systemctl start "$lim"
states "$lim"
run systemctl show "$lim" -p Result --value
systemctl disable --now "$lim" >/dev/null 2>&1

echo "================ 12. a mount unit whose device is not there (a parity pool whose array does not run) ================"
# The product's unit names its filesystem by UUID. No such device: how long
# does systemd wait, what does it answer, and in what state is the unit left?
printf '[Unit]\nDescription=NasBuster probe pool without its device\nDefaultDependencies=no\nAfter=local-fs-pre.target\nConflicts=umount.target\nBefore=umount.target\n\n[Mount]\nWhat=/dev/disk/by-uuid/0f0f0f0f-1111-2222-3333-444444444444\nWhere=/mnt/cwnsbprobenodev\nType=btrfs\nOptions=noatime,compress=zstd:1,nofail\n\n[Install]\nWantedBy=multi-user.target\n' >"$etc/$nodev"
systemctl daemon-reload
run systemctl show "$nodev" -p BindsTo -p After
from=$(date +%s)
run systemctl start "$nodev"
echo "waited $(( $(date +%s) - from )) s"
states "$nodev"
run systemctl show "$nodev" -p Result --value
echo "mounts on /mnt/cwnsbprobenodev: $(findmnt -rn -o TARGET --mountpoint /mnt/cwnsbprobenodev | wc -l)"

echo "================ 13. the journal of a transient unit started again under the same name ================"
# The helper's jobs keep their unit name from one run to the next
# (cwnsb-job-update-refresh…). What does the journal give for the unit, and
# for one run of it? What does systemd say of a unit it has forgotten?
job=cwnsb-job-probejournal
systemctl stop "$job.service" >/dev/null 2>&1; systemctl reset-failed "$job.service" >/dev/null 2>&1
systemd-run --unit="$job" --no-block -p Type=oneshot -p RemainAfterExit=yes /bin/sh -c 'echo "E: first run: signature refused"; exit 100' >/dev/null 2>&1
sleep 2
run systemctl show "$job.service" -p LoadState,ActiveState,Result,ExecMainStatus,InvocationID
systemctl stop "$job.service"; systemctl reset-failed "$job.service"
systemd-run --unit="$job" --no-block -p Type=oneshot -p RemainAfterExit=yes /bin/sh -c 'echo "E: second run: could not connect"; exit 100' >/dev/null 2>&1
sleep 2
run systemctl show "$job.service" -p LoadState,ActiveState,Result,ExecMainStatus,InvocationID
inv=$(systemctl show "$job.service" -p InvocationID --value)
echo "--- by unit: every run"
run journalctl -u "$job.service" -n 40 --no-pager -o cat
echo "--- by invocation: the unit's own output only"
run journalctl "_SYSTEMD_INVOCATION_ID=$inv" -n 40 --no-pager -o cat
echo "--- by invocation, with what systemd says of that run"
run journalctl "_SYSTEMD_INVOCATION_ID=$inv" + "INVOCATION_ID=$inv" -n 40 --no-pager -o cat
echo "--- an invocation the journal does not know"
run journalctl _SYSTEMD_INVOCATION_ID=00000000000000000000000000000000 + INVOCATION_ID=00000000000000000000000000000000 -n 40 --no-pager -o cat
echo "--- once stopped and forgotten"
systemctl stop "$job.service"; systemctl reset-failed "$job.service" >/dev/null 2>&1
run systemctl show "$job.service" -p LoadState,ActiveState,Result,ExecMainStatus,InvocationID
exit 0
