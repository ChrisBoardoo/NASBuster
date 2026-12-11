// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

// newDemoEnv is newEnv with the demo's fault route (POST /demo/faults).
func newDemoEnv(t *testing.T) *env {
	t.Helper()
	var e *env
	e = newEnvWith(t, func(d *Deps) {
		d.DemoFault = func(kind, disk string) error { return e.sys.Fault(kind, disk) }
	})
	return e
}

// installDocker installs Docker with its data on a pool, in the demo.
func (e *env) installDocker(pool string) {
	e.t.Helper()
	e.do("POST", "/api/v1/apps/engine/install", map[string]any{"pool": pool}, http.StatusAccepted, nil)
	e.advance(30 * time.Second)
	if !e.dockerRuns() {
		e.t.Fatal("Docker does not run after its installation")
	}
}

func (e *env) dockerRuns() bool {
	e.t.Helper()
	var engine helper.EngineStatus
	e.do("GET", "/api/v1/apps/engine", nil, http.StatusOK, &engine)
	return engine.Installed && engine.Active
}

// From the screen's side, the whole way through the API, the helper and the
// demo's docker.service: a mirror that lost a disk does not mount at boot,
// and Docker, whose data is on it, fails with its mount. The explicit
// degraded mount brings the pool back and starts Docker again (R7).
func TestDegradedMountStartsDockerAgain(t *testing.T) {
	e := newEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	e.installDocker("tank")

	if err := e.sys.Fault("unplug", demoSDA); err != nil {
		t.Fatal(err)
	}
	if e.dockerRuns() {
		t.Fatal("Docker runs while the pool of its data is not mounted")
	}
	var res struct {
		Mount helper.PoolMountResult
		Pool  poolView
	}
	e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, &res)
	if !res.Mount.Mounted || res.Mount.Stopped == nil || len(res.Mount.Stopped) != 0 || !res.Pool.Status.MountedDegraded {
		t.Fatalf("degraded mount = %+v %+v", res.Mount, res.Pool.Status)
	}
	if !e.dockerRuns() {
		t.Fatal("Docker was not started again with its pool")
	}
}

// A disk of a parity pool pulled out while the Pi is off (the Pi 5 on
// 2026-12-09): at boot the array waits, inactive, and Debian's
// mdadm-last-resort timer runs it degraded about 30 s later; its mount and
// Docker follow. Meanwhile nothing to click: no degraded mount offered, and
// one asked for is refused, so it never races Debian (R24, R25).
func TestParityDiskPulledWhileOff(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.createPool("tank", "parity1", demoSDA, demoSDC, demoSDD)
	e.installDocker("tank")

	e.do("POST", "/api/v1/demo/faults", map[string]any{"kind": "unplugoff", "disk": demoSDC}, http.StatusNoContent, nil)
	st := e.pool("tank").Status
	if st.Mounted || !st.StartingDegraded || st.CanMountDegraded || st.CanReassemble {
		t.Fatalf("at boot = %+v", st)
	}
	if e.dockerRuns() {
		t.Fatal("Docker runs while the pool of its data is not mounted")
	}
	if c := errCode(t, e, "POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusConflict); c != "storage.pool_starting" {
		t.Fatalf("degraded mount while Debian starts the array: %s", c)
	}
	e.advance(20 * time.Second)
	if st = e.pool("tank").Status; st.Mounted || !st.StartingDegraded {
		t.Fatalf("20 s after boot = %+v", st)
	}
	e.advance(15 * time.Second)
	st = e.pool("tank").Status
	if !st.Mounted || st.StartingDegraded || st.CanMountDegraded || st.MD == nil || !st.MD.Degraded() || st.Health != storage.HealthDegraded {
		t.Fatalf("after the last resort = %+v md=%+v", st, st.MD)
	}
	if !e.dockerRuns() {
		t.Fatal("Docker did not start with the pool of its data")
	}
}

