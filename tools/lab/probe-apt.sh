#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — what apt really answers, before the helper parses it
# (ADR-0041, updates from the UI). Runs ONLY in a throwaway debian:trixie
# container: it rewrites the apt sources and kills dpkg on purpose.
#
#   MSYS_NO_PATHCONV=1 docker run --rm -v "H:/Work/repos/NASBuster:/src:ro" \
#     debian:trixie bash /src/tools/lab/probe-apt.sh
#
# Fake packages "nbprobe" (1.0, 1.1 with a new dependency and NEWS.md),
# "nbold" (conflicts with nbnew 1.1: kept back by upgrade --with-new-pkgs),
# "nbslow" (a postinst that sleeps: lock held, dpkg killed), in a local
# repository signed with a key made here and thrown away with the container.
set -u
[ -f /.dockerenv ] || { echo "throwaway container only" >&2; exit 1; }
export DEBIAN_FRONTEND=noninteractive LC_ALL=C

W=/work
REPO=$W/repo
KEYRING=/usr/share/keyrings/nbprobe.asc

section() { printf '\n### %s\n' "$*"; }
run() { # show a command, its output and its exit code
	echo "\$ $*"
	"$@" 2>&1
	echo "[exit $?]"
}

mkpkg() { # name version [depends] [conflicts] [postinst-sleep]
	local name=$1 ver=$2 dep=${3:-} conf=${4:-} slow=${5:-} d=$W/build/$1-$2
	mkdir -p "$d/DEBIAN" "$d/usr/share/doc/$name"
	{
		echo "Package: $name"
		echo "Version: $ver"
		echo "Architecture: all"
		echo "Maintainer: probe <probe@example.invalid>"
		[ -n "$dep" ] && echo "Depends: $dep"
		[ -n "$conf" ] && echo "Conflicts: $conf"
		echo "Description: probe package $name"
	} >"$d/DEBIAN/control"
	printf '## %s\n\n- notes of %s %s\n' "$ver" "$name" "$ver" >"$d/usr/share/doc/$name/NEWS.md"
	if [ -n "$slow" ]; then
		printf '#!/bin/sh\nsleep %s\nexit 0\n' "$slow" >"$d/DEBIAN/postinst"
		chmod 0755 "$d/DEBIAN/postinst"
	fi
	dpkg-deb -Zxz --build "$d" "$REPO/pool/${name}_${ver}_all.deb" >/dev/null
}

publish() { # rebuild the indexes and sign them
	(cd "$REPO" && apt-ftparchive packages pool >dists/stable/main/binary-all/Packages)
	gzip -kf "$REPO/dists/stable/main/binary-all/Packages"
	apt-ftparchive -o APT::FTPArchive::Release::Suite=stable -o APT::FTPArchive::Release::Codename=stable \
		-o APT::FTPArchive::Release::Components=main -o APT::FTPArchive::Release::Architectures="all arm64 amd64" \
		release "$REPO/dists/stable" >"$REPO/dists/stable/Release"
	rm -f "$REPO/dists/stable/InRelease"
	gpg --batch --yes --clearsign -o "$REPO/dists/stable/InRelease" "$REPO/dists/stable/Release"
}

