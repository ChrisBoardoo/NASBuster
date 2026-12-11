// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/fixture"
	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

const (
	e2UUID = "30ab94bd:026ffe21:8fd777ae:9d3632d2" // from the Pi 5
	e2Want = "30ab94bd026ffe218fd777ae9d3632d2"
	// md127 runs with sdc1 left out by the forced assembly.
	e2Running = "-- dev/md/cwnsb-e2 -> ../md127 --\n-- proc/mdstat --\n" +
		"Personalities : [raid5]\n" +
		"md127 : active raid5 sda1[0] sdd1[2]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/2] [U_U]\n" +
		"      bitmap: 1/1 pages [4KB], 65536KB chunk\n\nunused devices: <none>\n"
)

// superblock renders `mdadm --examine` as on the Pi 5.
func superblock(part, uuid string, role int) sysexec.Result {
	return sysexec.Result{Stdout: []byte(fmt.Sprintf(`/dev/%s:
          Magic : a92b4efc
        Version : 1.2
     Array UUID : %s
     Raid Level : raid5
   Raid Devices : 3
         Events : 763
   Device Role : Active device %d
   Array State : AAA ('A' == active, '.' == missing, 'R' == replacing)
`, part, uuid, role))}
}

// The member left out is probed again just before --re-add or --add: a kernel
// name that now points at another disk is never written to.
func TestTakeBackLeftOutProbesFirst(t *testing.T) {
	roles := map[string]int{"sda1": 0, "sdc1": 1, "sdd1": 2}
	for _, tc := range []struct {
		name     string
		examine  sysexec.Result
		reAdd    int // exit code of --re-add
		taken    bool
		commands []string // mdadm --manage actions run
	}{
		{"same member, bitmap", superblock("sdc1", e2UUID, 1), 0, true, []string{"--re-add"}},
		{"same member, full rebuild", superblock("sdc1", e2UUID, 1), 1, true, []string{"--re-add", "--add"}},
		{"another array now", superblock("sdc1", "11111111:22222222:33333333:44444444", 1), 0, false, nil},
		{"another place now", superblock("sdc1", e2UUID, 2), 0, false, nil},
		{"no superblock now", sysexec.Result{ExitCode: 1}, 0, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := sysexec.NewFake().
				Set(tc.examine, "mdadm", "--examine", "/dev/sdc1").
				Set(sysexec.Result{ExitCode: tc.reAdd}, "mdadm", "--manage", "/dev/md/cwnsb-e2", "--re-add", "/dev/sdc1").
				Set(sysexec.Result{}, "mdadm", "--manage", "/dev/md/cwnsb-e2", "--add", "/dev/sdc1")
			o := &Ops{Run: run, FS: fixture.Parse([]byte(e2Running))}
			reAdded, leftOut := o.takeBackLeftOut(context.Background(), "e2", e2Want, []string{"sda1", "sdc1", "sdd1"}, roles)
			if got := slices.Contains(reAdded, "sdc1"); got != tc.taken || slices.Contains(leftOut, "sdc1") == tc.taken {
				t.Fatalf("reAdded %v, leftOut %v", reAdded, leftOut)
			}
			var manage []string
			for _, c := range run.Calls() {
				if len(c) == 5 && c[1] == "--manage" {
					manage = append(manage, c[3])
				}
			}
			if !slices.Equal(manage, tc.commands) {
				t.Fatalf("mdadm --manage %v, want %v", manage, tc.commands)
			}
		})
	}
}

func TestLockPoolOneOperationAtATime(t *testing.T) {
	o := &Ops{}
	unlock, err := o.lockPool("e2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.lockPool("e2"); err == nil || err.Code != CodePoolBusy {
		t.Fatalf("second operation on e2: %v", err)
	}
	other, err := o.lockPool("tank")
	if err != nil {
		t.Fatalf("another pool is free: %v", err)
	}
	other()
	unlock()
	again, err := o.lockPool("e2")
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	again()
	// Through Dispatch: a reassembly while another holds the pool.
	unlock, _ = o.lockPool("e2")
	defer unlock()
	_, derr := o.Dispatch(context.Background(), Request{Op: OpPoolReassemble, Args: []byte(`{"name":"e2","confirm":"e2"}`)})
	if derr == nil || derr.Code != CodePoolBusy {
		t.Fatalf("reassemble during another operation: %v", derr)
	}
}

