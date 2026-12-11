// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/helper"
)

// updateEnv is the demo with a fixed clock: the units of the emulated Pi end
// when the test advances it.
func updateEnv(t *testing.T) *env {
	t.Helper()
	e := newDemoEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	return e
}

func (e *env) update() updateView {
	e.t.Helper()
	var v updateView
	e.do("GET", "/api/v1/system/update", nil, http.StatusOK, &v)
	return v
}

// check searches for updates and waits for the answer.
func (e *env) check() updateView {
	e.t.Helper()
	e.do("POST", "/api/v1/system/update/check", nil, http.StatusAccepted, nil)
	if v := e.update(); !v.Checking {
		e.t.Fatalf("not checking: %+v", v)
	}
	e.advance(10 * time.Second)
	return e.update()
}

// From the screen's side, the whole way: the API, the daemon's state, the
// helper and the demo's apt (ADR-0041).
func TestUpdateFromTheScreen(t *testing.T) {
	e := updateEnv(t)
	if v := e.update(); v.ReadAt != 0 || v.Available || v.Changes == nil || v.KeptBack == nil || v.Job.Log == nil || v.CheckLog == nil {
		t.Fatalf("before any reading: %+v", v)
	}
	e.demoFault("newupdate")
	v := e.check()
	if a, r, _ := e.lastAudit(); a != "system.update_check" || r != "ok" {
		t.Fatalf("audit = %s %s", a, r)
	}
	if !v.Available || v.Installed != "0.1.1" || v.Candidate != "0.1.2" || v.Checking || v.CheckedAt == 0 || v.CheckError != "" || v.ReadAt == 0 {
		t.Fatalf("after the search: %+v", v)
	}
	if len(v.Changes) != 6 || !slices.Equal(v.KeptBack, []string{"libcamera-ipa", "librpicam-app1", "rpicam-apps-core"}) || !slices.Equal(v.Blocking, []string{"libcamera0.7"}) {
		t.Fatalf("packages: %+v, kept back %v, blocking %v", v.Changes, v.KeptBack, v.Blocking)
	}
	if v.Notes.State != "fetching" {
		t.Fatalf("notes = %+v", v.Notes)
	}
	e.advance(5 * time.Second)
	if v = e.update(); v.Notes.State != "done" || !strings.Contains(v.Notes.Text, "## 0.1.2") || strings.Contains(v.Notes.Text, "## 0.1.1") {
		t.Fatalf("notes = %+v", v.Notes)
	}

	// Only three words are accepted: never a package, never an option.
	for _, action := range []string{"", "full", "samba", "system --allow-downgrades", "dist-upgrade"} {
		if c := errCode(t, e, "POST", "/api/v1/system/update", map[string]string{"action": action}, http.StatusBadRequest); c != "validation.action" {
			t.Fatalf("action %q: %s", action, c)
		}
	}

	e.do("POST", "/api/v1/system/update", map[string]string{"action": "nasbuster"}, http.StatusAccepted, nil)
	if a, r, d := e.lastAudit(); a != "system.update_start" || r != "ok" || d != "" {
		t.Fatalf("audit = %s %s %s", a, r, d)
	}
	if c := errCode(t, e, "POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusConflict); c != "apps.job_running" {
		t.Fatalf("a second update: %s", c)
	}
	e.advance(5 * time.Second)
	if v = e.update(); v.Pending == nil || v.Pending.Action != "nasbuster" || v.Pending.Actor != "admin" || v.Job.State != "running" || len(v.Job.Log) == 0 || v.Last != nil {
		t.Fatalf("while it installs: %+v", v)
	}
	e.advance(10 * time.Second)
	v = e.update()
	if v.Pending != nil || v.Last == nil || !v.Last.OK || v.Last.From != "0.1.1" || v.Last.To != "0.1.2" || v.Installed != "0.1.2" || v.Available || v.Notes.State != "" {
		t.Fatalf("after the update: %+v", v)
	}
	// apt's output stays readable once it is over.
	if v.Job.State != "succeeded" || !slices.Contains(v.Job.Log, "Setting up nasbuster (0.1.2) ...") {
		t.Fatalf("job = %+v", v.Job)
	}
	if a, r, d := e.lastAudit(); a != "system.update" || r != "ok" || d != "nasbuster: 0.1.1 -> 0.1.2" {
		t.Fatalf("audit = %s %s %s", a, r, d)
	}
	if c := errCode(t, e, "POST", "/api/v1/system/update", map[string]string{"action": "nasbuster"}, http.StatusConflict); c != "system.update_nothing" {
		t.Fatalf("up to date: %s", c)
	}

	// The system, its new kernel, and the restart that is advised.
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusAccepted, nil)
	e.advance(25 * time.Second)
	if v = e.update(); v.Last == nil || !v.Last.OK || len(v.Changes) != 0 || !v.Reboot.Advised || v.Reboot.Newest != "6.12.62+rpt-rpi-v8" {
		t.Fatalf("after the system update: %+v", v)
	}
	for _, body := range []map[string]any{{}, {"confirm": "yes"}, {"confirm": true}} {
		var out struct{ Error apiError }
		status := http.StatusBadRequest
		e.do("POST", "/api/v1/system/reboot", body, status, &out)
		if out.Error.Code != "validation.confirm" && out.Error.Code != "validation.json" {
			t.Fatalf("restart with %v: %s", body, out.Error.Code)
		}
	}
	e.do("POST", "/api/v1/system/reboot", map[string]string{"confirm": "restart"}, http.StatusAccepted, nil)
	if a, r, _ := e.lastAudit(); a != "system.reboot" || r != "ok" {
		t.Fatalf("audit = %s %s", a, r)
	}
	if v = e.update(); v.Reboot.Advised || v.Reboot.Running != "6.12.62+rpt-rpi-v8" {
		t.Fatalf("after the restart: %+v", v.Reboot)
	}
}

