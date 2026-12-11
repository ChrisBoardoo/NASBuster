// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
	"github.com/crosswax/nasbuster/internal/updates"
)

// Updates from the interface (ADR-0041). Three rules shape this file:
//
//   - The package's postinst stops this helper and restarts the daemon: an
//     installation run from here would be killed half way. It runs in a
//     transient unit, like every long operation (ADR-0026).
//   - The helper has no network (RestrictAddressFamilies= in its unit), and
//     that stays so: `apt-get update` and `apt-get download` run in units of
//     their own too. The helper only reads what they left.
//   - Every command is fixed here. The caller picks one of three actions by
//     its name; no package name, option or path ever comes from it.
//
// What apt and dpkg answer was read from the real tools first
// (tools/lab/probe-apt.sh): `apt-get update` exits 0 on a refused signature
// unless --error-on=any is given, `dpkg --audit` exits 0 whatever it finds,
// and `install --only-upgrade -y` removes a conflicting package unless
// --no-remove forbids it.

const (
	aptGetBin = "/usr/bin/apt-get"
	dpkgBin   = "/usr/bin/dpkg"
	// updateNotesDir receives the downloaded package, for its release notes
	// only: emptied before and after.
	updateNotesDir = initramfsStateDir + "/update-notes"
	// newsFile holds the release notes inside the package.
	newsFile = "/usr/share/doc/" + updates.Package + "/NEWS"
	// Read through o.FS, the system's root: no leading slash.
	modulesDir    = "lib/modules"
	osReleaseFile = "proc/sys/kernel/osrelease"
	// aptRead bounds one read of apt's cache (a simulation takes a few
	// seconds on a Pi).
	aptRead = 2 * time.Minute
)