// sysfs is the truth for the work under way: a repair not yet in
// /proc/mdstat, and one stopped halfway (sync_min kept).
func TestMDStatusReadsSysfs(t *testing.T) {
	const idle = "-- dev/md/cwnsb-e2 -> ../md127 --\n-- proc/mdstat --\n" +
		"md127 : active raid5 sda1[0] sdd1[2] sdc1[1]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/3] [UUU]\n\nunused devices: <none>\n"
	for _, tc := range []struct {
		action, syncMin string
		sync            string // "" for none
		interrupted     bool
	}{
		{"idle\n", "0\n", "", false},
		{"idle\n", "81264640\n", "", true},
		{"idle\n", "", "", false},
		{"repair\n", "0\n", "repair", false},
		{"recover\n", "0\n", "", false}, // a failed member, no spare: nothing runs (lab)
		{"frozen\n", "0\n", "", false},
	} {
		files := idle + "-- sys/block/md127/md/sync_action --\n" + tc.action
		if tc.syncMin != "" {
			files += "-- sys/block/md127/md/sync_min --\n" + tc.syncMin
		}
		md := (&Ops{FS: fixture.Parse([]byte(files))}).mdStatus("e2")
		if md == nil {
			t.Fatalf("%q: no status", tc.action)
		}
		if (md.Sync == nil) != (tc.sync == "") || (md.Sync != nil && md.Sync.Action != tc.sync) || md.Interrupted != tc.interrupted {
			t.Fatalf("%q sync_min %q: sync %+v, interrupted %v", tc.action, tc.syncMin, md.Sync, md.Interrupted)
		}
	}
}

// A repair always covers the whole array: sync_min and sync_max are set back
// before it starts (Debian's mdcheck leaves sync_min where it stopped).
func TestRepairParityCoversTheWholeArray(t *testing.T) {
	const complete = "-- dev/md/cwnsb-e2 -> ../md127 --\n-- proc/mdstat --\n" +
		"md127 : active raid5 sda1[0] sdd1[2] sdc1[1]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/3] [UUU]\n\nunused devices: <none>\n" +
		"-- sys/block/md127/md/sync_action --\nidle\n-- sys/block/md127/md/sync_min --\n81264640\n"
	files := NewMemFiles()
	files.WriteFile("/etc/mdadm/mdadm.conf", []byte("# BEGIN CrossWax NasBuster pool e2\nARRAY /dev/md/cwnsb-e2 metadata=1.2 UUID="+e2UUID+"\n# END CrossWax NasBuster pool e2\n"), 0o644)
	run := sysexec.NewFake().Set(sysexec.Result{}, "mdadm", "--action=repair", "/dev/md/cwnsb-e2")
	var order []string
	o := &Ops{Run: run, FS: fixture.Parse([]byte(complete)), Files: files, MDConf: "/etc/mdadm/mdadm.conf",
		WriteSysfs: func(p string, v []byte) error { order = append(order, p+"="+string(v)); return nil }}
	if _, err := o.poolRepairParity(context.Background(), PoolArgs{Name: "e2"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"/sys/block/md127/md/sync_min=0", "/sys/block/md127/md/sync_max=max"}
	if !slices.Equal(order, want) || len(run.Calls()) != 1 {
		t.Fatalf("writes %v, calls %v", order, run.Calls())
	}
	// Without a way to set the window, no partial repair is started.
	o.WriteSysfs = nil
	if _, err := o.poolRepairParity(context.Background(), PoolArgs{Name: "e2"}); err == nil || len(run.Calls()) != 1 {
		t.Fatalf("repair without the window: %v, calls %v", err, run.Calls())
	}
}

// Debian's monthly mdcheck can start between the reading of the array's state
// and the write of sync_min: the kernel then refuses the write (EBUSY, seen
// in the lab). That is "busy", which the scheduler tries again, not a failure;
// and no repair is asked on a window that could not be set.
func TestRepairWindowRefusedByABusyArray(t *testing.T) {
	const complete = "-- dev/md/cwnsb-e2 -> ../md127 --\n" +
		"-- dev/disk/by-id/md-uuid-" + e2UUID + " -> ../../md127 --\n" +
		"-- proc/mdstat --\n" +
		"md127 : active raid5 sdd1[3] sdc1[1] sda1[0]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/3] [UUU]\n\nunused devices: <none>\n" +
		"-- sys/block/md127/md/sync_action --\nidle\n-- sys/block/md127/md/sync_min --\n81264640\n"
	files := NewMemFiles()
	files.WriteFile("/etc/mdadm/mdadm.conf", []byte("# BEGIN CrossWax NasBuster pool e2\nARRAY /dev/md/cwnsb-e2 metadata=1.2 UUID="+e2UUID+"\n# END CrossWax NasBuster pool e2\n"), 0o644)
	for _, c := range []struct {
		name string
		err  error
		code string
	}{
		{"busy", &fs.PathError{Op: "write", Path: "/sys/block/md127/md/sync_min", Err: syscall.EBUSY}, CodePoolBusy},
		{"other", &fs.PathError{Op: "write", Path: "/sys/block/md127/md/sync_min", Err: syscall.EINVAL}, CodeFailed},
		{"unknown", errors.New("write: resource busy, says a text"), CodeFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := sysexec.NewFake().Set(sysexec.Result{}, "mdadm", "--action=repair", "/dev/md/cwnsb-e2")
			o := &Ops{Run: run, FS: fixture.Parse([]byte(complete)), Files: files, MDConf: "/etc/mdadm/mdadm.conf",
				WriteSysfs: func(string, []byte) error { return c.err }}
			_, err := o.poolRepairParity(context.Background(), PoolArgs{Name: "e2"})
			if err == nil || err.Code != c.code {
				t.Fatalf("got %v, want %s", err, c.code)
			}
			if len(run.Calls()) != 0 {
				t.Fatalf("a repair was asked on a window that was not set: %v", run.Calls())
			}
		})
	}
}

