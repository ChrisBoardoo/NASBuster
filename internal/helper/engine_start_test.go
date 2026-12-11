// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"testing"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

// engineEnv is the mirror "tank", mounted, with Docker installed and its data
// on it. dockerDown: Docker does not run (it failed at boot with its mount,
// or was stopped).
func engineEnv(t *testing.T) *resumeEnv {
	t.Helper()
	e := newResumeEnv(t, sysDiskBackNoEntry)
	e.dockerDown = true
	e.run.Handle("dpkg-query", func([]string) (sysexec.Result, error) {
		// What dpkg-query prints for the helper's format on Debian 13.
		return sysexec.Result{Stdout: []byte("docker.io installed 26.1.5+dfsg1-9+deb13u1\ndocker-cli installed 26.1.5+dfsg1-9+deb13u1\ndocker-compose installed 2.26.1-4\n")}, nil
	})
	if err := e.ops.Files.WriteFile(apps.DaemonJSON, apps.DaemonConfig("tank"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

// Docker is installed and stopped, its pool is mounted: it is started, and
// the answer is what systemd says afterwards.
func TestEngineStart(t *testing.T) {
	e := engineEnv(t)
	out, err := e.ops.engineStart(context.Background())
	if err != nil || !out.Active || out.State != "active" || out.Pool != "tank" {
		t.Fatalf("start = %+v %v", out, err)
	}
	if !e.dockerStart {
		t.Fatal("Docker's start was not asked for")
	}
}

// Docker already runs: nothing is started, and the answer says so.
func TestEngineStartWhenDockerRuns(t *testing.T) {
	e := engineEnv(t)
	e.dockerDown = false
	out, err := e.ops.engineStart(context.Background())
	if err != nil || !out.Active || e.dockerStart {
		t.Fatalf("start = %+v %v, start asked for: %v", out, err, e.dockerStart)
	}
}

// The pool that holds Docker's data is not mounted: started now, Docker would
// write to the SD card. Refused, and nothing is started.
func TestEngineStartRefusedWithoutItsPool(t *testing.T) {
	e := engineEnv(t)
	e.unmounted = true
	_, err := e.ops.engineStart(context.Background())
	if errCodeOf(err) != CodePoolNotMounted || err.Params["pool"] != "tank" {
		t.Fatalf("start without the pool = %v", err)
	}
	if e.dockerStart {
		t.Fatal("Docker was started without its pool")
	}
}

// A daemon.json that does not keep Docker's data on a pool (the admin's own,
// or none): where Docker would write cannot be checked, so it is not started.
func TestEngineStartRefusedWhenDataIsNotOnAPool(t *testing.T) {
	for name, conf := range map[string]string{"none": "", "elsewhere": `{"data-root": "/var/lib/docker"}`, "unreadable": "{"} {
		e := engineEnv(t)
		if conf == "" {
			e.ops.Files.Remove(apps.DaemonJSON)
		} else if err := e.ops.Files.WriteFile(apps.DaemonJSON, []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := e.ops.engineStart(context.Background()); errCodeOf(err) != CodeEngineNoPool {
			t.Fatalf("%s: start = %v", name, err)
		}
		if e.dockerStart {
			t.Fatalf("%s: Docker was started", name)
		}
	}
}

// docker.service no longer requires the mount of its pool (the drop-in is
// gone, names another pool, or systemd does not answer): started, Docker would
// not stop with its pool. Refused, and nothing is started.
func TestEngineStartRefusedWhenNotTiedToItsPool(t *testing.T) {
	for name, set := range map[string]func(*resumeEnv){
		"no requirement": func(e *resumeEnv) { e.dockerRequires = "" },
		"another pool":   func(e *resumeEnv) { e.dockerRequires = "/srv/cwnsb/other" },
		"no answer":      func(e *resumeEnv) { e.tiesUnread = true },
		// Read in the lab: a service tied to such a path keeps running when
		// the pool's mount stops.
		"a pool whose name begins the same": func(e *resumeEnv) { e.dockerRequires = "/srv/cwnsb/tank2 /srv/cwnsb/tank2/.docker" },
		"above the pool":                    func(e *resumeEnv) { e.dockerRequires = "/srv/cwnsb /srv" },
		// systemd drops such a path itself; were it printed, it is not taken.
		"a path that leaves the pool": func(e *resumeEnv) { e.dockerRequires = "/srv/cwnsb/tank/../other" },
		"a path not normalized":       func(e *resumeEnv) { e.dockerRequires = "/srv/cwnsb/tank/" },
	} {
		e := engineEnv(t)
		set(e)
		_, err := e.ops.engineStart(context.Background())
		if errCodeOf(err) != CodeEngineUntied || err.Params["pool"] != "tank" {
			t.Fatalf("%s: start = %v", name, err)
		}
		if e.dockerStart {
			t.Fatalf("%s: Docker was started", name)
		}
	}

	// The pool's mount among others, or one of the pool's folders (an admin's
	// own setting: systemd requires the same mount unit, read in the lab): tied.
	for _, requires := range []string{"/var/lib/containerd /srv/cwnsb/tank", "/srv/cwnsb/tank/.docker", "/srv/cwnsb/other /srv/cwnsb/tank/a/b"} {
		e := engineEnv(t)
		e.dockerRequires = requires
		if out, err := e.ops.engineStart(context.Background()); err != nil || !out.Active {
			t.Fatalf("start with %q = %+v %v", requires, out, err)
		}
	}
}

// Docker is not installed: nothing to start.
func TestEngineStartRefusedWhenNotInstalled(t *testing.T) {
	e := engineEnv(t)
	e.run.Handle("dpkg-query", func([]string) (sysexec.Result, error) {
		return sysexec.Result{ExitCode: 1, Stderr: []byte("dpkg-query: no packages found matching docker.io\n")}, nil
	})
	if _, err := e.ops.engineStart(context.Background()); errCodeOf(err) != CodeEngineMissing || e.dockerStart {
		t.Fatalf("start = %v, start asked for: %v", err, e.dockerStart)
	}
}

// A repair holds the pool (it may be unmounting it): Docker is not started
// in the middle of it.
func TestEngineStartRefusedDuringARepair(t *testing.T) {
	e := engineEnv(t)
	unlock, lerr := e.ops.lockPool("tank")
	if lerr != nil {
		t.Fatal(lerr)
	}
	if _, err := e.ops.engineStart(context.Background()); errCodeOf(err) != CodePoolBusy || e.dockerStart {
		t.Fatalf("start during a repair = %v, start asked for: %v", err, e.dockerStart)
	}
	unlock()
	if out, err := e.ops.engineStart(context.Background()); err != nil || !out.Active {
		t.Fatalf("start after the repair = %+v %v", out, err)
	}
}

// The start job fails, or outlasts the helper's wait: no error, the answer
// carries systemd's word ("failed"; "activating": systemd goes on with it).
func TestEngineStartSaysWhatSystemdSays(t *testing.T) {
	e := engineEnv(t)
	e.dockerFails = true
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.Active || out.State != "failed" {
		t.Fatalf("failed start = %+v %v", out, err)
	}

	e = engineEnv(t)
	e.dockerSlow = "activating"
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.Active || out.State != "activating" {
		t.Fatalf("slow start = %+v %v", out, err)
	}

	e = engineEnv(t) // up by the time the helper asks
	e.dockerSlow = "active"
	if out, err := e.ops.engineStart(context.Background()); err != nil || !out.Active {
		t.Fatalf("slow start that got there = %+v %v", out, err)
	}
}

// systemd refuses the start, asked for too often (Debian's docker.service
// allows 3 a minute): no error, the answer carries the unit's Result. The
// limit is Debian's guard against a restart loop: it is told, never lifted.
func TestEngineStartToldTheStartLimit(t *testing.T) {
	e := engineEnv(t)
	e.dockerLimit = true
	out, err := e.ops.engineStart(context.Background())
	if err != nil || out.Active || out.State != "failed" || out.Result != ResultStartLimit {
		t.Fatalf("start refused by the limit = %+v %v", out, err)
	}
	for _, call := range e.run.Calls() {
		if call[0] == "systemctl" && len(call) > 1 && call[1] == "reset-failed" {
			t.Fatalf("the start limit was lifted: %v", call)
		}
	}
}

// The unit's Result is read only when Docker does not run: it tells nothing
// of a start that worked, or that goes on. Unread, the answer does without.
func TestEngineStartReadsTheResultOfAFailureOnly(t *testing.T) {
	e := engineEnv(t)
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.Result != "" || e.resultAsked {
		t.Fatalf("start that works = %+v %v, Result read: %v", out, err, e.resultAsked)
	}

	e = engineEnv(t)
	e.dockerSlow = "activating"
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.Result != "" || e.resultAsked {
		t.Fatalf("slow start = %+v %v, Result read: %v", out, err, e.resultAsked)
	}

	e = engineEnv(t)
	e.dockerFails = true
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.State != "failed" || out.Result != "exit-code" {
		t.Fatalf("failed start = %+v %v", out, err)
	}

	e = engineEnv(t) // systemd does not answer that question
	e.dockerFails, e.resultUnread = true, true
	if out, err := e.ops.engineStart(context.Background()); err != nil || out.State != "failed" || out.Result != "" {
		t.Fatalf("failed start, Result unread = %+v %v", out, err)
	}
}

// The operation goes through the helper's dispatch, with no argument.
func TestEngineStartOperation(t *testing.T) {
	e := engineEnv(t)
	res, err := e.ops.Dispatch(context.Background(), Request{Op: OpEngineStart})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if out, ok := res.(EngineStartResult); !ok || !out.Active {
		t.Fatalf("dispatch = %#v", res)
	}
}
