// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/scheduler"
	"github.com/crosswax/nasbuster/internal/store"
	"github.com/crosswax/nasbuster/internal/updates"
)

// Updates from the interface (ADR-0041). The page is polled: it reads what
// the daemon keeps in the database (scheduler.UpdateState), and apt is only
// asked when something is expected to change. Every command is the helper's;
// the caller picks one of three actions by its name.

// updateView answers GET /api/v1/system/update.
type updateView struct {
	Installed string `json:"installed"` // NasBuster's version, "" if apt does not know the package
	Candidate string `json:"candidate"`
	Available bool   `json:"available"`
	// Notes: the release notes of the candidate, from its package.
	Notes updateNotesView `json:"notes"`
	// Changes: what "update the system" would install (NasBuster included
	// when a newer version exists: apt upgrades it with the rest).
	Changes  []updates.Change `json:"changes"`
	KeptBack []string         `json:"keptBack"` // upgradable only by removing a package: not from here
	Blocking []string         `json:"blocking"` // the packages that removal would take
	// Interrupted: an installation was cut; "configure" finishes it.
	Interrupted bool                `json:"interrupted"`
	Busy        bool                `json:"busy"` // another package tool is at work
	Reboot      helper.RebootAdvice `json:"reboot"`
	ReadAt      int64               `json:"readAt"`    // when apt's lists were last read (0: never)
	ReadError   string              `json:"readError"` // why the last reading failed
	// The search for updates (apt-get update).
	Checking   bool     `json:"checking"`
	CheckedAt  int64    `json:"checkedAt"`  // the last one that worked
	CheckError string   `json:"checkError"` // signature, unreachable, other
	CheckLog   []string `json:"checkLog"`   // apt's own lines
	// Pending: an update under way; Job is its unit, with apt's output.
	// Last: how the last one ended (Job then keeps its output).
	Pending *scheduler.PendingUpdate `json:"pending"`
	Last    *scheduler.UpdateResult  `json:"last"`
	Job     apps.Job                 `json:"job"`
}

type updateNotesView struct {
	State string `json:"state"` // "", fetching, done, failed
	Text  string `json:"text"`
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request, _ store.User) {
	// Not cut with the request: a reading left half way would be redone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	state, err := scheduler.LoadUpdates(ctx, s.d.Store)
	if err != nil {
		s.internalError(w, "load updates", err)
		return
	}
	if state.InFlight() {
		// Something is expected to end: look now rather than at the
		// scheduler's next minute, unless the scheduler is looking already
		// (the stored state is then answered without waiting for it).
		if state, err = scheduler.PeekUpdates(ctx, s.d.Store, s.d.Helper, s.d.Now()); err != nil {
			s.internalError(w, "step updates", err)
			return
		}
	}
	st := state.Status
	v := updateView{
		Installed: st.Installed, Candidate: st.Candidate, Available: state.Available(),
		Changes: st.Changes, KeptBack: st.KeptBack, Blocking: st.Blocking,
		Interrupted: st.Interrupted, Busy: st.Busy, Reboot: st.Reboot,
		ReadAt: state.StatusAt, ReadError: state.StatusError,
		Checking: state.Refreshing, CheckedAt: state.RefreshedAt, CheckError: state.RefreshError, CheckLog: state.RefreshLog,
		Pending: state.Pending, Last: state.Last, Job: st.Job,
		// The state keeps the notes of the candidate only, never of another version.
		Notes: updateNotesView{State: state.NotesState, Text: state.Notes},
	}
	if state.Pending != nil {
		// apt's output as it comes. No answer (the package replaces the
		// helper): the update is still pending, and the page waits.
		v.Job = apps.Job{State: "running", Log: []string{}}
		var j apps.Job
		if err := s.d.Helper.Call(ctx, helper.OpAppJob, helper.JobArgs{Job: apps.UpdateJob}, &j); err == nil {
			v.Job = j
		}
	}
	if v.Job.Log == nil {
		v.Job.Log = []string{}
	}
	writeJSON(w, http.StatusOK, v)
}

// handleUpdateCheck fetches apt's lists now, in the helper's unit.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx, cancel := s.appsCtx(r, user, time.Minute)
	defer cancel()
	if _, err := scheduler.RefreshUpdates(ctx, s.d.Store, s.d.Helper, s.d.Now()); err != nil {
		s.helperError(w, r, user, "system.update_check", err)
		return
	}
	s.audit(r, user.Username, "system.update_check", "", "ok", "")
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

// handleUpdateStart starts one of the three actions. Its end is recorded by
// the scheduler, under the same name: the package restarts this daemon.
func (s *Server) handleUpdateStart(w http.ResponseWriter, r *http.Request, user store.User) {
	var body struct {
		Action string `json:"action"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !updates.ValidAction(body.Action) {
		writeError(w, http.StatusBadRequest, "validation.action", "action must be nasbuster, system or configure", nil)
		return
	}
	ctx, cancel := s.appsCtx(r, user, 2*time.Minute)
	defer cancel()
	if err := scheduler.StartUpdate(ctx, s.d.Store, s.d.Helper, body.Action, user.Username, s.d.Now()); err != nil {
		s.helperError(w, r, user, "system.update_start", err)
		return
	}
	s.audit(r, user.Username, "system.update_start", body.Action, "ok", "")
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

// rebootConfirm is what the caller sends to restart the NAS: a restart cuts
// every share and every application.
const rebootConfirm = "restart"

func (s *Server) handleReboot(w http.ResponseWriter, r *http.Request, user store.User) {
	var body struct {
		Confirm string `json:"confirm"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Confirm != rebootConfirm {
		writeError(w, http.StatusBadRequest, "validation.confirm", `confirm must be "restart"`, nil)
		return
	}
	ctx, cancel := s.appsCtx(r, user, 2*time.Minute)
	defer cancel()
	// An update that ended and is not recorded yet is recorded first: after
	// the restart its unit is gone, and little would tell how it ended.
	state, err := scheduler.LoadUpdates(ctx, s.d.Store)
	if err == nil && state.Pending != nil {
		state, err = scheduler.StepUpdates(ctx, s.d.Store, s.d.Helper, s.d.Now(), false)
	}
	if err != nil {
		s.internalError(w, "updates before a restart", err)
		return
	}
	if state.Pending != nil {
		writeError(w, http.StatusConflict, helper.CodeJobRunning, "an update is under way, or its end is not recorded yet", nil)
		return
	}
	if err := s.d.Helper.Call(ctx, helper.OpReboot, nil, nil); err != nil {
		s.helperError(w, r, user, "system.reboot", err)
		return
	}
	s.audit(r, user.Username, "system.reboot", "", "ok", "")
	if s.d.Demo {
		// The emulated Pi "restarts" without this daemon restarting: read
		// its state again, as a daemon that starts does.
		if _, err := scheduler.StepUpdates(ctx, s.d.Store, s.d.Helper, s.d.Now(), true); err != nil {
			s.d.Logger.Warn("updates: read after the demo's restart", "err", err)
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"rebooting": true})
}