// installOptions are given to every installation: answer yes, never remove a
// package, wait up to 10 minutes for another package tool, and keep the
// configuration files the administrator changed (as OMV does). Never
// --allow-unauthenticated, --allow-downgrades or --force-yes.
var installOptions = []string{"-y", "--no-remove", "-o", "DPkg::Lock::Timeout=600",
	"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}

// installEnv: no question is ever asked on a terminal nobody watches.
var installEnv = []string{"DEBIAN_FRONTEND=noninteractive", "APT_LISTCHANGES_FRONTEND=none"}

// updateCommand is the whole command of an action, nil for an unknown one.
func updateCommand(action string) []string {
	switch action {
	case updates.ActionNasBuster:
		return slices.Concat([]string{aptGetBin, "install", "--only-upgrade"}, installOptions, []string{updates.Package})
	case updates.ActionSystem:
		return slices.Concat([]string{aptGetBin, "upgrade", "--with-new-pkgs"}, installOptions)
	case updates.ActionConfigure:
		return []string{dpkgBin, "--configure", "-a", "--force-confdef", "--force-confold"}
	}
	return nil
}

// UpdateStatus answers OpUpdateStatus: what apt would do, from its local
// lists. Nothing is downloaded or installed to know it.
type UpdateStatus struct {
	Installed string           `json:"installed"` // NasBuster's version, "" if apt does not know the package
	Candidate string           `json:"candidate"` // the version apt would install
	Changes   []updates.Change `json:"changes"`   // what "update the system" would install
	KeptBack  []string         `json:"keptBack"`  // upgradable, but only by removing a package
	Blocking  []string         `json:"blocking"`  // the packages a full upgrade would remove for them
	// Interrupted: dpkg left packages half installed and nothing is at work
	// on them (a power cut during an update).
	Interrupted bool `json:"interrupted"`
	// Busy: another package tool holds dpkg's database right now.
	Busy    bool          `json:"busy"`
	Reboot  RebootAdvice  `json:"reboot"`
	Refresh UpdateRefresh `json:"refresh"`
	Job     apps.Job      `json:"job"` // the update itself
}

// RebootAdvice: a kernel newer than the running one is installed.
type RebootAdvice struct {
	Advised bool   `json:"advised"`
	Running string `json:"running"`
	Newest  string `json:"newest"`
}

// UpdateRefresh is the last `apt-get update` asked from here.
type UpdateRefresh struct {
	State string   `json:"state"` // none, running, succeeded, failed
	Kind  string   `json:"kind"`  // why it failed: updates.RefreshSignature…
	Log   []string `json:"log"`   // apt's own error lines
}

// UpdateNotesArgs asks for the release notes of the version apt would install.
type UpdateNotesArgs struct {
	Version string `json:"version"`
}

// UpdateNotes answers OpUpdateNotes. "running": the package is being
// downloaded, ask again; "done": Notes holds what the installed version does
// not have ("" for a package without notes).
type UpdateNotes struct {
	State   string `json:"state"`
	Version string `json:"version"`
	Notes   string `json:"notes"`
}

// UpdateStartArgs picks one of the three actions.
type UpdateStartArgs struct {
	Action string `json:"action"`
}

// UpdateStarted answers OpUpdateStart. Installed is NasBuster's version read
// right before the start: what the update starts from. Planned, for "update
// the system": how many packages apt is about to install, read by the same
// simulation as the page (nil when it could not be read).
type UpdateStarted struct {
	Started   bool   `json:"started"`
	Installed string `json:"installed"`
	Planned   *int   `json:"planned,omitempty"`
}

// maxNewsFile bounds the release notes read from a package (a few kB today).
const maxNewsFile = 1 << 20

// aptRun runs one read of apt or dpkg with its own time limit.
func (o *Ops) aptRun(ctx context.Context, name string, args ...string) (sysexec.Result, *Error) {
	ctx, cancel := context.WithTimeout(ctx, aptRead)
	defer cancel()
	res, err := o.Run.Run(ctx, name, args...)
	if err != nil {
		return res, errorf(CodeFailed, "%s: %v", name, err)
	}
	return res, nil
}

// aptError picks apt's "E: …" line, on either stream.
func aptError(res sysexec.Result) string {
	for _, b := range [][]byte{res.Stderr, res.Stdout} {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "E: ") {
				return firstLine([]byte(line))
			}
		}
	}
	return firstLine(res.Stderr)
}

// simulate reads what an apt-get command would do.
func (o *Ops) simulate(ctx context.Context, args ...string) (updates.Plan, *Error) {
	res, err := o.aptRun(ctx, "apt-get", append([]string{"-s"}, args...)...)
	if err != nil {
		return updates.Plan{}, err
	}
	if res.ExitCode != 0 {
		return updates.Plan{}, errorf(CodeFailed, "apt-get -s %s exited with %d: %s", args[0], res.ExitCode, aptError(res))
	}
	plan, perr := updates.ParseSimulation(string(res.Stdout))
	if perr != nil {
		return updates.Plan{}, errorf(CodeFailed, "apt-get -s %s: %v", args[0], perr)
	}
	return plan, nil
}

// packageVersions reads NasBuster's installed version and the one apt would
// install ("" and "" when apt does not know the package: a build copied by
// hand).
func (o *Ops) packageVersions(ctx context.Context) (installed, candidate string, err *Error) {
	res, err := o.aptRun(ctx, "apt-cache", "policy", updates.Package)
	if err != nil {
		return "", "", err
	}
	if res.ExitCode != 0 {
		return "", "", errorf(CodeFailed, "apt-cache policy exited with %d: %s", res.ExitCode, aptError(res))
	}
	installed, candidate, _ = updates.ParsePolicy(string(res.Stdout))
	// Shown, compared and given back to apt: nothing but a version.
	for _, v := range []string{installed, candidate} {
		if v != "" && !updates.ValidVersion(v) {
			return "", "", errorf(CodeFailed, "apt-cache policy: unexpected version %q", clipText(v))
		}
	}
	return installed, candidate, nil
}

