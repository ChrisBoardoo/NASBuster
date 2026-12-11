# SPDX-License-Identifier: AGPL-3.0-or-later
# CrossWax NasBuster — test the Debian package on a FRESH Debian 13 (WSL2),
# like a brand-new Raspberry Pi OS would see it. The distro is disposable:
# created, used, then unregistered (pass -Keep to inspect it afterwards).
#
#   .\scripts\build.ps1 -Arch amd64 -Package
#   .\tools\lab\pkgtest.ps1
#
# With -Update: updates from the interface (ADR-0041), end to end, instead of
# the installation checks. Two packages are made from the amd64 binaries, 9.9.1
# and 9.9.2, and the distro installs the first from a throwaway repository,
# then updates to the second through the API (updatetest-inside.sh).
#
#   .\scripts\build.ps1 -Arch amd64
#   .\tools\lab\pkgtest.ps1 -Update
[CmdletBinding()]
param([switch]$Keep, [switch]$Update)
$ErrorActionPreference = 'Stop'
$name = 'cwnsb-pkgtest'
$tar = Join-Path $env:TEMP 'cwnsb-pkgtest-rootfs.tar'
$dest = Join-Path $env:LOCALAPPDATA $name
$inside = 'pkgtest-inside.sh'

if ($Update) {
    $inside = 'updatetest-inside.sh'
    $root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
    $out = Join-Path $root 'dist\updatetest'
    foreach ($b in 'nasbusterd', 'nbhelper') {
        if (-not (Test-Path "$root\bin\linux-amd64\$b")) { throw 'build first: .\scripts\build.ps1 -Arch amd64' }
    }
    New-Item -ItemType Directory -Force $out, "$root\bin\pkg" | Out-Null
    Copy-Item "$root\bin\linux-amd64\nasbusterd", "$root\bin\linux-amd64\nbhelper" "$root\bin\pkg\" -Force # nfpm paths are fixed
    # Release notes of versions that do not exist: the real file has no section for them.
    [IO.File]::WriteAllText("$out\NEWS", "## 9.9.2`n`n- Lab release: seen from the interface before the update.`n`n## 9.9.1`n`n- Lab base.`n")
    $conf = [IO.File]::ReadAllText("$root\packaging\nfpm.yaml")
    if (-not $conf.Contains('./packaging/NEWS')) { throw 'packaging/nfpm.yaml no longer ships ./packaging/NEWS' }
    [IO.File]::WriteAllText("$out\nfpm.yaml", $conf.Replace('./packaging/NEWS', './dist/updatetest/NEWS'))
    Push-Location $root
    try {
        $env:CWNSB_ARCH = 'amd64'
        foreach ($v in '9.9.1', '9.9.2') {
            $env:CWNSB_VERSION = $v
            go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.47.0 package -f dist/updatetest/nfpm.yaml -p deb -t dist/updatetest/
            if ($LASTEXITCODE -ne 0) { throw 'nfpm failed' }
        }
    } finally {
        Remove-Item Env:CWNSB_ARCH, Env:CWNSB_VERSION -ErrorAction SilentlyContinue
        Pop-Location
    }
}

if (((wsl -l -q) -replace "`0", '') -contains $name) { wsl --unregister $name | Out-Null }
docker create --name cwnsb-pkgtest-rootfs debian:trixie-slim | Out-Null
docker export cwnsb-pkgtest-rootfs -o $tar
docker rm cwnsb-pkgtest-rootfs | Out-Null
New-Item -ItemType Directory -Force $dest | Out-Null
wsl --import $name $dest $tar --version 2 | Out-Null
Remove-Item $tar

# The container image has no init system; a real Raspberry Pi OS boots systemd.
wsl -d $name -u root -- apt-get update -qq
wsl -d $name -u root -- apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus
# systemd as PID 1, own hostname (the in-distro script checks it). Copied from
# a file: piping text from PowerShell into wsl is not reliable.
wsl -d $name -u root -- cp /mnt/h/Work/repos/NASBuster/tools/lab/pkgtest-wsl.conf /etc/wsl.conf
wsl --terminate $name
try {
    wsl -d $name -- bash "/mnt/h/Work/repos/NASBuster/tools/lab/$inside"
    $code = $LASTEXITCODE
} finally {
    if (-not $Keep) { wsl --unregister $name | Out-Null }
}
exit $code
