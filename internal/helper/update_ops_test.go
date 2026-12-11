// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/fixture"
	"github.com/crosswax/nasbuster/internal/sysexec"
	"github.com/crosswax/nasbuster/internal/updates"
)

// realOutput returns one section of an archive of real tool outputs.
func realOutput(t *testing.T, file, name string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range fixture.Sections(data) {
		if s.Name == name {
			return string(s.Data)
		}
	}
	t.Fatalf("no section %q in %s", name, file)
	return ""
}

func aptOutput(t *testing.T, name string) string {
	return realOutput(t, "../updates/testdata/apt.txtar", name)
}

// policyText is `apt-cache policy nasbuster`, in the format read on the Pi 5.
func policyText(installed, candidate string) string {
	return "nasbuster:\n  Installed: " + installed + "\n  Candidate: " + candidate + "\n  Version table:\n     " + candidate + " 500\n" +
		"        500 https://chrisboardoo.github.io/NASBuster stable/main arm64 Packages\n"
}

// updateEnv fakes systemd, apt and dpkg. The helper has no network: any
// apt-get it runs itself that is not a simulation fails the test.
type updateEnv struct {
	t       *testing.T
	ops     *Ops
	run     *sysexec.Fake
	files   *MemFiles
	units   map[string]string   // unit -> ActiveState; absent: systemd does not know it
	journal map[string][]string // unit -> lines of its current run
	past    map[string][]string // unit -> lines of its earlier runs under the same name
	runs    map[string]int      // unit -> how many times it was started
	// showFails: systemd cannot describe these units (a bus that times out).
	showFails map[string]bool
	// stopFails: systemctl stop fails on these units, and they keep running.
	stopFails map[string]bool
	started   [][]string // every systemd-run
	policy    string
	sim       sysexec.Result // apt-get -s upgrade --with-new-pkgs
	full      sysexec.Result // apt-get -s dist-upgrade
	audit     string
	news      string // what dpkg-deb -x unpacks as the package's NEWS
	// failures
	listFails, auditFails bool
	reboots               int
	unpacked              []string
}

func newUpdateEnv(t *testing.T) *updateEnv {
	t.Helper()
	e := &updateEnv{t: t, run: sysexec.NewFake(), files: NewMemFiles(), units: map[string]string{}, journal: map[string][]string{},
		past: map[string][]string{}, runs: map[string]int{}, showFails: map[string]bool{}, stopFails: map[string]bool{},
		policy: policyText("0.1.2", "0.1.3"),
		sim:    sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: nothing but a package kept back"))},
		full:   sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: dist-upgrade removes"))},
	}
	e.ops = &Ops{Run: e.run, Files: e.files, FS: kernelFS("6.18.65+rpt-rpi-2712", "6.18.65+rpt-rpi-2712"), Logger: quietLogger()}
	e.run.Handle("apt-cache", func(args []string) (sysexec.Result, error) {
		if !slices.Equal(args, []string{"policy", updates.Package}) {
			t.Errorf("apt-cache %v", args)
		}
		return sysexec.Result{Stdout: []byte(e.policy)}, nil
	})
	e.run.Handle("apt-get", func(args []string) (sysexec.Result, error) {
		switch {
		case slices.Equal(args, []string{"-s", "upgrade", "--with-new-pkgs"}):
			return e.sim, nil
		case slices.Equal(args, []string{"-s", "dist-upgrade"}):
			return e.full, nil
		}
		t.Errorf("apt-get run by the helper itself, outside a unit: %v", args)
		return sysexec.Result{ExitCode: 100}, nil
	})
	e.run.Handle("dpkg", func(args []string) (sysexec.Result, error) {
		if !slices.Equal(args, []string{"--audit"}) {
			t.Errorf("dpkg run by the helper itself: %v", args)
		}
		if e.auditFails {
			return sysexec.Result{}, errors.New("dpkg: context deadline exceeded")
		}
		return sysexec.Result{Stdout: []byte(e.audit)}, nil // exit 0 whatever it finds
	})
	e.run.Handle("dpkg-deb", func(args []string) (sysexec.Result, error) {
		if len(args) != 3 || args[0] != "-x" || !e.files.Exists(args[1]) {
			return sysexec.Result{ExitCode: 2, Stderr: []byte("dpkg-deb: error: failed to read archive")}, nil
		}
		e.unpacked = append(e.unpacked, args[1])
		if e.news != "" {
			e.files.WriteFile(args[2]+newsFile, []byte(e.news), 0o644)
		}
		return sysexec.Result{}, nil
	})
	e.run.Handle("rm", func(args []string) (sysexec.Result, error) {
		if !slices.Equal(args, []string{"-rf", "--one-file-system", "--", updateNotesDir}) {
			t.Errorf("rm %v", args)
			return sysexec.Result{ExitCode: 1}, nil
		}
		for _, p := range e.files.Paths() {
			if strings.HasPrefix(p, updateNotesDir+"/") {
				_ = e.files.Remove(p)
			}
		}
		return sysexec.Result{}, nil
	})
	e.run.Handle("systemd-run", func(args []string) (sysexec.Result, error) {
		e.started = append(e.started, args)
		for _, a := range args {
			if unit, ok := strings.CutPrefix(a, "--unit="); ok {
				e.units[unit+".service"] = "activating"
				e.runs[unit+".service"]++
			}
		}
		return sysexec.Result{}, nil
	})
	e.run.Handle("systemctl", func(args []string) (sysexec.Result, error) {
		switch {
		case slices.Equal(args, []string{"--no-block", "reboot"}):
			e.reboots++
		case args[0] == "stop" && e.stopFails[args[1]]:
			return sysexec.Result{ExitCode: 1, Stderr: []byte("Failed to stop " + args[1] + ": Connection timed out")}, nil
		// The real reset-failed leaves a unit at work alone: it only clears a
		// failed one.
		case args[0] == "reset-failed" && (e.units[args[1]] == "activating" || e.units[args[1]] == "active"):
		case args[0] == "stop" || args[0] == "reset-failed":
			if _, ok := e.units[args[1]]; !ok {
				return sysexec.Result{ExitCode: 5, Stderr: []byte("Failed to stop " + args[1] + ": Unit " + args[1] + " not loaded.")}, nil
			}
			delete(e.units, args[1])
		case args[0] == "show":
			if !slices.Equal(args[2:], []string{"-p", apps.JobProperties}) {
				t.Errorf("systemctl %v", args)
			}
			if e.showFails[args[1]] {
				return sysexec.Result{ExitCode: 1, Stderr: []byte("Failed to get properties: Connection timed out")}, nil
			}
			state, ok := e.units[args[1]]
			if !ok {
				return sysexec.Result{Stdout: []byte("Result=success\nExecMainStatus=0\nLoadState=not-found\nActiveState=inactive\nInvocationID=\n")}, nil
			}
			result := "success"
			if state == "failed" {
				result = "exit-code"
			}
			return sysexec.Result{Stdout: []byte("Result=" + result + "\nExecMainStatus=0\nLoadState=loaded\nActiveState=" + state +
				"\nInvocationID=" + e.invocation(args[1]) + "\n")}, nil
		case args[0] == "list-units":
			if !slices.Equal(args, []string{"list-units", "cwnsb-job-*", "--state=activating", "--plain", "--no-legend"}) {
				t.Errorf("systemctl %v", args)
			}
			if e.listFails {
				return sysexec.Result{ExitCode: 1, Stderr: []byte("Failed to list units: Connection timed out")}, nil
			}
			var b strings.Builder
			for unit, state := range e.units {
				if state == "activating" {
					b.WriteString(unit + " loaded activating start CrossWax NasBuster job\n")
				}
			}
			return sysexec.Result{Stdout: []byte(b.String())}, nil
		default:
			t.Errorf("systemctl %v", args)
		}
		return sysexec.Result{}, nil
	})
	e.run.Handle("journalctl", func(args []string) (sysexec.Result, error) {
		lines := []string{}
		if args[0] == "-u" {
			// As the real one (tools/lab/probe-services.sh, section 13):
			// every run under that name, the oldest first.
			lines = append(append(lines, e.past[args[1]]...), e.journal[args[1]]...)
		} else {
			id, ok := strings.CutPrefix(args[0], "_SYSTEMD_INVOCATION_ID=")
			if !ok || len(args) < 3 || args[1] != "+" || args[2] != "INVOCATION_ID="+id {
				t.Errorf("journalctl %v", args)
			}
			for unit := range e.units {
				if e.invocation(unit) == id {
					lines = e.journal[unit]
				}
			}
		}
		if len(lines) == 0 {
			return sysexec.Result{}, nil
		}
		return sysexec.Result{Stdout: []byte(strings.Join(lines, "\n") + "\n")}, nil
	})
	return e
}

