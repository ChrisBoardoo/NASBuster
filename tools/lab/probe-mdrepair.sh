#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — capture what md and mdadm really answer around a parity
# repair, on lab loops (the demo's fake mdadm copies these outputs, ADR-0032):
# a repair asked during a repair or a rebuild, the sync_min / sync_max window,
# --add and --re-add of members in every state, --stop of a mounted or unknown
# array, a forced assembly without enough members.
# Lab only; cleans up after itself.
#   wsl -d cwnsb-lab -u root -- bash /mnt/h/Work/repos/NASBuster/tools/lab/probe-mdrepair.sh
set -uo pipefail
[ "$(hostname)" = "cwnsb-lab" ] && [ "$(id -u)" -eq 0 ] || { echo "lab only" >&2; exit 1; }
export COLUMNS=512 LINES=50

dir=/var/lib/cwnsb-lab/probe-mdrepair
mnt=/mnt/cwnsb-probe-mdrepair
md=/dev/md/cwnsb-probemd
mkdir -p "$dir" "$mnt"
# Globals: the EXIT trap reads them after every function has returned.
loops=()
cleanup() {
  umount "$mnt" 2>/dev/null
  mdadm --stop "$md" 2>/dev/null
  # Whatever array still holds one of our loops, under any name.
  for l in "${loops[@]}"; do
    for holder in /sys/class/block/"$(basename "$l")p1"/holders/*; do
      [ -e "$holder" ] && mdadm --stop "/dev/$(basename "$holder")" 2>/dev/null
    done
  done
  for l in "${loops[@]}"; do
    mdadm --zero-superblock "${l}p1" 2>/dev/null
    losetup -d "$l" 2>/dev/null
  done
  rm -rf "$dir" "$mnt"
}
trap cleanup EXIT

run() { echo "\$ $*"; "$@"; echo "[exit $?]"; }
# newloop NAME: attaches a 512 MiB image and sets $LOOP. Not "$(newloop …)":
# a command substitution is a subshell, and loops+= would be lost for cleanup.
newloop() {
  truncate -s 512M "$dir/$1.img"
  LOOP=$(losetup --find --show --partscan "$dir/$1.img")
  loops+=("$LOOP")
}
part() { sgdisk -n 1:0:-100M -t 1:fd00 -c 1:cwnsb-probe "$1" >/dev/null && udevadm settle; }
# kern: the kernel name of the array now (it changes across stop and assemble).
kern() { basename "$(readlink -f "$md")"; }
sys() { echo "/sys/block/$(kern)/md"; }
show() {
  local s; s=$(sys)
  echo "sync_action=$(cat "$s/sync_action") sync_min=$(cat "$s/sync_min") sync_max=$(cat "$s/sync_max") sync_completed=$(cat "$s/sync_completed") mismatch_cnt=$(cat "$s/mismatch_cnt")"
  grep -A3 "^$(kern) " /proc/mdstat
}
# slow: both limits, or md keeps the higher minimum that fast() left (first
# run of this probe: every "halfway" case had in fact finished).
slow() { echo 100 >"$(sys)/sync_speed_min"; echo 1000 >"$(sys)/sync_speed_max"; }
fast() { echo 500000 >"$(sys)/sync_speed_max"; echo 500000 >"$(sys)/sync_speed_min"; }
# quiet: wait (bounded) until md does nothing.
quiet() {
  fast
  for _ in $(seq 1 120); do
    [ "$(cat "$(sys)/sync_action")" = idle ] && return 0
    sleep 1
  done
  echo "!! still $(cat "$(sys)/sync_action") after 120 s"
}
# write VALUE ATTR: echo into a sysfs attribute, showing the kernel's answer.
write() { echo "\$ echo $1 > md/$2"; echo "$1" >"$(sys)/$2"; echo "[exit $?]"; }

echo "mdadm: $(mdadm --version 2>&1)   kernel: $(uname -r)"
newloop a; a=$LOOP; newloop b; b=$LOOP; newloop c; c=$LOOP; newloop d; d=$LOOP
part "$a"; part "$b"; part "$c"; part "$d"

echo "================ A. RAID5, a repair asked during a repair ================"
run mdadm --create "$md" --run --quiet --level=5 --raid-devices=3 --metadata=1.2 --bitmap=internal --homehost=any "${a}p1" "${b}p1" "${c}p1"
udevadm settle
quiet
uuid=$(mdadm --detail "$md" | awk '/UUID/ {print $3}')
echo "array uuid: $uuid"
show
slow
run mdadm --action=repair "$md"
sleep 2
show
echo "--- a second repair while the first runs ---"
run mdadm --action=repair "$md"
echo "--- a check while the repair runs ---"
run mdadm --action=check "$md"

echo "================ B. sync_min and sync_max ================"
echo "--- stopped halfway (echo idle) ---"
sleep 4
write idle sync_action
sleep 1
show
echo "--- started again without touching sync_min: where does it start? ---"
run mdadm --action=repair "$md"
sleep 2
show
echo "--- to its end: what is sync_min afterwards? ---"
quiet
show
echo "--- values the kernel takes for sync_min ---"
write 204800 sync_min
show
write 12345 sync_min
echo "sync_min=$(cat "$(sys)/sync_min")"
write abc sync_min
write -5 sync_min
write max sync_min
write 0 sync_min
write max sync_max
show
echo "--- sync_min written while a repair runs ---"
slow
run mdadm --action=repair "$md"
sleep 2
write 0 sync_min
write 204800 sync_min
write idle sync_action
sleep 1
write 0 sync_min
show

echo "================ C. a repair asked during a rebuild ================"
run mdadm --manage "$md" --fail "${c}p1"
run mdadm --manage "$md" --remove "${c}p1"
show
echo "--- a repair on a degraded array ---"
run mdadm --action=repair "$md"
slow
run mdadm --manage "$md" --add "${d}p1"
sleep 2
show
echo "--- a repair while it rebuilds ---"
run mdadm --action=repair "$md"

echo "================ D. --add and --re-add in every state ================"
echo "--- --add of a member already active ---"
run mdadm --manage "$md" --add "${a}p1"
echo "--- --add of a second disk while one rebuilds (the old member) ---"
run mdadm --manage "$md" --add "${c}p1"
show
run mdadm --manage "$md" --remove "${c}p1"
echo "--- --re-add of the old member while another rebuilds in its place ---"
run mdadm --manage "$md" --re-add "${c}p1"
show
mdadm --manage "$md" --remove "${c}p1" 2>/dev/null
quiet
show
echo "--- --re-add of the old member once the array is full again ---"
run mdadm --manage "$md" --re-add "${c}p1"
run mdadm --examine "${c}p1"
echo "--- --add of a device that does not exist ---"
run mdadm --manage "$md" --add /dev/cwnsb-nosuch1

echo "================ E. --stop ================"
mkfs.btrfs -q -f -L cwnsb-probe "$md"
mount -o noatime "$md" "$mnt"
echo "--- a mounted array ---"
run mdadm --stop "$md"
umount "$mnt"
echo "--- an unknown array ---"
run mdadm --stop /dev/md/cwnsb-nosuch
run mdadm --stop /dev/md99
echo "--- an array that rebuilds ---"
run mdadm --manage "$md" --fail "${d}p1"
run mdadm --manage "$md" --remove "${d}p1"
# Without its superblock, --add cannot catch up from the bitmap ("re-added",
# done at once): a full rebuild, slow enough to be stopped halfway.
mdadm --zero-superblock "${d}p1"
slow
run mdadm --manage "$md" --add "${d}p1"
sleep 3
show
run mdadm --stop "$md"
cat /proc/mdstat
echo "--- examine after the stop: the member that was rebuilding ---"
mdadm --examine "${a}p1" "${d}p1" | grep -E "^/dev|Events|Device Role|Array State|Recovery"

echo "================ F. forced assembly ================"
echo "--- not enough members (1 of 3) ---"
run mdadm --assemble --force --uuid="$uuid" "$md" "${a}p1"
cat /proc/mdstat
for holder in /sys/class/block/"$(basename "$a")p1"/holders/*; do
  [ -e "$holder" ] && run mdadm --stop "/dev/$(basename "$holder")"
done
echo "--- a wrong uuid ---"
run mdadm --assemble --force --uuid=00000000:00000000:00000000:00000000 "$md" "${a}p1" "${b}p1" "${d}p1"
echo "--- all three, one of them half rebuilt ---"
run mdadm --assemble --force --uuid="$uuid" "$md" "${a}p1" "${b}p1" "${d}p1"
udevadm settle
sleep 2
show
echo "--- assembled again while it runs ---"
run mdadm --assemble --force --uuid="$uuid" "$md" "${a}p1" "${b}p1" "${d}p1"
echo "--- another form of --assemble on a running array ---"
run mdadm --assemble --run "$md"
quiet
show
exit 0
