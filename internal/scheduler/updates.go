// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/crosswax/nasbuster/internal/alerts"
	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/store"
	"github.com/crosswax/nasbuster/internal/updates"
)

// Updates from the interface (ADR-0041), the daemon's side. The helper reads
// apt and starts the units; what it read last is kept here, in the database:
// reading it again costs a few seconds on a Pi, and the page is polled.

// UpdatesKey stores UpdateState.
const UpdatesKey = "updates"

const (
	// updateStatusEvery: how often apt's local lists are read again when
	// nothing is under way (the administrator may have used apt over SSH).
	updateStatusEvery = time.Hour
	// updateRefreshEvery: how often the lists are fetched again. Nothing
	// else does it on Raspberry Pi OS (apt-daily has no setting there).
	updateRefreshEvery = 24 * time.Hour
	// updateRetryAfter: a refresh that failed is tried again sooner.
	updateRetryAfter = time.Hour
	// updateGiveUp: a refresh that nobody can report on.
	updateGiveUp = 20 * time.Minute
	// updateUnreadTries: the scheduler's minutes an update's end cannot be
	// read (the helper does not answer, or apt cannot be read) before it is
	// called unknown and the page given back. Counted in tries, not on the
	// clock: a Pi's clock jumps by years when the network sets it.
	updateUnreadTries = 30
)

// UpdateState is what the daemon knows about updates.
type UpdateState struct {
	// Status is what the helper last read, at StatusAt (0: never).
	Status   helper.UpdateStatus `json:"status"`
	StatusAt int64               `json:"statusAt"`
	// StatusError: the last reading failed; Status is the one before.
	StatusError string `json:"statusError"`

	// The fetching of apt's lists.
	Refreshing     bool     `json:"refreshing"`
	RefreshAskedAt int64    `json:"refreshAskedAt"` // paces the daily fetch
	RefreshedAt    int64    `json:"refreshedAt"`    // the last one that succeeded
	RefreshError   string   `json:"refreshError"`   // why the last one failed (updates.RefreshSignature…)
	RefreshLog     []string `json:"refreshLog"`

	// The release notes of NotesVersion: "fetching", "done" or "failed".
	NotesVersion string `json:"notesVersion"`
	NotesState   string `json:"notesState"`
	Notes        string `json:"notes"`
	NotesTriedAt int64  `json:"notesTriedAt"`

	// Notified is the last version announced: once per version.
	Notified string `json:"notified"`
	// Pending is an update started from here whose end is not recorded yet.
	// It survives the daemon's own restart by the package.
	Pending *PendingUpdate `json:"pending"`
	// Last is how the last update started from here ended.
	Last *UpdateResult `json:"last"`
}

// PendingUpdate is an update under way.
type PendingUpdate struct {
	Action string `json:"action"`
	From   string `json:"from"` // NasBuster's version when it started
	Actor  string `json:"actor"`
	At     int64  `json:"at"`
	// Planned: the packages "update the system" was about to install (nil:
	// not known). For the activity log.
	Planned *int `json:"planned,omitempty"`
	// Unread counts the scheduler's tries that could not read how it ended.
	Unread int `json:"unread,omitempty"`
}

// UpdateResult is how an update ended.
type UpdateResult struct {
	Action  string `json:"action"`
	From    string `json:"from"`
	To      string `json:"to"`
	OK      bool   `json:"ok"`
	Failure string `json:"failure"` // updates.FailLocked…, "unknown", FailUnread, or ""
	At      int64  `json:"at"`
}

// Available tells whether apt would install a newer NasBuster: newer in
// Debian's order, not merely different (a pin can propose an older one).
func (u UpdateState) Available() bool {
	return u.Status.Installed != "" && u.Status.Candidate != "" &&
		updates.CompareVersions(u.Status.Candidate, u.Status.Installed) > 0
}

// InFlight tells whether something is expected to change soon: the page
// then asks more often.
func (u UpdateState) InFlight() bool {
	return u.Pending != nil || u.Refreshing || u.NotesState == "fetching"
}