// After a reboot on the Pi 5, the initramfs (built before the pool existed)
// assembled the array as /dev/md/rpi5-nas:cwnsb-e2: no /dev/md/cwnsb-e2. The
// array is found by its UUID, and mdadm is given its kernel device.
func TestArrayFoundByUUIDAfterBoot(t *testing.T) {
	const renamed = "-- dev/md/rpi5-nas:cwnsb-e2 -> ../md127 --\n" +
		"-- dev/disk/by-id/md-uuid-" + e2UUID + " -> ../../md127 --\n" +
		"-- dev/md/cwnsb-other -> ../md126 --\n" + // another pool's name: never taken for e2
		"-- proc/mdstat --\n" +
		"md127 : active (auto-read-only) raid5 sdd1[3] sdc1[1] sda1[0]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/3] [UUU]\n\nunused devices: <none>\n" +
		"-- sys/block/md127/md/sync_action --\nidle\n-- sys/block/md127/md/sync_min --\n0\n"
	files := NewMemFiles()
	files.WriteFile("/etc/mdadm/mdadm.conf", []byte("# BEGIN CrossWax NasBuster pool e2\nARRAY /dev/md/cwnsb-e2 metadata=1.2 UUID="+e2UUID+"\n# END CrossWax NasBuster pool e2\n"), 0o644)
	run := sysexec.NewFake().Set(sysexec.Result{}, "mdadm", "--action=repair", "/dev/md127")
	o := &Ops{Run: run, FS: fixture.Parse([]byte(renamed)), Files: files, MDConf: "/etc/mdadm/mdadm.conf",
		WriteSysfs: func(string, []byte) error { return nil }}
	md := o.mdStatus("e2")
	if md == nil || md.Active != 3 || md.Degraded() {
		t.Fatalf("array not seen after the boot: %+v", md)
	}
	if got := o.mdDevice("e2"); got != "/dev/md127" {
		t.Fatalf("mdDevice = %q", got)
	}
	if _, err := o.poolRepairParity(context.Background(), PoolArgs{Name: "e2"}); err != nil {
		t.Fatalf("repair: %v (calls %v)", err, run.Calls())
	}
	// Without the UUID link (no mdadm.conf block), a name is the only way.
	o.Files = NewMemFiles()
	if k := o.mdKernel("e2"); k != "" {
		t.Fatalf("found %q without its UUID nor its name", k)
	}
}

// parityEnv is the parity pool e2 with its array not running and the pool not
// mounted: what the helper finds after a boot, or after a first reassembly
// that failed once the pool was unmounted.
type parityEnv struct {
	ops           *Ops
	run           *sysexec.Fake
	mounted       bool
	assembleFails bool
	showFails     bool              // `systemctl show` answers nothing
	active        map[string]bool   // services already running
	started       []string          // units started, in order
	startFails    map[string]bool   // services whose start job fails
	mountUnseen   bool              // the mount unit's start succeeds, yet the pool is not mounted
	stopLate      bool              // the mount unit's stop fails (its time is up), yet the pool is unmounted in the end
	timers        map[string]string // `systemctl show <timer> -p ActiveState,SubState` answers; absent: unknown unit
	timerFails    bool              // that `systemctl show` fails (no bus)
}