// clipText keeps an unexpected answer short in an error.
func clipText(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

// dpkgState reads `dpkg --audit`: its output, never its exit code.
func (o *Ops) dpkgState(ctx context.Context) (broken, busy bool, err *Error) {
	res, err := o.aptRun(ctx, "dpkg", "--audit")
	if err != nil {
		return false, false, err
	}
	if res.ExitCode != 0 {
		return false, false, errorf(CodeFailed, "dpkg --audit exited with %d: %s", res.ExitCode, firstLine(res.Stderr))
	}
	broken, busy = updates.ParseAudit(string(res.Stdout))
	return broken, busy, nil
}

// updateStatus reads everything the update page shows. A reading that fails
// fails as a whole: half a list would hide an update, and an unknown dpkg
// state must not read as a healthy one. The units too: the daemon records
// how an update ended from what is read here, and a unit systemd could not
// describe is not a unit that is gone.
func (o *Ops) updateStatus(ctx context.Context) (UpdateStatus, *Error) {
	st := UpdateStatus{Changes: []updates.Change{}, KeptBack: []string{}, Blocking: []string{}}
	var err *Error
	if st.Job, err = o.jobRead(ctx, apps.UpdateJob, 40); err != nil {
		return UpdateStatus{}, err
	}
	if st.Refresh, err = o.refreshResult(ctx); err != nil {
		return UpdateStatus{}, err
	}
	st.Reboot = o.rebootAdvice()
	if st.Installed, st.Candidate, err = o.packageVersions(ctx); err != nil {
		return UpdateStatus{}, err
	}
	plan, err := o.simulate(ctx, "upgrade", "--with-new-pkgs")
	if err != nil {
		return UpdateStatus{}, err
	}
	st.Changes, st.KeptBack = plan.Changes, plan.KeptBack
	if len(plan.KeptBack) > 0 {
		// Why they are kept back: what a full upgrade would remove. Told on
		// the page, never done from here.
		if full, err := o.simulate(ctx, "dist-upgrade"); err == nil {
			st.Blocking = full.Removes
		} else {
			o.logger().Warn("could not read what holds packages back", "err", err.Message)
		}
	}
	broken, busy, err := o.dpkgState(ctx)
	if err != nil {
		return UpdateStatus{}, err
	}
	st.Busy = busy
	st.Interrupted = broken && !busy && st.Job.State != "running"
	return st, nil
}

// refreshResult reads how the last `apt-get update` ended, from its unit.
func (o *Ops) refreshResult(ctx context.Context) (UpdateRefresh, *Error) {
	j, err := o.jobRead(ctx, apps.UpdateRefreshJob, 40)
	if err != nil {
		return UpdateRefresh{}, err
	}
	r := UpdateRefresh{State: j.State, Log: []string{}}
	if j.State != "failed" {
		return r, nil
	}
	if r.Kind, r.Log = updates.RefreshFailure(strings.Join(j.Log, "\n")); r.Kind == "" {
		r.Kind, r.Log = updates.RefreshOther, []string{jobError(j.Log)}
	}
	return r, nil
}

// rebootAdvice compares the running kernel with the installed ones, read
// from the system's own files. Advice only: anything unreadable gives none.
func (o *Ops) rebootAdvice() RebootAdvice {
	b, err := fs.ReadFile(o.FS, osReleaseFile)
	if err != nil {
		return RebootAdvice{}
	}
	adv := RebootAdvice{Running: strings.TrimSpace(string(b))}
	entries, err := fs.ReadDir(o.FS, modulesDir)
	if err != nil {
		return adv
	}
	var installed []string
	for _, e := range entries {
		// A removed kernel may leave its folder, without its modules.
		if _, err := fs.Stat(o.FS, modulesDir+"/"+e.Name()+"/modules.dep"); err == nil {
			installed = append(installed, e.Name())
		}
	}
	adv.Newest, adv.Advised = updates.NewerKernel(adv.Running, installed)
	return adv
}

// updateRefresh starts `apt-get update` in its unit: the only use of the
// network here, towards the sources already configured. --error-on=any: a
// refused signature or a source that does not answer is a failure, not a
// warning with exit 0.
func (o *Ops) updateRefresh(ctx context.Context) (map[string]bool, *Error) {
	if err := o.updateMu.lock(ctx); err != nil {
		return nil, err
	}
	defer o.updateMu.unlock()
	if state, err := o.jobState(ctx, apps.UpdateJob); err != nil {
		return nil, err
	} else if state == "running" {
		return nil, errorf(CodeJobRunning, "an update is running")
	}
	// The lists are about to be rewritten: a download of the release notes
	// would read them half way (R42). It is stopped; the page asks for the
	// notes again, and they wait for the end of the search (updateNotes).
	// Both decide under updateMu.
	if state, err := o.jobState(ctx, apps.UpdateNotesJob); err != nil {
		return nil, err
	} else if state == "running" {
		o.forgetUnit(ctx, apps.JobUnit(apps.UpdateNotesJob))
		// forgetUnit only logs a stop that failed: seen again, and a
		// download still at work refuses the search (the scheduler asks
		// again later). No answer is no.
		if state, err := o.jobState(ctx, apps.UpdateNotesJob); err != nil {
			return nil, err
		} else if state == "running" {
			return nil, errorf(CodeSystemBusy, "the release notes are still being downloaded").with(map[string]any{"jobs": []string{apps.UpdateNotesJob}})
		}
	}
	if err := o.startUnit(ctx, apps.UpdateRefreshJob, "CrossWax NasBuster "+apps.UpdateRefreshJob, "", installEnv, nil, nil,
		[]string{aptGetBin, "update", "--error-on=any", "-o", "DPkg::Lock::Timeout=120"}); err != nil {
		return nil, err
	}
	return map[string]bool{"started": true}, nil
}

// busyJobs lists the units an update or a restart would cut: package work
// (Docker's installation, the initramfs), deployments, copies, and the Btrfs
// operations that restore redundancy. A scrub is not one: it reads, survives
// an update in its unit, and is resumed after a restart; nor is the blinking
// of a disk. A list that cannot be read is an error: no answer is no.
func (o *Ops) busyJobs(ctx context.Context) ([]string, *Error) {
	res, err := o.aptRun(ctx, "systemctl", "list-units", "cwnsb-job-*", "--state=activating", "--plain", "--no-legend")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errorf(CodeFailed, "systemctl list-units exited with %d: %s", res.ExitCode, firstLine(res.Stderr))
	}
	jobs := []string{}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		job, ok := strings.CutPrefix(strings.TrimSuffix(f[0], ".service"), "cwnsb-job-")
		if !ok {
			continue
		}
		if cutByUpdate(job) {
			jobs = append(jobs, job)
		}
	}
	sort.Strings(jobs)
	return jobs, nil
}

