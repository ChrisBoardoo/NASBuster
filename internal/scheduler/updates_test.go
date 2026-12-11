// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/alerts"
	"github.com/crosswax/nasbuster/internal/apps"
	fx "github.com/crosswax/nasbuster/internal/fixture"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/store"
	"github.com/crosswax/nasbuster/internal/sysexec"
	"github.com/crosswax/nasbuster/internal/system"
	"github.com/crosswax/nasbuster/internal/updates"
)

// updHelper answers the five update operations as the test scripts them, and
// counts the calls: what the daemon asks of apt matters as much as what it
// keeps.
type updHelper struct {
	mu        sync.Mutex
	status    helper.UpdateStatus
	statusErr error
	jobs      map[string]string // job → state ("running", "succeeded", "failed"; "": gone)
	jobsDown  bool              // the helper does not answer about jobs
	statusJob string            // the update unit as the status reads it, when it differs
	notes     helper.UpdateNotes
	notesErr  error
	startErr  error
	planned   *int // what the start counts for "update the system"
	calls     map[string]int
	started   []string
}

func newUpdHelper() *updHelper {
	return &updHelper{jobs: map[string]string{}, calls: map[string]int{},
		status: helper.UpdateStatus{Installed: "0.1.1", Candidate: "0.1.1"}}
}

