#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — updates from the interface (ADR-0041), end to end, with
# the real apt and dpkg of a FRESH Debian 13 (run as root inside the disposable
# cwnsb-pkgtest distro, see pkgtest.ps1 -Update).
#
# A throwaway repository, signed with a key made here and served over HTTP on
# this machine, holds NasBuster 9.9.1 (the same binaries as 9.9.2) and a few
# fake packages. NasBuster is installed from it, then everything goes through
# the API, as the page does:
#   - a new version is published: seen with its release notes, the packages
#     waiting, and the one a full upgrade would have to remove something for;
#   - NasBuster updates itself (the daemon and the helper are replaced);
#   - the system's packages are updated, never with a removal;
#   - refusals: another task running, an installation that was cut;
#   - a search that fails: signature refused, source that does not answer.
# Not here: the restart of the NAS (a WSL distro does not reboot like a Pi).
set -uo pipefail
export COLUMNS=512 LINES=50 # procps: "screen size is bogus" under wsl.exe
[ "$(hostname)" = "cwnsb-pkgtest" ] && [ "$(id -u)" -eq 0 ] || { echo "pkgtest distro only" >&2; exit 1; }

SRC=/mnt/h/Work/repos/NASBuster
DEBS=$SRC/dist/updatetest
REPO=/srv/updrepo
KEYRING=/etc/apt/keyrings/updtest.asc
BASE=https://127.0.0.1/api/v1
OLD=9.9.1
NEW=9.9.2
work=$(mktemp -d)
jar=$work/cookies
fails=0

pass() { printf '  PASS %s\n' "$1"; }
fail() { printf '  FAIL %s\n' "$1"; fails=$((fails + 1)); }
check() { if eval "$2" >/dev/null 2>&1; then pass "$1"; else fail "$1"; fi; }
csrf() { awk '$6 == "cwnsb_csrf" { print $7 }' "$jar" 2>/dev/null; }

# req METHOD PATH [JSON] -> prints "STATUS BODY"
req() {
	local method=$1 path=$2 body=${3:-}
	local args=(-sk -o "$work/body" -w '%{http_code}' -b "$jar" -c "$jar" -X "$method" -H "X-CSRF-Token: $(csrf)")
	if [ -n "$body" ]; then args+=(-H 'Content-Type: application/json' --data "$body"); fi
	: >"$work/body"
	printf '%s %s' "$(curl "${args[@]}" "$BASE$path")" "$(cat "$work/body")"
}
# expect DESCRIPTION ANSWER STATUS TEXT
expect() {
	case "$2" in
	"$3 "*"$4"*) pass "$1" ;;
	*) fail "$1 (got: $(printf '%s' "$2" | head -c 400))" ;;
	esac
}
# What the page reads. Empty while the daemon restarts.
view() { curl -sk -m 200 -b "$jar" "$BASE/system/update" 2>/dev/null; }
field() { view | jq -r "$1" 2>/dev/null; }
# wait_for DESCRIPTION JQ-EXPRESSION [SECONDS]: until the expression says true
wait_for() {
	local what=$1 expr=$2 max=${3:-150} i
	for ((i = 0; i < max; i++)); do
		[ "$(field "$expr")" = true ] && { pass "$what"; return 0; }
		sleep 1
	done
	fail "$what (last answer: $(view | head -c 700))"
	return 1
}
is() { # is DESCRIPTION JQ-EXPRESSION WANTED
	local got
	got=$(field "$2")
	if [ "$got" = "$3" ]; then pass "$1"; else fail "$1 (got: $got)"; fi
}
installed() { dpkg-query -W -f='${Version}' "$1" 2>/dev/null; }

mkpkg() { # name version [conflicts] [hang]: a fake package; "hang" = a postinst that can be made to wait
	local name=$1 ver=$2 conf=${3:-} hang=${4:-} d=$work/build/$1-$2
	mkdir -p "$d/DEBIAN"
	{
		echo "Package: $name"
		echo "Version: $ver"
		echo "Architecture: all"
		echo "Maintainer: lab <lab@example.invalid>"
		[ -n "$conf" ] && echo "Conflicts: $conf"
		echo "Description: lab package $name"
	} >"$d/DEBIAN/control"
	if [ -n "$hang" ]; then
		printf '#!/bin/sh\n[ -e /run/labslow-hang ] && sleep 600\nexit 0\n' >"$d/DEBIAN/postinst"
		chmod 0755 "$d/DEBIAN/postinst"
	fi
	dpkg-deb -Zxz --build "$d" "$REPO/pool/${name}_${ver}_all.deb" >/dev/null
}

