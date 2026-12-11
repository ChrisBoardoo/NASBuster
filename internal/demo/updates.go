// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/crosswax/nasbuster/internal/sysexec"
	"github.com/crosswax/nasbuster/internal/updates"
)

// simUpdates emulates apt, dpkg and the installed kernels for the updates
// made from the interface (ADR-0041). Every output follows the real tools
// (tools/lab/probe-apt.sh, internal/updates/testdata/apt.txtar). Guarded by
// appsSim.mu: its jobs are the transient units of that simulation.
type simUpdates struct {
	installed string // NasBuster's version
	// repo is what the repositories hold; lists, what apt knows of them: the
	// repo as it was at the last `apt-get update` that worked.
	repo, lists simRepo
	have        map[string]string // system package -> installed version, once upgraded here
	// interrupted: dpkg left a package half configured (a power cut during
	// an installation).
	interrupted bool
	// failNext: the next `apt-get update` reaches no source.
	failNext bool
	// lockNext: the next installation finds dpkg's lock held for its whole
	// wait. removalNext: NasBuster's next version needs a package removed
	// (samba-ad-dc, which it conflicts with): its own installation refuses,
	// and "update the system" keeps it back, as apt does.
	lockNext, removalNext bool
	running               string   // the kernel that runs
	kernels               []string // the kernels in /lib/modules
}

type simRepo struct {
	version  string // NasBuster's
	news     string // its release notes (/usr/share/doc/nasbuster/NEWS)
	packages []simPackage
	// camera: the libcamera transition seen on the test Pi 5 (2026-12-10):
	// three packages a plain upgrade keeps back, because the full one would
	// remove libcamera0.7.
	camera bool
}

type simPackage struct {
	name, from, to string // from "": not installed yet
	kernel         string // the kernel release it installs, if any
}

const (
	simRefreshTime       = 4 * time.Second
	simDownloadTime      = 3 * time.Second
	simUpdateTime        = 12 * time.Second
	simSystemUpdateTime  = 20 * time.Second
	simConfigureTime     = 5 * time.Second
	simKernel            = "6.12.47"
	simNewKernel         = "6.12.62"
	simOriginPi          = "Raspberry Pi Foundation:stable" // as on the test Pi 5
	simOriginNasBuster   = "NasBuster:stable"               // the repository's Label (tools/apt/build-repo.sh)
	simRepoURL           = "https://chrisboardoo.github.io/NASBuster"
	simHalfPackage       = "raspi-firmware"
	simHalfVersion       = "1:1.20250915-1"
	simInterruptedLine   = "E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem."
	simAptReading        = "Reading package lists...\nBuilding dependency tree...\nReading state information...\n"
	simNotFullyInstalled = "1 not fully installed or removed.\n"
)

// dpkg --audit, word for word (dpkg 1.22.22).
const (
	simAuditHalf = "The following packages are only half configured, probably due to problems\n" +
		"configuring them the first time.  The configuration should be retried using\n" +
		"dpkg --configure <package> or the configure menu option in dselect:\n" +
		" raspi-firmware       Raspberry Pi family GPU firmware and bootloaders\n\n"
	simAuditBusy = "Another process has locked the database for writing, and might currently be\n" +
		"modifying it, some of the following problems might just be due to that.\n\n"
)

// simNews is the NEWS file of the version the demo publishes. One line per
// entry, as in the real file (packaging/NEWS): the page wraps it.
const simNews = `## 0.1.2

- Updates from the interface: Settings, Updates shows the new version of NasBuster and its release notes, and the system packages waiting. One button installs them; no package is ever removed from there.
- A restart is advised when a newer kernel is installed, with a button.
- Samba never serves the SD card in the place of a pool that is not mounted.

## 0.1.1

- Logs kept 90 days.
- Repair cards: result of a reassembly, services left stopped.
`