// newParityEnv: roles gives the place each plugged-in member claims in its
// superblock; services, the answer of `systemctl is-enabled` for each service
// that requires the pool's mount. None of them runs.
func newParityEnv(t *testing.T, roles map[string]int, services map[string]string) *parityEnv {
	t.Helper()
	e := &parityEnv{run: sysexec.NewFake()}
	const notStarted = "-- proc/mdstat --\nPersonalities : [raid5]\nunused devices: <none>\n"
	const unit = "srv-cwnsb-e2.mount"
	files := NewMemFiles()
	files.WriteFile("/etc/mdadm/mdadm.conf", []byte("# BEGIN CrossWax NasBuster pool e2\nARRAY /dev/md/cwnsb-e2 metadata=1.2 UUID="+e2UUID+"\n# END CrossWax NasBuster pool e2\n"), 0o644)
	files.WriteFile("/etc/systemd/system/"+unit, []byte(storage.MountUnit("e2", testUUID)), 0o644)
	var disks []storage.Disk
	var parts []string
	for part := range roles {
		parts = append(parts, part)
	}
	slices.Sort(parts)
	for _, part := range parts {
		disks = append(disks, storage.Disk{ID: strings.TrimSuffix(part, "1"),
			Partitions: []storage.Partition{{Name: part, FSType: "linux_raid_member", UUID: e2UUID}}})
	}
	e.ops = &Ops{Run: e.run, FS: fixture.Parse([]byte(notStarted)), Logger: quietLogger(), Files: files,
		UnitDir: "/etc/systemd/system", MDConf: "/etc/mdadm/mdadm.conf", Sleep: func(time.Duration) {},
		Discover: func(context.Context) ([]storage.Disk, error) { return disks, nil }}

	e.run.Handle("findmnt", func([]string) (sysexec.Result, error) {
		if !e.mounted {
			return sysexec.Result{ExitCode: 1}, nil
		}
		return sysexec.Result{Stdout: []byte(`{"filesystems":[{"target":"/srv/cwnsb/e2","source":"/dev/md127","fstype":"btrfs","uuid":"` + testUUID + `","options":"rw,noatime"}]}`)}, nil
	})
	e.run.Handle("udevadm", func([]string) (sysexec.Result, error) { return sysexec.Result{}, nil })
	e.run.Handle("mdadm", func(args []string) (sysexec.Result, error) {
		switch args[0] {
		case "--examine":
			part := strings.TrimPrefix(args[1], "/dev/")
			role, ok := roles[part]
			if !ok {
				return sysexec.Result{ExitCode: 1}, nil
			}
			return superblock(part, e2UUID, role), nil
		case "--assemble":
			if e.assembleFails {
				return sysexec.Result{ExitCode: 1, Stderr: []byte("mdadm: failed to RUN_ARRAY /dev/md/cwnsb-e2: Input/output error\n")}, nil
			}
			// The array runs with every member that was plugged in.
			line := "md127 : active raid5"
			for _, part := range parts {
				line += fmt.Sprintf(" %s[%d]", part, roles[part])
			}
			files.WriteFile("/dev/md/cwnsb-e2", nil, 0o644)
			e.ops.FS = fixture.Parse([]byte("-- dev/md/cwnsb-e2 -> ../md127 --\n-- proc/mdstat --\nPersonalities : [raid5]\n" + line + "\n" +
				fmt.Sprintf("      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/%d] [UUU]\n\nunused devices: <none>\n", len(parts))))
		}
		return sysexec.Result{}, nil
	})
	e.run.Handle("systemctl", func(args []string) (sysexec.Result, error) {
		switch {
		case args[0] == "show" && strings.HasPrefix(args[1], "mdadm-last-resort@"):
			if e.timerFails {
				return sysexec.Result{ExitCode: 1, Stderr: []byte("Failed to connect to bus: No such file or directory\n")}, nil
			}
			if out, ok := e.timers[args[1]]; ok {
				return sysexec.Result{Stdout: []byte(out)}, nil
			}
			// An unknown unit: systemd 257 answers with its defaults, code 0.
			return sysexec.Result{Stdout: []byte("ActiveState=inactive\nSubState=dead\n")}, nil
		case args[0] == "show" && args[1] == unit:
			if e.showFails {
				return sysexec.Result{ExitCode: 1, Stderr: []byte("Failed to connect to bus: No such file or directory\n")}, nil
			}
			required := []string{"srv-cwnsb-e2-.docker-overlay2-ab12-merged.mount"}
			for s := range services {
				required = append(required, s)
			}
			slices.Sort(required)
			return sysexec.Result{Stdout: []byte(strings.Join(required, " ") + "\n")}, nil
		case args[0] == "is-active":
			if e.active[args[1]] || (args[1] == unit && e.mounted) {
				return sysexec.Result{Stdout: []byte("active\n")}, nil
			}
			return sysexec.Result{ExitCode: 3, Stdout: []byte("inactive\n")}, nil
		case args[0] == "is-enabled":
			// Codes read on systemd 257: 0 for enabled, static and alias;
			// the manual gives 0 for indirect too, and non-zero for the rest.
			state, code := services[args[1]], 1
			switch state {
			case "enabled", "enabled-runtime", "static", "alias", "indirect":
				code = 0
			}
			return sysexec.Result{ExitCode: code, Stdout: []byte(state + "\n")}, nil
		case args[0] == "stop" && args[1] == unit && e.stopLate:
			e.mounted = false
			return sysexec.Result{ExitCode: -1}, fmt.Errorf("systemctl: %w", context.DeadlineExceeded)
		case args[0] == "start":
			e.started = append(e.started, args[1])
			if args[1] == unit {
				e.mounted = !e.mountUnseen
			}
			if e.startFails[args[1]] {
				// What systemd 257 prints (tools/lab/probe-services.sh).
				return sysexec.Result{ExitCode: 1, Stderr: []byte("Job for " + args[1] + " failed because the control process exited with error code.\n")}, nil
			}
		}
		return sysexec.Result{}, nil
	})
	return e
}