// invocation is the id systemd gives the current run of a unit: another one
// at each start.
func (e *updateEnv) invocation(unit string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(unit+"#"+strconv.Itoa(e.runs[unit]))))
}

// kernelArchive describes the running kernel and the installed ones, as the
// system's files show them.
func kernelArchive(running string, installed ...string) string {
	a := "-- proc/sys/kernel/osrelease --\n" + running + "\n"
	for _, k := range installed {
		a += "-- lib/modules/" + k + "/modules.dep --\n"
	}
	return a
}

func kernelFS(running string, installed ...string) fs.FS {
	return fixture.Parse([]byte(kernelArchive(running, installed...)))
}

// unitCommand returns what a systemd-run call would execute, and its options.
func unitCommand(args []string) (opts, cmd []string) {
	for i, a := range args {
		if strings.HasPrefix(a, "/usr/") {
			return args[:i], args[i:]
		}
	}
	return args, nil
}

func (e *updateEnv) status() UpdateStatus {
	e.t.Helper()
	st, err := e.ops.updateStatus(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func TestUpdateStatusReadsWhatAptWouldDo(t *testing.T) {
	e := newUpdateEnv(t)
	e.sim = sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: upgrade --with-new-pkgs"))}
	// A kernel removed since (6.19.0): its folder stays, without its modules.
	e.ops.FS = fixture.Parse([]byte(kernelArchive("6.18.50+rpt-rpi-2712", "6.18.50+rpt-rpi-2712", "6.18.65+rpt-rpi-2712", "6.18.65+rpt-rpi-v8") +
		"-- lib/modules/6.19.0+rpt-rpi-2712/kernel.old --\n"))

	st := e.status()
	if st.Installed != "0.1.2" || st.Candidate != "0.1.3" {
		t.Errorf("versions: %q -> %q", st.Installed, st.Candidate)
	}
	want := []updates.Change{{Name: "nbdep", To: "1.0", Origin: "stable"}, {Name: "nbprobe", From: "1.0", To: "1.1", Origin: "stable"}}
	if !reflect.DeepEqual(st.Changes, want) {
		t.Errorf("changes: %+v", st.Changes)
	}
	if !slices.Equal(st.KeptBack, []string{"nbnew"}) || !slices.Equal(st.Blocking, []string{"nbold"}) {
		t.Errorf("kept back %v, because of %v", st.KeptBack, st.Blocking)
	}
	if st.Interrupted || st.Busy {
		t.Errorf("interrupted %v busy %v on a healthy dpkg", st.Interrupted, st.Busy)
	}
	if !st.Reboot.Advised || st.Reboot.Running != "6.18.50+rpt-rpi-2712" || st.Reboot.Newest != "6.18.65+rpt-rpi-2712" {
		t.Errorf("reboot advice: %+v", st.Reboot)
	}
	if st.Job.State != "none" || st.Refresh.State != "none" {
		t.Errorf("job %q refresh %q", st.Job.State, st.Refresh.State)
	}
	if len(e.started) != 0 {
		t.Errorf("reading the state started a unit: %v", e.started)
	}
	// What the API sends is lists, never null.
	b, _ := json.Marshal(UpdateStatus{})
	_ = b
	st2 := newUpdateEnv(t).status()
	if st2.Changes == nil || st2.KeptBack == nil || st2.Blocking == nil || st2.Refresh.Log == nil {
		t.Errorf("a null list: %+v", st2)
	}
	if st2.Reboot.Advised {
		t.Errorf("reboot advised on the newest kernel: %+v", st2.Reboot)
	}
}

func TestUpdateStatusTellsAnInterruptedInstallation(t *testing.T) {
	half := aptOutput(t, "audit: half configured")
	cases := []struct {
		name              string
		audit, job        string
		interrupted, busy bool
	}{
		{"healthy", "", "", false, false},
		{"half configured, nothing at work", half, "", true, false},
		{"another dpkg at work", aptOutput(t, "audit: another dpkg is at work"), "", false, true},
		{"our own update at work", half, "activating", false, false},
		{"our update ended, dpkg left half way", half, "failed", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newUpdateEnv(t)
			e.audit = c.audit
			if c.job != "" {
				e.units[apps.JobUnit(apps.UpdateJob)] = c.job
			}
			if st := e.status(); st.Interrupted != c.interrupted || st.Busy != c.busy {
				t.Errorf("interrupted %v busy %v", st.Interrupted, st.Busy)
			}
		})
	}
}

// Half a reading is never shown as the whole: it would hide an update, or
// show a dpkg nobody could read as a healthy one.
func TestUpdateStatusFailsAsAWhole(t *testing.T) {
	for name, breakIt := range map[string]func(e *updateEnv){
		"a line apt never wrote": func(e *updateEnv) {
			e.sim = sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: upgrade --with-new-pkgs") + "Inst nbweird\n")}
		},
		"the simulation fails": func(e *updateEnv) {
			e.sim = sysexec.Result{ExitCode: 100, Stderr: []byte("E: The package lists or status file could not be parsed or opened.\n")}
		},
		// apt wrote its summary, then refused: a list that looks complete.
		"the simulation fails after its summary": func(e *updateEnv) {
			e.sim = sysexec.Result{ExitCode: 100, Stdout: []byte(aptOutput(t, "install: a removal is needed, --no-remove"))}
		},
		"dpkg does not answer": func(e *updateEnv) { e.auditFails = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newUpdateEnv(t)
			breakIt(e)
			if st, err := e.ops.updateStatus(context.Background()); err == nil {
				t.Errorf("answered: %+v", st)
			}
		})
	}
	// What holds packages back is a detail: the page still shows them.
	e := newUpdateEnv(t)
	e.full = sysexec.Result{ExitCode: 100, Stderr: []byte("E: Unmet dependencies.\n")}
	if st := e.status(); !slices.Equal(st.KeptBack, []string{"nbnew"}) || len(st.Blocking) != 0 {
		t.Errorf("kept back %v because of %v", st.KeptBack, st.Blocking)
	}
}

