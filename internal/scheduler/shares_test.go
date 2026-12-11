// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/helper"
	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/store"
)

// smbHelper is the emulated Pi's helper, except that smb.apply leaves out the
// shares the test names, and pool.status shows the mount the test sets: what
// the real helper answers when a folder sits on the SD card under the empty
// mount point, or another file system is mounted there (R26).
type smbHelper struct {
	helper.Client
	mu       sync.Mutex
	withheld []string
	applies  int
	failNext int      // smb.apply calls that fail before the next one works
	sent     []string // share names of the last smb.apply
	mount    *string  // nil: the pool as the demo has it; "": not mounted; else the mounted UUID
}

func (h *smbHelper) Call(ctx context.Context, op string, args, result any) error {
	switch op {
	case helper.OpSMBApply:
		h.mu.Lock()
		h.applies++
		h.sent = h.sent[:0]
		for _, sh := range args.(helper.SMBApplyArgs).Shares {
			h.sent = append(h.sent, sh.Name)
		}
		if h.failNext > 0 {
			h.failNext--
			h.mu.Unlock()
			return &helper.Error{Code: helper.CodeFailed, Message: "testparm rejected the configuration"}
		}
		res := helper.SMBApplyResult{Unmounted: []string{}, Withheld: slices.Clone(h.withheld)}
		h.mu.Unlock()
		if res.Withheld == nil {
			res.Withheld = []string{}
		}
		if result == nil {
			return nil
		}
		b, err := json.Marshal(res)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, result)
	case helper.OpPoolStatus:
		if err := h.Client.Call(ctx, op, args, result); err != nil {
			return err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if st, ok := result.(*storage.PoolStatus); ok && h.mount != nil {
			st.Mounted, st.UUID = *h.mount != "", *h.mount
			if !st.Mounted {
				st.Health = storage.HealthUnmounted
			}
		}
		return nil
	}
	return h.Client.Call(ctx, op, args, result)
}

func (h *smbHelper) set(withheld []string, mount string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.withheld, h.mount = withheld, &mount
}

func (h *smbHelper) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.applies
}

func lastAudit(t *testing.T, st *store.Store, action string) store.AuditEntry {
	t.Helper()
	list, err := st.AuditList(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		if e.Action == action {
			return e
		}
	}
	t.Fatalf("no %s in the activity log", action)
	return store.AuditEntry{}
}

// A share Samba does not serve was only said in the helper's log, and came
// back at the next share change or restart of the daemon (R26). Now the
// activity log and an alert say it, and the scheduler applies smb.conf again
// once its pool is mounted.
func TestWithheldShareComesBackOnceItsPoolIsMounted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var pool storage.PoolStatus
	if err := f.hc.Call(ctx, helper.OpPoolStatus, helper.PoolArgs{Name: "tank"}, &pool); err != nil || pool.UUID == "" {
		t.Fatalf("pool status: %+v %v", pool, err)
	}
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h

	// The pool is down, and a folder "photos" sits on the SD card in its place.
	h.set([]string{"photos"}, "")
	all, err := f.st.Shares(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ApplyShares(helper.WithActor(ctx, "alice"), f.st, h, all)
	if err != nil || !slices.Equal(res.Withheld, []string{"photos"}) {
		t.Fatalf("apply = %+v %v", res, err)
	}
	if e := lastAudit(t, f.st, "smb.withheld"); e.Actor != "alice" || e.Result != "warn" || e.Target != "photos" {
		t.Fatalf("activity log = %+v", e)
	}

	f.sched.Tick(ctx)
	active, _ := f.st.ActiveAlerts(ctx)
	if active["share.withheld:photos"] != "warn" {
		t.Fatalf("no alert for the share Samba does not serve: %v", active)
	}
	if n := h.count(); n != 1 {
		t.Fatalf("smb.conf applied %d times while the pool is still down (want 1)", n)
	}
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 1 {
		t.Fatalf("smb.conf applied again while nothing changed: %d", n)
	}

	// The pool's Btrfs is mounted again: the share is served within 5 minutes.
	h.set(nil, pool.UUID)
	f.clock = f.clock.Add(5 * time.Minute)
	r := f.sched.Tick(ctx)
	if n := h.count(); n != 2 {
		t.Fatalf("smb.conf applied %d times once the pool is back (want 2)", n)
	}
	active, _ = f.st.ActiveAlerts(ctx)
	if _, still := active["share.withheld:photos"]; still || r.AlertsResolved == 0 {
		t.Fatalf("the alert holds once the share is served: %v %+v", active, r)
	}
	if e := lastAudit(t, f.st, "smb.withheld"); e.Actor != "scheduler" || e.Result != "ok" || e.Target != "photos" {
		t.Fatalf("activity log = %+v", e)
	}

	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 2 {
		t.Fatalf("smb.conf applied again with every share served: %d", n)
	}
}

