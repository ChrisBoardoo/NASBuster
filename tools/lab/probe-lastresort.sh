#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — what Debian does at boot with a parity array that lacks
# a member (seen on the Pi 5 on 2026-12-09, R24): udev's incremental assembly
# leaves it inactive and arms mdadm-last-resort@<md>.timer, which runs it 30 s
# later. Captures the timer's states (while waiting, once fired, and when the
# run fails for lack of members), /dev/md and the md-uuid link meanwhile.
# Lab only; cleans up after itself.
#   wsl -d cwnsb-lab -u root -- bash /mnt/h/Work/repos/NASBuster/tools/lab/probe-lastresort.sh
set -uo pipefail
[ "$(hostname)" = "cwnsb-lab" ] && [ "$(id -u)" -eq 0 ] || { echo "lab only" >&2; exit 1; }
export COLUMNS=512 LINES=50

dir=/var/lib/cwnsb-lab/probe-lastresort
md=/dev/md/cwnsb-probelr
mkdir -p "$dir"
# Globals: the EXIT trap reads them after every function has returned.
loops=()
cleanup() {
  for t in $(systemctl list-units --all --plain --no-legend 'mdadm-last-resort@*' | awk '{print $1}'); do
    systemctl stop "$t" 2>/dev/null
  done
  for l in "${loops[@]}"; do
    for holder in /sys/class/block/"$(basename "$l")p1"/holders/*; do
      [ -e "$holder" ] && mdadm --stop "/dev/$(basename "$holder")" 2>/dev/null
    done
  done
  for l in "${loops[@]}"; do
    mdadm --zero-superblock "${l}p1" 2>/dev/null
    losetup -d "$l" 2>/dev/null
  done
  rm -rf "$dir"
}
trap cleanup EXIT

# newloop NAME: attaches a 512 MiB image and sets $LOOP. Not "$(newloop …)":
# a command substitution is a subshell, and loops+= would be lost for cleanup.
newloop() {
  truncate -s 512M "$dir/$1.img"
  LOOP=$(losetup --find --show --partscan "$dir/$1.img")
  loops+=("$LOOP")
}
part() { sgdisk -n 1:0:-100M -t 1:fd00 -c 1:cwnsb-probe "$1" >/dev/null && udevadm settle; }
# replug PART...: what udev does when a disk appears at boot (incremental assembly).
replug() {
  for p in "$@"; do udevadm trigger --action=add "/sys/class/block/$(basename "$p")"; done
  udevadm settle
}
state() {
  echo "-- $1 ($(date +%T))"
  grep -A1 '^md' /proc/mdstat | grep -v '^--' || echo "(no array)"
  echo "/dev/md: $(ls /dev/md 2>/dev/null | tr '\n' ' ')"
  echo "md-uuid links: $(ls /dev/disk/by-id 2>/dev/null | grep -c '^md-uuid-')"
  for u in $(systemctl list-units --all --plain --no-legend 'mdadm-last-resort@*' | awk '{print $1}'); do
    echo "$u: $(systemctl show -p ActiveState,SubState,Result --value "$u" | tr '\n' ' ')"
  done
  systemctl list-timers --all --no-legend 'mdadm-last-resort@*'
}

main() {
  systemctl cat 'mdadm-last-resort@.timer' 2>/dev/null | grep -vE '^#|^$'
  systemctl cat 'mdadm-last-resort@.service' 2>/dev/null | grep -vE '^#|^$'
  newloop a; a=$LOOP; newloop b; b=$LOOP; newloop c; c=$LOOP
  part "$a"; part "$b"; part "$c"
  mdadm --create "$md" --run --level=5 --raid-devices=3 --metadata=1.2 --bitmap=internal \
    --name=cwnsb-probelr "${a}p1" "${b}p1" "${c}p1" >/dev/null 2>&1
  mdadm --wait "$md" 2>/dev/null
  uuid=$(mdadm --detail --export "$md" | sed -n 's/^MD_UUID=//p')
  echo "array uuid $uuid"

  echo "== 1. one member missing at boot (2 of 3: enough to run degraded)"
  mdadm --stop "$md" >/dev/null
  losetup -d "$c"
  replug "${a}p1" "${b}p1"
  state "after the incremental assembly"
  sleep 35
  state "35 s later"

  # Seen on 2026-12-09: the timer stopped here is NOT armed again by a second
  # add event (inactive dead throughout); only a fresh device unit arms it.
  echo "== 2. one member only, after the timer was stopped by hand: armed again?"
  for k in $(ls /sys/class/block/"$(basename "$a")p1"/holders/); do mdadm --stop "/dev/$k" >/dev/null; done
  for t in $(systemctl list-units --all --plain --no-legend 'mdadm-last-resort@*' | awk '{print $1}'); do systemctl stop "$t"; done
  replug "${a}p1"
  state "after the incremental assembly"
  sleep 35
  state "35 s later"
  for u in $(systemctl list-units --all --plain --no-legend 'mdadm-last-resort@*.service' | awk '{print $1}'); do
    journalctl -u "$u" --no-pager -o cat | tail -3
  done
}
main </dev/null
exit 0