func TestUpdateStartRunsAFixedCommand(t *testing.T) {
	options := []string{"-y", "--no-remove", "-o", "DPkg::Lock::Timeout=600", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}
	cases := []struct {
		action string
		cmd    []string
	}{
		{updates.ActionNasBuster, slices.Concat([]string{"/usr/bin/apt-get", "install", "--only-upgrade"}, options, []string{"nasbuster"})},
		{updates.ActionSystem, slices.Concat([]string{"/usr/bin/apt-get", "upgrade", "--with-new-pkgs"}, options)},
		{updates.ActionConfigure, []string{"/usr/bin/dpkg", "--configure", "-a", "--force-confdef", "--force-confold"}},
	}
	for _, c := range cases {
		t.Run(c.action, func(t *testing.T) {
			e := newUpdateEnv(t)
			if c.action == updates.ActionConfigure {
				e.audit = aptOutput(t, "audit: half configured")
			}
			if _, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"` + c.action + `"}`)}); err != nil {
				t.Fatal(err)
			}
			if len(e.started) != 1 {
				t.Fatalf("units started: %v", e.started)
			}
			opts, cmd := unitCommand(e.started[0])
			if !slices.Equal(cmd, c.cmd) {
				t.Errorf("command:\n got  %v\n want %v", cmd, c.cmd)
			}
			for _, want := range []string{"--unit=cwnsb-job-update", "--expand-environment=no", "--setenv=DEBIAN_FRONTEND=noninteractive", "TimeoutStartSec=3h"} {
				if !slices.Contains(opts, want) {
					t.Errorf("option %q missing from %v", want, opts)
				}
			}
			// Nothing that lets an unsigned package, an older one or a
			// removal through.
			for _, a := range e.started[0] {
				for _, bad := range []string{"allow-unauthenticated", "allow-downgrades", "force-yes", "allow-remove", "dist-upgrade", "full-upgrade", "autoremove", "purge"} {
					if strings.Contains(a, bad) {
						t.Errorf("%q in the command: %v", bad, e.started[0])
					}
				}
			}
		})
	}
}

// "Update the system" counts what it is about to install, for the activity
// log, by the simulation the page reads. A count that cannot be had does not
// stop the update.
func TestUpdateStartCountsThePackages(t *testing.T) {
	start := func(e *updateEnv, action string) UpdateStarted {
		t.Helper()
		res, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"` + action + `"}`)})
		if err != nil || len(e.started) != 1 {
			t.Fatalf("err = %v, started = %v", err, e.started)
		}
		return res.(UpdateStarted)
	}
	e := newUpdateEnv(t)
	e.sim = sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: upgrade --with-new-pkgs"))}
	if got := start(e, updates.ActionSystem); got.Installed != "0.1.2" || got.Planned == nil || *got.Planned != 2 {
		t.Fatalf("started = %+v", got)
	}
	e = newUpdateEnv(t)
	e.sim = sysexec.Result{ExitCode: 100, Stderr: []byte("E: Could not open lock file /var/lib/dpkg/lock-frontend")}
	if got := start(e, updates.ActionSystem); got.Planned != nil {
		t.Fatalf("started = %+v", got)
	}
	e = newUpdateEnv(t)
	if got := start(e, updates.ActionNasBuster); got.Planned != nil {
		t.Fatalf("started = %+v", got)
	}

	// The count is a simulation of a few seconds on a Pi: it runs before
	// the update lock, which a pool operation may be waiting for (R44).
	e = newUpdateEnv(t)
	e.sim = sysexec.Result{Stdout: []byte(aptOutput(t, "simulate: upgrade --with-new-pkgs"))}
	held := false
	e.run.Handle("apt-get", func(args []string) (sysexec.Result, error) {
		held = held || len(e.ops.updateMu.ch) > 0
		return e.sim, nil
	})
	if got := start(e, updates.ActionSystem); got.Planned == nil || *got.Planned != 2 || held {
		t.Fatalf("started = %+v, simulated under the update lock: %v", got, held)
	}
	// A request refused anyway does not pay for the simulation.
	e = newUpdateEnv(t)
	e.units[apps.JobUnit(apps.EngineJob)] = "activating"
	simulated := false
	e.run.Handle("apt-get", func(args []string) (sysexec.Result, error) {
		simulated = true
		return e.sim, nil
	})
	if _, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"system"}`)}); err == nil || err.Code != CodeSystemBusy || simulated {
		t.Fatalf("refused request: %v, simulated %v", err, simulated)
	}
}

// dpkg writes its progress with carriage returns, in one journal line of
// about 1 kB (the test Pi 5, 2026-12-10): only what a terminal would show
// last is kept, not a long line cut at 300 characters (R40).
func TestJobLogKeepsWhatATerminalShows(t *testing.T) {
	var b strings.Builder
	b.WriteString("(Reading database ... \r")
	for p := 5; p <= 100; p += 5 {
		fmt.Fprintf(&b, "(Reading database ... %d%%\r", p)
	}
	b.WriteString("(Reading database ... 89803 files and directories currently installed.)")
	e := newUpdateEnv(t)
	u := apps.JobUnit(apps.UpdateJob)
	e.units[u] = "activating"
	e.journal[u] = []string{"Preparing to unpack .../nasbuster_0.1.2~pi2_arm64.deb ...", b.String(), "Unpacking nasbuster (0.1.2~pi2) over (0.1.2~pi1) ...\r"}
	j := e.ops.job(context.Background(), apps.UpdateJob, 40)
	want := []string{"Preparing to unpack .../nasbuster_0.1.2~pi2_arm64.deb ...",
		"(Reading database ... 89803 files and directories currently installed.)",
		"Unpacking nasbuster (0.1.2~pi2) over (0.1.2~pi1) ..."}
	if !slices.Equal(j.Log, want) {
		t.Fatalf("log:\n got  %q\n want %q", j.Log, want)
	}
}

func TestUpdateStartRefusals(t *testing.T) {
	half := aptOutput(t, "audit: half configured")
	locked := aptOutput(t, "audit: another dpkg is at work")
	unit := func(job string) string { return apps.JobUnit(job) }
	cases := []struct {
		name   string
		action string
		setup  func(e *updateEnv)
		code   string // "" when the update must start
	}{
		{"a word that is not an action", "full", nil, CodeInvalidArgs},
		{"a package name", "samba", nil, CodeInvalidArgs},
		{"an option", "system --allow-downgrades", nil, CodeInvalidArgs},
		{"nothing", "", nil, CodeInvalidArgs},
		{"an update already runs", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.UpdateJob)] = "activating" }, CodeJobRunning},
		{"Docker is being installed", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.EngineJob)] = "activating" }, CodeSystemBusy},
		{"a disk is being replaced", updates.ActionNasBuster, func(e *updateEnv) { e.units[unit("replace-tank")] = "activating" }, CodeSystemBusy},
		{"an application is being deployed", updates.ActionNasBuster, func(e *updateEnv) { e.units[unit("app-portainer")] = "activating" }, CodeSystemBusy},
		{"the initramfs is being rebuilt", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.InitramfsJob)] = "activating" }, CodeSystemBusy},
		{"a scrub only reads", updates.ActionSystem, func(e *updateEnv) { e.units[unit("scrub-tank")] = "activating" }, ""},
		{"a disk blinks", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.LocateJob)] = "activating" }, ""},
		// apt would read lists that are being rewritten.
		{"the lists are being refreshed", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.UpdateRefreshJob)] = "activating" }, CodeSystemBusy},
		{"the release notes are being fetched", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.UpdateNotesJob)] = "activating" }, ""},
		{"systemd cannot describe the search", updates.ActionSystem, func(e *updateEnv) { e.showFails[unit(apps.UpdateRefreshJob)] = true }, CodeFailed},
		{"apt answers something that is not a version", updates.ActionSystem, func(e *updateEnv) { e.policy = policyText("0.1.2", "0.1.3; reboot") }, CodeFailed},
		{"a finished job stays loaded", updates.ActionSystem, func(e *updateEnv) { e.units[unit(apps.EngineJob)] = "active" }, ""},
		{"systemd does not list its units", updates.ActionSystem, func(e *updateEnv) { e.listFails = true }, CodeFailed},
		{"dpkg does not answer", updates.ActionSystem, func(e *updateEnv) { e.auditFails = true }, CodeFailed},
		{"an installation was cut", updates.ActionSystem, func(e *updateEnv) { e.audit = half }, CodeUpdateInterrupted},
		{"an installation was cut (NasBuster alone)", updates.ActionNasBuster, func(e *updateEnv) { e.audit = half }, CodeUpdateInterrupted},
		{"finishing it", updates.ActionConfigure, func(e *updateEnv) { e.audit = half }, ""},
		{"nothing to finish", updates.ActionConfigure, nil, CodeUpdateNothing},
		{"finishing while another dpkg works", updates.ActionConfigure, func(e *updateEnv) { e.audit = locked }, CodeSystemBusy},
		// The button of a page left open since the installation.
		{"NasBuster is up to date", updates.ActionNasBuster, func(e *updateEnv) { e.policy = policyText("0.1.3", "0.1.3") }, CodeUpdateNothing},
		{"apt does not know NasBuster", updates.ActionNasBuster, func(e *updateEnv) { e.policy = "" }, CodeUpdateNothing},
		// A pin above 1000 makes apt propose an older version: never installed.
		{"apt proposes an older NasBuster", updates.ActionNasBuster, func(e *updateEnv) { e.policy = policyText("0.1.3", "0.1.2") }, CodeUpdateNothing},
		{"the system has its own updates then", updates.ActionSystem, func(e *updateEnv) { e.policy = policyText("0.1.3", "0.1.3") }, ""},
		// apt waits for the lock itself, 10 minutes.
		{"updating while another dpkg works", updates.ActionSystem, func(e *updateEnv) { e.audit = locked }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newUpdateEnv(t)
			if c.setup != nil {
				c.setup(e)
			}
			args, _ := json.Marshal(UpdateStartArgs{Action: c.action})
			_, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: args})
			switch {
			case c.code == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.code == "" && len(e.started) != 1:
				t.Fatalf("units started: %v", e.started)
			case c.code != "" && (err == nil || err.Code != c.code):
				t.Fatalf("got %v, want %s", err, c.code)
			case c.code != "" && len(e.started) != 0:
				t.Fatalf("refused, yet started: %v", e.started)
			}
		})
	}
}

// The package's postinst stops the helper: an operation of the helper on a
// pool (a reassembly, a takeover) would be cut half way.
func TestNoUpdateNorRestartDuringAPoolOperation(t *testing.T) {
	e := newUpdateEnv(t)
	unlock, lerr := e.ops.lockPool("tank")
	if lerr != nil {
		t.Fatal(lerr)
	}
	for _, req := range []Request{{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"system"}`)}, {Op: OpReboot}} {
		_, err := e.ops.Dispatch(context.Background(), req)
		if err == nil || err.Code != CodeSystemBusy || !reflect.DeepEqual(err.Params["pools"], []string{"tank"}) {
			t.Errorf("%s: %v", req.Op, err)
		}
	}
	if len(e.started) != 0 || e.reboots != 0 {
		t.Fatalf("started %v, reboots %d", e.started, e.reboots)
	}
	unlock()
	if _, err := e.ops.Dispatch(context.Background(), Request{Op: OpReboot}); err != nil || e.reboots != 1 {
		t.Fatalf("after the operation: %v, reboots %d", err, e.reboots)
	}
}

