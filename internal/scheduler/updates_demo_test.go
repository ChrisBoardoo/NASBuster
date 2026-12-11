// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/updates"
)

// The whole path on the emulated Pi: the real helper, the demo's apt and
// dpkg (which follow the outputs of the real ones), and the daemon's state.
func TestUpdatesOnTheEmulatedPi(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	step := func(after time.Duration, force bool) UpdateState {
		t.Helper()
		f.clock = f.clock.Add(after)
		state, err := StepUpdates(ctx, f.st, f.hc, f.clock, force)
		if err != nil {
			t.Fatal(err)
		}
		if state.StatusError != "" {
			t.Fatalf("reading failed: %s", state.StatusError)
		}
		return state
	}
	refuses := func(err error, code string) *helper.Error {
		t.Helper()
		var he *helper.Error
		if !errors.As(err, &he) || he.Code != code {
			t.Fatalf("got %v, want %s", err, code)
		}
		return he
	}

	// Up to date. The scheduler reads apt and fetches its lists.
	f.sched.Tick(ctx)
	state := step(10*time.Second, false)
	if state.Available() || state.Refreshing || state.RefreshedAt == 0 || state.RefreshError != "" {
		t.Fatalf("at start: %+v", state)
	}
	if s := state.Status; s.Installed != "0.1.1" || len(s.Changes) != 0 || s.Interrupted || s.Reboot.Advised || s.Reboot.Running != "6.12.47+rpt-rpi-v8" {
		t.Fatalf("at start: %+v", s)
	}

	// A new version is published: apt knows only after the next fetch.
	f.demo.PublishUpdate()
	if state = step(time.Minute, true); state.Available() {
		t.Fatal("apt knew before fetching its lists")
	}
	if _, err := RefreshUpdates(ctx, f.st, f.hc, f.clock); err != nil {
		t.Fatal(err)
	}
	state = step(10*time.Second, false)
	s := state.Status
	if !state.Available() || s.Candidate != "0.1.2" || state.RefreshError != "" {
		t.Fatalf("after the fetch: %+v", state)
	}
	var names []string
	for _, c := range s.Changes {
		names = append(names, c.Name)
	}
	if want := []string{"linux-image-6.12.62+rpt-rpi-2712", "linux-image-6.12.62+rpt-rpi-v8", "linux-image-rpi-2712",
		"linux-image-rpi-v8", "nasbuster", "raspi-firmware"}; !slices.Equal(names, want) {
		t.Fatalf("changes = %v", names)
	}
	if nb := s.Changes[4]; nb.From != "0.1.1" || nb.To != "0.1.2" || nb.Origin != "NasBuster:stable" {
		t.Fatalf("NasBuster's line = %+v", nb)
	}
	// Three packages wait for a removal nobody does from here: said, with
	// the package that would go.
	if !slices.Equal(s.KeptBack, []string{"libcamera-ipa", "librpicam-app1", "rpicam-apps-core"}) || !slices.Equal(s.Blocking, []string{"libcamera0.7"}) {
		t.Fatalf("kept back %v, blocking %v", s.KeptBack, s.Blocking)
	}
	// The release notes come from the package itself, downloaded in a unit.
	if state.NotesState != "fetching" {
		t.Fatalf("notes: %q", state.NotesState)
	}
	state = step(5*time.Second, false)
	if state.NotesState != "done" || !strings.Contains(state.Notes, "## 0.1.2") || strings.Contains(state.Notes, "## 0.1.1") {
		t.Fatalf("notes: %q %q", state.NotesState, state.Notes)
	}
	if left, _ := f.demo.Files.ReadDir("/var/lib/cwnsb-helper/update-notes"); len(left) != 0 {
		t.Fatalf("the downloaded package was left behind: %v", left)
	}

	// Nothing starts while Docker is being installed, nor does the NAS restart.
	if err := f.hc.Call(ctx, helper.OpEngineInstall, helper.EngineInstallArgs{Pool: "tank"}, nil); err != nil {
		t.Fatal(err)
	}
	he := refuses(StartUpdate(ctx, f.st, f.hc, updates.ActionNasBuster, "alice", f.clock), helper.CodeSystemBusy)
	if fmt.Sprint(he.Params["jobs"]) != "["+apps.EngineJob+"]" {
		t.Fatalf("params = %v", he.Params)
	}
	refuses(f.hc.Call(ctx, helper.OpReboot, nil, nil), helper.CodeSystemBusy)
	f.clock = f.clock.Add(time.Minute)

	// NasBuster alone.
	if err := StartUpdate(ctx, f.st, f.hc, updates.ActionNasBuster, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	refuses(StartUpdate(ctx, f.st, f.hc, updates.ActionSystem, "alice", f.clock), helper.CodeJobRunning)
	if state = step(5*time.Second, false); state.Pending == nil || state.Last != nil {
		t.Fatalf("while it installs: %+v", state)
	}
	var job apps.Job
	if err := f.hc.Call(ctx, helper.OpAppJob, helper.JobArgs{Job: apps.UpdateJob}, &job); err != nil || job.State != "running" || len(job.Log) == 0 {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	state = step(10*time.Second, false)
	if state.Pending != nil || state.Last == nil || !state.Last.OK || state.Last.To != "0.1.2" || state.Available() || len(state.Status.Changes) != 5 {
		t.Fatalf("after the update: last %+v, status %+v", state.Last, state.Status)
	}
	if e := lastAudit(t, f.st, "system.update"); e.Actor != "alice" || e.Result != "ok" || e.Detail != "nasbuster: 0.1.1 -> 0.1.2" {
		t.Fatalf("activity log = %+v", e)
	}
	refuses(StartUpdate(ctx, f.st, f.hc, updates.ActionNasBuster, "alice", f.clock), helper.CodeUpdateNothing)

	// The system: a new kernel comes with it, and a restart is advised.
	if err := StartUpdate(ctx, f.st, f.hc, updates.ActionSystem, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	state = step(25*time.Second, false)
	if state.Last == nil || !state.Last.OK || len(state.Status.Changes) != 0 || len(state.Status.KeptBack) != 3 {
		t.Fatalf("after the system update: last %+v, status %+v", state.Last, state.Status)
	}
	if r := state.Status.Reboot; !r.Advised || r.Running != "6.12.47+rpt-rpi-v8" || r.Newest != "6.12.62+rpt-rpi-v8" {
		t.Fatalf("restart advice = %+v", r)
	}
	if err := f.hc.Call(ctx, helper.OpReboot, nil, nil); err != nil {
		t.Fatal(err)
	}
	if r := step(time.Minute, true).Status.Reboot; r.Advised || r.Running != "6.12.62+rpt-rpi-v8" {
		t.Fatalf("after the restart: %+v", r)
	}

	// A power cut during an installation: said, nothing else starts, and one
	// button finishes it.
	if err := f.demo.Fault("cutupdate", ""); err != nil {
		t.Fatal(err)
	}
	f.demo.PublishUpdate() // same repository; apt's lists already have it
	if state = step(time.Minute, true); !state.Status.Interrupted {
		t.Fatalf("interruption not seen: %+v", state.Status)
	}
	refuses(StartUpdate(ctx, f.st, f.hc, updates.ActionSystem, "alice", f.clock), helper.CodeUpdateInterrupted)
	if err := StartUpdate(ctx, f.st, f.hc, updates.ActionConfigure, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	state = step(10*time.Second, false)
	if state.Last == nil || !state.Last.OK || state.Last.Action != updates.ActionConfigure || state.Status.Interrupted {
		t.Fatalf("after finishing: last %+v, status %+v", state.Last, state.Status)
	}
	refuses(StartUpdate(ctx, f.st, f.hc, updates.ActionConfigure, "alice", f.clock), helper.CodeUpdateNothing)

	// A search that reaches no source: said with apt's own lines, and what
	// was known stays.
	if err := f.demo.Fault("failcheck", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshUpdates(ctx, f.st, f.hc, f.clock); err != nil {
		t.Fatal(err)
	}
	state = step(10*time.Second, false)
	if state.Refreshing || state.RefreshError != updates.RefreshUnreachable || len(state.RefreshLog) == 0 ||
		!strings.HasPrefix(state.RefreshLog[0], "E: Failed to fetch ") || state.Status.Installed != "0.1.2" {
		t.Fatalf("after a failed search: %+v", state)
	}
}