func (h *updHelper) Call(_ context.Context, op string, args, result any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls[op]++
	var out any
	switch op {
	case helper.OpUpdateStatus:
		if h.statusErr != nil {
			return h.statusErr
		}
		st := h.status
		st.Job = apps.Job{State: h.job(apps.UpdateJob), Log: st.Job.Log}
		if h.statusJob != "" {
			st.Job.State = h.statusJob
		}
		out = st
	case helper.OpAppJob:
		if h.jobsDown {
			return errors.New("helper: no answer")
		}
		job := args.(helper.JobArgs).Job
		out = apps.Job{State: h.job(job)}
	case helper.OpUpdateRefresh:
		h.jobs[apps.UpdateRefreshJob] = "running"
		return nil
	case helper.OpUpdateNotes:
		if h.notesErr != nil {
			return h.notesErr
		}
		out = h.notes
	case helper.OpUpdateStart:
		if h.startErr != nil {
			return h.startErr
		}
		h.started = append(h.started, args.(helper.UpdateStartArgs).Action)
		h.jobs[apps.UpdateJob] = "running"
		out = helper.UpdateStarted{Started: true, Installed: h.status.Installed}
		if args.(helper.UpdateStartArgs).Action == updates.ActionSystem {
			out = helper.UpdateStarted{Started: true, Installed: h.status.Installed, Planned: h.planned}
		}
	default:
		return errors.New("unexpected helper call: " + op)
	}
	if result == nil {
		return nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

// job is a unit's state as the helper tells it: "none" once it is gone.
func (h *updHelper) job(name string) string {
	if s := h.jobs[name]; s != "" {
		return s
	}
	return "none"
}

func (h *updHelper) set(f func(h *updHelper)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func (h *updHelper) count(op string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[op]
}

type updFixture struct {
	st    *store.Store
	h     *updHelper
	sched *Scheduler
	clock time.Time
}

func newUpdFixture(t *testing.T) *updFixture {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &updFixture{st: st, h: newUpdHelper(), clock: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	f.sched = &Scheduler{Store: st, Helper: f.h, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return f.clock }}
	return f
}

// tick is the scheduler's minute.
func (f *updFixture) tick(t *testing.T, after time.Duration) UpdateState {
	t.Helper()
	f.clock = f.clock.Add(after)
	f.sched.updates(context.Background(), f.clock)
	state, err := LoadUpdates(context.Background(), f.st)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// apt's lists are read when the daemon starts, then once an hour; they are
// fetched once a day. Nothing else is asked of apt: the page reads the
// database.
func TestUpdatesReadHourlyAndFetchedDaily(t *testing.T) {
	f := newUpdFixture(t)
	state := f.tick(t, 0)
	if f.h.count(helper.OpUpdateStatus) != 1 || f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatalf("first minute: calls = %v", f.h.calls)
	}
	if state.Status.Installed != "0.1.1" || state.StatusAt != f.clock.Unix() || !state.Refreshing || state.Available() {
		t.Fatalf("state = %+v", state)
	}
	// The lists are being fetched: only the unit is looked at.
	state = f.tick(t, time.Minute)
	if f.h.count(helper.OpUpdateStatus) != 1 || f.h.count(helper.OpUpdateRefresh) != 1 || !state.Refreshing {
		t.Fatalf("while fetching: calls = %v, state = %+v", f.h.calls, state)
	}
	// Fetched: apt is read again, at once, with a new version in its lists.
	f.h.set(func(h *updHelper) {
		h.jobs[apps.UpdateRefreshJob] = "succeeded"
		h.status.Candidate = "0.1.2"
		h.status.Refresh = helper.UpdateRefresh{State: "succeeded"}
		h.notes = helper.UpdateNotes{State: "done", Version: "0.1.2", Notes: "## 0.1.2\n\n- Updates from the interface.\n"}
	})
	state = f.tick(t, time.Minute)
	if f.h.count(helper.OpUpdateStatus) != 2 || state.Refreshing || state.RefreshedAt != f.clock.Unix() ||
		state.RefreshError != "" || !state.Available() {
		t.Fatalf("after the fetch: calls = %v, state = %+v", f.h.calls, state)
	}
	// Nothing for an hour, then the lists are read again (not fetched).
	for i := 0; i < 58; i++ {
		f.tick(t, time.Minute)
	}
	if f.h.count(helper.OpUpdateStatus) != 2 {
		t.Fatalf("read %d times within the hour", f.h.count(helper.OpUpdateStatus))
	}
	f.tick(t, 2*time.Minute)
	if f.h.count(helper.OpUpdateStatus) != 3 || f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatalf("after an hour: calls = %v", f.h.calls)
	}
	// Fetched again a day after the one that worked (09:02), not before.
	f.clock = time.Date(2026, 12, 11, 9, 1, 0, 0, time.UTC)
	f.tick(t, 0)
	if f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatal("fetched again before a day had passed")
	}
	f.tick(t, 2*time.Minute)
	if f.h.count(helper.OpUpdateRefresh) != 2 {
		t.Fatalf("not fetched after a day: calls = %v", f.h.calls)
	}
}

// A fetch that failed says why, keeps what was known, and is tried again
// within the hour rather than the next day.
func TestFailedFetchIsToldAndTriedAgainSooner(t *testing.T) {
	f := newUpdFixture(t)
	f.tick(t, 0)
	f.h.set(func(h *updHelper) {
		h.jobs[apps.UpdateRefreshJob] = "failed"
		h.status.Refresh = helper.UpdateRefresh{State: "failed", Kind: updates.RefreshSignature,
			Log: []string{"E: The repository 'https://chrisboardoo.github.io/NASBuster stable InRelease' is not signed."}}
	})
	state := f.tick(t, time.Minute)
	if state.Refreshing || state.RefreshedAt != 0 || state.RefreshError != updates.RefreshSignature ||
		len(state.RefreshLog) != 1 || state.Status.Installed != "0.1.1" {
		t.Fatalf("state = %+v", state)
	}
	f.tick(t, 58*time.Minute)
	if f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatal("tried again before an hour")
	}
	f.tick(t, 2*time.Minute)
	if f.h.count(helper.OpUpdateRefresh) != 2 {
		t.Fatalf("not tried again after an hour: calls = %v", f.h.calls)
	}
	// It works this time: the failure is forgotten.
	f.h.set(func(h *updHelper) {
		h.jobs[apps.UpdateRefreshJob] = "succeeded"
		h.status.Refresh = helper.UpdateRefresh{State: "succeeded"}
	})
	state = f.tick(t, time.Minute)
	if state.RefreshError != "" || len(state.RefreshLog) != 0 || state.RefreshedAt != f.clock.Unix() {
		t.Fatalf("state = %+v", state)
	}
}

// A unit that ends without saying why (killed, gone with a restart of the
// NAS) is a failure too, never a success.
func TestFetchThatVanishedIsNotASuccess(t *testing.T) {
	f := newUpdFixture(t)
	f.tick(t, 0)
	f.h.set(func(h *updHelper) {
		h.jobs[apps.UpdateRefreshJob] = ""
		h.status.Refresh = helper.UpdateRefresh{}
	})
	state := f.tick(t, time.Minute)
	if state.Refreshing || state.RefreshedAt != 0 || state.RefreshError != updates.RefreshOther {
		t.Fatalf("state = %+v", state)
	}
}