func TestUpdateRefresh(t *testing.T) {
	e := newUpdateEnv(t)
	if _, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err != nil {
		t.Fatal(err)
	}
	if len(e.started) != 1 {
		t.Fatalf("units started: %v", e.started)
	}
	opts, cmd := unitCommand(e.started[0])
	// --error-on=any: without it a refused signature is a warning, exit 0.
	if !slices.Equal(cmd, []string{"/usr/bin/apt-get", "update", "--error-on=any", "-o", "DPkg::Lock::Timeout=120"}) {
		t.Errorf("command: %v", cmd)
	}
	if !slices.Contains(opts, "--unit=cwnsb-job-update-refresh") || !slices.Contains(opts, "TimeoutStartSec=10min") {
		t.Errorf("options: %v", opts)
	}
	if st := e.status(); st.Refresh.State != "running" {
		t.Errorf("refresh state %q", st.Refresh.State)
	}
	// A second one while it runs.
	if _, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err == nil || err.Code != CodeJobRunning {
		t.Errorf("second refresh: %v", err)
	}

	refresh := apps.JobUnit(apps.UpdateRefreshJob)
	e.units[refresh] = "active"
	if st := e.status(); st.Refresh.State != "succeeded" || st.Refresh.Kind != "" {
		t.Errorf("refresh %+v", st.Refresh)
	}
	for section, kind := range map[string]string{
		"update: signed by another key":    updates.RefreshSignature,
		"update: a source does not answer": updates.RefreshUnreachable,
	} {
		e.units[refresh] = "failed"
		e.journal[refresh] = strings.Split(aptOutput(t, section), "\n")
		st := e.status()
		if st.Refresh.State != "failed" || st.Refresh.Kind != kind || len(st.Refresh.Log) == 0 {
			t.Errorf("%s: %+v", section, st.Refresh)
		}
	}
	// A failure apt did not explain is a failure all the same.
	e.journal[refresh] = []string{"cwnsb-job-update-refresh.service: Main process exited, code=killed, status=9/KILL"}
	if st := e.status(); st.Refresh.Kind != updates.RefreshOther || len(st.Refresh.Log) != 1 {
		t.Errorf("unexplained failure: %+v", st.Refresh)
	}

	// The lists are rewritten: a download of the release notes under way
	// would read them half way (R42). It is stopped; the page asks again,
	// and the notes wait for the end of the search.
	e3 := newUpdateEnv(t)
	notes := apps.JobUnit(apps.UpdateNotesJob)
	e3.units[notes] = "activating"
	if _, err := e3.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err != nil || len(e3.started) != 1 {
		t.Fatalf("refresh during the notes: %v, started %v", err, e3.started)
	}
	if _, ok := e3.units[notes]; ok {
		t.Error("the download of the notes still runs during the search")
	}
	// A finished download is left alone: its package is read next time.
	e4 := newUpdateEnv(t)
	e4.units[notes] = "active"
	if _, err := e4.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err != nil || e4.units[notes] != "active" {
		t.Errorf("finished notes: %v, unit %q", err, e4.units[notes])
	}

	// The download cannot be stopped: no search either, apt-get download
	// would read the lists half way (independent review of R42).
	e5 := newUpdateEnv(t)
	e5.units[notes] = "activating"
	e5.stopFails[notes] = true
	if _, err := e5.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err == nil || err.Code != CodeSystemBusy || len(e5.started) != 0 {
		t.Errorf("refresh with a download that does not stop: %v, started %v", err, e5.started)
	}

	// Not while an update installs.
	e2 := newUpdateEnv(t)
	e2.units[apps.JobUnit(apps.UpdateJob)] = "activating"
	if _, err := e2.ops.Dispatch(context.Background(), Request{Op: OpUpdateRefresh}); err == nil || err.Code != CodeJobRunning || len(e2.started) != 0 {
		t.Errorf("refresh during an update: %v, started %v", err, e2.started)
	}
}