// cutByUpdate tells whether an update or a restart would cut a job: all of
// them but a scrub, the blinking of a disk, and the two units that only
// fetch (the lists, the package of the release notes).
func cutByUpdate(job string) bool {
	kind, _, _ := strings.Cut(job, "-")
	return kind != apps.ScrubJob && job != apps.LocateJob && job != apps.UpdateRefreshJob && job != apps.UpdateNotesJob
}

// refuseDuringUpdate is the other side of refuseIfBusy: what an update would
// cut does not start while one installs (the package stops this helper, and
// apt holds dpkg). The caller holds updateMu, so that an update cannot start
// between this answer and what follows it. No answer is no.
func (o *Ops) refuseDuringUpdate(ctx context.Context) *Error {
	state, err := o.jobState(ctx, apps.UpdateJob)
	if err != nil {
		return err
	}
	if state == "running" {
		return errorf(CodeUpdating, "an update is being installed")
	}
	return nil
}

// heldPools lists the pools an operation of this helper is working on (a
// reassembly, a takeover, a degraded mount): the package's postinst stops
// the helper, and a restart stops everything.
func (o *Ops) heldPools() []string {
	o.busy.mu.Lock()
	defer o.busy.mu.Unlock()
	pools := []string{}
	for name := range o.busy.held {
		pools = append(pools, name)
	}
	sort.Strings(pools)
	return pools
}