// The helper does not answer about the unit: nothing is concluded for 20
// minutes, then the fetch is given up, as a failure.
func TestFetchNobodyReportsOnIsGivenUp(t *testing.T) {
	f := newUpdFixture(t)
	f.tick(t, 0)
	f.h.set(func(h *updHelper) {
		h.jobsDown = true
		h.status.Refresh = helper.UpdateRefresh{State: "running"}
	})
	state := f.tick(t, 19*time.Minute)
	if !state.Refreshing {
		t.Fatalf("given up after 19 minutes: %+v", state)
	}
	state = f.tick(t, time.Minute)
	if state.Refreshing || state.RefreshError != updates.RefreshOther || state.RefreshedAt != 0 {
		t.Fatalf("state = %+v", state)
	}
}

// A reading that fails keeps the one before, says so, and is tried again at
// the next minute.
func TestFailedReadingKeepsTheOneBefore(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
	read := f.tick(t, 0).StatusAt
	f.h.set(func(h *updHelper) {
		h.statusErr = &helper.Error{Code: helper.CodeFailed, Message: "apt-get: exit status 100"}
	})
	state := f.tick(t, time.Hour)
	if state.StatusError == "" || state.Status.Candidate != "0.1.2" || state.StatusAt != read {
		t.Fatalf("state = %+v", state)
	}
	n := f.h.count(helper.OpUpdateStatus)
	f.h.set(func(h *updHelper) { h.statusErr = nil })
	state = f.tick(t, time.Minute)
	if f.h.count(helper.OpUpdateStatus) != n+1 || state.StatusError != "" || state.StatusAt != f.clock.Unix() {
		t.Fatalf("not read again: calls = %v, state = %+v", f.h.calls, state)
	}
}

// The first reading after the daemon starts is forced, and stays so until
// one works: the daemon may be the new version itself.
func TestFirstReadingForcedUntilOneWorks(t *testing.T) {
	f := newUpdFixture(t)
	f.tick(t, 0)
	// A new daemon on the same database, one minute later.
	f.sched = &Scheduler{Store: f.st, Helper: f.h, Logger: f.sched.Logger, Now: f.sched.Now}
	f.h.set(func(h *updHelper) { h.statusErr = errors.New("helper: not ready") })
	f.tick(t, time.Minute)
	f.h.set(func(h *updHelper) { h.statusErr = nil; h.status.Installed = "0.1.2"; h.status.Candidate = "0.1.2" })
	state := f.tick(t, time.Minute)
	if state.Status.Installed != "0.1.2" || f.h.count(helper.OpUpdateStatus) != 3 {
		t.Fatalf("calls = %v, state = %+v", f.h.calls, state)
	}
	f.tick(t, time.Minute)
	if f.h.count(helper.OpUpdateStatus) != 3 {
		t.Fatal("read every minute once a reading worked")
	}
}

// A new version of NasBuster is announced once (ntfy), and noted in the
// activity log; the next version is announced in its turn.
func TestNewVersionAnnouncedOnce(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
	}))
	defer srv.Close()
	f.st.SetSetting(ctx, NotificationsKey, alerts.Channels{Ntfy: alerts.NtfyConfig{Enabled: true, URL: srv.URL + "/nas"}})
	f.sched.Notifier = alerts.NewNotifier()
	sent := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(bodies)
	}

	f.tick(t, 0)
	if got := sent(); len(got) != 0 {
		t.Fatalf("up to date, yet announced: %q", got)
	}
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
	f.tick(t, time.Hour)
	got := sent()
	if len(got) != 1 || !strings.Contains(got[0], "NasBuster 0.1.2 is available") || !strings.Contains(got[0], "0.1.1") {
		t.Fatalf("announcement = %q", got)
	}
	if e := lastAudit(t, f.st, "system.update_available"); e.Target != "0.1.2" || e.Actor != "scheduler" {
		t.Fatalf("activity log = %+v", e)
	}
	for i := 0; i < 3; i++ {
		f.tick(t, time.Hour)
	}
	if got := sent(); len(got) != 1 {
		t.Fatalf("announced again: %q", got)
	}
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.3" })
	f.tick(t, time.Hour)
	if got := sent(); len(got) != 2 || !strings.Contains(got[1], "0.1.3") {
		t.Fatalf("next version: %q", got)
	}
	// Installed: nothing to announce, and nothing kept about its notes.
	f.h.set(func(h *updHelper) { h.status.Installed = "0.1.3" })
	state := f.tick(t, time.Hour)
	if got := sent(); len(got) != 2 || state.Available() || state.NotesVersion != "" {
		t.Fatalf("after the installation: %q, %+v", got, state)
	}
}