const packageNews = "## 0.1.3\n\n- Updates from the interface.\n\n## 0.1.2\n\n- Docker can be started from the Applications page.\n"

func TestUpdateNotes(t *testing.T) {
	notes := apps.JobUnit(apps.UpdateNotesJob)
	ask := func(e *updateEnv, version string) (UpdateNotes, *Error) {
		args, _ := json.Marshal(UpdateNotesArgs{Version: version})
		res, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateNotes, Args: args})
		if err != nil {
			return UpdateNotes{}, err
		}
		return res.(UpdateNotes), nil
	}

	e := newUpdateEnv(t)
	e.news = packageNews
	// First call: the download starts, in its folder.
	res, err := ask(e, "0.1.3")
	if err != nil || res.State != "running" {
		t.Fatalf("first call: %+v %v", res, err)
	}
	if len(e.started) != 1 {
		t.Fatalf("units started: %v", e.started)
	}
	opts, cmd := unitCommand(e.started[0])
	if !slices.Equal(cmd, []string{"/usr/bin/apt-get", "download", "nasbuster=0.1.3"}) {
		t.Errorf("command: %v", cmd)
	}
	if !slices.Contains(opts, "WorkingDirectory="+updateNotesDir) || !slices.Contains(opts, "--unit=cwnsb-job-update-notes") {
		t.Errorf("options: %v", opts)
	}
	// While it runs: wait, do not start another.
	if res, err := ask(e, "0.1.3"); err != nil || res.State != "running" || len(e.started) != 1 {
		t.Fatalf("second call: %+v %v, started %d", res, err, len(e.started))
	}
	// Done: the notes the installed version (0.1.2) does not have.
	deb := updateNotesDir + "/nasbuster_0.1.3_arm64.deb"
	e.files.WriteFile(deb, []byte("deb"), 0o644)
	e.units[notes] = "active"
	res, err = ask(e, "0.1.3")
	if err != nil || res.State != "done" || res.Version != "0.1.3" {
		t.Fatalf("third call: %+v %v", res, err)
	}
	if !strings.Contains(res.Notes, "Updates from the interface") || strings.Contains(res.Notes, "## 0.1.2") {
		t.Errorf("notes: %q", res.Notes)
	}
	if !slices.Equal(e.unpacked, []string{deb}) {
		t.Errorf("unpacked: %v", e.unpacked)
	}
	// Nothing stays: neither the package, nor what was unpacked, nor the unit.
	for _, p := range e.files.Paths() {
		if strings.HasPrefix(p, updateNotesDir) {
			t.Errorf("left behind: %s", p)
		}
	}
	if _, ok := e.units[notes]; ok {
		t.Error("the notes unit was not forgotten")
	}
}