// Another file system on the mount point (a USB disk mounted by hand) is
// "mounted" too: smb.conf is applied again only when what is mounted there
// changes, not every 5 minutes while it stays.
func TestWithheldShareRetriedOnlyWhenTheMountChanges(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var pool storage.PoolStatus
	if err := f.hc.Call(ctx, helper.OpPoolStatus, helper.PoolArgs{Name: "tank"}, &pool); err != nil {
		t.Fatal(err)
	}
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h
	h.set([]string{"photos"}, "a-foreign-uuid")
	all, _ := f.st.Shares(ctx)
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}

	f.sched.Tick(ctx) // first look at the pool: what is mounted there is new, tried once
	first := h.count()
	if first != 2 {
		t.Fatalf("smb.conf applied %d times at the first look (want 2)", first)
	}
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(5 * time.Minute)
		f.sched.Tick(ctx)
	}
	if n := h.count(); n != first {
		t.Fatalf("smb.conf applied %d more times while the same file system stayed", n-first)
	}
	active, _ := f.st.ActiveAlerts(ctx)
	if active["share.withheld:photos"] != "warn" {
		t.Fatalf("alerts = %v", active)
	}

	// Unmounted by hand: nothing new is there, nothing to try.
	h.set([]string{"photos"}, "")
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != first {
		t.Fatalf("smb.conf applied once nothing was mounted any more: %d (want %d)", n, first)
	}

	h.set(nil, pool.UUID)
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != first+1 {
		t.Fatalf("smb.conf applied %d times after the pool replaced it (want %d)", n, first+1)
	}
	active, _ = f.st.ActiveAlerts(ctx)
	if _, still := active["share.withheld:photos"]; still {
		t.Fatalf("alerts = %v", active)
	}
}

// The helper unreachable for a while is no news about the mount: the next
// answer compares with the last one actually seen.
func TestWithheldShareUnknownMountIsNotAChange(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h
	h.set([]string{"photos"}, "a-foreign-uuid")
	all, _ := f.st.Shares(ctx)
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}
	f.sched.Tick(ctx) // first look: tried once
	f.sched.Helper = failingStatus{h}
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	f.sched.Helper = h
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 2 {
		t.Fatalf("smb.conf applied %d times with the same file system there all along (want 2)", n)
	}
	active, _ := f.st.ActiveAlerts(ctx)
	if active["share.withheld:photos"] != "warn" {
		t.Fatalf("alerts = %v", active)
	}
}

// Through the real helper and the emulated Pi: a pool that is down keeps its
// shares in smb.conf (R23), nothing is withheld, nothing is said about them.
// The demo used to show the share's folder while its pool was unmounted.
func TestShareOfAPoolThatIsDownIsKeptNotWithheld(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if res, err := f.demo.Runner.Run(ctx, "systemctl", "stop", "srv-cwnsb-tank.mount"); err != nil || res.ExitCode != 0 {
		t.Fatalf("unmount: %+v %v", res, err)
	}
	all, _ := f.st.Shares(ctx)
	res, err := ApplyShares(ctx, f.st, f.hc, all)
	if err != nil || len(res.Withheld) != 0 || !slices.Equal(res.Unmounted, []string{"photos"}) || res.Shares != 1 {
		t.Fatalf("apply = %+v %v", res, err)
	}
	if list, _ := f.st.AuditList(ctx, 50); slices.ContainsFunc(list, func(e store.AuditEntry) bool { return e.Action == "smb.withheld" }) {
		t.Fatalf("activity log = %+v", list)
	}
	f.sched.Tick(ctx)
	if active, _ := f.st.ActiveAlerts(ctx); active["share.withheld:photos"] != "" {
		t.Fatalf("alerts = %v", active)
	}
}