// "Available" means newer, not different: a pin above 1000 makes apt propose
// an older version, which is neither announced nor offered.
func TestOlderCandidateIsNotAnUpdate(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) { h.status.Installed = "0.1.2"; h.status.Candidate = "0.1.1" })
	state := f.tick(t, 0)
	if state.Available() || state.NotesVersion != "" || state.Notified != "" || f.h.count(helper.OpUpdateNotes) != 0 {
		t.Fatalf("state = %+v, calls = %v", state, f.h.calls)
	}
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2~pi2" })
	if state = f.tick(t, time.Hour); state.Available() {
		t.Fatalf("a pre-release of the installed version is available: %+v", state)
	}
	f.h.set(func(h *updHelper) { h.status.Installed = "0.1.2~pi1" })
	if state = f.tick(t, time.Hour); !state.Available() {
		t.Fatalf("a newer pre-release is not available: %+v", state)
	}
}

// The release notes are downloaded once per version: the first call starts
// the download, the next ones read it.
func TestNotesFetchedOncePerVersion(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) {
		h.status.Candidate = "0.1.2"
		h.notes = helper.UpdateNotes{State: "running", Version: "0.1.2"}
	})
	state := f.tick(t, 0)
	if state.NotesVersion != "0.1.2" || state.NotesState != "fetching" || state.Notes != "" || !state.InFlight() {
		t.Fatalf("state = %+v", state)
	}
	f.h.set(func(h *updHelper) {
		h.notes = helper.UpdateNotes{State: "done", Version: "0.1.2", Notes: "## 0.1.2\n\n- Updates from the interface.\n"}
	})
	state = f.tick(t, time.Minute)
	if state.NotesState != "done" || !strings.Contains(state.Notes, "Updates from the interface") {
		t.Fatalf("state = %+v", state)
	}
	n := f.h.count(helper.OpUpdateNotes)
	for i := 0; i < 5; i++ {
		f.tick(t, time.Hour)
	}
	if f.h.count(helper.OpUpdateNotes) != n {
		t.Fatalf("notes asked again once read: %d → %d", n, f.h.count(helper.OpUpdateNotes))
	}
	// The next version has its own notes; the old ones are not shown for it.
	f.h.set(func(h *updHelper) {
		h.status.Candidate = "0.1.3"
		h.notes = helper.UpdateNotes{State: "running", Version: "0.1.3"}
	})
	state = f.tick(t, time.Hour)
	if state.NotesVersion != "0.1.3" || state.NotesState != "fetching" || state.Notes != "" {
		t.Fatalf("state = %+v", state)
	}
}

// Notes that cannot be had (no network, package gone from the repository)
// are not asked for every minute: again after the next fetch that works.
func TestNotesFailureWaitsForTheNextFetch(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) {
		h.status.Candidate = "0.1.2"
		h.notesErr = &helper.Error{Code: helper.CodeFailed, Message: "the download failed"}
	})
	state := f.tick(t, 0)
	if state.NotesState != "failed" || state.NotesVersion != "0.1.2" {
		t.Fatalf("state = %+v", state)
	}
	n := f.h.count(helper.OpUpdateNotes)
	for i := 0; i < 5; i++ {
		f.tick(t, time.Minute)
	}
	if f.h.count(helper.OpUpdateNotes) != n {
		t.Fatal("asked again every minute")
	}
	// The daily fetch (asked at the first minute) ends well: one more try.
	f.h.set(func(h *updHelper) {
		h.jobs[apps.UpdateRefreshJob] = "succeeded"
		h.status.Refresh = helper.UpdateRefresh{State: "succeeded"}
		h.notesErr = nil
		h.notes = helper.UpdateNotes{State: "done", Version: "0.1.2", Notes: "## 0.1.2\n"}
	})
	state = f.tick(t, time.Minute)
	if f.h.count(helper.OpUpdateNotes) != n+1 || state.NotesState != "done" {
		t.Fatalf("calls = %v, state = %+v", f.h.calls, state)
	}
}

// A download seen running is waited for, whatever the clock says (the network
// sets a Pi's clock years ahead): systemd stops its unit after 10 minutes,
// and the helper then says it failed.
func TestNotesDownloadNotGivenUpOnTheClock(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) {
		h.status.Candidate = "0.1.2"
		h.notes = helper.UpdateNotes{State: "running", Version: "0.1.2"}
	})
	f.tick(t, 0)
	if state := f.tick(t, 3*365*24*time.Hour); state.NotesState != "fetching" {
		t.Fatalf("a download seen running was given up: %+v", state)
	}
	f.h.set(func(h *updHelper) {
		h.notesErr = &helper.Error{Code: helper.CodeFailed, Message: "the package could not be downloaded: timeout"}
	})
	if state := f.tick(t, time.Minute); state.NotesState != "failed" {
		t.Fatalf("state = %+v", state)
	}
}