// The disk is plugged back before Debian's timer fires: udev's incremental
// assembly adds it to the inactive array, which runs at once with every
// member, and the timer is stopped with it. Nothing degraded, nothing owed.
func TestParityDiskBackBeforeDebiansLastResort(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.createPool("tank", "parity1", demoSDA, demoSDC, demoSDD)
	e.installDocker("tank")
	e.fault("unplugoff", demoSDC)
	e.advance(10 * time.Second)
	e.fault("replug", demoSDC)
	st := e.pool("tank").Status
	if !st.Mounted || st.StartingDegraded || st.CanResume || st.MD == nil || st.MD.Degraded() || st.Health != storage.HealthOK {
		t.Fatalf("all back before the timer = %+v md=%+v", st, st.MD)
	}
	if !e.dockerRuns() {
		t.Fatal("Docker did not start with the pool of its data")
	}
	e.advance(30 * time.Second) // the timer was stopped: nothing changes
	if st = e.pool("tank").Status; !st.Mounted || st.MD.Degraded() {
		t.Fatalf("after the timer's time = %+v md=%+v", st, st.MD)
	}
}

// Docker is slow to start: the helper's wait ends before it is ready. The
// pool is mounted all the same, and the answer names the service that does
// not run yet (R11), down to the activity log. It runs a moment later.
func TestDegradedMountNamesDockerWhenItDoesNotStart(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	e.installDocker("tank")
	if err := e.sys.Fault("unplug", demoSDA); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/api/v1/demo/faults", map[string]any{"kind": "slowdocker"}, http.StatusNoContent, nil)

	var res struct {
		Mount helper.PoolMountResult
		Pool  poolView
	}
	e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, &res)
	if !res.Mount.Mounted || !slices.Equal(res.Mount.Stopped, []string{"docker.service"}) || !res.Pool.Status.Mounted {
		t.Fatalf("degraded mount = %+v", res.Mount)
	}
	if e.dockerRuns() {
		t.Fatal("Docker runs although its start is not over")
	}
	var audit struct {
		Entries []struct{ Action, Detail string }
	}
	e.do("GET", "/api/v1/audit?limit=1", nil, http.StatusOK, &audit)
	if len(audit.Entries) != 1 || audit.Entries[0].Action != "pool.mount_degraded" || audit.Entries[0].Detail != "not running: docker.service" {
		t.Fatalf("audit = %+v", audit.Entries)
	}
	e.advance(31 * time.Second)
	if !e.dockerRuns() {
		t.Fatal("Docker never came up after its slow start")
	}
}

// "Take it back" remounts the pool: systemd stops Docker with the mount, and
// the helper starts it again once the pool is back (ADR-0027). The answer
// names it when it does not come back in time.
func TestResumeStartsDockerAgain(t *testing.T) {
	for _, slow := range []bool{false, true} {
		e := newDemoEnv(t)
		e.setup()
		start := time.Now()
		e.sys.Clock = func() time.Time { return start }
		e.createPool("tank", "mirror", demoSDC, demoSDA)
		e.installDocker("tank")
		e.fault("unplug", demoSDA)
		e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, nil)
		e.fault("replug", demoSDA)
		if !e.dockerRuns() {
			t.Fatal("Docker does not run on the pool mounted degraded")
		}
		want := []string{}
		if slow {
			e.do("POST", "/api/v1/demo/faults", map[string]any{"kind": "slowdocker"}, http.StatusNoContent, nil)
			want = []string{"docker.service"}
		}
		var res struct{ Resume helper.PoolResumeResult }
		e.do("POST", "/api/v1/storage/pools/tank/resume", map[string]any{"confirm": "tank"}, http.StatusAccepted, &res)
		if !res.Resume.Remounted || res.Resume.Stopped == nil || !slices.Equal(res.Resume.Stopped, want) {
			t.Fatalf("slow %v: resume = %+v", slow, res.Resume)
		}
		if e.dockerRuns() == slow {
			t.Fatalf("slow %v: Docker runs: %v", slow, !slow)
		}
	}
}