// The libcamera transition, as `apt-get -s full-upgrade` printed it on the
// test Pi 5.
var (
	simCameraKept = []string{"libcamera-ipa", "librpicam-app1", "rpicam-apps-core"}
	simCameraInst = []string{
		"Inst libcamera0.8 (0.8.0+rpt20261104-1 Raspberry Pi Foundation:stable [arm64]) []",
		"Inst rpicam-apps-core [1.14.0-1] (1.15.0-1 Raspberry Pi Foundation:stable [arm64]) []",
		"Inst librpicam-app1 [1.14.0-1] (1.15.0-1 Raspberry Pi Foundation:stable [arm64]) []",
		"Remv libcamera0.7 [0.7.2+rpt20261009-1] [libcamera-ipa:arm64 ]",
		"Inst libcamera-ipa [0.7.2+rpt20261009-1] (0.8.0+rpt20261104-1 Raspberry Pi Foundation:stable [arm64])",
	}
	simCameraConf = []string{
		"Conf libcamera0.8 (0.8.0+rpt20261104-1 Raspberry Pi Foundation:stable [arm64])",
		"Conf rpicam-apps-core (1.15.0-1 Raspberry Pi Foundation:stable [arm64])",
		"Conf librpicam-app1 (1.15.0-1 Raspberry Pi Foundation:stable [arm64])",
		"Conf libcamera-ipa (0.8.0+rpt20261104-1 Raspberry Pi Foundation:stable [arm64])",
	}
)

var simRefreshLog = []string{
	"Hit:1 http://deb.debian.org/debian trixie InRelease",
	"Hit:2 http://deb.debian.org/debian trixie-updates InRelease",
	"Hit:3 http://deb.debian.org/debian-security trixie-security InRelease",
	"Hit:4 http://archive.raspberrypi.com/debian trixie InRelease",
	"Get:5 " + simRepoURL + " stable InRelease [2312 B]",
	"Reading package lists...",
}

// A source that does not answer: the lines of the probe, with this
// repository's address. With --error-on=any they are errors and apt exits
// 100; without, warnings and apt exits 0.
func simRefreshFailure(prefix string) []string {
	return []string{
		"Ign:5 " + simRepoURL + " stable InRelease",
		"Err:5 " + simRepoURL + " stable InRelease",
		"  Could not connect to chrisboardoo.github.io:443 (185.199.108.153). - connect (111: Connection refused)",
		"Reading package lists...",
		prefix + ": Failed to fetch " + simRepoURL + "/dists/stable/InRelease  Could not connect to chrisboardoo.github.io:443 (185.199.108.153). - connect (111: Connection refused)",
		prefix + ": Some index files failed to download. They have been ignored, or old ones used instead.",
	}
}

func newSimUpdates() simUpdates {
	return simUpdates{installed: "0.1.1", repo: simRepo{version: "0.1.1"}, lists: simRepo{version: "0.1.1"},
		have: map[string]string{}, running: simKernel + "+rpt-rpi-v8",
		kernels: []string{simKernel + "+rpt-rpi-2712", simKernel + "+rpt-rpi-v8"}}
}

// PublishUpdate puts a new version of NasBuster, a kernel and the libcamera
// transition in the emulated repositories. apt learns of them at its next
// `apt-get update`, as on a real system.
func (s *System) PublishUpdate() {
	a := s.apps
	a.mu.Lock()
	defer a.mu.Unlock()
	kernelVersion := "1:" + simNewKernel + "-1+rpt1"
	a.upd.repo = simRepo{version: "0.1.2", news: simNews, camera: true, packages: []simPackage{
		{name: "linux-image-" + simNewKernel + "+rpt-rpi-2712", to: kernelVersion, kernel: simNewKernel + "+rpt-rpi-2712"},
		{name: "linux-image-" + simNewKernel + "+rpt-rpi-v8", to: kernelVersion, kernel: simNewKernel + "+rpt-rpi-v8"},
		{name: "linux-image-rpi-2712", from: "1:" + simKernel + "-1+rpt1", to: kernelVersion},
		{name: "linux-image-rpi-v8", from: "1:" + simKernel + "-1+rpt1", to: kernelVersion},
		{name: simHalfPackage, from: simHalfVersion, to: "1:1.20251118-1"},
	}}
}

// updateFault applies the faults that name no disk: "newupdate" (see
// PublishUpdate), "cutupdate" (dpkg was cut during an installation),
// "failcheck" (the next search for updates reaches no source), "lockupdate"
// (the next installation finds dpkg's lock held) and "removeupdate"
// (NasBuster's next installation needs a removal).
func (s *System) updateFault(kind string) bool {
	if kind == "newupdate" {
		s.PublishUpdate()
		return true
	}
	s.apps.mu.Lock()
	defer s.apps.mu.Unlock()
	u := &s.apps.upd
	switch kind {
	case "cutupdate":
		u.interrupted = true
	case "failcheck":
		u.failNext = true
	case "lockupdate":
		u.lockNext = true
	case "removeupdate":
		u.removalNext = true
	default:
		return false
	}
	return true
}