// An update started from the interface is remembered in the database: its
// end is recorded under the name of who started it, even though the package
// restarts the daemon in the middle. While apt installs, it is asked nothing.
func TestUpdateEndIsRecorded(t *testing.T) {
	cases := []struct {
		name     string
		action   string
		jobState string
		log      []string
		toAfter  string
		ok       bool
		failure  string
		detail   string
		// What apt and dpkg show once it is over.
		left        []updates.Change
		interrupted bool
		uncounted   bool // the start could not count the packages
	}{
		{"installed", updates.ActionNasBuster, "succeeded", nil, "0.1.2", true, "", "nasbuster: 0.1.1 -> 0.1.2", nil, false, false},
		{"the lock is held", updates.ActionNasBuster, "failed",
			[]string{"E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 3125 (apt-get)",
				"E: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?"},
			"0.1.1", false, updates.FailLocked, "nasbuster: 0.1.1 -> 0.1.1 (locked)", nil, false, false},
		{"a failure apt explains only in its log", updates.ActionSystem, "failed",
			[]string{"dpkg: error processing package samba (--configure):", "E: Sub-process /usr/bin/dpkg returned an error code (1)"},
			"0.1.1", false, "unknown",
			"system: 24 packages planned (unknown: E: Sub-process /usr/bin/dpkg returned an error code (1))", nil, false, false},
		// The activity log says what a system update installed, and
		// NasBuster's versions only when they changed.
		{"the system, NasBuster with it", updates.ActionSystem, "succeeded", nil, "0.1.2", true, "",
			"system: 24 packages installed, nasbuster 0.1.1 -> 0.1.2", nil, false, false},
		{"the system, packages not counted", updates.ActionSystem, "succeeded", nil, "0.1.1", true, "", "system", nil, false, true},
		// The unit is gone with a restart of the NAS: apt's words are lost,
		// and what apt and dpkg show now tells.
		{"restarted before the end, the version changed", updates.ActionNasBuster, "", nil, "0.1.2", true, "", "nasbuster: 0.1.1 -> 0.1.2", nil, false, false},
		{"restarted before the end, the version did not change", updates.ActionNasBuster, "", nil, "0.1.1", false, "unknown", "nasbuster: 0.1.1 -> 0.1.1 (unknown)", nil, false, false},
		{"restarted in the middle of the new version: half installed", updates.ActionNasBuster, "", nil, "0.1.2", false, updates.FailInterrupted,
			"nasbuster: 0.1.1 -> 0.1.2 (interrupted)", nil, true, false},
		{"restarted after a system update: nothing is left to install", updates.ActionSystem, "", nil, "0.1.1", true, "", "system: 24 packages installed", nil, false, false},
		{"restarted during a system update: packages are left", updates.ActionSystem, "", nil, "0.1.1", false, "unknown", "system: 24 packages planned (unknown)",
			[]updates.Change{{Name: "samba", From: "1", To: "2"}}, false, false},
		{"restarted during a system update: half installed", updates.ActionSystem, "", nil, "0.1.1", false, updates.FailInterrupted,
			"system: 24 packages planned (interrupted)", nil, true, false},
		{"restarted after the installation was finished", updates.ActionConfigure, "", nil, "0.1.1", true, "", "configure", nil, false, false},
		{"restarted while the installation was being finished", updates.ActionConfigure, "", nil, "0.1.1", false, updates.FailInterrupted,
			"configure (interrupted)", nil, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newUpdFixture(t)
			ctx := context.Background()
			f.h.set(func(h *updHelper) {
				h.status.Candidate = "0.1.2"
				if !c.uncounted {
					n := 24
					h.planned = &n
				}
			})
			f.tick(t, 0)
			f.h.set(func(h *updHelper) { h.jobs[apps.UpdateRefreshJob] = "succeeded"; h.status.Refresh.State = "succeeded" })
			f.tick(t, time.Minute)

			if err := StartUpdate(ctx, f.st, f.h, c.action, "alice", f.clock); err != nil {
				t.Fatal(err)
			}
			state, _ := LoadUpdates(ctx, f.st)
			if state.Pending == nil || state.Pending.Action != c.action || state.Pending.From != "0.1.1" ||
				state.Pending.Actor != "alice" || !state.InFlight() {
				t.Fatalf("pending = %+v", state.Pending)
			}
			if !slices.Equal(f.h.started, []string{c.action}) {
				t.Fatalf("started = %v", f.h.started)
			}
			// apt installs: neither read nor refreshed, even a day later.
			reads := f.h.count(helper.OpUpdateStatus)
			f.tick(t, time.Minute)
			state = f.tick(t, 25*time.Hour)
			if f.h.count(helper.OpUpdateStatus) != reads || f.h.count(helper.OpUpdateRefresh) != 1 || state.Pending == nil {
				t.Fatalf("apt disturbed while it installs: calls = %v", f.h.calls)
			}

			f.h.set(func(h *updHelper) {
				h.jobs[apps.UpdateJob] = c.jobState
				h.status.Installed = c.toAfter
				h.status.Job.Log = c.log
				h.status.Changes = c.left
				h.status.Interrupted = c.interrupted
			})
			state = f.tick(t, time.Minute)
			if state.Pending != nil || state.Last == nil {
				t.Fatalf("not settled: %+v", state)
			}
			if l := state.Last; l.OK != c.ok || l.Failure != c.failure || l.Action != c.action || l.From != "0.1.1" ||
				l.To != c.toAfter || l.At != f.clock.Unix() {
				t.Fatalf("last = %+v", l)
			}
			e := lastAudit(t, f.st, "system.update")
			want := "error"
			if c.ok {
				want = "ok"
			}
			if e.Actor != "alice" || e.Target != c.action || e.Result != want || e.Detail != c.detail {
				t.Fatalf("activity log = %+v", e)
			}
			// Settled once.
			f.tick(t, time.Hour)
			list, _ := f.st.AuditList(ctx, 50)
			n := 0
			for _, e := range list {
				if e.Action == "system.update" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("%d entries for one update", n)
			}
		})
	}
}