// What the helper refuses reaches the screen with its reason: the task that
// an update or a restart would cut.
func TestUpdateRefusedWhileAnotherTaskRuns(t *testing.T) {
	e := updateEnv(t)
	e.createPool("tank", "mirror", demoSDA, demoSDD)
	e.demoFault("newupdate")
	e.check()
	e.do("POST", "/api/v1/apps/engine/install", map[string]any{"pool": "tank"}, http.StatusAccepted, nil)
	for _, c := range []struct {
		path string
		body map[string]string
	}{
		{"/api/v1/system/update", map[string]string{"action": "nasbuster"}},
		{"/api/v1/system/update", map[string]string{"action": "system"}},
		{"/api/v1/system/reboot", map[string]string{"confirm": "restart"}},
	} {
		var out struct{ Error apiError }
		e.do("POST", c.path, c.body, http.StatusConflict, &out)
		if jobs, _ := out.Error.Params["jobs"].([]any); out.Error.Code != "system.busy" || len(jobs) != 1 || jobs[0] != "engine" {
			t.Fatalf("%s %v: %+v", c.path, c.body, out.Error)
		}
	}
	if v := e.update(); v.Pending != nil {
		t.Fatalf("a refused update is pending: %+v", v.Pending)
	}
	// Docker installed: the update starts.
	e.advance(30 * time.Second)
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "nasbuster"}, http.StatusAccepted, nil)
}

// A power cut during an installation: the page says it, refuses anything
// else, and one action finishes it.
func TestInterruptedInstallationFromTheScreen(t *testing.T) {
	e := updateEnv(t)
	e.demoFault("newupdate")
	e.demoFault("cutupdate")
	if v := e.check(); !v.Interrupted || !v.Available {
		t.Fatalf("interruption not shown: %+v", v)
	}
	for _, action := range []string{"nasbuster", "system"} {
		if c := errCode(t, e, "POST", "/api/v1/system/update", map[string]string{"action": action}, http.StatusConflict); c != "system.update_interrupted" {
			t.Fatalf("%s: %s", action, c)
		}
	}
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "configure"}, http.StatusAccepted, nil)
	e.advance(10 * time.Second)
	if v := e.update(); v.Interrupted || v.Last == nil || !v.Last.OK || v.Last.Action != "configure" {
		t.Fatalf("after finishing: %+v", v)
	}
	if c := errCode(t, e, "POST", "/api/v1/system/update", map[string]string{"action": "configure"}, http.StatusConflict); c != "system.update_nothing" {
		t.Fatalf("nothing to finish: %s", c)
	}
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "nasbuster"}, http.StatusAccepted, nil)
}

