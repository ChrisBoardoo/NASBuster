// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/crosswax/nasbuster/internal/alerts"
	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/shares"
	"github.com/crosswax/nasbuster/internal/store"
)

// SMBKey stores what the last smb.apply left out of Samba (R26).
const SMBKey = "smb"

// SMBState is what Samba last accepted, and what it left out: shares whose
// pool is not mounted while their folder exists anyway (on the SD card), or
// with another file system mounted in the pool's place.
type SMBState struct {
	Withheld []WithheldShare `json:"withheld"`
	// Applied is the desired state Samba last accepted. The scheduler applies
	// it again, never a list read from the database: the API writes a change
	// there only once Samba took it, so a list read in between would undo it.
	Applied []shares.Share `json:"applied"`
}

// WithheldShare is a share Samba does not serve, and its pool.
type WithheldShare struct {
	Share string `json:"share"`
	Pool  string `json:"pool"`
}

// LoadSMBState returns what the last smb.apply recorded (nothing if none ran).
func LoadSMBState(ctx context.Context, st *store.Store) (SMBState, error) {
	var s SMBState
	if err := st.GetSetting(ctx, SMBKey, &s); err != nil && !errors.Is(err, store.ErrNotFound) {
		return s, err
	}
	return s, nil
}

// smbSlot: one smb.apply at a time in nasbusterd, so that what is recorded
// is the configuration Samba really has (the API and the scheduler both
// apply it). A channel, so that a request gives up when its client does.
var smbSlot = make(chan struct{}, 1)