// LoadUpdates returns the stored state (empty if none).
func LoadUpdates(ctx context.Context, st *store.Store) (UpdateState, error) {
	var u UpdateState
	if err := st.GetSetting(ctx, UpdatesKey, &u); err != nil && !errors.Is(err, store.ErrNotFound) {
		return u, err
	}
	if u.Status.Changes == nil {
		u.Status.Changes = []updates.Change{}
	}
	if u.Status.KeptBack == nil {
		u.Status.KeptBack = []string{}
	}
	if u.Status.Blocking == nil {
		u.Status.Blocking = []string{}
	}
	if u.RefreshLog == nil {
		u.RefreshLog = []string{}
	}
	return u, nil
}

// updateSlot: the API and the scheduler both move this state; one at a time.
var updateSlot = make(chan struct{}, 1)

func lockUpdates(ctx context.Context) error {
	select {
	case updateSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlockUpdates() { <-updateSlot }

// jobRunning asks the helper for a job's state. known is false when it did
// not answer: nothing is concluded then.
func jobRunning(ctx context.Context, hc helper.Client, job string) (running, known bool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var j apps.Job
	if err := hc.Call(ctx, helper.OpAppJob, helper.JobArgs{Job: job}, &j); err != nil {
		return false, false
	}
	return j.State == "running", true
}

// FailUnread: an update whose end could not be read for updateUnreadTries.
const FailUnread = "unread"

// StepUpdates moves the state forward: it records how a refresh or an update
// ended, reads apt again when something changed or the last reading is old
// (force: now), and fetches the release notes of a new version. Cheap while
// an update installs: only its unit is looked at.
func StepUpdates(ctx context.Context, st *store.Store, hc helper.Client, now time.Time, force bool) (UpdateState, error) {
	if err := lockUpdates(ctx); err != nil {
		return UpdateState{}, err
	}
	defer unlockUpdates()
	return stepUpdates(ctx, st, hc, now, force, false)
}

// PeekUpdates is StepUpdates for a page that polls: when another step holds
// the state (the scheduler reading apt takes seconds on a Pi, minutes at
// worst), the stored state is returned at once; the next poll moves it.
func PeekUpdates(ctx context.Context, st *store.Store, hc helper.Client, now time.Time) (UpdateState, error) {
	select {
	case updateSlot <- struct{}{}:
	default:
		return LoadUpdates(ctx, st)
	}
	defer unlockUpdates()
	return stepUpdates(ctx, st, hc, now, false, false)
}

// stepUpdates is StepUpdates under the lock. scheduled: the scheduler's own
// minute, the only one that counts the tries of an end that cannot be read
// (the page polls every few seconds).
func stepUpdates(ctx context.Context, st *store.Store, hc helper.Client, now time.Time, force, scheduled bool) (UpdateState, error) {
	state, err := LoadUpdates(ctx, st)
	if err != nil {
		return state, err
	}
	age := now.Sub(time.Unix(state.StatusAt, 0))
	read := force || state.StatusAt == 0 || age >= updateStatusEvery || age < 0
	if state.Pending != nil {
		running, known := jobRunning(ctx, hc, apps.UpdateJob)
		switch {
		case running && state.Pending.Unread == 0:
			return state, nil // apt is at work: nothing else is asked of it
		case running:
			state.Pending.Unread = 0
			return state, st.SetSetting(ctx, UpdatesKey, state)
		case !known:
			if !scheduled {
				return state, nil // a page's poll counts nothing, and changes nothing
			}
			return state, unreadEnd(ctx, st, &state, now, scheduled)
		}
		read = true
	}
	refreshOver := false
	if state.Refreshing {
		running, known := jobRunning(ctx, hc, apps.UpdateRefreshJob)
		// Given up only when nobody can tell. A unit seen running is waited
		// for, whatever the clock says: systemd stops it after 10 minutes,
		// and the clock of a Pi jumps by years when the network sets it.
		gaveUp := !known && now.Sub(time.Unix(state.RefreshAskedAt, 0)) >= updateGiveUp
		refreshOver = (known && !running) || gaveUp
		read = read || refreshOver
	}
	if read {
		var status helper.UpdateStatus
		rctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := hc.Call(rctx, helper.OpUpdateStatus, nil, &status)
		cancel()
		if err != nil {
			// Nothing is concluded from a reading that failed: the state
			// before stays, and the next step tries again.
			state.StatusError = err.Error()
			if state.Pending != nil {
				return state, unreadEnd(ctx, st, &state, now, scheduled)
			}
			return state, st.SetSetting(ctx, UpdatesKey, state)
		}
		state.Status, state.StatusAt, state.StatusError = status, now.Unix(), ""
		if refreshOver {
			settleRefresh(&state, now)
		}
		if state.Pending != nil && status.Job.State != "running" {
			settleUpdate(ctx, st, &state, now)
		}
	}
	stepNotes(ctx, hc, &state, now)
	return state, st.SetSetting(ctx, UpdatesKey, state)
}

// settleRefresh records how the fetching of the lists ended.
func settleRefresh(state *UpdateState, now time.Time) {
	state.Refreshing = false
	r := state.Status.Refresh
	if r.State == "succeeded" {
		state.RefreshedAt, state.RefreshError, state.RefreshLog = now.Unix(), "", []string{}
		// The next day is counted from here: the clock may have been set
		// since the fetch was asked, and it would be asked again at once.
		state.RefreshAskedAt = now.Unix()
		return
	}
	// Failed, still running after updateGiveUp, or gone with a restart of
	// the NAS: not refreshed. Tried again within the hour, not tomorrow.
	state.RefreshError, state.RefreshLog = r.Kind, r.Log
	if state.RefreshError == "" {
		state.RefreshError = updates.RefreshOther
	}
	if state.RefreshLog == nil {
		state.RefreshLog = []string{}
	}
	state.RefreshAskedAt = now.Add(updateRetryAfter - updateRefreshEvery).Unix()
}

// settleUpdate records how an update ended, in the state and in the activity
// log, under the name of who started it.
func settleUpdate(ctx context.Context, st *store.Store, state *UpdateState, now time.Time) {
	p, job := state.Pending, state.Status.Job
	res := &UpdateResult{Action: p.Action, From: p.From, To: state.Status.Installed, At: now.Unix()}
	switch {
	case job.State == "succeeded":
		res.OK = true
	case job.State == "failed":
		if res.Failure = updates.JobFailure(job.Log); res.Failure == "" {
			res.Failure = "unknown"
		}
	default:
		// The unit is gone: the NAS restarted before the end, and apt's own
		// words went with it. What apt and dpkg show now tells: never a
		// success while packages are half installed; NasBuster by its
		// version, the system by what is left to install, a finished
		// installation by dpkg being whole again.
		switch {
		case state.Status.Interrupted:
			res.Failure = updates.FailInterrupted
		case p.Action == updates.ActionNasBuster:
			res.OK = res.To != "" && res.To != p.From
		case p.Action == updates.ActionSystem:
			res.OK = len(state.Status.Changes) == 0
		default:
			res.OK = true
		}
		if !res.OK && res.Failure == "" {
			res.Failure = "unknown"
		}
	}
	detail := updateDetail(p, res)
	result := "ok"
	if !res.OK {
		result = "error"
		detail += " (" + res.Failure
		if n := len(job.Log); n > 0 && res.Failure == "unknown" {
			detail += ": " + job.Log[n-1]
		}
		detail += ")"
	}
	_ = st.Audit(ctx, store.AuditEntry{Actor: p.Actor, Action: "system.update", Target: p.Action, Result: result, Detail: detail})
	state.Pending, state.Last = nil, res
}

// unreadEnd counts one more try that could not read how an update ended.
// After updateUnreadTries the end is called unknown: the page shows it and
// gives the buttons back, rather than "under way" for ever.
func unreadEnd(ctx context.Context, st *store.Store, state *UpdateState, now time.Time, scheduled bool) error {
	if !scheduled {
		return st.SetSetting(ctx, UpdatesKey, *state)
	}
	p := state.Pending
	if p.Unread++; p.Unread >= updateUnreadTries {
		res := &UpdateResult{Action: p.Action, From: p.From, Failure: FailUnread, At: now.Unix()}
		_ = st.Audit(ctx, store.AuditEntry{Actor: p.Actor, Action: "system.update", Target: p.Action, Result: "error",
			Detail: p.Action + " (" + FailUnread + " after " + strconv.Itoa(p.Unread) + " tries)"})
		state.Pending, state.Last = nil, res
	}
	return st.SetSetting(ctx, UpdatesKey, *state)
}

// updateDetail says what an update did, for the activity log: NasBuster's
// versions for its own update; for the others, the packages and NasBuster's
// versions only if they changed ("system: 0.1.2 -> 0.1.2" said nothing).
func updateDetail(p *PendingUpdate, res *UpdateResult) string {
	if p.Action == updates.ActionNasBuster {
		return p.Action + ": " + p.From + " -> " + res.To
	}
	var parts []string
	if p.Planned != nil {
		word := "planned"
		if res.OK {
			word = "installed"
		}
		parts = append(parts, strconv.Itoa(*p.Planned)+" packages "+word)
	}
	if res.To != "" && res.To != p.From {
		parts = append(parts, updates.Package+" "+p.From+" -> "+res.To)
	}
	if len(parts) == 0 {
		return p.Action
	}
	return p.Action + ": " + strings.Join(parts, ", ")
}

// stepNotes fetches the release notes of a new version, once: the helper
// downloads the package in a unit, so the first call starts it and the next
// ones read it. A failure is tried again after the next refresh that works.
// The download is never given up on the clock.
func stepNotes(ctx context.Context, hc helper.Client, state *UpdateState, now time.Time) {
	if !state.Available() {
		state.NotesVersion, state.NotesState, state.Notes, state.NotesTriedAt = "", "", "", 0
		return
	}
	candidate := state.Status.Candidate
	switch {
	case state.NotesVersion != candidate:
		state.NotesVersion, state.NotesState, state.Notes, state.NotesTriedAt = candidate, "", "", now.Unix()
	case state.NotesState == "done":
		return
	case state.NotesState == "failed" && state.RefreshedAt <= state.NotesTriedAt:
		return
	case state.NotesState == "failed":
		state.NotesTriedAt = now.Unix()
	}
	// A download seen running is waited for, whatever the clock says:
	// systemd stops its unit after 10 minutes, and the helper then says it
	// failed. Only a helper that does not answer gives it up.
	nctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var res helper.UpdateNotes
	if err := hc.Call(nctx, helper.OpUpdateNotes, helper.UpdateNotesArgs{Version: candidate}, &res); err != nil {
		state.NotesState = "failed"
		return
	}
	if res.State == "done" {
		state.NotesState, state.Notes = "done", res.Notes
		return
	}
	state.NotesState = "fetching"
}

// RefreshUpdates asks the helper to fetch apt's lists; StepUpdates records
// how it ended.
func RefreshUpdates(ctx context.Context, st *store.Store, hc helper.Client, now time.Time) (UpdateState, error) {
	if err := lockUpdates(ctx); err != nil {
		return UpdateState{}, err
	}
	defer unlockUpdates()
	state, err := LoadUpdates(ctx, st)
	if err != nil {
		return state, err
	}
	if state.Refreshing {
		// One runs already. Its time is not counted again from this click.
		return state, nil
	}
	if err := hc.Call(ctx, helper.OpUpdateRefresh, nil, nil); err != nil {
		return state, err
	}
	state.Refreshing, state.RefreshAskedAt = true, now.Unix()
	return state, st.SetSetting(ctx, UpdatesKey, state)
}

// StartUpdate starts one of the three actions (updates.Action…) and
// remembers it, so that its end is recorded even after the daemon restarts.
func StartUpdate(ctx context.Context, st *store.Store, hc helper.Client, action, actor string, now time.Time) error {
	if err := lockUpdates(ctx); err != nil {
		return err
	}
	defer unlockUpdates()
	state, err := LoadUpdates(ctx, st)
	if err != nil {
		return err
	}
	if state.Pending != nil {
		// The one before is not recorded yet (the next step does it): a new
		// one would take its place, and its end would never be written.
		return &helper.Error{Code: helper.CodeJobRunning, Message: "the last update is not recorded yet"}
	}
	// From: the version the helper read as it started, not the one of a
	// reading that may be an hour old (apt may have been used over SSH).
	var started helper.UpdateStarted
	if err := hc.Call(ctx, helper.OpUpdateStart, helper.UpdateStartArgs{Action: action}, &started); err != nil {
		return err
	}
	state.Pending = &PendingUpdate{Action: action, From: started.Installed, Actor: actor, At: now.Unix(), Planned: started.Planned}
	state.Last = nil
	return st.SetSetting(ctx, UpdatesKey, state)
}

// markNotified records that a version was announced.
func markNotified(ctx context.Context, st *store.Store, version string) error {
	if err := lockUpdates(ctx); err != nil {
		return err
	}
	defer unlockUpdates()
	state, err := LoadUpdates(ctx, st)
	if err != nil {
		return err
	}
	state.Notified = version
	return st.SetSetting(ctx, UpdatesKey, state)
}

// stepUpdates is StepUpdates on the scheduler's minute, the one that counts
// the tries of an end that cannot be read.
func (s *Scheduler) stepUpdates(ctx context.Context, now time.Time) (UpdateState, error) {
	if err := lockUpdates(ctx); err != nil {
		return UpdateState{}, err
	}
	defer unlockUpdates()
	return stepUpdates(ctx, s.Store, s.Helper, now, !s.updatesRead, true)
}

// updates is the scheduler's part: it moves the state every minute, fetches
// the lists once a day, and announces a new version of NasBuster once
// (ntfy, webhook). System packages are not announced: they come every week.
func (s *Scheduler) updates(ctx context.Context, now time.Time) {
	state, err := s.stepUpdates(ctx, now)
	if err != nil {
		s.logger().Warn("updates: step", "err", err)
		return
	}
	// The first reading after the daemon starts is forced: the daemon may
	// be the new version itself.
	s.updatesRead = s.updatesRead || state.StatusError == ""
	// Not on a clock the network has not set: apt refuses lists "not valid
	// yet", and a day cannot be counted on it.
	since := now.Sub(time.Unix(state.RefreshAskedAt, 0))
	if !state.Refreshing && state.Pending == nil && (since >= updateRefreshEvery || since < 0) && s.clockTrusted() {
		if _, err := RefreshUpdates(ctx, s.Store, s.Helper, now); err != nil {
			var he *helper.Error
			if !errors.As(err, &he) || he.Code != helper.CodeJobRunning {
				s.logger().Warn("updates: refresh", "err", err)
			}
		}
	}
	if !state.Available() || state.Notified == state.Status.Candidate {
		return
	}
	version := state.Status.Candidate
	if err := markNotified(ctx, s.Store, version); err != nil {
		s.logger().Warn("updates: record the announcement", "err", err)
		return // not announced: it would be announced again every minute
	}
	nas := "nasbuster"
	if s.Prober != nil {
		if h := s.Prober.Info().Hostname; h != "" {
			nas = h
		}
	}
	params := map[string]any{"version": version, "installed": state.Status.Installed}
	channels, _ := LoadChannels(ctx, s.Store)
	s.notify(ctx, channels, alerts.Message{NAS: nas, Title: alerts.Title("update.available", s.Store.AdminLanguage(ctx), params),
		Level: "info", Code: "update.available", Params: params, Time: now.Unix()})
	s.audit(ctx, "system.update_available", version, "ok", strings.TrimSpace("installed: "+state.Status.Installed))
}