// A hub cut on a parity pool: the reassembly unmounts the broken array, which
// stops Docker, and starts it again with the pool (ADR-0032).
func TestReassembleStartsDockerAgain(t *testing.T) {
	for _, slow := range []bool{false, true} {
		e := newDemoEnv(t)
		e.setup()
		start := time.Now()
		e.sys.Clock = func() time.Time { return start }
		e.createPool("tank", "parity1", demoSDA, demoSDC, demoSDD)
		e.installDocker("tank")
		for _, kind := range []string{"unplug", "replug"} {
			e.fault(kind, demoSDC)
			e.fault(kind, demoSDD)
		}
		want := []string{}
		if slow {
			e.do("POST", "/api/v1/demo/faults", map[string]any{"kind": "slowdocker"}, http.StatusNoContent, nil)
			want = []string{"docker.service"}
		}
		var res struct{ Reassemble helper.PoolReassembleResult }
		e.do("POST", "/api/v1/storage/pools/tank/reassemble", map[string]any{"confirm": "tank"}, http.StatusAccepted, &res)
		if !res.Reassemble.Mounted || res.Reassemble.Stopped == nil || !slices.Equal(res.Reassemble.Stopped, want) {
			t.Fatalf("slow %v: reassemble = %+v", slow, res.Reassemble)
		}
		if e.dockerRuns() == slow {
			t.Fatalf("slow %v: Docker runs: %v", slow, !slow)
		}
		e.advance(31 * time.Second)
		if !e.dockerRuns() {
			t.Fatalf("slow %v: Docker never came up after the reassembly", slow)
		}
	}
}

// waitRecorder notes, for each helper operation, how long the API was ready
// to wait for it.
type waitRecorder struct {
	helper.Client
	mu    sync.Mutex
	waits map[string]time.Duration
}

func (c *waitRecorder) Call(ctx context.Context, op string, args any, result any) error {
	if until, ok := ctx.Deadline(); ok {
		c.mu.Lock()
		c.waits[op] = time.Until(until)
		c.mu.Unlock()
	}
	return c.Client.Call(ctx, op, args, result)
}

// The repairs that remount a pool are waited for longer than the helper may
// take when each of its steps goes to its limit: an API that gives up first
// answers 502 to a repair that worked, and never names the services that did
// not come back with the pool.
func TestRemountsAreWaitedForLongerThanTheHelperMayTake(t *testing.T) {
	newEnv := func() (*env, *waitRecorder) {
		rec := &waitRecorder{waits: map[string]time.Duration{}}
		e := newEnvWith(t, func(d *Deps) {
			rec.Client = d.Helper
			d.Helper = rec
		})
		e.setup()
		return e, rec
	}
	waited := func(rec *waitRecorder, op string) {
		t.Helper()
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if w, asked := rec.waits[op]; !asked || w <= helper.RemountBudget {
			t.Fatalf("%s: the API waits %v (asked for: %v), the helper may take %v", op, w, asked, helper.RemountBudget)
		}
	}

	e, rec := newEnv()
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	e.fault("unplug", demoSDA)
	e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, nil)
	waited(rec, helper.OpPoolMountDegraded)
	e.fault("replug", demoSDA)
	e.do("POST", "/api/v1/storage/pools/tank/resume", map[string]any{"confirm": "tank"}, http.StatusAccepted, nil)
	waited(rec, helper.OpPoolResume)

	e, rec = newEnv()
	e.createPool("tank", "parity1", demoSDA, demoSDC, demoSDD)
	for _, kind := range []string{"unplug", "replug"} {
		e.fault(kind, demoSDC)
		e.fault(kind, demoSDD)
	}
	e.do("POST", "/api/v1/storage/pools/tank/reassemble", map[string]any{"confirm": "tank"}, http.StatusAccepted, nil)
	waited(rec, helper.OpPoolReassemble)
}

// The demo's fault route takes no disk for "slowdocker", and still refuses
// what it does not know.
func TestDemoFaultWithoutADisk(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	for _, body := range []map[string]any{{"kind": "slowdocker", "disk": demoSDA}, {"kind": "stopdocker", "disk": demoSDA}, {"kind": "unplug"}, {"kind": "reboot"}} {
		if c := errCode(t, e, "POST", "/api/v1/demo/faults", body, http.StatusBadRequest); c != "validation.fault" {
			t.Fatalf("%v: %s", body, c)
		}
	}
}

// fault breaks something in the demo, and stops the test if the demo refuses.
func (e *env) fault(kind, disk string) {
	e.t.Helper()
	if err := e.sys.Fault(kind, disk); err != nil {
		e.t.Fatalf("fault %s on %s: %v", kind, disk, err)
	}
}