func lockSMB(ctx context.Context) error {
	select {
	case smbSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlockSMB() { <-smbSlot }

// ApplyShares pushes the complete desired state to Samba through the helper
// (ADR-0009), then records it with the shares left out, and writes to the
// activity log when that list changes. The actor comes from ctx
// (helper.WithActor).
func ApplyShares(ctx context.Context, st *store.Store, hc helper.Client, all []store.Share) (helper.SMBApplyResult, error) {
	desired := make([]shares.Share, 0, len(all))
	for _, sh := range all {
		access := make([]shares.Access, 0, len(sh.Access))
		for _, a := range sh.Access {
			access = append(access, shares.Access{User: a.User, Mode: a.Mode})
		}
		desired = append(desired, shares.Share{Name: sh.Name, Pool: sh.Pool, Access: access,
			TimeMachine: sh.TimeMachine, TimeMachineMaxGiB: sh.TimeMachineMaxGiB, Recycle: sh.Recycle, RecycleDays: sh.RecycleDays})
	}
	if err := lockSMB(ctx); err != nil {
		return helper.SMBApplyResult{}, err
	}
	defer unlockSMB()
	return applyLocked(ctx, st, hc, desired)
}

// reapplyShares applies again what Samba last accepted (R26).
func reapplyShares(ctx context.Context, st *store.Store, hc helper.Client) error {
	if err := lockSMB(ctx); err != nil {
		return err
	}
	defer unlockSMB()
	prev, err := LoadSMBState(ctx, st)
	if err != nil {
		return err
	}
	if len(prev.Applied) == 0 { // a share is left out, so it was applied: never an empty smb.conf
		return errors.New("no applied Samba configuration recorded")
	}
	_, err = applyLocked(ctx, st, hc, prev.Applied)
	return err
}

func applyLocked(ctx context.Context, st *store.Store, hc helper.Client, desired []shares.Share) (helper.SMBApplyResult, error) {
	var res helper.SMBApplyResult
	if err := hc.Call(ctx, helper.OpSMBApply, helper.SMBApplyArgs{Shares: desired}, &res); err != nil {
		return res, err
	}
	pools := make(map[string]string, len(desired))
	for _, sh := range desired {
		pools[sh.Name] = sh.Pool
	}
	next := SMBState{Withheld: []WithheldShare{}, Applied: desired}
	for _, name := range res.Withheld {
		next.Withheld = append(next.Withheld, WithheldShare{Share: name, Pool: pools[name]})
	}
	prev, err := LoadSMBState(ctx, st)
	if err != nil {
		slog.Warn("could not read what Samba last left out", "err", err)
	}
	// Samba has the new configuration: a failure to record it is not the
	// caller's failure, but it is said. The scheduler then sees nothing left
	// out, and the next apply records it.
	if err := st.SetSetting(ctx, SMBKey, next); err != nil {
		slog.Warn("could not record the shares Samba left out", "withheld", res.Withheld, "err", err)
	}
	was, now := withheldNames(prev), withheldNames(next)
	if slices.Equal(was, now) {
		return res, nil
	}
	actor := helper.ActorOf(ctx)
	if actor == "" {
		actor = "nasbusterd"
	}
	e := store.AuditEntry{Actor: actor, Action: "smb.withheld", Target: strings.Join(now, ", "), Result: "warn",
		Detail: "not served: pool not mounted, or another file system in its place"}
	if len(now) == 0 {
		// Only those still configured are served again; a deleted one is not.
		back := slices.DeleteFunc(was, func(n string) bool { _, kept := pools[n]; return !kept })
		if len(back) == 0 {
			return res, nil
		}
		e.Target, e.Result, e.Detail = strings.Join(back, ", "), "ok", "served again"
	}
	if err := st.Audit(ctx, e); err != nil {
		slog.Warn("could not write to the activity log", "action", e.Action, "err", err)
	}
	return res, nil
}

func withheldNames(s SMBState) []string {
	out := make([]string, 0, len(s.Withheld))
	for _, w := range s.Withheld {
		out = append(out, w.Share)
	}
	slices.Sort(out)
	return out
}

// mountSeen is what pool.status shows on a pool's mount point: "" when
// nothing is mounted, else what is (another file system counts too).
func mountSeen(mounted bool, uuid string) string {
	if !mounted {
		return ""
	}
	return "mounted:" + uuid
}

// sharesBack applies smb.conf again when the pool of a share Samba does not
// serve (R26) shows something new mounted in its place, or its own Btrfs:
// once the pool is back, the share is served within 5 minutes, not at the
// next share change or restart of the daemon. Not every 5 minutes while
// another file system stays there. A pool whose status is unknown keeps what
// was last seen; a mount is taken as seen only once Samba accepted the
// configuration, so a failed apply is tried again. It returns the shares
// still left out, for their alerts.
func (s *Scheduler) sharesBack(ctx context.Context, state *State, pools []alerts.PoolInput, r *Report) []alerts.ShareInput {
	own := map[string]string{} // pool -> its file system UUID
	if recorded, err := s.Store.Pools(ctx); err == nil {
		for _, p := range recorded {
			own[p.Name] = p.UUID
		}
	}
	retry := map[string]bool{}
	seen := make(map[string]string, len(pools))
	for _, in := range pools {
		was, known := state.PoolMounts[in.Name]
		if in.Status == nil {
			if known {
				seen[in.Name] = was
			}
			continue
		}
		now := mountSeen(in.Status.Mounted, in.Status.UUID)
		seen[in.Name] = now
		back := in.Status.Mounted && in.Status.UUID != "" && in.Status.UUID == own[in.Name]
		retry[in.Name] = back || (now != "" && now != was) // never seen: was is ""
	}

	smb, err := LoadSMBState(ctx, s.Store)
	if err != nil {
		r.Errors = append(r.Errors, "smb state: "+err.Error())
		state.PoolMounts = seen
		return nil
	}
	if slices.ContainsFunc(smb.Withheld, func(w WithheldShare) bool { return retry[w.Pool] }) {
		if err := reapplyShares(ctx, s.Store, s.Helper); err != nil {
			r.Errors = append(r.Errors, "smb.apply: "+err.Error())
			s.audit(ctx, "smb.apply", "", "error", err.Error())
			// Not taken as seen: the next evaluation tries again.
			for name, again := range retry {
				if !again {
					continue
				}
				if was, known := state.PoolMounts[name]; known {
					seen[name] = was
				} else {
					delete(seen, name)
				}
			}
		} else if smb, err = LoadSMBState(ctx, s.Store); err != nil {
			r.Errors = append(r.Errors, "smb state: "+err.Error())
			state.PoolMounts = seen
			return nil
		}
	}
	state.PoolMounts = seen
	out := make([]alerts.ShareInput, 0, len(smb.Withheld))
	for _, w := range smb.Withheld {
		out = append(out, alerts.ShareInput{Share: w.Share, Pool: w.Pool})
	}
	return out
}