publish() { # [gnupg home]: rebuild the indexes and sign them
	(cd "$REPO" && apt-ftparchive packages pool >dists/stable/main/binary-amd64/Packages)
	gzip -kf "$REPO/dists/stable/main/binary-amd64/Packages"
	apt-ftparchive -o APT::FTPArchive::Release::Origin="Lab" -o APT::FTPArchive::Release::Label="Lab" \
		-o APT::FTPArchive::Release::Suite=stable -o APT::FTPArchive::Release::Codename=stable \
		-o APT::FTPArchive::Release::Components=main -o APT::FTPArchive::Release::Architectures="amd64" \
		release "$REPO/dists/stable" >"$work/Release"
	mv "$work/Release" "$REPO/dists/stable/Release"
	rm -f "$REPO/dists/stable/InRelease"
	GNUPGHOME=${1:-$work/gnupg} gpg --batch --yes --clearsign -o "$REPO/dists/stable/InRelease" "$REPO/dists/stable/Release"
}

serve() { # the repository over HTTP; returns once it answers
	systemd-run --quiet --unit=updtest-http --collect python3 -m http.server 8765 --bind 127.0.0.1 --directory "$REPO"
	local i
	for ((i = 0; i < 30; i++)); do
		curl -sf -o /dev/null http://127.0.0.1:8765/dists/stable/InRelease && return 0
		sleep 0.5
	done
	echo "the repository does not answer on 127.0.0.1:8765" >&2
	return 1
}

search() { # ask for a search, as the button does
	expect "search for updates accepted" "$(req POST /system/update/check)" 202 '"started":true'
}