// dockerEnv is the demo with Docker installed on the mirror "tank".
func dockerEnv(t *testing.T) *env {
	t.Helper()
	e := newDemoEnv(t)
	e.setup()
	start := time.Now()
	e.sys.Clock = func() time.Time { return start }
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	e.installDocker("tank")
	return e
}

// demoFault asks the demo's fault route for a fault that names no disk.
func (e *env) demoFault(kind string) {
	e.t.Helper()
	e.do("POST", "/api/v1/demo/faults", map[string]any{"kind": kind}, http.StatusNoContent, nil)
}

// lastAudit reads the latest entry of the activity log.
func (e *env) lastAudit() (action, result, detail string) {
	e.t.Helper()
	var audit struct {
		Entries []struct{ Action, Result, Detail string }
	}
	e.do("GET", "/api/v1/audit?limit=1", nil, http.StatusOK, &audit)
	if len(audit.Entries) != 1 {
		e.t.Fatalf("audit = %+v", audit.Entries)
	}
	return audit.Entries[0].Action, audit.Entries[0].Result, audit.Entries[0].Detail
}

// Docker is installed and stopped while its pool is mounted (stopped by hand,
// crashed, or left behind by a repair): "Start Docker" starts it (R15).
func TestStartDocker(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	if e.dockerRuns() {
		t.Fatal("Docker runs although it was stopped")
	}
	var res struct{ Start helper.EngineStartResult }
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res)
	if !res.Start.Active || res.Start.State != "active" || res.Start.Pool != "tank" || !e.dockerRuns() {
		t.Fatalf("start = %+v", res.Start)
	}
	if action, result, _ := e.lastAudit(); action != "apps.engine_start" || result != "ok" {
		t.Fatalf("audit = %s %s", action, result)
	}
	// Asked again while it runs: nothing to do, and no error.
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res)
	if !res.Start.Active {
		t.Fatalf("second start = %+v", res.Start)
	}
}

// A slow start is not a failure: the answer says Docker is still starting,
// and it runs a moment later.
func TestStartDockerSlow(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	e.demoFault("slowdocker")
	var res struct{ Start helper.EngineStartResult }
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res)
	if res.Start.Active || res.Start.State != "activating" || e.dockerRuns() {
		t.Fatalf("slow start = %+v", res.Start)
	}
	if action, result, detail := e.lastAudit(); action != "apps.engine_start" || result != "ok" || detail != "still starting" {
		t.Fatalf("audit = %s %s %q", action, result, detail)
	}
	e.advance(31 * time.Second)
	if !e.dockerRuns() {
		t.Fatal("Docker never came up after its slow start")
	}
}

// Docker's start job fails: an error that says so, down to the activity log.
// A second try that works is taken.
func TestStartDockerFails(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	e.demoFault("faildocker")
	var failed struct {
		Error struct {
			Code   string
			Params map[string]any
		}
	}
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway, &failed)
	if failed.Error.Code != "apps.engine_start_failed" || failed.Error.Params["state"] != "failed" || failed.Error.Params["result"] != "exit-code" || e.dockerRuns() {
		t.Fatalf("failed start = %+v", failed.Error)
	}
	if action, result, detail := e.lastAudit(); action != "apps.engine_start" || result != "error" || detail != "docker.service: failed (exit-code)" {
		t.Fatalf("audit = %s %s %q", action, result, detail)
	}
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
	if !e.dockerRuns() {
		t.Fatal("Docker does not run after the second try")
	}
}

// Debian's docker.service allows 3 starts a minute, the installation's
// included: the fourth is refused by systemd, and the answer says why. The
// limit is not lifted: a minute after the first start, Docker starts again.
func TestStartDockerRefusedByTheStartLimit(t *testing.T) {
	e := dockerEnv(t) // the installation started Docker: one
	for i := 2; i <= 3; i++ {
		e.demoFault("stopdocker")
		e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
		if !e.dockerRuns() {
			t.Fatalf("start %d of the minute: Docker does not run", i)
		}
	}
	e.demoFault("stopdocker")
	var refused struct {
		Error struct {
			Code   string
			Params map[string]any
		}
	}
	for try := 1; try <= 2; try++ { // asked again at once: still refused
		e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusConflict, &refused)
		if refused.Error.Code != "apps.engine_start_limit" || refused.Error.Params["state"] != "failed" || refused.Error.Params["result"] != "start-limit-hit" {
			t.Fatalf("fourth start of the minute, try %d = %+v", try, refused.Error)
		}
		if e.dockerRuns() {
			t.Fatal("Docker runs although systemd refused its start")
		}
	}
	if action, result, detail := e.lastAudit(); action != "apps.engine_start" || result != "error" || detail != "docker.service: failed (start-limit-hit)" {
		t.Fatalf("audit = %s %s %q", action, result, detail)
	}
	e.advance(61 * time.Second)
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
	if !e.dockerRuns() {
		t.Fatal("Docker does not start once the minute is over")
	}
}