// A re-apply that fails is tried again at the next evaluation: the new mount
// is not taken as seen until Samba accepted the configuration (review of R26).
func TestWithheldShareRetriedAfterAFailedApply(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h
	h.set([]string{"photos"}, "a-foreign-uuid")
	all, _ := f.st.Shares(ctx)
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}
	f.sched.Tick(ctx) // first look: tried once (2)

	h.set([]string{"photos"}, "another-foreign-uuid")
	h.mu.Lock()
	h.failNext = 1
	h.mu.Unlock()
	f.clock = f.clock.Add(5 * time.Minute)
	if r := f.sched.Tick(ctx); len(r.Errors) == 0 {
		t.Fatalf("the failed apply is not reported: %+v", r)
	}
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 4 {
		t.Fatalf("smb.conf applied %d times (want 4: once more after the failure)", n)
	}
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 4 {
		t.Fatalf("smb.conf applied again once it worked: %d", n)
	}
}

// The pool's own Btrfs is back and a share is still left out (the helper saw
// the mount differently a moment): tried again until it is served.
func TestWithheldShareRetriedWhileItsOwnPoolIsMounted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var pool storage.PoolStatus
	if err := f.hc.Call(ctx, helper.OpPoolStatus, helper.PoolArgs{Name: "tank"}, &pool); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.st.Pools(ctx); err != nil || len(rec) != 1 || rec[0].UUID != pool.UUID {
		t.Fatalf("the recorded pool UUID is not the mounted file system's: %+v %v (mounted %s)", rec, err, pool.UUID)
	}
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h
	h.set([]string{"photos"}, pool.UUID)
	all, _ := f.st.Shares(ctx)
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}
	f.sched.Tick(ctx)
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 3 {
		t.Fatalf("smb.conf applied %d times with the pool's own Btrfs there (want 3)", n)
	}
	h.set(nil, pool.UUID)
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	if n := h.count(); n != 4 {
		t.Fatalf("smb.conf applied %d times once served (want 4)", n)
	}
}

// The scheduler applies again what Samba last accepted, never a list read
// from the database: the API writes a share there only after Samba took it,
// so a list read in between would drop it (review of R26).
func TestReapplyUsesWhatSambaLastAccepted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var pool storage.PoolStatus
	if err := f.hc.Call(ctx, helper.OpPoolStatus, helper.PoolArgs{Name: "tank"}, &pool); err != nil {
		t.Fatal(err)
	}
	h := &smbHelper{Client: f.hc}
	f.sched.Helper = h
	h.set([]string{"photos"}, "")
	all, _ := f.st.Shares(ctx)
	all = append(all, store.Share{Name: "docs", Pool: "tank"}) // accepted by Samba, not yet in the database
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}
	f.sched.Tick(ctx)
	h.set(nil, pool.UUID)
	f.clock = f.clock.Add(5 * time.Minute)
	f.sched.Tick(ctx)
	h.mu.Lock()
	sent := slices.Clone(h.sent)
	h.mu.Unlock()
	if h.count() != 2 || !slices.Equal(sent, []string{"photos", "docs"}) {
		t.Fatalf("re-applied %v (applies %d), want what Samba last accepted", sent, h.count())
	}
}

// A share left out and then deleted is not "served again".
func TestDeletedWithheldShareIsNotServedAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	h := &smbHelper{Client: f.hc}
	h.set([]string{"photos"}, "")
	all, _ := f.st.Shares(ctx)
	if _, err := ApplyShares(ctx, f.st, h, all); err != nil {
		t.Fatal(err)
	}
	h.set(nil, "")
	if _, err := ApplyShares(ctx, f.st, h, nil); err != nil {
		t.Fatal(err)
	}
	list, _ := f.st.AuditList(ctx, 50)
	for _, e := range list {
		if e.Action == "smb.withheld" && e.Result == "ok" {
			t.Fatalf("activity log says a deleted share is served again: %+v", e)
		}
	}
}

// failingStatus: the helper does not answer pool.status.
type failingStatus struct{ helper.Client }

func (c failingStatus) Call(ctx context.Context, op string, args, result any) error {
	if op == helper.OpPoolStatus {
		return &helper.Error{Code: helper.CodeFailed, Message: "unreachable"}
	}
	return c.Client.Call(ctx, op, args, result)
}