// What apt says when dpkg's lock stays held (DPkg::Lock::Timeout=600, cut
// short here), and when an installation needs a removal under --no-remove:
// the probe's lines (internal/updates/testdata/apt.txtar).
var simLockedLog = []string{
	"Waiting for cache lock: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 920 (apt-get)...",
	"E: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?",
}

func simRemovalLog(others int) []string {
	return append(strings.Split(strings.TrimSpace(simAptReading), "\n"),
		"The following packages will be REMOVED:", "  samba-ad-dc",
		"The following packages will be upgraded:", "  "+updates.Package,
		fmt.Sprintf("1 upgraded, 0 newly installed, 1 to remove and %d not upgraded.", others),
		"E: Packages need to be removed but remove is disabled.")
}

// addFiles shows the kernel that runs and the installed ones.
func (a *appsSim) addFiles(file func(name, content string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	file("proc/sys/kernel/osrelease", a.upd.running+"\n")
	for _, k := range a.upd.kernels {
		file("lib/modules/"+k+"/modules.dep", "")
	}
}

// pending lists what `apt-get upgrade --with-new-pkgs` would install, by
// name: NasBuster too, when a newer version is in the lists.
func (u *simUpdates) pending() []simPackage {
	var out []simPackage
	if u.lists.version != u.installed {
		out = append(out, simPackage{name: updates.Package, from: u.installed, to: u.lists.version})
	}
	for _, p := range u.lists.packages {
		if u.have[p.name] != p.to {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func simOrigin(name string) string {
	if name == updates.Package {
		return simOriginNasBuster
	}
	return simOriginPi
}

// simulation is the output of `apt-get -s upgrade --with-new-pkgs`, or of
// `apt-get -s dist-upgrade` (full), which alone takes the packages kept back
// and removes what stands in their way.
func (u *simUpdates) simulation(full bool) string {
	var removed, fresh, kept, upgraded, inst, conf []string
	for _, p := range u.pending() {
		v := "(" + p.to + " " + simOrigin(p.name) + " [arm64])"
		if p.from == "" {
			fresh = append(fresh, p.name)
			inst = append(inst, "Inst "+p.name+" "+v)
		} else {
			upgraded = append(upgraded, p.name)
			inst = append(inst, "Inst "+p.name+" ["+p.from+"] "+v)
		}
		conf = append(conf, "Conf "+p.name+" "+v)
	}
	switch {
	case u.lists.camera && full:
		removed, fresh = append(removed, "libcamera0.7"), append(fresh, "libcamera0.8")
		upgraded = append(upgraded, simCameraKept...)
		inst, conf = append(inst, simCameraInst...), append(conf, simCameraConf...)
	case u.lists.camera:
		kept = simCameraKept
	}
	var b strings.Builder
	b.WriteString(simAptReading + "Calculating upgrade...\n")
	list := func(title string, names []string) {
		if len(names) > 0 {
			names = slices.Clone(names)
			sort.Strings(names)
			b.WriteString(title + "\n  " + strings.Join(names, " ") + "\n")
		}
	}
	list("The following packages will be REMOVED:", removed)
	list("The following NEW packages will be installed:", fresh)
	list("The following packages have been kept back:", kept)
	list("The following packages will be upgraded:", upgraded)
	fmt.Fprintf(&b, "%d upgraded, %d newly installed, %d to remove and %d not upgraded.\n", len(upgraded), len(fresh), len(removed), len(kept))
	if u.interrupted {
		b.WriteString(simNotFullyInstalled)
		conf = append(conf, "Conf "+simHalfPackage+" ("+simHalfVersion+" "+simOriginPi+" [arm64])")
	}
	for _, l := range append(inst, conf...) {
		b.WriteString(l + "\n")
	}
	return b.String()
}

// aptCache answers `apt-cache policy <package>`: nothing at all, and exit 0,
// for a package apt does not know.
func (a *appsSim) aptCache(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if len(args) != 2 || args[0] != "policy" {
		return fail("unsupported apt-cache call")
	}
	if args[1] != updates.Package {
		return sysexec.Result{}, nil
	}
	u := &a.upd
	var b strings.Builder
	fmt.Fprintf(&b, "%s:\n  Installed: %s\n  Candidate: %s\n  Version table:\n", updates.Package, u.installed, u.lists.version)
	if u.lists.version != u.installed {
		fmt.Fprintf(&b, "     %s 500\n        500 %s stable/main arm64 Packages\n", u.lists.version, simRepoURL)
		fmt.Fprintf(&b, " *** %s 100\n        100 /var/lib/dpkg/status\n", u.installed)
	} else {
		fmt.Fprintf(&b, " *** %s 500\n        500 %s stable/main arm64 Packages\n        100 /var/lib/dpkg/status\n", u.installed, simRepoURL)
	}
	return sysexec.Result{Stdout: []byte(b.String())}, nil
}

// aptAtWork tells whether a unit of this simulation runs apt or dpkg.
func (a *appsSim) aptAtWork() bool {
	for _, job := range []string{"cwnsb-job-update.service", "cwnsb-job-engine.service"} {
		if j, ok := a.jobs[job]; ok && !j.ended {
			return true
		}
	}
	return false
}

// dpkg answers `dpkg --audit`, which exits 0 whatever it finds.
func (a *appsSim) dpkg(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if len(args) != 1 || args[0] != "--audit" {
		return fail("unsupported dpkg call")
	}
	switch {
	case a.aptAtWork():
		return sysexec.Result{Stdout: []byte(simAuditBusy + simAuditHalf)}, nil
	case a.upd.interrupted:
		return sysexec.Result{Stdout: []byte(simAuditHalf)}, nil
	}
	return sysexec.Result{}, nil
}

// dpkgDeb answers `dpkg-deb -x <package> <folder>`: of the downloaded
// package, the demo keeps the release notes only.
func (a *appsSim) dpkgDeb(args []string) (sysexec.Result, error) {
	if len(args) != 3 || args[0] != "-x" {
		return fail("unsupported dpkg-deb call")
	}
	news, err := a.sys.Files.ReadFile(args[1])
	if err != nil {
		return sysexec.Result{ExitCode: 2, Stderr: []byte("dpkg-deb: error: failed to read archive '" + args[1] + "': No such file or directory\n")}, nil
	}
	dir := path.Join(args[2], "usr/share/doc", updates.Package)
	if err := a.sys.Files.MkdirAll(dir, 0o755); err != nil {
		return fail(err.Error())
	}
	if err := a.sys.Files.WriteFile(path.Join(dir, "NEWS"), news, 0o644); err != nil {
		return fail(err.Error())
	}
	return done, nil
}

// rm answers `rm -rf --one-file-system -- <folder>`, the only form the
// helper uses.
func (a *appsSim) rm(args []string) (sysexec.Result, error) {
	if len(args) != 4 || args[0] != "-rf" || args[1] != "--one-file-system" || args[2] != "--" || !path.IsAbs(args[3]) {
		return fail("unsupported rm call")
	}
	a.sys.Files.RemoveAll(args[3])
	return done, nil
}

// failedJob is a unit whose command exits with 100, as apt does.
func failedJob(now time.Time, length time.Duration, log ...string) *simJob {
	return &simJob{started: now, length: length, failed: true, log: log}
}

// updateJob builds the unit of one of the helper's update commands (called
// with the simulation's lock held). false: not one of them.
func (a *appsSim) updateJob(cmd []string, workDir string, now time.Time) (*simJob, bool) {
	u := &a.upd
	apt := cmd[0] == "/usr/bin/apt-get" && len(cmd) > 1
	switch {
	case apt && cmd[1] == "update":
		if !u.failNext {
			return &simJob{started: now, length: simRefreshTime, log: simRefreshLog, done: func() { u.lists = u.repo }}, true
		}
		u.failNext = false
		if !slices.Contains(cmd, "--error-on=any") {
			// apt only warns, and exits 0: the lists stay as they were.
			return &simJob{started: now, length: simRefreshTime, log: simRefreshFailure("W")}, true
		}
		return failedJob(now, simRefreshTime, simRefreshFailure("E")...), true

	case apt && cmd[1] == "download" && len(cmd) == 3:
		name, version, _ := strings.Cut(cmd[2], "=")
		if name != updates.Package || version != u.lists.version || workDir == "" {
			return failedJob(now, time.Second, "E: Version '"+version+"' for '"+name+"' was not found"), true
		}
		deb, news := path.Join(workDir, name+"_"+version+"_arm64.deb"), u.lists.news
		return &simJob{started: now, length: simDownloadTime,
			log:  []string{"Get:1 " + simRepoURL + " stable/main arm64 " + name + " arm64 " + version + " [9412 kB]", "Fetched 9412 kB in 2s (4706 kB/s)"},
			done: func() { _ = a.sys.Files.WriteFile(deb, []byte(news), 0o644) }}, true

	case apt && cmd[1] == "install" && slices.Contains(cmd, "--only-upgrade") && cmd[len(cmd)-1] == updates.Package:
		if u.interrupted {
			return failedJob(now, time.Second, simInterruptedLine), true
		}
		from, to := u.installed, u.lists.version
		others := len(u.pending())
		if u.lockNext {
			u.lockNext = false
			return failedJob(now, 3*time.Second, simLockedLog...), true
		}
		if u.removalNext && from != to {
			u.removalNext = false
			return failedJob(now, 2*time.Second, simRemovalLog(others-1)...), true
		}
		if from == to {
			return &simJob{started: now, length: 2 * time.Second, log: append(strings.Split(strings.TrimSpace(simAptReading), "\n"),
				updates.Package+" is already the newest version ("+from+").",
				fmt.Sprintf("0 upgraded, 0 newly installed, 0 to remove and %d not upgraded.", others))}, true
		}
		log := append(strings.Split(strings.TrimSpace(simAptReading), "\n"),
			"The following packages will be upgraded:", "  "+updates.Package,
			fmt.Sprintf("1 upgraded, 0 newly installed, 0 to remove and %d not upgraded.", others-1),
			"Need to get 9412 kB of archives.",
			"Get:1 "+simRepoURL+" stable/main arm64 "+updates.Package+" arm64 "+to+" [9412 kB]",
			"Fetched 9412 kB in 2s (4706 kB/s)",
			"(Reading database ... 71234 files and directories currently installed.)",
			"Preparing to unpack .../"+updates.Package+"_"+to+"_arm64.deb ...",
			"Unpacking "+updates.Package+" ("+to+") over ("+from+") ...",
			"Setting up "+updates.Package+" ("+to+") ...")
		return &simJob{started: now, length: simUpdateTime, log: log, done: func() { u.installed = to }}, true

	case apt && cmd[1] == "upgrade" && slices.Contains(cmd, "--with-new-pkgs"):
		if u.interrupted {
			return failedJob(now, time.Second, simInterruptedLine), true
		}
		if u.lockNext {
			u.lockNext = false
			return failedJob(now, 3*time.Second, simLockedLog...), true
		}
		pkgs := u.pending()
		if u.removalNext {
			// Kept back: a plain upgrade never removes.
			pkgs = slices.DeleteFunc(pkgs, func(p simPackage) bool { return p.name == updates.Package })
		}
		log := append(strings.Split(strings.TrimSpace(simAptReading), "\n"), "Calculating upgrade...")
		if len(pkgs) == 0 {
			kept := 0
			if u.lists.camera {
				kept = len(simCameraKept)
			}
			log = append(log, fmt.Sprintf("0 upgraded, 0 newly installed, 0 to remove and %d not upgraded.", kept))
			return &simJob{started: now, length: 2 * time.Second, log: log}, true
		}
		log = append(log, "(Reading database ... 71234 files and directories currently installed.)")
		for _, p := range pkgs {
			log = append(log, "Preparing to unpack .../"+p.name+"_"+strings.ReplaceAll(p.to, ":", "%3a")+"_arm64.deb ...")
			if p.from == "" {
				log = append(log, "Unpacking "+p.name+" ("+p.to+") ...")
			} else {
				log = append(log, "Unpacking "+p.name+" ("+p.to+") over ("+p.from+") ...")
			}
		}
		for _, p := range pkgs {
			log = append(log, "Setting up "+p.name+" ("+p.to+") ...")
		}
		return &simJob{started: now, length: simSystemUpdateTime, log: log, done: func() {
			for _, p := range pkgs {
				if p.name == updates.Package {
					u.installed = p.to
					continue
				}
				u.have[p.name] = p.to
				if p.kernel != "" && !slices.Contains(u.kernels, p.kernel) {
					u.kernels = append(u.kernels, p.kernel)
				}
			}
		}}, true

	case cmd[0] == "/usr/bin/dpkg" && len(cmd) >= 3 && cmd[1] == "--configure" && cmd[2] == "-a":
		if !u.interrupted {
			return &simJob{started: now, length: time.Second}, true // nothing to do: no output, exit 0
		}
		return &simJob{started: now, length: simConfigureTime, log: []string{"Setting up " + simHalfPackage + " (" + simHalfVersion + ") ..."},
			done: func() { u.interrupted = false }}, true
	}
	return nil, false
}

// reboot is `systemctl --no-block reboot`: the transient units are gone, and
// the newest kernel of the running flavour runs. The demo itself keeps
// running, with the same boot id: no shutdown is recorded.
func (a *appsSim) reboot() {
	a.jobs = map[string]*simJob{}
	if newest, ok := updates.NewerKernel(a.upd.running, a.upd.kernels); ok {
		a.upd.running = newest
	}
}