func TestUpdateNotesRefusalsAndFailures(t *testing.T) {
	notes := apps.JobUnit(apps.UpdateNotesJob)
	ask := func(e *updateEnv, version string) (UpdateNotes, *Error) {
		args, _ := json.Marshal(UpdateNotesArgs{Version: version})
		res, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateNotes, Args: args})
		if err != nil {
			return UpdateNotes{}, err
		}
		return res.(UpdateNotes), nil
	}
	for _, v := range []string{"", "0.1.3 --allow-unauthenticated", "../0.1.3", "1:0.1.3", "0.1.3\n"} {
		e := newUpdateEnv(t)
		if _, err := ask(e, v); err == nil || err.Code != CodeInvalidArgs || len(e.started) != 0 {
			t.Errorf("version %q: %v, started %v", v, err, e.started)
		}
	}
	// Only the version apt would install, and only if it is not there yet.
	for _, v := range []string{"0.1.2", "0.1.4", "9.9.9"} {
		e := newUpdateEnv(t)
		if _, err := ask(e, v); err == nil || err.Code != CodeUpdateNothing || len(e.started) != 0 {
			t.Errorf("version %q: %v, started %v", v, err, e.started)
		}
	}
	e := newUpdateEnv(t)
	e.policy = policyText("0.1.3", "0.1.3")
	if _, err := ask(e, "0.1.3"); err == nil || err.Code != CodeUpdateNothing {
		t.Errorf("up to date: %v", err)
	}
	e = newUpdateEnv(t)
	e.policy = policyText("0.1.3", "0.1.2")
	if _, err := ask(e, "0.1.2"); err == nil || err.Code != CodeUpdateNothing || len(e.started) != 0 {
		t.Errorf("an older version: %v, started %v", err, e.started)
	}

	// The download failed: said, and nothing stays.
	e = newUpdateEnv(t)
	e.units[notes] = "failed"
	e.journal[notes] = []string{"E: Failed to fetch https://example.invalid/nasbuster_0.1.3_arm64.deb  Could not resolve 'example.invalid'"}
	e.files.WriteFile(updateNotesDir+"/partial", nil, 0o644)
	if _, err := ask(e, "0.1.3"); err == nil || err.Code != CodeFailed || !strings.Contains(err.Message, "Could not resolve") {
		t.Errorf("failed download: %v", err)
	}
	if e.files.Exists(updateNotesDir+"/partial") || len(e.started) != 0 {
		t.Errorf("after a failed download: files %v, started %v", e.files.Paths(), e.started)
	}
	if _, ok := e.units[notes]; ok {
		t.Error("the failed unit was not forgotten")
	}

	// The package of another version is there (a newer release came out
	// meanwhile): never read as this one's notes.
	e = newUpdateEnv(t)
	e.news = packageNews
	e.units[notes] = "active"
	e.files.WriteFile(updateNotesDir+"/nasbuster_0.1.25_arm64.deb", []byte("deb"), 0o644)
	res, err := ask(e, "0.1.3")
	if err != nil || res.State != "running" || len(e.unpacked) != 0 || len(e.started) != 1 {
		t.Errorf("another version's package: %+v %v, unpacked %v, started %d", res, err, e.unpacked, len(e.started))
	}
	if e.files.Exists(updateNotesDir + "/nasbuster_0.1.25_arm64.deb") {
		t.Error("the other package stayed")
	}

	// The search for updates rewrites the lists: the download waits for its
	// end, without an error, and starts at the next call (R42).
	e = newUpdateEnv(t)
	e.units[apps.JobUnit(apps.UpdateRefreshJob)] = "activating"
	if res, err := ask(e, "0.1.3"); err != nil || res.State != "running" || len(e.started) != 0 {
		t.Errorf("during the search: %+v %v, started %v", res, err, e.started)
	}
	e.units[apps.JobUnit(apps.UpdateRefreshJob)] = "active"
	if res, err := ask(e, "0.1.3"); err != nil || res.State != "running" || len(e.started) != 1 {
		t.Errorf("after the search: %+v %v, started %v", res, err, e.started)
	}
	// systemd cannot say whether the search runs: no download.
	e = newUpdateEnv(t)
	e.showFails[apps.JobUnit(apps.UpdateRefreshJob)] = true
	if _, err := ask(e, "0.1.3"); err == nil || len(e.started) != 0 {
		t.Errorf("search state unknown: %v, started %v", err, e.started)
	}

	// A package without notes (built before them): an empty text, no error.
	e = newUpdateEnv(t)
	e.units[notes] = "active"
	e.files.WriteFile(updateNotesDir+"/nasbuster_0.1.3_arm64.deb", []byte("deb"), 0o644)
	if res, err := ask(e, "0.1.3"); err != nil || res.State != "done" || res.Notes != "" {
		t.Errorf("no notes in the package: %+v %v", res, err)
	}
}