// A start that systemd refuses for the limit does not use up the fault armed
// for Docker's next start: that start has not happened.
func TestStartLimitLeavesTheNextStartArmed(t *testing.T) {
	e := dockerEnv(t)
	for i := 2; i <= 3; i++ {
		e.demoFault("stopdocker")
		e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
	}
	e.demoFault("stopdocker")
	e.demoFault("faildocker")
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusConflict); c != "apps.engine_start_limit" {
		t.Fatalf("fourth start of the minute: %s", c)
	}
	e.advance(61 * time.Second)
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway); c != "apps.engine_start_failed" {
		t.Fatalf("the start armed to fail, once the minute is over: %s", c)
	}
}

// The pool that holds Docker's data is down (a mirror that lost a disk does
// not mount): Docker is not started without it, whatever the page shows.
func TestStartDockerRefusedWithoutItsPool(t *testing.T) {
	e := dockerEnv(t)
	e.fault("unplug", demoSDA)
	var refused struct {
		Error struct {
			Code   string
			Params map[string]any
		}
	}
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusConflict, &refused)
	if refused.Error.Code != "storage.pool_not_mounted" || refused.Error.Params["pool"] != "tank" {
		t.Fatalf("start without the pool = %+v", refused.Error)
	}
	if e.dockerRuns() {
		t.Fatal("Docker runs without its pool")
	}
	// Mounted in degraded mode, the pool is there: Docker came back with it
	// (R7), and can be started again if it stops.
	e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, nil)
	e.demoFault("stopdocker")
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
	if !e.dockerRuns() {
		t.Fatal("Docker does not run on the pool mounted degraded")
	}
}

// gateRunner holds the helper at one command (the disk scan of a resume, made
// while the pool is unmounted) until the test lets it go.
type gateRunner struct {
	sysexec.Runner
	armed            atomic.Bool
	reached, release chan struct{}
}

func (g *gateRunner) Run(ctx context.Context, name string, args ...string) (sysexec.Result, error) {
	if name == "btrfs" && slices.Equal(args, []string{"device", "scan"}) && g.armed.CompareAndSwap(true, false) {
		close(g.reached)
		<-g.release
	}
	return g.Runner.Run(ctx, name, args...)
}