// ran reports whether a command starting with these words was run.
func (e *parityEnv) ran(words ...string) bool {
	for _, c := range e.run.Calls() {
		if len(c) >= len(words) && slices.Equal(c[:len(words)], words) {
			return true
		}
	}
	return false
}

// Two disks claim the same place (an old member, replaced, then plugged back):
// mdadm would pick one of them by itself. Never forced (ADR-0032), and that
// holds for the degraded mount too, whatever page the request comes from.
func TestParityDegradedMountRefusedWhenDisksDisagree(t *testing.T) {
	ctx := context.Background()
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2, "sdd1": 1}, nil)
	st, err := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Reassemble == nil || st.Reassemble.Reason != storage.ReassembleRoles || st.CanReassemble {
		t.Fatalf("four members, two on one place: %+v", st.Reassemble)
	}
	if st.CanMountDegraded {
		t.Fatal("a degraded mount is offered while two disks claim the same place")
	}
	_, err = e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"})
	if errCodeOf(err) != CodeCannotReassemble || err.Params["reason"] != storage.ReassembleRoles {
		t.Fatalf("degraded mount with two disks on one place: %v", err)
	}
	if e.ran("mdadm", "--assemble") || e.ran("mdadm", "--stop") || len(e.started) > 0 || e.mounted {
		t.Fatalf("the refusal touched the array: %v", e.run.Calls())
	}

	// One disk missing, the others agree: the degraded mount stays possible.
	e = newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, nil)
	if st, _ := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"}); !st.CanMountDegraded || st.Reassemble.Reason != storage.ReassembleMissingDisks {
		t.Fatalf("one disk missing: canMountDegraded %v, %+v", st.CanMountDegraded, st.Reassemble)
	}
	if out, err := e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"}); err != nil || !out.Mounted {
		t.Fatalf("degraded mount with one disk missing: %+v %v", out, err)
	}
	if !e.ran("mdadm", "--assemble", "--run", "/dev/md/cwnsb-e2") {
		t.Fatalf("no assembly: %v", e.run.Calls())
	}
}