func TestReboot(t *testing.T) {
	recovery := realOutput(t, "../storage/testdata/degraded.txtar", "mdstat-recovery.txt")
	cases := []struct {
		name  string
		setup func(e *updateEnv)
		code  string
	}{
		{"nothing under way", nil, ""},
		{"no md array at all", func(e *updateEnv) { e.ops.FS = fixture.Parse(nil) }, ""},
		{"an array at rest", func(e *updateEnv) {
			e.ops.FS = fixture.Parse([]byte("-- proc/mdstat --\n" + realOutput(t, "../storage/testdata/degraded.txtar", "mdstat-faulty.txt")))
		}, ""},
		{"an array rebuilds", func(e *updateEnv) { e.ops.FS = fixture.Parse([]byte("-- proc/mdstat --\n" + recovery)) }, CodeSystemBusy},
		{"an array is only checked", func(e *updateEnv) {
			e.ops.FS = fixture.Parse([]byte("-- proc/mdstat --\n" + strings.Replace(recovery, "recovery =", "check =", 1)))
		}, ""},
		{"an update installs", func(e *updateEnv) { e.units[apps.JobUnit(apps.UpdateJob)] = "activating" }, CodeJobRunning},
		{"a copy runs", func(e *updateEnv) { e.units[apps.JobUnit("import-photos")] = "activating" }, CodeSystemBusy},
		{"redundancy is being restored", func(e *updateEnv) { e.units[apps.JobUnit("balance-tank")] = "activating" }, CodeSystemBusy},
		{"a scrub runs (resumed after the restart)", func(e *updateEnv) { e.units[apps.JobUnit("scrub-tank")] = "activating" }, ""},
		{"systemd does not list its units", func(e *updateEnv) { e.listFails = true }, CodeFailed},
		// apt run from a terminal: a restart would leave packages half installed.
		{"another package tool is at work", func(e *updateEnv) { e.audit = aptOutput(t, "audit: another dpkg is at work") }, CodeSystemBusy},
		{"dpkg does not answer", func(e *updateEnv) { e.auditFails = true }, CodeFailed},
		// A cut installation does not forbid the restart: nothing is at work.
		{"an installation was cut", func(e *updateEnv) { e.audit = aptOutput(t, "audit: half configured") }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newUpdateEnv(t)
			if c.setup != nil {
				c.setup(e)
			}
			_, err := e.ops.Dispatch(context.Background(), Request{Op: OpReboot})
			switch {
			case c.code == "" && (err != nil || e.reboots != 1):
				t.Fatalf("err %v, reboots %d", err, e.reboots)
			case c.code != "" && (err == nil || err.Code != c.code || e.reboots != 0):
				t.Fatalf("got %v (reboots %d), want %s", err, e.reboots, c.code)
			}
		})
	}
}