main() {
	section "tools"
	apt-get update -qq >/dev/null 2>&1
	apt-get install -y -qq gnupg apt-utils procps >/dev/null 2>&1
	apt-get --version | head -1
	dpkg --version | head -1

	mkdir -p "$REPO/pool" "$REPO/dists/stable/main/binary-all" "$W/build"
	export GNUPGHOME=$W/gnupg
	mkdir -m 0700 "$GNUPGHOME"
	gpg --batch --quiet --passphrase '' --quick-gen-key "nbprobe <probe@example.invalid>" ed25519 sign 1d
	gpg --armor --export >"$KEYRING"

	mkpkg nbprobe 1.0
	mkpkg nbold 1.0
	mkpkg nbnew 1.0
	mkpkg nbslow 1.0
	publish
	rm -f /etc/apt/sources.list.d/*
	cat >/etc/apt/sources.list.d/nbprobe.sources <<EOF
Types: deb
URIs: file://$REPO
Suites: stable
Components: main
Signed-By: $KEYRING
EOF

	section "1. apt-get update, repository fine"
	run apt-get update
	run apt-get install -y -q nbprobe nbold nbnew nbslow

	section "2. new versions published: nbprobe 1.1 (new dependency nbdep), nbnew 1.1 (conflicts with nbold)"
	mkpkg nbdep 1.0
	mkpkg nbprobe 1.1 nbdep
	mkpkg nbnew 1.1 "" nbold
	publish
	run apt-get update
	section "2a. apt list --upgradable"
	run apt list --upgradable
	section "2b. simulation: upgrade --with-new-pkgs"
	run apt-get -s upgrade --with-new-pkgs
	section "2c. simulation: install --only-upgrade nbprobe"
	run apt-get -s install --only-upgrade nbprobe
	section "2d. simulation: plain upgrade (new dependency held back?)"
	run apt-get -s upgrade
	section "2e. candidate and installed"
	run apt-cache policy nbprobe
	run dpkg-query -W -f='${Version}\n' nbprobe
	section "2g. what holds nbnew back: a removal (dist-upgrade), and --no-remove"
	run apt-get -s dist-upgrade
	run apt-get -s install --only-upgrade nbnew
	run apt-get -s install --only-upgrade --no-remove nbnew
	run apt-get -s install --only-upgrade --no-remove nbprobe
	section "2f. policy of a package not installed, and of one apt does not know"
	run apt-cache policy nbdep
	run apt-cache policy nbnothere

	section "3. notes from the new package, before installing it"
	mkdir -p "$W/dl" && cd "$W/dl" || exit 1
	run apt-get download nbprobe=1.1
	ls -l
	run dpkg-deb -x nbprobe_1.1_all.deb x
	run cat x/usr/share/doc/nbprobe/NEWS.md
	run apt-get download nbprobe=9.9
	cd / || exit 1
	section "3b. the helper has no working directory: env -C"
	mkdir -p "$W/dl2"
	run env -C "$W/dl2" apt-get download nbprobe=1.1
	ls -l "$W/dl2"

	section "4. a source that does not answer, next to a good one"
	cat >/etc/apt/sources.list.d/dead.sources <<EOF
Types: deb
URIs: http://127.0.0.1:9/debian
Suites: stable
Components: main
Signed-By: $KEYRING
EOF
	run apt-get update
	run apt-get update --error-on=any
	rm -f /etc/apt/sources.list.d/dead.sources

	section "5. a tampered index (signature no longer matches)"
	cp "$REPO/dists/stable/InRelease" "$W/InRelease.good"
	sed -i 's/^Suite: stable/Suite: stab1e/' "$REPO/dists/stable/InRelease"
	run apt-get update
	cp "$W/InRelease.good" "$REPO/dists/stable/InRelease"
	section "5b. signed by another key"
	mkdir -m 0700 "$W/other"
	GNUPGHOME=$W/other gpg --batch --quiet --passphrase '' --quick-gen-key "other <o@example.invalid>" ed25519 sign 1d
	GNUPGHOME=$W/other gpg --batch --yes --clearsign -o "$REPO/dists/stable/InRelease" "$REPO/dists/stable/Release"
	run apt-get update
	run apt-get update --error-on=any
	cp "$W/InRelease.good" "$REPO/dists/stable/InRelease"
	run apt-get update -q

	section "6. the lock held by another apt (nbslow 1.1, postinst sleeps 20 s)"
	mkpkg nbslow 1.1 "" "" 20
	publish
	apt-get update -qq
	apt-get install -y -q nbslow >"$W/slow.log" 2>&1 &
	sleep 4
	run apt-get -o DPkg::Lock::Timeout=2 -y install --only-upgrade nbprobe
	run apt-get -s upgrade --with-new-pkgs
	run apt-get update --error-on=any
	wait

	section "7. dpkg killed in a postinst (power cut), then what apt says"
	mkpkg nbslow 1.2 "" "" 30
	publish
	apt-get update -qq
	apt-get install -y -q nbslow >"$W/slow2.log" 2>&1 &
	sleep 6
	ps -eo pid,args | grep "[n]bslow.postinst\|[d]pkg \|[a]pt-get"
	pkill -9 -x apt-get
	pkill -9 -x dpkg
	pkill -9 -f "nbslow.postinst"
	pkill -9 -x sleep
	sleep 1
	run dpkg --audit
	run dpkg-query -W -f='${Status} ${Version}\n' nbslow
	run apt-get -s upgrade --with-new-pkgs
	run apt-get -y install --only-upgrade nbprobe
	section "7b. dpkg --configure -a"
	run dpkg --configure -a
	run dpkg --audit

	section "8. the real upgrade, as the helper would run it"
	run apt-get -y -q -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold upgrade --with-new-pkgs
	run dpkg-query -W -f='${Package} ${Version}\n' nbprobe nbdep nbold nbnew nbslow
	run apt-get -s upgrade --with-new-pkgs
	exit 0
}

main </dev/null
exit 0