// At boot, udev leaves a parity array that lacks a disk inactive, and Debian's
// mdadm-last-resort@<md>.timer runs it 30 s later (seen on the Pi 5 and in the
// lab, tools/lab/probe-lastresort.sh): /dev/md is empty meanwhile, as if
// nothing held the members. No degraded mount is offered nor done while that
// timer waits or fires: the helper would stop the array Debian is about to run.
// Once it has fired (elapsed), or when none is armed, the button is back.
func TestParityDegradedMountWaitsForDebiansLastResort(t *testing.T) {
	ctx := context.Background()
	const timer = "mdadm-last-resort@md127.timer"
	const inactive = "-- proc/mdstat --\nPersonalities : [raid5]\nmd127 : inactive sdc1[2](S) sda1[0](S)\n      243063808 blocks super 1.2\n\nunused devices: <none>\n"
	for _, sub := range []string{"waiting", "running"} {
		e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, nil)
		e.ops.FS = fixture.Parse([]byte(inactive))
		e.timers = map[string]string{timer: "ActiveState=active\nSubState=" + sub + "\n"}
		st, err := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"})
		if err != nil {
			t.Fatal(err)
		}
		if st.CanMountDegraded || !st.StartingDegraded {
			t.Fatalf("%s: canMountDegraded %v, startingDegraded %v", sub, st.CanMountDegraded, st.StartingDegraded)
		}
		_, err = e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"})
		if errCodeOf(err) != CodePoolStarting {
			t.Fatalf("%s: degraded mount while Debian starts the array: %v", sub, err)
		}
		if e.ran("mdadm", "--stop") || e.ran("mdadm", "--assemble") || e.mounted {
			t.Fatalf("%s: the refusal touched the array: %v", sub, e.run.Calls())
		}
	}
	// systemd cannot say: the button stays (a wasted click at worst), but the
	// mount itself refuses before it stops anything (a check that cannot
	// answer says no).
	for name, fails := range map[string]bool{"empty answer": false, "systemd unreachable": true} {
		e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, nil)
		e.ops.FS = fixture.Parse([]byte(inactive))
		e.timers, e.timerFails = map[string]string{timer: ""}, fails
		if st, _ := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"}); !st.CanMountDegraded || st.StartingDegraded {
			t.Fatalf("%s: canMountDegraded %v, startingDegraded %v", name, st.CanMountDegraded, st.StartingDegraded)
		}
		if _, err := e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"}); errCodeOf(err) != CodeFailed {
			t.Fatalf("%s: degraded mount without knowing Debian's timer: %v", name, err)
		}
		if e.ran("mdadm", "--stop") || e.ran("mdadm", "--assemble") || e.mounted {
			t.Fatalf("%s: the refusal touched the array: %v", name, e.run.Calls())
		}
	}
	for name, answer := range map[string]string{
		"fired":   "ActiveState=active\nSubState=elapsed\n",
		"stopped": "ActiveState=inactive\nSubState=dead\n",
	} {
		e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, nil)
		e.ops.FS = fixture.Parse([]byte(inactive))
		e.timers = map[string]string{timer: answer}
		if st, _ := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"}); !st.CanMountDegraded || st.StartingDegraded {
			t.Fatalf("%s: canMountDegraded %v, startingDegraded %v", name, st.CanMountDegraded, st.StartingDegraded)
		}
		if out, err := e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"}); err != nil || !out.Mounted {
			t.Fatalf("%s: degraded mount: %+v %v", name, out, err)
		}
		if !e.ran("mdadm", "--stop", "/dev/md127") {
			t.Fatalf("%s: the inactive array was not released first: %v", name, e.run.Calls())
		}
	}
}

// A disk plugged in between the reading of the members and the assembly (it
// comes back under another name, or cannot be read any more): the degraded
// mount reads the members again just before assembling, and refuses.
func TestParityDegradedMountRefusedWhenDisksChange(t *testing.T) {
	ctx := context.Background()
	disk := func(part string) storage.Disk {
		return storage.Disk{ID: strings.TrimSuffix(part, "1"),
			Partitions: []storage.Partition{{Name: part, FSType: "linux_raid_member", UUID: e2UUID}}}
	}
	for _, c := range []struct {
		name  string
		later []storage.Disk // what the second reading finds
		err   error
		place int // the place sdc1 claims at the second reading
	}{
		{"another name", []storage.Disk{disk("sda1"), disk("sde1")}, nil, 2},
		{"one more", []storage.Disk{disk("sda1"), disk("sdc1"), disk("sde1")}, nil, 2},
		{"one less", []storage.Disk{disk("sda1")}, nil, 2},
		{"none", nil, nil, 2},
		{"unreadable", nil, errors.New("lsblk: exit status 32"), 2},
		// Another disk took the name: same list, but it claims sda1's place.
		{"same names, same place twice", []storage.Disk{disk("sda1"), disk("sdc1")}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			roles := map[string]int{"sda1": 0, "sdc1": 2, "sde1": 1}
			e := newParityEnv(t, roles, nil)
			readings := 0
			e.ops.Discover = func(context.Context) ([]storage.Disk, error) {
				if readings++; readings == 1 {
					return []storage.Disk{disk("sda1"), disk("sdc1")}, nil
				}
				roles["sdc1"] = c.place
				return c.later, c.err
			}
			_, err := e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"})
			if errCodeOf(err) != CodeCannotReassemble || err.Params["reason"] != "changed" {
				t.Fatalf("degraded mount after the disks changed: %v", err)
			}
			if readings != 2 {
				t.Fatalf("members read %d times, want 2", readings)
			}
			if e.ran("mdadm", "--assemble") || len(e.started) > 0 || e.mounted {
				t.Fatalf("assembled all the same: %v", e.run.Calls())
			}
		})
	}
}

// A pool that is not mounted when the reassembly begins (after a boot, or
// after a first try that failed once the pool was unmounted) has no running
// service to remember. Once it is back, the services a boot would have
// started are started: those that require its mount and are enabled.
func TestReassembleStartsWhatABootWouldHave(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2},
		map[string]string{"docker.service": "enabled", "manual.service": "disabled", "helper-of-another.service": "static"})
	out, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted {
		t.Fatalf("reassemble = %+v %v", out, err)
	}
	// The mount first, then Docker; never a service the admin disabled, nor
	// one that only runs when another unit asks for it.
	if want := []string{"srv-cwnsb-e2.mount", "docker.service"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
}

