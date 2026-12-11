// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/sysexec"
)

// limitRecorder notes the limit of every command an operation runs: what the
// operation would take if each command went to its own limit.
type limitRecorder struct {
	sysexec.Runner
	total   time.Duration
	longest time.Duration
	cmds    []string
	// unbounded: commands run without a limit of their own.
	unbounded []string
}

func (r *limitRecorder) Run(ctx context.Context, name string, args ...string) (sysexec.Result, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	if until, ok := ctx.Deadline(); ok {
		d := time.Until(until).Round(time.Second)
		r.total += d
		r.longest = max(r.longest, d)
		r.cmds = append(r.cmds, d.String()+" "+cmd)
	} else {
		r.unbounded = append(r.unbounded, cmd)
	}
	return r.Runner.Run(ctx, name, args...)
}

// remountReads are the commands a repair may run without a limit of its own:
// they only read.
var remountReads = []string{
	"findmnt ", "mdadm --examine ", "systemctl show ", "systemctl is-active ", "systemctl is-enabled ", "journalctl _SYSTEMD_INVOCATION_ID=",
	"btrfs filesystem show ", "btrfs filesystem usage ", "btrfs --format json ", "btrfs scrub status ", "btrfs replace status ", "btrfs balance status ",
}

// RemountBudget is what the API waits for (plus a margin). It must cover what
// the three repairs that remount a pool take when every command they give a
// limit to goes to that limit, with Docker tied to the pool: otherwise the API
// answers 502 to a repair that worked, and the services that did not come
// back are never named. The limits are summed from the commands really run,
// so a step added to one of these operations shows here. The short reads
// (findmnt, mdadm --examine, systemctl show) have no limit of their own and
// are not in the sum: they take milliseconds, and no budget could count
// dozens of them at the runner's default (30 s).
func TestRemountBudgetCoversEveryStep(t *testing.T) {
	docker := map[string]string{"docker.service": "enabled"}
	for name, run := range map[string]func(t *testing.T, rec *limitRecorder){
		"mirror, degraded mount": func(t *testing.T, rec *limitRecorder) {
			e := newResumeEnv(t, sysDiskBackNoEntry)
			e.unmounted, e.oldName, e.dockerDown = true, true, true
			rec.Runner, e.ops.Run = e.ops.Run, rec
			if out, err := e.ops.poolMountDegraded(context.Background(), PoolConfirmArgs{Name: "tank", Confirm: "tank"}); err != nil || !out.Mounted {
				t.Fatalf("degraded mount = %+v %v", out, err)
			}
		},
		"mirror, resume": func(t *testing.T, rec *limitRecorder) {
			e := newResumeEnv(t, sysDiskBackNoEntry)
			e.degraded, e.mixed = true, true
			rec.Runner, e.ops.Run = e.ops.Run, rec
			if out, err := e.ops.poolResume(context.Background(), PoolResumeArgs{Name: "tank", Confirm: "tank", Shares: []string{"photos", "docs"}}); err != nil || !out.Remounted {
				t.Fatalf("resume = %+v %v", out, err)
			}
		},
		"parity, degraded mount": func(t *testing.T, rec *limitRecorder) {
			e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, docker)
			rec.Runner, e.ops.Run = e.ops.Run, rec
			if out, err := e.ops.poolMountDegraded(context.Background(), PoolConfirmArgs{Name: "e2", Confirm: "e2"}); err != nil || !out.Mounted {
				t.Fatalf("degraded mount = %+v %v", out, err)
			}
		},
		"parity, reassembly": func(t *testing.T, rec *limitRecorder) {
			e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, docker)
			rec.Runner, e.ops.Run = e.ops.Run, rec
			if out, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"}); err != nil || !out.Mounted {
				t.Fatalf("reassembly = %+v %v", out, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &limitRecorder{}
			run(t, rec)
			t.Logf("%d commands with a limit, %v in all (longest %v); %d without a limit", len(rec.cmds), rec.total, rec.longest, len(rec.unbounded))
			if rec.total > RemountBudget {
				t.Errorf("each command at its limit: %v, more than RemountBudget (%v):\n%s", rec.total, RemountBudget, strings.Join(rec.cmds, "\n"))
			}
			// A step given no limit must be a read, never something that
			// changes the pool: those are the ones a budget has to count.
			for _, cmd := range rec.unbounded {
				if !slices.ContainsFunc(remountReads, func(read string) bool { return strings.HasPrefix(cmd, read) }) {
					t.Errorf("a command that is not a read runs without a limit of its own: %s", cmd)
				}
			}
		})
	}
}