func TestUpdateJobsHaveTheirOwnTimeLimits(t *testing.T) {
	for job, want := range map[string]string{apps.UpdateJob: "3h", apps.UpdateRefreshJob: "10min", apps.UpdateNotesJob: "10min"} {
		if got := jobTimeout(job); got != want {
			t.Errorf("jobTimeout(%q) = %s, want %s", job, got, want)
		}
	}
	if !apps.ValidJob(apps.UpdateJob) || apps.ValidJob("update-x") {
		t.Error("apps.ValidJob: the update job must be readable, and nothing near it")
	}
}

// A pool operation that waits for the update lock gives up with its request,
// rather than after the operation that holds the lock (R36).
func TestPoolOperationStopsWaitingWithItsRequest(t *testing.T) {
	e := newUpdateEnv(t)
	if err := e.ops.updateMu.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.ops.updateMu.unlock)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ran := false
	done := make(chan *Error, 1)
	go func() {
		_, err := e.ops.exclusive(ctx, "tank", func() (any, *Error) { ran = true; return nil, nil })
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || ran {
			t.Fatalf("err = %v, ran = %v", err, ran)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after its request ended")
	}
	// Given up: the pool is free again.
	if unlock, err := e.ops.lockPool("tank"); err != nil {
		t.Fatalf("pool still held: %v", err)
	} else {
		unlock()
	}
}

// Unpacking the release notes (dpkg-deb, up to 2 minutes) holds the notes'
// folder only: a pool operation does not wait behind it (R36).
func TestNotesDoNotHoldPoolOperations(t *testing.T) {
	e := newUpdateEnv(t)
	e.news = packageNews
	e.files.WriteFile(updateNotesDir+"/nasbuster_0.1.3_arm64.deb", []byte("deb"), 0o644)
	e.units[apps.JobUnit(apps.UpdateNotesJob)] = "active"
	inside, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	e.run.Handle("dpkg-deb", func(args []string) (sysexec.Result, error) {
		close(inside)
		<-release
		return sysexec.Result{}, nil
	})
	notesDone := make(chan *Error, 1)
	go func() {
		_, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateNotes, Args: json.RawMessage(`{"version":"0.1.3"}`)})
		notesDone <- err
	}()
	select {
	case <-inside:
	case <-time.After(5 * time.Second):
		t.Fatal("the notes never reached dpkg-deb")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ran := false
	if _, err := e.ops.exclusive(ctx, "tank", func() (any, *Error) { ran = true; return nil, nil }); err != nil || !ran {
		t.Fatalf("pool operation behind the notes: err = %v, ran = %v", err, ran)
	}
	releaseOnce()
	if err := <-notesDone; err != nil {
		t.Fatalf("notes: %v", err)
	}
}

// The two locks at work together (R39), with requests held on channels and
// released in a cleanup. One way: an update asked while a pool operation
// runs is refused, and names the pool.
func TestUpdateRefusedWhileAPoolOperationRuns(t *testing.T) {
	e := newUpdateEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	opDone := make(chan *Error, 1)
	go func() {
		_, err := e.ops.exclusive(context.Background(), "tank", func() (any, *Error) {
			close(inside)
			<-release
			return nil, nil
		})
		opDone <- err
	}()
	select {
	case <-inside:
	case <-time.After(5 * time.Second):
		t.Fatal("the pool operation never started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := e.ops.Dispatch(ctx, Request{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"system"}`)})
	if err == nil || err.Code != CodeSystemBusy || !reflect.DeepEqual(err.Params["pools"], []string{"tank"}) {
		t.Fatalf("update during a pool operation: %v (%+v)", err, err)
	}
	if len(e.started) != 0 {
		t.Fatalf("started: %v", e.started)
	}
	releaseOnce()
	if err := <-opDone; err != nil {
		t.Fatal(err)
	}
}

// The other way: a pool operation asked while an update is starting waits
// for the start, then sees the update and is refused; it never runs in the
// gap between the update's checks and its unit.
func TestPoolOperationWaitsForAnUpdateThatStarts(t *testing.T) {
	e := newUpdateEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	e.run.Handle("systemd-run", func(args []string) (sysexec.Result, error) {
		close(inside)
		<-release
		e.started = append(e.started, args)
		e.units[apps.JobUnit(apps.UpdateJob)] = "activating"
		return sysexec.Result{}, nil
	})
	startDone := make(chan *Error, 1)
	go func() {
		_, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: json.RawMessage(`{"action":"system"}`)})
		startDone <- err
	}()
	select {
	case <-inside:
	case <-time.After(5 * time.Second):
		t.Fatal("the update never reached its unit")
	}
	ran := false
	opDone := make(chan *Error, 1)
	go func() {
		_, err := e.ops.exclusive(context.Background(), "tank", func() (any, *Error) { ran = true; return nil, nil })
		opDone <- err
	}()
	// Without the lock, the operation would run now, before the unit.
	select {
	case err := <-opDone:
		t.Fatalf("the pool operation did not wait for the update: err = %v, ran = %v", err, ran)
	case <-time.After(100 * time.Millisecond):
	}
	releaseOnce()
	if err := <-startDone; err != nil {
		t.Fatal(err)
	}
	if err := <-opDone; err == nil || err.Code != CodeUpdating || ran {
		t.Fatalf("pool operation after the start: err = %v, ran = %v", err, ran)
	}
}