// The helper does not answer about the update's unit (it is being replaced
// by the package): nothing is concluded.
func TestUpdateNotSettledWhileTheHelperIsAway(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
	f.tick(t, 0)
	if err := StartUpdate(ctx, f.st, f.h, updates.ActionNasBuster, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	f.h.set(func(h *updHelper) { h.jobsDown = true; h.jobs[apps.UpdateJob] = "" })
	state := f.tick(t, time.Minute)
	if state.Pending == nil || state.Last != nil {
		t.Fatalf("settled without an answer: %+v", state)
	}
	// It answers, and the reading fails: still nothing concluded.
	f.h.set(func(h *updHelper) {
		h.jobsDown = false
		h.jobs[apps.UpdateJob] = "succeeded"
		h.statusErr = errors.New("busy")
	})
	state = f.tick(t, time.Minute)
	if state.Pending == nil || state.Last != nil || state.StatusError == "" {
		t.Fatalf("settled on a failed reading: %+v", state)
	}
	// The reading works, and finds the unit at work after all (the answer
	// about it was a moment old): nothing concluded either.
	f.h.set(func(h *updHelper) { h.statusErr = nil; h.statusJob = "running" })
	state = f.tick(t, time.Minute)
	if state.Pending == nil || state.Last != nil {
		t.Fatalf("settled while the unit runs: %+v", state)
	}
	f.h.set(func(h *updHelper) { h.statusJob = ""; h.status.Installed = "0.1.2" })
	state = f.tick(t, time.Minute)
	if state.Pending != nil || state.Last == nil || !state.Last.OK {
		t.Fatalf("state = %+v", state)
	}
}

// An update whose end cannot be read (the helper does not answer, or apt
// cannot be read) stays under way for 30 of the scheduler's minutes, counted
// in tries and not on the clock, then is called unknown: the page gives the
// buttons back. The page's own polls do not count.
func TestUpdateEndNeverReadIsGivenBack(t *testing.T) {
	for _, c := range []struct {
		name   string
		break_ func(h *updHelper)
	}{
		{"the helper does not answer", func(h *updHelper) { h.jobsDown = true }},
		{"apt cannot be read", func(h *updHelper) {
			h.jobs[apps.UpdateJob] = "succeeded"
			h.statusErr = &helper.Error{Code: helper.CodeFailed, Message: "systemctl show: timeout"}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newUpdFixture(t)
			ctx := context.Background()
			f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
			f.tick(t, 0)
			if err := StartUpdate(ctx, f.st, f.h, updates.ActionNasBuster, "alice", f.clock); err != nil {
				t.Fatal(err)
			}
			f.h.set(c.break_)
			// The page polls: it never counts.
			for i := 0; i < 100; i++ {
				if _, err := PeekUpdates(ctx, f.st, f.h, f.clock); err != nil {
					t.Fatal(err)
				}
			}
			// A clock that jumps three years does not count either.
			state := f.tick(t, 3*365*24*time.Hour)
			for i := 0; i < 28; i++ {
				state = f.tick(t, time.Minute)
			}
			if state.Pending == nil || state.Pending.Unread != 29 || state.Last != nil {
				t.Fatalf("after 29 tries: %+v", state)
			}
			state = f.tick(t, time.Minute)
			if state.Pending != nil || state.Last == nil || state.Last.OK || state.Last.Failure != FailUnread ||
				state.Last.From != "0.1.1" || state.Last.At != f.clock.Unix() {
				t.Fatalf("after 30 tries: %+v", state)
			}
			if e := lastAudit(t, f.st, "system.update"); e.Actor != "alice" || e.Result != "error" || e.Detail != "nasbuster (unread after 30 tries)" {
				t.Fatalf("activity log = %+v", e)
			}
		})
	}
}

// The count starts again when the unit is seen at work: a helper away for a
// moment (the package replaces it) is not an end nobody can read.
func TestUpdateSeenRunningCountsAgainFromZero(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
	f.tick(t, 0)
	if err := StartUpdate(ctx, f.st, f.h, updates.ActionNasBuster, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	f.h.set(func(h *updHelper) { h.jobsDown = true })
	for i := 0; i < 20; i++ {
		f.tick(t, time.Minute)
	}
	f.h.set(func(h *updHelper) { h.jobsDown = false })
	if state := f.tick(t, time.Minute); state.Pending == nil || state.Pending.Unread != 0 {
		t.Fatalf("state = %+v", state)
	}
	f.h.set(func(h *updHelper) { h.jobsDown = true })
	for i := 0; i < 20; i++ {
		f.tick(t, time.Minute)
	}
	if state, _ := LoadUpdates(ctx, f.st); state.Pending == nil || state.Last != nil {
		t.Fatalf("given up after 20 + 20 tries: %+v", state)
	}
}

// The page does not wait behind the scheduler (a reading of apt takes
// seconds on a Pi, minutes at worst): it gets the stored state at once.
func TestPollDoesNotWaitForTheScheduler(t *testing.T) {
	f := newUpdFixture(t)
	f.h.set(func(h *updHelper) {
		h.status.Candidate = "0.1.2"
		h.notes = helper.UpdateNotes{State: "running", Version: "0.1.2"}
	})
	f.tick(t, 0)
	if err := lockUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	t.Cleanup(func() {
		if !unlocked {
			unlockUpdates()
		}
	})
	n := f.h.count(helper.OpUpdateNotes)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	state, err := PeekUpdates(ctx, f.st, f.h, f.clock.Add(time.Minute))
	if err != nil || state.NotesState != "fetching" || state.Status.Candidate != "0.1.2" || f.h.count(helper.OpUpdateNotes) != n {
		t.Fatalf("state = %+v, err = %v, calls = %v", state, err, f.h.calls)
	}
	unlockUpdates()
	unlocked = true
	// Free: the poll moves the state itself.
	if _, err := PeekUpdates(context.Background(), f.st, f.h, f.clock.Add(time.Minute)); err != nil || f.h.count(helper.OpUpdateNotes) != n+1 {
		t.Fatalf("err = %v, calls = %v", err, f.h.calls)
	}
}

// An update the helper refuses leaves no trace of a start.
func TestRefusedUpdateIsNotPending(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	f.tick(t, 0)
	f.h.set(func(h *updHelper) {
		h.startErr = &helper.Error{Code: helper.CodeSystemBusy, Message: "a pool operation is under way"}
	})
	err := StartUpdate(ctx, f.st, f.h, updates.ActionSystem, "alice", f.clock)
	var he *helper.Error
	if !errors.As(err, &he) || he.Code != helper.CodeSystemBusy {
		t.Fatalf("err = %v", err)
	}
	if state, _ := LoadUpdates(ctx, f.st); state.Pending != nil {
		t.Fatalf("state = %+v", state)
	}
}

// "Check now" while a fetch runs does not start another.
func TestCheckNow(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	state, err := RefreshUpdates(ctx, f.st, f.h, f.clock)
	if err != nil || !state.Refreshing || state.RefreshAskedAt != f.clock.Unix() {
		t.Fatalf("state = %+v, err = %v", state, err)
	}
	// Nor does it count the first one's time again: clicks would keep a
	// fetch nobody reports on from ever being given up.
	if state, err = RefreshUpdates(ctx, f.st, f.h, f.clock.Add(time.Minute)); err != nil || state.RefreshAskedAt != f.clock.Unix() {
		t.Fatalf("state = %+v, err = %v", state, err)
	}
	if stored, _ := LoadUpdates(ctx, f.st); stored.RefreshAskedAt != f.clock.Unix() {
		t.Fatalf("stored = %+v", stored)
	}
	if f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatalf("asked %d times", f.h.count(helper.OpUpdateRefresh))
	}
}

// A Pi has no battery: its clock starts in the past, and jumps when the
// network sets it. No daily fetch on such a clock (apt refuses lists "not
// valid yet"), and a fetch seen running is never given up for its age.
func TestFetchesAndAClockNotSet(t *testing.T) {
	f := newUpdFixture(t)
	synced := false
	f.sched.Prober = system.New(fx.Parse([]byte("-- etc/hostname --\npi\n")), sysexec.NewFake())
	f.sched.Prober.ClockSynced = func() (bool, bool) { return synced, true }
	state := f.tick(t, 0)
	if state.Refreshing || f.h.count(helper.OpUpdateRefresh) != 0 || state.StatusAt == 0 {
		t.Fatalf("fetched on a clock not set: %+v", state)
	}
	f.tick(t, 30*time.Hour)
	if f.h.count(helper.OpUpdateRefresh) != 0 {
		t.Fatal("fetched on a clock not set, a day later")
	}
	synced = true
	if state = f.tick(t, time.Minute); !state.Refreshing || f.h.count(helper.OpUpdateRefresh) != 1 {
		t.Fatalf("not fetched once the clock is set: %+v", state)
	}
	// The network sets the clock three years ahead while apt fetches.
	state = f.tick(t, 3*365*24*time.Hour)
	if !state.Refreshing || state.RefreshError != "" {
		t.Fatalf("a fetch seen running was given up: %+v", state)
	}
	f.h.set(func(h *updHelper) { h.jobs[apps.UpdateRefreshJob] = "succeeded"; h.status.Refresh.State = "succeeded" })
	if state = f.tick(t, time.Minute); state.Refreshing || state.RefreshError != "" || state.RefreshedAt != f.clock.Unix() {
		t.Fatalf("state = %+v", state)
	}
}

// What the update starts from is the version the helper read as it started:
// the daemon's last reading may be an hour old (apt used over SSH since).
func TestUpdateStartsFromTheVersionTheHelperRead(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.3" })
	f.tick(t, 0)
	f.h.set(func(h *updHelper) { h.status.Installed = "0.1.2" }) // not read by the daemon yet
	if err := StartUpdate(ctx, f.st, f.h, updates.ActionNasBuster, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	if state, _ := LoadUpdates(ctx, f.st); state.Pending == nil || state.Pending.From != "0.1.2" {
		t.Fatalf("pending = %+v", state.Pending)
	}
}

// An update that ended is recorded before another one takes its place.
func TestSecondUpdateWaitsForTheFirstToBeRecorded(t *testing.T) {
	f := newUpdFixture(t)
	ctx := context.Background()
	f.h.set(func(h *updHelper) { h.status.Candidate = "0.1.2" })
	f.tick(t, 0)
	if err := StartUpdate(ctx, f.st, f.h, updates.ActionNasBuster, "alice", f.clock); err != nil {
		t.Fatal(err)
	}
	f.h.set(func(h *updHelper) { h.jobs[apps.UpdateJob] = "succeeded"; h.status.Installed = "0.1.2" })
	err := StartUpdate(ctx, f.st, f.h, updates.ActionSystem, "bob", f.clock)
	var he *helper.Error
	if !errors.As(err, &he) || he.Code != helper.CodeJobRunning || len(f.h.started) != 1 {
		t.Fatalf("err = %v, started = %v", err, f.h.started)
	}
	if state, _ := LoadUpdates(ctx, f.st); state.Pending == nil || state.Pending.Actor != "alice" {
		t.Fatalf("pending = %+v", state.Pending)
	}
	state := f.tick(t, time.Minute)
	if state.Pending != nil || state.Last == nil || !state.Last.OK || lastAudit(t, f.st, "system.update").Actor != "alice" {
		t.Fatalf("first update not recorded: %+v", state)
	}
	if err := StartUpdate(ctx, f.st, f.h, updates.ActionSystem, "bob", f.clock); err != nil {
		t.Fatal(err)
	}
}