// "Start Docker" asked while a repair has the pool of its data unmounted: the
// helper's lock on the pool answers "busy" (409), and Docker is not started
// on the bare mount point. The repair then ends as usual, and brings Docker
// back with the pool.
func TestStartDockerRefusedDuringARepair(t *testing.T) {
	gate := &gateRunner{reached: make(chan struct{}), release: make(chan struct{})}
	var e *env
	e = newEnvWith(t, func(d *Deps) {
		d.DemoFault = func(kind, disk string) error { return e.sys.Fault(kind, disk) }
		ops := d.Helper.(*helper.LocalClient).Ops
		gate.Runner, ops.Run = ops.Run, gate
	})
	e.setup()
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	e.installDocker("tank")
	e.fault("unplug", demoSDA)
	e.do("POST", "/api/v1/storage/pools/tank/mount-degraded", map[string]any{"confirm": "tank"}, http.StatusOK, nil)
	e.fault("replug", demoSDA)
	if !e.dockerRuns() {
		t.Fatal("Docker does not run before the resume")
	}

	// The resume, from another request: it stops at its disk scan. Let go
	// whatever happens: a test that fails here must not leave the request
	// waiting, which the server's shutdown would wait for.
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	gate.armed.Store(true)
	resumed := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/storage/pools/tank/resume", strings.NewReader(`{"confirm":"tank"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", e.csrf)
		resp, err := e.client.Do(req)
		if err != nil {
			resumed <- 0
			return
		}
		resp.Body.Close()
		resumed <- resp.StatusCode
	}()
	select {
	case <-gate.reached:
	case status := <-resumed:
		t.Fatalf("the resume ended (%d) without scanning the disks", status)
	case <-time.After(10 * time.Second):
		t.Fatal("the resume never reached its disk scan")
	}
	if e.dockerRuns() {
		t.Fatal("Docker still runs while its pool is unmounted")
	}
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusConflict); c != "storage.pool_busy" {
		t.Fatalf("start during the resume = %s", c)
	}
	if e.dockerRuns() {
		t.Fatal("Docker was started during the repair of its pool")
	}

	release()
	select {
	case status := <-resumed:
		if status != http.StatusAccepted {
			t.Fatalf("resume = %d", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the resume did not end")
	}
	if !e.dockerRuns() {
		t.Fatal("Docker did not come back with its pool")
	}
	// The lock is free again.
	e.demoFault("stopdocker")
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
}

// docker.service is no longer tied to the pool of its data (its drop-in is
// gone): started, it would not stop with its pool. Refused.
func TestStartDockerRefusedWhenUntied(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	if err := e.sys.Files.Remove("/etc/systemd/system/" + apps.DropInName); err != nil {
		t.Fatal(err)
	}
	var refused struct {
		Error struct {
			Code   string
			Params map[string]any
		}
	}
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusConflict, &refused)
	if refused.Error.Code != "apps.engine_untied" || refused.Error.Params["pool"] != "tank" {
		t.Fatalf("start of an untied Docker = %+v", refused.Error)
	}
	if e.dockerRuns() {
		t.Fatal("Docker runs although nothing ties it to its pool")
	}
}

// engineStartStub answers "Start Docker" in the helper's place.
type engineStartStub struct {
	helper.Client
	answer helper.EngineStartResult
}

func (c *engineStartStub) Call(ctx context.Context, op string, args any, result any) error {
	if op != helper.OpEngineStart {
		return c.Client.Call(ctx, op, args, result)
	}
	*result.(*helper.EngineStartResult) = c.answer
	return nil
}

// systemd answered nothing after the start (no state, no result): nobody
// knows whether Docker runs. Not a success; the empty state reaches the page,
// which has words for it, and the activity log says what happened.
func TestStartDockerWhenSystemdDoesNotAnswer(t *testing.T) {
	e := newEnvWith(t, func(d *Deps) {
		d.Helper = &engineStartStub{Client: d.Helper, answer: helper.EngineStartResult{Pool: "tank"}}
	})
	e.setup()
	var failed struct {
		Error struct {
			Code   string
			Params map[string]any
		}
	}
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway, &failed)
	if state, sent := failed.Error.Params["state"]; failed.Error.Code != "apps.engine_start_failed" || !sent || state != "" {
		t.Fatalf("start without an answer = %+v", failed.Error)
	}
	if action, result, detail := e.lastAudit(); action != "apps.engine_start" || result != "error" || detail != "docker.service: no answer from systemd" {
		t.Fatalf("audit = %s %s %q", action, result, detail)
	}
}

// The demo's two faults on Docker's next start do not add up: the last one
// asked for is the one that happens, and nothing stays armed behind it.
func TestDockerStartFaultsDoNotAddUp(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	e.demoFault("slowdocker")
	e.demoFault("faildocker")
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway); c != "apps.engine_start_failed" {
		t.Fatalf("start after slow then fail: %s", c)
	}
	var res struct{ Start helper.EngineStartResult }
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res)
	if !res.Start.Active || !e.dockerRuns() {
		t.Fatalf("the slow start stayed armed: %+v", res.Start)
	}
}

// A fault about Docker is refused where there is no Docker to break.
func TestDockerFaultsNeedDocker(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	for _, kind := range []string{"slowdocker", "faildocker", "stopdocker"} {
		if c := errCode(t, e, "POST", "/api/v1/demo/faults", map[string]any{"kind": kind}, http.StatusConflict); c != "apps.engine_missing" {
			t.Fatalf("%s without Docker: %s", kind, c)
		}
	}
}