// refuseIfBusy refuses while something an update or a restart would cut is
// under way.
func (o *Ops) refuseIfBusy(ctx context.Context) *Error {
	if pools := o.heldPools(); len(pools) > 0 {
		return errorf(CodeSystemBusy, "an operation on pool %s is under way", strings.Join(pools, ", ")).with(map[string]any{"pools": pools})
	}
	if ops := o.running.list(); len(ops) > 0 {
		return errorf(CodeSystemBusy, "an operation is under way: %s", strings.Join(ops, ", ")).with(map[string]any{"ops": ops})
	}
	jobs, err := o.busyJobs(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(jobs, apps.UpdateJob) {
		return errorf(CodeJobRunning, "an update is running")
	}
	if len(jobs) > 0 {
		return errorf(CodeSystemBusy, "another task is running: %s", strings.Join(jobs, ", ")).with(map[string]any{"jobs": jobs})
	}
	return nil
}

// updateStart starts one of the three fixed commands in the update unit.
func (o *Ops) updateStart(ctx context.Context, a UpdateStartArgs) (UpdateStarted, *Error) {
	none := UpdateStarted{}
	cmd := updateCommand(a.Action)
	if cmd == nil {
		return none, errorf(CodeInvalidArgs, "unknown update action")
	}
	// Only for the activity log: how many packages "update the system"
	// installs, by the simulation the page reads. A few seconds on a Pi, so
	// before the lock a pool operation may be waiting for (R44). A
	// simulation that fails does not stop the update (apt says why itself,
	// in the unit's journal).
	var planned *int
	if a.Action == updates.ActionSystem {
		// The cheap refusals first, so that a request refused anyway does
		// not pay for the simulation (independent review). They are asked
		// again under the lock: this answer decides nothing.
		if err := o.refuseIfBusy(ctx); err != nil {
			return none, err
		}
		if plan, err := o.simulate(ctx, "upgrade", "--with-new-pkgs"); err == nil {
			n := len(plan.Changes)
			planned = &n
		} else {
			o.logger().Warn("could not count the packages of the update", "err", err.Message)
		}
	}
	if err := o.updateMu.lock(ctx); err != nil {
		return none, err
	}
	defer o.updateMu.unlock()
	if err := o.refuseIfBusy(ctx); err != nil {
		return none, err
	}
	// The lists are being rewritten: apt would read them half way.
	if state, err := o.jobState(ctx, apps.UpdateRefreshJob); err != nil {
		return none, err
	} else if state == "running" {
		return none, errorf(CodeSystemBusy, "the search for updates is still running").with(map[string]any{"jobs": []string{apps.UpdateRefreshJob}})
	}
	broken, busy, err := o.dpkgState(ctx)
	if err != nil {
		return none, err
	}
	switch {
	case a.Action == updates.ActionConfigure && busy:
		// dpkg --configure does not wait for the lock.
		return none, errorf(CodeSystemBusy, "another package tool is at work").with(map[string]any{"dpkg": true})
	case a.Action == updates.ActionConfigure && !broken:
		return none, errorf(CodeUpdateNothing, "no interrupted installation to finish")
	case a.Action != updates.ActionConfigure && broken && !busy:
		// apt would refuse too ("dpkg was interrupted"): said before, with
		// the action that fixes it.
		return none, errorf(CodeUpdateInterrupted, "an installation was interrupted: finish it first")
	}
	installed, candidate, err := o.packageVersions(ctx)
	if err != nil {
		return none, err
	}
	if a.Action == updates.ActionNasBuster && !newerCandidate(installed, candidate) {
		return none, errorf(CodeUpdateNothing, "NasBuster is up to date")
	}
	started := UpdateStarted{Started: true, Installed: installed, Planned: planned}
	if err := o.startUnit(ctx, apps.UpdateJob, "CrossWax NasBuster update ("+a.Action+")", "", installEnv, nil, nil, cmd); err != nil {
		return none, err
	}
	return started, nil
}

// newerCandidate: apt would install a newer NasBuster. Never an older one,
// which apt proposes only when a pin above 1000 asks for it.
func newerCandidate(installed, candidate string) bool {
	return updates.Newer(candidate, installed)
}

// notesPackage finds the downloaded package of a version in the notes folder
// ("nasbuster_0.1.3_arm64.deb").
func (o *Ops) notesPackage(version string) string {
	names, err := o.Files.ReadDir(updateNotesDir)
	if err != nil {
		return ""
	}
	for _, name := range names {
		if strings.HasPrefix(name, updates.Package+"_"+version+"_") && strings.HasSuffix(name, ".deb") {
			return name
		}
	}
	return ""
}

// clearNotes empties the notes folder and forgets its unit.
func (o *Ops) clearNotes(ctx context.Context) *Error {
	o.forgetUnit(ctx, apps.JobUnit(apps.UpdateNotesJob))
	return o.check(ctx, "rm", "-rf", "--one-file-system", "--", updateNotesDir)
}

// updateNotes gives the release notes of the version apt would install,
// taken from the package itself: apt checks it against the signed index, as
// for any installation, and nothing comes from another server. The download
// needs the network, so it runs in a unit: the first call starts it, the
// next ones read its result. The package is unpacked in a folder of its own,
// never installed, and removed right after.
func (o *Ops) updateNotes(ctx context.Context, a UpdateNotesArgs) (UpdateNotes, *Error) {
	// No epoch: apt would write it "%3a" in the file's name, and NasBuster's
	// versions have none (ADR-0016).
	if !updates.ValidVersion(a.Version) || strings.Contains(a.Version, ":") {
		return UpdateNotes{}, errorf(CodeInvalidArgs, "invalid version")
	}
	if err := o.notesMu.lock(ctx); err != nil {
		return UpdateNotes{}, err
	}
	defer o.notesMu.unlock()
	installed, candidate, err := o.packageVersions(ctx)
	if err != nil {
		return UpdateNotes{}, err
	}
	if candidate != a.Version || !newerCandidate(installed, candidate) {
		return UpdateNotes{}, errorf(CodeUpdateNothing, "version %s is not the one apt would install", a.Version)
	}
	state, err := o.jobState(ctx, apps.UpdateNotesJob)
	if err != nil {
		return UpdateNotes{}, err
	}
	out := UpdateNotes{State: "running", Version: a.Version}
	switch state {
	case "running":
		return out, nil
	case "failed":
		cause := jobError(o.job(ctx, apps.UpdateNotesJob, 10).Log)
		if err := o.clearNotes(ctx); err != nil {
			o.logger().Warn("could not empty the notes folder", "err", err.Message)
		}
		return UpdateNotes{}, errorf(CodeFailed, "the package could not be downloaded: %s", cause)
	case "succeeded":
		if deb := o.notesPackage(a.Version); deb != "" {
			defer func() {
				if err := o.clearNotes(ctx); err != nil {
					o.logger().Warn("could not empty the notes folder", "err", err.Message)
				}
			}()
			if err := o.checkTimeout(ctx, aptRead, "dpkg-deb", "-x", updateNotesDir+"/"+deb, updateNotesDir+"/x"); err != nil {
				return UpdateNotes{}, err
			}
			// A plain file of the package, read without leaving the folder
			// it was unpacked in: never what a link in it points to.
			news, rerr := o.Files.ReadFileIn(updateNotesDir+"/x", strings.TrimPrefix(newsFile, "/"), maxNewsFile)
			if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				return UpdateNotes{}, errorf(CodeFailed, "read the release notes: %v", rerr)
			}
			out.State, out.Notes = "done", updates.NotesSince(string(news), installed)
			return out, nil
		}
		// The package of another version: start again.
	}
	// Not while the search for updates rewrites the lists apt-get download
	// reads (R42): wait for its end, the page asks again. Decided under
	// updateMu, as the search is started, so that it cannot start between
	// this answer and the download. Taken after notesMu, never before it.
	// startUnit below takes updateMu itself for a job an update would cut
	// (cutByUpdate): the notes are not one, or this would wait for ever
	// (ctxMutex is not reentrant). TestUpdateNotes would hang.
	if err := o.updateMu.lock(ctx); err != nil {
		return UpdateNotes{}, err
	}
	defer o.updateMu.unlock()
	if state, err := o.jobState(ctx, apps.UpdateRefreshJob); err != nil {
		return UpdateNotes{}, err
	} else if state == "running" {
		return out, nil
	}
	if err := o.clearNotes(ctx); err != nil {
		return UpdateNotes{}, err
	}
	if err := o.Files.MkdirAll(updateNotesDir, 0o755); err != nil {
		return UpdateNotes{}, errorf(CodeFailed, "create %s: %v", updateNotesDir, err)
	}
	if err := o.startUnit(ctx, apps.UpdateNotesJob, "CrossWax NasBuster "+apps.UpdateNotesJob, updateNotesDir, installEnv, nil, nil,
		[]string{aptGetBin, "download", updates.Package + "=" + a.Version}); err != nil {
		return UpdateNotes{}, err
	}
	return out, nil
}