// The two ends apt explains (R37): the lock held for the whole wait, and a
// removal NasBuster refuses. The page says why, and nothing was changed.
func TestFailedUpdatesFromTheScreen(t *testing.T) {
	for _, c := range []struct {
		fault, action, failure string
	}{
		{"lockupdate", "system", "locked"},
		{"lockupdate", "nasbuster", "locked"},
		{"removeupdate", "nasbuster", "removal"},
	} {
		t.Run(c.fault+" "+c.action, func(t *testing.T) {
			e := updateEnv(t)
			e.demoFault("newupdate")
			e.check()
			e.demoFault(c.fault)
			e.do("POST", "/api/v1/system/update", map[string]string{"action": c.action}, http.StatusAccepted, nil)
			e.advance(30 * time.Second)
			v := e.update()
			if v.Pending != nil || v.Last == nil || v.Last.OK || v.Last.Failure != c.failure || v.Job.State != "failed" || len(v.Job.Log) == 0 {
				t.Fatalf("after the failure: last %+v, job %+v", v.Last, v.Job)
			}
			if v.Installed != "0.1.1" || !v.Available || len(v.Changes) == 0 {
				t.Fatalf("something was installed: %+v", v)
			}
			if a, r, _ := e.lastAudit(); a != "system.update" || r != "error" {
				t.Fatalf("audit = %s %s", a, r)
			}
			// Once: the next try works.
			e.do("POST", "/api/v1/system/update", map[string]string{"action": c.action}, http.StatusAccepted, nil)
			e.advance(30 * time.Second)
			if v = e.update(); v.Last == nil || !v.Last.OK {
				t.Fatalf("the next try: %+v", v.Last)
			}
		})
	}
	// A removal concerns NasBuster's own package: "update the system" never
	// removes, and is not refused for it.
	e := updateEnv(t)
	e.demoFault("newupdate")
	e.check()
	e.demoFault("removeupdate")
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusAccepted, nil)
	e.advance(30 * time.Second)
	if v := e.update(); v.Last == nil || !v.Last.OK || v.Installed != "0.1.1" || !v.Available {
		t.Fatalf("system update with a removal waiting for NasBuster (kept back): last %+v, installed %s", v.Last, v.Installed)
	}
}

// A search that reaches no source says so, with apt's own lines, and keeps
// what was known.
func TestFailedSearchFromTheScreen(t *testing.T) {
	e := updateEnv(t)
	e.demoFault("newupdate")
	e.check()
	e.demoFault("failcheck")
	v := e.check()
	if v.Checking || v.CheckError != "unreachable" || len(v.CheckLog) == 0 || !strings.HasPrefix(v.CheckLog[0], "E: Failed to fetch ") || !v.Available || v.CheckedAt == 0 {
		t.Fatalf("after a failed search: %+v", v)
	}
	// The next one works: the failure is forgotten.
	if v = e.check(); v.CheckError != "" || len(v.CheckLog) != 0 {
		t.Fatalf("after a search that works: %+v", v)
	}
}