// Docker is not installed: nothing to start.
func TestStartDockerRefusedWhenNotInstalled(t *testing.T) {
	e := newDemoEnv(t)
	e.setup()
	e.createPool("tank", "mirror", demoSDC, demoSDA)
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusConflict); c != "apps.engine_missing" {
		t.Fatalf("start without Docker: %s", c)
	}
}

// dockerUnitSays asks the demo's systemd about docker.service, as the helper does.
func (e *env) dockerUnitSays(args ...string) string {
	e.t.Helper()
	res, err := e.sys.Runner.Run(context.Background(), "systemctl", args...)
	if err != nil {
		e.t.Fatalf("systemctl %v: %v", args, err)
	}
	return strings.TrimSpace(string(res.Stdout))
}

// Stopping a unit whose start failed leaves it "failed", with its Result
// (systemd 257, tools/lab/probe-services.sh, section 11): the demo no longer
// turns it into a plain "inactive" (R18).
func TestStoppingAFailedDockerLeavesItFailed(t *testing.T) {
	e := dockerEnv(t)
	e.demoFault("stopdocker")
	if got := e.dockerUnitSays("is-active", "docker.service"); got != "inactive" {
		t.Fatalf("a Docker that ran, stopped: %s", got)
	}
	e.demoFault("faildocker")
	if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway); c != "apps.engine_start_failed" {
		t.Fatalf("the start armed to fail: %s", c)
	}
	e.demoFault("stopdocker")
	if state, result := e.dockerUnitSays("is-active", "docker.service"), e.dockerUnitSays("show", "docker.service", "-p", "Result", "--value"); state != "failed" || result != "exit-code" {
		t.Fatalf("a failed Docker, stopped: %s (%s)", state, result)
	}
	// A start that works clears both.
	e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, nil)
	if state, result := e.dockerUnitSays("is-active", "docker.service"), e.dockerUnitSays("show", "docker.service", "-p", "Result", "--value"); state != "active" || result != "success" {
		t.Fatalf("after a start that works: %s (%s)", state, result)
	}
}

// "Slow next start" and "next start fails" wait an hour for that start, not
// for ever: asked for and forgotten, they would spoil a start made days later.
func TestDockerStartFaultsAreForgotten(t *testing.T) {
	for _, kind := range []string{"faildocker", "slowdocker"} {
		e := dockerEnv(t)
		e.demoFault("stopdocker")
		e.demoFault(kind)
		e.advance(59 * time.Minute)
		// Still armed within the hour (a slow start answers 200, "activating").
		var res struct{ Start helper.EngineStartResult }
		if kind == "faildocker" {
			if c := errCode(t, e, "POST", "/api/v1/apps/engine/start", nil, http.StatusBadGateway); c != "apps.engine_start_failed" {
				t.Fatalf("%s after 59 min: %s", kind, c)
			}
		} else if e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res); res.Start.Active {
			t.Fatalf("%s after 59 min: started at once: %+v", kind, res.Start)
		}

		e = dockerEnv(t)
		e.demoFault("stopdocker")
		e.demoFault(kind)
		e.advance(61 * time.Minute)
		e.do("POST", "/api/v1/apps/engine/start", nil, http.StatusOK, &res)
		if !res.Start.Active || !e.dockerRuns() {
			t.Fatalf("%s after 61 min: still armed: %+v", kind, res.Start)
		}
	}
}

// Docker stops with the mount of its pool whichever way the unit goes down:
// "disable --now" (a pool being destroyed) as well as "stop".
func TestDockerStopsWithEveryUnmountOfItsPool(t *testing.T) {
	for _, stop := range [][]string{{"stop", "srv-cwnsb-tank.mount"}, {"disable", "--now", "srv-cwnsb-tank.mount"}} {
		e := dockerEnv(t)
		if !e.dockerRuns() {
			t.Fatal("Docker does not run to begin with")
		}
		e.dockerUnitSays(stop...)
		if got := e.dockerUnitSays("is-active", "docker.service"); got != "inactive" {
			t.Fatalf("after systemctl %v, docker.service is %s", stop, got)
		}
	}
}