// rebuildingArrays lists the md arrays that rebuild, resync or repair: a
// restart makes a repair start again from the beginning, and prolongs the
// time a pool spends without redundancy. A check only reads. nil, false when
// /proc/mdstat cannot be read on a system that has it.
func (o *Ops) rebuildingArrays() ([]string, bool) {
	b, err := fs.ReadFile(o.FS, "proc/mdstat")
	if err != nil {
		// No md driver loaded: no array.
		return nil, errors.Is(err, fs.ErrNotExist)
	}
	arrays := []string{}
	for name, md := range storage.ParseMDStat(string(b)) {
		if md.Sync != nil && md.Sync.Action != "check" {
			arrays = append(arrays, name)
		}
	}
	sort.Strings(arrays)
	return arrays, true
}

// reboot restarts the machine, unless that would cut something under way.
// The pools unmount through their units, as at any shutdown (ADR-0028).
func (o *Ops) reboot(ctx context.Context) (map[string]bool, *Error) {
	if err := o.updateMu.lock(ctx); err != nil {
		return nil, err
	}
	defer o.updateMu.unlock()
	if err := o.refuseIfBusy(ctx); err != nil {
		return nil, err
	}
	arrays, ok := o.rebuildingArrays()
	if !ok {
		return nil, errorf(CodeFailed, "cannot read the state of the md arrays")
	}
	if len(arrays) > 0 {
		return nil, errorf(CodeSystemBusy, "an array is rebuilding: %s", strings.Join(arrays, ", ")).with(map[string]any{"arrays": arrays})
	}
	// apt or dpkg run from a terminal: a restart would leave packages half
	// installed. A state that cannot be read is not a free one.
	if _, busy, err := o.dpkgState(ctx); err != nil {
		return nil, err
	} else if busy {
		return nil, errorf(CodeSystemBusy, "another package tool is at work").with(map[string]any{"dpkg": true})
	}
	if err := o.check(ctx, "systemctl", "--no-block", "reboot"); err != nil {
		return nil, err
	}
	return map[string]bool{"rebooting": true}, nil
}