main() {
	for v in "$OLD" "$NEW"; do
		[ -f "$DEBS/nasbuster_${v}_amd64.deb" ] || { echo "missing $DEBS/nasbuster_${v}_amd64.deb: run pkgtest.ps1 -Update" >&2; exit 1; }
	done

	echo "== A throwaway signed repository, served over HTTP"
	[ "$(cat /proc/1/comm)" = "systemd" ] && pass "systemd is PID 1 (like a real Pi)" || fail "systemd is PID 1 (like a real Pi)"
	rm -f /usr/sbin/policy-rc.d # Docker-exported images forbid service starts; real systems do not
	# They also tell dpkg to leave out /usr/share/doc (all but copyright), where
	# the package puts its release notes; a real Raspberry Pi OS has no such rule.
	rm -f /etc/dpkg/dpkg.cfg.d/docker
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq
	apt-get install -y -qq curl jq gnupg apt-utils python3 procps >/dev/null
	mkdir -p "$REPO/pool" "$REPO/dists/stable/main/binary-amd64" "$work/build" /etc/apt/keyrings
	mkdir -m 0700 "$work/gnupg" "$work/other"
	GNUPGHOME=$work/gnupg gpg --batch --quiet --passphrase '' --quick-gen-key "lab <lab@example.invalid>" ed25519 sign 1d
	GNUPGHOME=$work/other gpg --batch --quiet --passphrase '' --quick-gen-key "other <other@example.invalid>" ed25519 sign 1d
	GNUPGHOME=$work/gnupg gpg --armor --export >"$KEYRING"
	cp "$DEBS/nasbuster_${OLD}_amd64.deb" "$REPO/pool/"
	mkpkg labdummy 1.0
	mkpkg labkept 1.0
	mkpkg labvictim 1.0
	mkpkg labslow 1.0 "" hang
	publish
	serve
	cat >/etc/apt/sources.list.d/updtest.sources <<EOF
Types: deb
URIs: http://127.0.0.1:8765
Suites: stable
Components: main
Signed-By: $KEYRING
EOF
	apt-get update -qq
	apt-get install -y -qq nasbuster labdummy labkept labvictim labslow 2>&1 | tail -3
	check "NasBuster $OLD installed from the repository" "[ \"\$(installed nasbuster)\" = $OLD ]"
	# From here on, apt only knows the throwaway repository: what the daemon
	# reads no longer depends on what Debian published today.
	mkdir -p /root/sources-aside
	mv /etc/apt/sources.list.d/debian.sources /root/sources-aside/ 2>/dev/null
	[ -s /etc/apt/sources.list ] && mv /etc/apt/sources.list /root/sources-aside/
	apt-get update -qq
	# The daemon started with its package, and may already have read apt with
	# Debian's lists (the packages Debian published since the image was made).
	# Its first reading after a start is forced: restart it, and only take a
	# reading made from here on.
	since=$(date +%s)
	systemctl restart nasbusterd
	for ((i = 0; i < 60; i++)); do
		curl -sk -m 5 -o /dev/null "$BASE/bootstrap" && break
		sleep 0.5
	done
	check "nasbusterd active" "systemctl is-active --quiet nasbusterd"
	# Nothing below means anything without the package: stop here, not after
	# every wait has run out.
	[ "$fails" -eq 0 ] || { echo "setup failed"; exit 1; }
	sleep 2

	echo "== First admin, first reading"
	req GET /bootstrap >/dev/null
	code=$(cat /var/lib/cwnsb/setup-code)
	expect "first admin created" "$(req POST /setup/admin "{\"setupCode\":\"$code\",\"username\":\"admin\",\"password\":\"lab-password-123\",\"language\":\"en\"}")" 201 '"username":"admin"'
	wait_for "the daemon read apt by itself" ".readAt >= $since and .readError == \"\""
	is "installed version shown" .installed "$OLD"
	is "nothing new yet" .available false
	is "no package waiting" '.changes | length' 0
	is "no restart advised" .reboot.advised false

	echo "== A new version is published"
	cp "$DEBS/nasbuster_${NEW}_amd64.deb" "$REPO/pool/"
	mkpkg labdummy 2.0
	mkpkg labkept 2.0 labvictim
	publish
	is "not seen before a search" .available false
	search
	wait_for "new version seen after the search" ".available and .candidate == \"$NEW\" and (.checking | not)"
	is "the search left no error" .checkError ""
	is "packages waiting, NasBuster among them" '[.changes[].name] | join(",")' "labdummy,nasbuster"
	is "versions of a waiting package" '.changes[] | select(.name == "labdummy") | .from + ">" + .to' "1.0>2.0"
	is "the package a removal would be needed for is kept back" '.keptBack | join(",")' "labkept"
	is "the package that removal would take is named" '.blocking | join(",")' "labvictim"
	wait_for "release notes fetched from the new package" '.notes.state == "done"'
	is "notes of the new version only" '(.notes.text | contains("Lab release")) and (.notes.text | contains("Lab base") | not)' true
	check "nothing left of the downloaded package" "! find / -xdev -name 'nasbuster_${NEW}_*.deb' -not -path '$REPO/*' -not -path '/var/cache/apt/*' 2>/dev/null | grep -q ."

	echo "== Refused while another task runs"
	systemd-run --quiet --unit=cwnsb-job-app-labtest --service-type=oneshot --no-block sleep 60
	sleep 1
	expect "update refused, the task named" "$(req POST /system/update '{"action":"nasbuster"}')" 409 '"jobs":["app-labtest"]'
	expect "refused as busy" "$(req POST /system/update '{"action":"nasbuster"}')" 409 'system.busy'
	systemctl stop cwnsb-job-app-labtest.service 2>/dev/null
	expect "unknown action refused" "$(req POST /system/update '{"action":"dist-upgrade"}')" 400 'validation.action'
	check "nothing was installed by a refusal" "[ \"\$(installed nasbuster)\" = $OLD ]"

	echo "== NasBuster updates itself"
	pid_before=$(systemctl show -p MainPID --value nasbusterd)
	expect "update accepted" "$(req POST /system/update '{"action":"nasbuster"}')" 202 '"started":true'
	wait_for "update ended, seen with the same session" '.pending == null and .last != null and .last.action == "nasbuster"' 240
	is "it ended well" .last.ok true
	is "from and to recorded" '.last.from + ">" + .last.to' "$OLD>$NEW"
	is "installed version shown" .installed "$NEW"
	is "nothing new any more" .available false
	check "dpkg has $NEW" "[ \"\$(installed nasbuster)\" = $NEW ]"
	check "the daemon was restarted by the package" "[ \"\$(systemctl show -p MainPID --value nasbusterd)\" != \"$pid_before\" ] && systemctl is-active --quiet nasbusterd"
	check "no process runs a replaced binary" "! ls -l /proc/[0-9]*/exe 2>/dev/null | grep -E 'nasbusterd|nbhelper' | grep -q deleted"
	check "only NasBuster was updated" "[ \"\$(installed labdummy)\" = 1.0 ]"
	check "the update ran in its own unit" "[ \"\$(systemctl show -p Result --value cwnsb-job-update.service)\" = success ]"
	expect "recorded in the activity log" "$(req GET '/audit?limit=50')" 200 '"system.update"'
	expect "a second update has nothing to do" "$(req POST /system/update '{"action":"nasbuster"}')" 409 'system.update_nothing'

	echo "== The system's packages"
	expect "update accepted" "$(req POST /system/update '{"action":"system"}')" 202 '"started":true'
	wait_for "update ended" '.pending == null and .last.action == "system"' 240
	is "it ended well" .last.ok true
	check "the waiting package is installed" "[ \"\$(installed labdummy)\" = 2.0 ]"
	check "the kept-back package was left alone" "[ \"\$(installed labkept)\" = 1.0 ]"
	check "nothing was removed" "[ \"\$(installed labvictim)\" = 1.0 ]"
	is "no package waiting any more" '.changes | length' 0
	is "the kept-back package is still told" '.keptBack | join(",")' "labkept"

	echo "== A search that fails"
	publish "$work/other" # signed by a key apt was never given
	search
	wait_for "signature refused, and said so" '.checkError == "signature" and (.checking | not)'
	is "apt's own lines are kept" '.checkLog | length > 0' true
	is "the lists of the last good search still serve" .installed "$NEW"
	publish
	search
	wait_for "good signature again: no error left" '.checkError == "" and (.checking | not)'
	systemctl stop updtest-http.service
	search
	wait_for "source that does not answer, and said so" '.checkError == "unreachable" and (.checking | not)'
	serve
	search
	wait_for "source back: no error left" '.checkError == "" and (.checking | not)'

	echo "== Nothing an update would cut starts during one"
	mkpkg labslow 2.0 "" hang
	publish
	search
	wait_for "the slow package seen" 'any(.changes[]; .name == "labslow") and (.checking | not)'
	touch /run/labslow-hang
	expect "update accepted" "$(req POST /system/update '{"action":"system"}')" 202 '"started":true'
	for _ in $(seq 60); do pgrep -f 'labslow.postinst' >/dev/null && break; sleep 1; done
	# A oneshot unit at work is "activating": is-active says no until it ends.
	check "the update is held in its unit" "[ \"\$(systemctl show -p ActiveState --value cwnsb-job-update.service)\" = activating ]"
	# R33: what the package's postinst would cut is refused, in the helper.
	expect "no user created during an update" "$(req POST /users '{"name":"labupd","password":"lab-password-123"}')" 409 'system.updating'
	check "the user does not exist" "! id labupd"
	expect "no rename during an update" "$(req PUT /system/identity '{"hostname":"labupd","timezone":"Etc/UTC"}')" 409 'system.updating'
	check "the name is unchanged" "[ \"\$(hostnamectl --static 2>/dev/null || hostname)\" != labupd ]"
	rm -f /run/labslow-hang
	pkill -f 'sleep 600'
	wait_for "update ended" '.pending == null and .last.action == "system"' 240
	is "it ended well" .last.ok true
	check "the slow package is installed" "[ \"\$(installed labslow)\" = 2.0 ]"
	expect "a user can be created again" "$(req POST /users '{"name":"labupd","password":"lab-password-123"}')" 201 ''
	check "the user exists" "id labupd"

	echo "== An installation that was cut"
	mkpkg labslow 3.0 "" hang
	publish
	apt-get update -qq
	touch /run/labslow-hang
	apt-get install -y -q labslow >/dev/null 2>&1 &
	for _ in $(seq 40); do pgrep -f 'labslow.postinst' >/dev/null && break; sleep 1; done
	# apt at work in a terminal: a restart would leave its packages half installed.
	expect "no restart while apt works in a terminal" "$(req POST /system/reboot '{"confirm":"restart"}')" 409 '"dpkg":true'
	pkill -9 -x apt-get
	pkill -9 -x dpkg
	pkill -9 -f 'labslow.postinst'
	pkill -9 -f 'sleep 600'
	wait 2>/dev/null
	rm -f /run/labslow-hang
	check "dpkg left a package half installed" "dpkg --audit | grep -q labslow"
	search
	wait_for "the cut installation is seen" '.interrupted and (.checking | not)'
	expect "no update before it is finished" "$(req POST /system/update '{"action":"system"}')" 409 'system.update_interrupted'
	expect "finishing it accepted" "$(req POST /system/update '{"action":"configure"}')" 202 '"started":true'
	wait_for "finished" '.pending == null and .last.action == "configure"' 240
	is "it ended well" .last.ok true
	is "no interrupted installation any more" .interrupted false
	check "dpkg has nothing left to finish" "[ -z \"\$(dpkg --audit)\" ]"
	check "the cut package is installed" "[ \"\$(installed labslow)\" = 3.0 ]"
	expect "nothing left to finish" "$(req POST /system/update '{"action":"configure"}')" 409 'system.update_nothing'

	echo "== Restart"
	expect "a restart is not started without its confirmation" "$(req POST /system/reboot '{"confirm":"yes"}')" 400 'validation.confirm'
	check "nasbusterd still active" "systemctl is-active --quiet nasbusterd"

	systemctl stop updtest-http.service 2>/dev/null
	rm -rf "$work"
	echo
	if [ "$fails" -eq 0 ]; then echo "UPDATES OK"; else echo "$fails FAILED"; exit 1; fi
}

main "$@" </dev/null
exit 0