// When that reassembly fails, nothing is started (it would write to the SD
// card), and the answer names the services still stopped.
func TestReassembleFailureNamesTheServicesStillStopped(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2},
		map[string]string{"docker.service": "enabled", "manual.service": "disabled"})
	e.assembleFails = true
	_, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err == nil {
		t.Fatal("the forced assembly failed, the reassembly did not")
	}
	if stopped, _ := err.Params["stopped"].([]string); !slices.Equal(stopped, []string{"docker.service"}) {
		t.Fatalf("stopped = %v", err.Params["stopped"])
	}
	if len(e.started) > 0 {
		t.Fatalf("started after a failure: %v", e.started)
	}
}

// No member can be read (none plugged in, or the disks cannot be listed):
// whether they agree on their places cannot be told. A check that cannot
// answer says no, in the status and in the operation.
func TestParityDegradedMountRefusedWhenNoMemberIsRead(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(*parityEnv){
		"no member plugged in": func(*parityEnv) {},
		"the disks cannot be listed": func(e *parityEnv) {
			e.ops.Discover = func(context.Context) ([]storage.Disk, error) { return nil, errors.New("lsblk: exit status 32") }
		},
		"no superblock can be read": func(e *parityEnv) {
			e.ops.Discover = func(context.Context) ([]storage.Disk, error) {
				return []storage.Disk{{ID: "sdz", Partitions: []storage.Partition{{Name: "sdz1", FSType: "linux_raid_member", UUID: e2UUID}}}}, nil
			}
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			e := newParityEnv(t, map[string]int{}, nil)
			breakIt(e)
			st, err := e.ops.poolStatus(ctx, PoolArgs{Name: "e2"})
			if err != nil {
				t.Fatal(err)
			}
			if st.CanMountDegraded || st.CanReassemble {
				t.Fatalf("offered with no member read: mount %v, reassemble %v", st.CanMountDegraded, st.CanReassemble)
			}
			if _, err := e.ops.poolMountDegraded(ctx, PoolConfirmArgs{Name: "e2", Confirm: "e2"}); errCodeOf(err) != CodeDiskNotFound {
				t.Fatalf("degraded mount with no member read: %v", err)
			}
			if e.ran("mdadm", "--assemble") || e.ran("mdadm", "--stop") || len(e.started) > 0 {
				t.Fatalf("the refusal touched the array: %v", e.run.Calls())
			}
		})
	}
}

// `systemctl is-enabled` exits 0 for more than "enabled" (static and alias,
// read on systemd 257; indirect, by the manual): the word decides, not the
// code. A service that already runs is not started again.
func TestReassembleStartsOnlyEnabledServicesNotRunning(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, map[string]string{
		"a-masked.service": "masked", "b-runtime.service": "enabled-runtime", "c-indirect.service": "indirect",
		"d-linked.service": "linked", "e-running.service": "enabled", "f-alias.service": "alias", "g-enabled.service": "enabled"})
	e.active = map[string]bool{"e-running.service": true}
	out, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted {
		t.Fatalf("reassemble = %+v %v", out, err)
	}
	if want := []string{"srv-cwnsb-e2.mount", "b-runtime.service", "g-enabled.service"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
}

// systemd does not answer: the pool is reassembled all the same, and no
// service is started on a guess.
func TestReassembleWhenSystemdDoesNotListTheServices(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, map[string]string{"docker.service": "enabled"})
	e.showFails = true
	out, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted {
		t.Fatalf("reassemble = %+v %v", out, err)
	}
	if want := []string{"srv-cwnsb-e2.mount"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
}