// A restart asked right after an update ended: its end is recorded first,
// while its unit can still tell (a restart takes the unit away).
func TestRestartRecordsAnEndedUpdateFirst(t *testing.T) {
	e := updateEnv(t)
	e.demoFault("newupdate")
	e.check()
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusAccepted, nil)
	e.advance(25 * time.Second) // over, and nobody has looked since
	e.do("POST", "/api/v1/system/reboot", map[string]string{"confirm": "restart"}, http.StatusAccepted, nil)
	var audit struct {
		Entries []struct{ Action, Result, Detail string }
	}
	e.do("GET", "/api/v1/audit?limit=2", nil, http.StatusOK, &audit)
	if len(audit.Entries) != 2 || audit.Entries[0].Action != "system.reboot" || audit.Entries[1].Action != "system.update" || audit.Entries[1].Result != "ok" {
		t.Fatalf("audit = %+v", audit.Entries)
	}
	if v := e.update(); v.Pending != nil || v.Last == nil || !v.Last.OK || v.Last.Action != "system" {
		t.Fatalf("after the restart: pending %+v, last %+v", v.Pending, v.Last)
	}
}

// statusFails is the demo's helper, except that apt cannot be read while
// fail is set: an update over whose end cannot be recorded.
type statusFails struct {
	helper.Client
	fail *atomic.Bool
}

func (s statusFails) Call(ctx context.Context, op string, args, result any) error {
	if op == helper.OpUpdateStatus && s.fail.Load() {
		return &helper.Error{Code: helper.CodeFailed, Message: "apt-cache policy: context deadline exceeded"}
	}
	return s.Client.Call(ctx, op, args, result)
}

// An update that ended but whose end cannot be recorded (apt cannot be
// read) refuses a restart by itself: the helper alone would let it through,
// and the restart would take away the unit that tells how it ended (R34).
func TestRestartRefusedWhileAnUpdateEndIsNotRecorded(t *testing.T) {
	var fail atomic.Bool
	var e *env
	e = newEnvWith(t, func(d *Deps) {
		d.DemoFault = func(kind, disk string) error { return e.sys.Fault(kind, disk) }
		d.Helper = statusFails{Client: d.Helper, fail: &fail}
	})
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.demoFault("newupdate")
	e.check()
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusAccepted, nil)
	e.advance(25 * time.Second) // over in the helper, not recorded here
	fail.Store(true)
	if c := errCode(t, e, "POST", "/api/v1/system/reboot", map[string]string{"confirm": "restart"}, http.StatusConflict); c != "apps.job_running" {
		t.Fatalf("restart with an end not recorded: %s", c)
	}
	if a, _, _ := e.lastAudit(); a == "system.reboot" {
		t.Fatal("the restart was asked of the helper")
	}
	// apt answers again: the end is recorded, then the restart goes.
	fail.Store(false)
	e.do("POST", "/api/v1/system/reboot", map[string]string{"confirm": "restart"}, http.StatusAccepted, nil)
	if v := e.update(); v.Pending != nil || v.Last == nil || !v.Last.OK {
		t.Fatalf("after the restart: pending %+v, last %+v", v.Pending, v.Last)
	}
}

// No restart while an update installs, and nothing an update would cut
// starts meanwhile.
func TestNothingStartsWhileAnUpdateInstalls(t *testing.T) {
	e := updateEnv(t)
	e.createPool("tank", "mirror", demoSDA, demoSDD)
	e.demoFault("newupdate")
	e.check()
	e.do("POST", "/api/v1/system/update", map[string]string{"action": "system"}, http.StatusAccepted, nil)
	e.advance(2 * time.Second)
	if c := errCode(t, e, "POST", "/api/v1/system/reboot", map[string]string{"confirm": "restart"}, http.StatusConflict); c != "apps.job_running" {
		t.Fatalf("restart during an update: %s", c)
	}
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/install", map[string]any{"pool": "tank"}, http.StatusConflict); c != "system.updating" {
		t.Fatalf("Docker's installation during an update: %s", c)
	}
	if v := e.update(); v.Pending == nil {
		t.Fatalf("the update is gone: %+v", v)
	}
	// Over: Docker installs.
	e.advance(30 * time.Second)
	if v := e.update(); v.Pending != nil || v.Last == nil || !v.Last.OK {
		t.Fatalf("after the update: %+v", v.Last)
	}
	e.do("POST", "/api/v1/apps/engine/install", map[string]any{"pool": "tank"}, http.StatusAccepted, nil)
}