// The case R6 was noted for: a first try fails once the pool is unmounted,
// its services stay stopped; the second try, which succeeds, starts them.
func TestReassembleSecondTryStartsTheServices(t *testing.T) {
	ctx := context.Background()
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, map[string]string{"docker.service": "enabled"})
	e.assembleFails = true
	if _, err := e.ops.poolReassemble(ctx, PoolReassembleArgs{Name: "e2", Confirm: "e2"}); err == nil || len(e.started) > 0 {
		t.Fatalf("first try: %v, started %v", err, e.started)
	}
	e.assembleFails = false
	out, err := e.ops.poolReassemble(ctx, PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted {
		t.Fatalf("second try = %+v %v", out, err)
	}
	if want := []string{"srv-cwnsb-e2.mount", "docker.service"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
}

// The degraded mount is the other way a pool comes back after a boot (one
// disk missing, the others agree): Docker failed at boot with its mount, and
// mounting does not start it. Same rule as the reassembly: what a boot would
// have started with the pool is started with it.
func TestParityDegradedMountStartsWhatABootWouldHave(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2},
		map[string]string{"docker.service": "enabled", "manual.service": "disabled", "helper-of-another.service": "static"})
	out, err := e.ops.poolMountDegraded(context.Background(), PoolConfirmArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted || len(out.Stopped) != 0 {
		t.Fatalf("degraded mount = %+v %v", out, err)
	}
	if want := []string{"srv-cwnsb-e2.mount", "docker.service"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
}

// The pool is back and one of its services does not start: the pool stays
// mounted, the answer names the service, the others run.
func TestParityRepairsNameAServiceThatDidNotStart(t *testing.T) {
	services := map[string]string{"docker.service": "enabled", "other.service": "enabled"}
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, services)
	e.startFails = map[string]bool{"docker.service": true}
	out, err := e.ops.poolMountDegraded(context.Background(), PoolConfirmArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !out.Mounted || !slices.Equal(out.Stopped, []string{"docker.service"}) {
		t.Fatalf("degraded mount = %+v %v", out, err)
	}
	if want := []string{"srv-cwnsb-e2.mount", "docker.service", "other.service"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}

	e = newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, services)
	e.startFails = map[string]bool{"docker.service": true}
	re, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err != nil || !re.Mounted || !slices.Equal(re.Stopped, []string{"docker.service"}) {
		t.Fatalf("reassemble = %+v %v", re, err)
	}

	e = newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, services) // every service starts
	if re, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"}); err != nil || re.Stopped == nil || len(re.Stopped) != 0 {
		t.Fatalf("reassemble = %+v %v", re, err)
	}
}

// systemd says the mount unit started, yet the pool is not mounted: the
// reassembly fails, and no service is started on systemd's word alone.
func TestReassembleStartsNothingOnAPoolNotSeenMounted(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, map[string]string{"docker.service": "enabled"})
	e.mountUnseen = true
	_, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if errCodeOf(err) != CodeFailed {
		t.Fatalf("reassembly of a pool not mounted = %v", err)
	}
	if want := []string{"srv-cwnsb-e2.mount"}; !slices.Equal(e.started, want) {
		t.Fatalf("started %v, want %v", e.started, want)
	}
	if stopped, _ := err.Params["stopped"].([]string); !slices.Equal(stopped, []string{"docker.service"}) {
		t.Fatalf("stopped = %v", err.Params["stopped"])
	}
}

// The broken array is still mounted. The stop of the mount unit fails late,
// and the pool is unmounted after all: the services systemd stopped are not
// started again without it, and the refusal names them.
func TestReassembleStartsNothingAfterAStopThatUnmounted(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdb1": 1, "sdc1": 2}, map[string]string{"docker.service": "enabled"})
	e.mounted, e.stopLate = true, true
	e.active = map[string]bool{"docker.service": true}
	// What the kernel showed after the hub cut (testdata/hubcut.txtar).
	e.ops.Files.WriteFile("/dev/md/cwnsb-e2", nil, 0o644)
	e.ops.FS = fixture.Parse([]byte("-- dev/md/cwnsb-e2 -> ../md127 --\n-- proc/mdstat --\nPersonalities : [raid5]\nmd127 : broken raid5 sda1[0]\n" +
		"      243063808 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/1] [U__]\n\nunused devices: <none>\n"))
	_, err := e.ops.poolReassemble(context.Background(), PoolReassembleArgs{Name: "e2", Confirm: "e2"})
	if err == nil {
		t.Fatal("the stop failed, the reassembly did not")
	}
	if len(e.started) > 0 {
		t.Fatalf("started without the pool: %v", e.started)
	}
	if stopped, _ := err.Params["stopped"].([]string); !slices.Equal(stopped, []string{"docker.service"}) {
		t.Fatalf("stopped = %v (%v)", err.Params["stopped"], err)
	}
}

// The degraded mount fails: the pool is not there, nothing is started.
func TestParityDegradedMountFailureStartsNothing(t *testing.T) {
	e := newParityEnv(t, map[string]int{"sda1": 0, "sdc1": 2}, map[string]string{"docker.service": "enabled"})
	e.assembleFails = true
	if _, err := e.ops.poolMountDegraded(context.Background(), PoolConfirmArgs{Name: "e2", Confirm: "e2"}); err == nil {
		t.Fatal("the assembly failed, the degraded mount did not")
	}
	if len(e.started) > 0 {
		t.Fatalf("started after a failure: %v", e.started)
	}
}

func errCodeOf(err *Error) string {
	if err == nil {
		return ""
	}
	return err.Code
}
