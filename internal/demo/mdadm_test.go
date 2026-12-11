// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crosswax/nasbuster/internal/sysexec"
)

// The fake mdadm answers like the real one in the cases the helper must
// survive: outputs captured in the lab by tools/lab/probe-mdrepair.sh
// (mdadm 4.4). A demo kinder than the kernel hides bugs.

const (
	diskA = "wwn-0x5000c500c1234567"
	diskB = "usb-Seagate_ST2000LM015-2E8174_0123456789ABCDEF-0:0"
	diskC = "wwn-0x50014ee2b1234567"
	tank  = "/dev/md/cwnsb-tank"
)

type tool func([]string) (sysexec.Result, error)

// mdEnv is an emulated Pi with a mounted RAID5 pool "tank" on three disks.
type mdEnv struct {
	t     *testing.T
	s     *System
	clock time.Time
	k     map[string]string // by-id name -> kernel name
}

func newMDEnv(t *testing.T) *mdEnv {
	t.Helper()
	e := &mdEnv{t: t, s: New(), clock: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC), k: map[string]string{}}
	e.s.Clock = func() time.Time { return e.clock }
	create := []string{"--create", tank, "--level=5", "--raid-devices=3"}
	for _, id := range []string{diskA, diskB, diskC} {
		link := "/dev/disk/by-id/" + id
		e.k[id] = e.s.byID[link]
		if e.k[id] == "" {
			t.Fatalf("the demo has no disk %s", id)
		}
		e.ok(e.s.sim.sgdisk, "-n", "1:0:-100M", "-t", "1:FD00", "-c", "1:cwnsb-tank", link)
		create = append(create, link+"-part1")
	}
	e.ok(e.s.sim.mdadm, create...)
	e.ok(e.s.sim.mkfs, "-L", "cwnsb-tank", tank)
	e.ok(e.s.sim.systemctl, "enable", "--now", "srv-cwnsb-tank.mount")
	return e
}

// part is the member partition of a disk, as the helper names it for mdadm.
func (e *mdEnv) part(id string) string { return "/dev/" + e.k[id] + "1" }

func (e *mdEnv) ok(run tool, args ...string) {
	e.t.Helper()
	res, err := run(args)
	if err != nil || res.ExitCode != 0 {
		e.t.Fatalf("%v: exit %d %q %v", args, res.ExitCode, res.Stderr, err)
	}
}

// refused runs mdadm and expects this exit code and these words on stderr.
func (e *mdEnv) refused(code int, words string, args ...string) {
	e.t.Helper()
	res, err := e.s.sim.mdadm(args)
	if err != nil || res.ExitCode != code || !strings.Contains(string(res.Stderr), words) {
		e.t.Fatalf("mdadm %v: exit %d %q %v, want exit %d with %q", args, res.ExitCode, res.Stderr, err, code, words)
	}
}

func (e *mdEnv) read(name string) string {
	e.t.Helper()
	b, err := fs.ReadFile(e.s.FS, name)
	if err != nil {
		e.t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func (e *mdEnv) md(attr string) string {
	e.t.Helper()
	return strings.TrimSpace(e.read("sys/block/md127/md/" + attr))
}

func (e *mdEnv) fault(kind, id string) {
	e.t.Helper()
	if err := e.s.Fault(kind, id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mdEnv) unmount() {
	e.t.Helper()
	e.ok(e.s.sim.systemctl, "stop", "srv-cwnsb-tank.mount")
}

// hubCut: two members of three go and come back, the array is stopped: what
// the helper finds when it reassembles a broken pool.
func (e *mdEnv) hubCut() {
	e.t.Helper()
	for _, id := range []string{diskB, diskC} {
		e.fault("unplug", id)
	}
	if !strings.Contains(e.read("proc/mdstat"), "md127 : broken raid5") {
		e.t.Fatalf("two members of three gone, not broken:\n%s", e.read("proc/mdstat"))
	}
	for _, id := range []string{diskB, diskC} {
		e.fault("replug", id)
	}
	e.unmount()
	e.ok(e.s.sim.mdadm, "--stop", "/dev/md127")
}

func (e *mdEnv) assemble(ids ...string) []string {
	args := []string{"--assemble", "--force", "--uuid=" + arrayUUID(tank), tank}
	for _, id := range ids {
		args = append(args, e.part(id))
	}
	return args
}

// The kernel refuses a sync action while another runs: mdadm says so in two
// lines, and the helper reads "resource busy" in the first.
func TestRepairIsRefusedWhileMDWorks(t *testing.T) {
	e := newMDEnv(t)
	e.ok(e.s.sim.mdadm, "--action=repair", tank)
	if got := e.md("sync_action"); got != "repair" {
		t.Fatalf("sync_action = %q", got)
	}
	e.refused(1, "mdadm: failed to write 'repair' to '/sys/block/md127/md//sync_action' (Device or resource busy)", "--action=repair", tank)
	e.refused(1, "mdadm: Count not set action for /dev/md127 to repair: Device or resource busy", "--action=repair", "/dev/md127")
	// The window cannot move either.
	// With the kernel's own error, which the helper reads (not a text).
	if err := e.s.WriteSysfs("/sys/block/md127/md/sync_min", []byte("0")); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("sync_min written during a repair: %v", err)
	}
	e.clock = e.clock.Add(simRepairTime)
	if got := e.md("sync_action"); got != "idle" {
		t.Fatalf("after the repair, sync_action = %q", got)
	}

	// During a rebuild too. A member left outside is rebuilt in its own place.
	e.fault("unplug", diskC)
	e.fault("replug", diskC)
	e.ok(e.s.sim.mdadm, "--manage", tank, "--add", e.part(diskC))
	if got := e.md("sync_action"); got != "recover" {
		t.Fatalf("sync_action = %q", got)
	}
	e.refused(1, "(Device or resource busy)", "--action=repair", tank)
	e.clock = e.clock.Add(simRecoveryTime)
	mdstat := e.read("proc/mdstat")
	if !strings.Contains(mdstat, "[3/3] [UUU]") || strings.Count(mdstat, e.k[diskC]+"1[") != 1 {
		t.Fatalf("after the rebuild, the member is not back once:\n%s", mdstat)
	}
	// On a degraded array, the kernel takes the request and starts nothing.
	e.fault("unplug", diskC)
	e.ok(e.s.sim.mdadm, "--action=repair", tank)
	if got := e.md("sync_action"); got != "idle" {
		t.Fatalf("a repair started on a degraded array: %q", got)
	}
}

func TestRepairWindow(t *testing.T) {
	e := newMDEnv(t)
	write := func(attr, value string) error {
		return e.s.WriteSysfs("/sys/block/md127/md/"+attr, []byte(value))
	}
	for _, bad := range []string{"abc", "-5", "max", ""} {
		if err := write("sync_min", bad); err == nil {
			t.Errorf("sync_min took %q", bad)
		}
	}
	if err := write("sync_max", "abc"); err == nil {
		t.Error("sync_max took abc")
	}
	if err := write("sync_min", "204800\n"); err != nil || e.md("sync_min") != "204800" {
		t.Fatalf("sync_min = %q %v", e.md("sync_min"), err)
	}
	if err := write("sync_max", "max"); err != nil || e.md("sync_max") != "max" {
		t.Fatalf("sync_max = %q %v", e.md("sync_max"), err)
	}
	if err := e.s.WriteSysfs("/sys/block/md99/md/sync_min", []byte("0")); err == nil {
		t.Error("an attribute of an array that does not exist was written")
	}

	// A repair that does not start at 0 skips the start of the array. At its
	// end the kernel forgets the window: sync_min says 0 either way, so only
	// the demo can tell that the parity was not checked over its whole length.
	e.hubCut()
	e.ok(e.s.sim.mdadm, e.assemble(diskA, diskB, diskC)...)
	e.ok(e.s.sim.mdadm, "--manage", tank, "--re-add", e.part(diskC))
	if !e.s.ParityUnchecked("tank") {
		t.Fatal("a forced assembly leaves the parity unchecked")
	}
	if err := write("sync_min", "204800"); err != nil {
		t.Fatal(err)
	}
	e.ok(e.s.sim.mdadm, "--action=repair", tank)
	e.clock = e.clock.Add(simRepairTime)
	if e.md("sync_action") != "idle" || e.md("sync_min") != "0" {
		t.Fatalf("after a repair: %s, sync_min %s", e.md("sync_action"), e.md("sync_min"))
	}
	if !e.s.ParityUnchecked("tank") {
		t.Fatal("a repair that started at sector 204800 passed for a whole one")
	}
	// A repair held by sync_max never ends.
	if err := write("sync_max", "409600"); err != nil {
		t.Fatal(err)
	}
	e.ok(e.s.sim.mdadm, "--action=repair", tank)
	e.clock = e.clock.Add(10 * simRepairTime)
	if e.md("sync_action") != "repair" || !e.s.ParityUnchecked("tank") {
		t.Fatalf("a repair went past sync_max: %s", e.md("sync_action"))
	}
	// Stopped by a member that drops: md keeps its last checkpoint.
	e.fault("unplug", diskC)
	if e.md("sync_action") != "idle" || e.md("sync_min") == "0" {
		t.Fatalf("a member dropped: %s, sync_min %s", e.md("sync_action"), e.md("sync_min"))
	}
	e.fault("replug", diskC)
	e.ok(e.s.sim.mdadm, "--manage", tank, "--re-add", e.part(diskC))
	// The whole array, as the helper asks for it: this one counts.
	for attr, value := range map[string]string{"sync_min": "0", "sync_max": "max"} {
		if err := write(attr, value); err != nil {
			t.Fatal(err)
		}
	}
	e.ok(e.s.sim.mdadm, "--action=repair", tank)
	e.clock = e.clock.Add(simRepairTime)
	if e.md("sync_action") != "idle" || e.s.ParityUnchecked("tank") {
		t.Fatalf("a whole repair left the parity unchecked (%s)", e.md("sync_action"))
	}
}

func TestStopRefusals(t *testing.T) {
	e := newMDEnv(t)
	e.refused(1, "mdadm: Cannot get exclusive access to /dev/md127:Perhaps a running process, mounted filesystem or active volume group?", "--stop", "/dev/md127")
	e.refused(1, "mdadm: Cannot get exclusive access to "+tank, "--stop", tank)
	e.refused(1, "mdadm: error opening /dev/md/cwnsb-nosuch: No such file or directory", "--stop", "/dev/md/cwnsb-nosuch")
	e.refused(1, "mdadm: error opening /dev/md99: No such file or directory", "--stop", "/dev/md99")
	if !strings.Contains(e.read("proc/mdstat"), "md127 : active raid5") {
		t.Fatalf("a refused stop changed the array:\n%s", e.read("proc/mdstat"))
	}
	e.unmount()
	e.ok(e.s.sim.mdadm, "--stop", "/dev/md127")
	if strings.Contains(e.read("proc/mdstat"), "md127") {
		t.Fatalf("a stopped array is still listed:\n%s", e.read("proc/mdstat"))
	}
	// Already stopped: there is nothing to open.
	e.refused(1, "mdadm: error opening /dev/md127: No such file or directory", "--stop", "/dev/md127")
	e.refused(1, "mdadm: error opening "+tank, "--action=repair", tank)
	e.refused(1, "mdadm: error opening "+tank, "--manage", tank, "--re-add", e.part(diskC))
}

func TestForcedAssembly(t *testing.T) {
	e := newMDEnv(t)
	// A running array: its members are busy.
	e.refused(2, "mdadm: "+e.part(diskA)+" is busy - skipping", e.assemble(diskA, diskB, diskC)...)

	e.hubCut()
	wrong := e.assemble(diskA, diskB, diskC)
	wrong[2] = "--uuid=00000000:00000000:00000000:00000000"
	e.refused(2, "mdadm: "+e.part(diskB)+" has wrong uuid.", wrong...)
	// Not enough members, even by force: nothing is left running.
	e.refused(1, "mdadm: "+tank+" assembled from 1 drive - not enough to start the array.", e.assemble(diskA)...)
	if strings.Contains(e.read("proc/mdstat"), "md127") {
		t.Fatalf("an assembly that failed left an array:\n%s", e.read("proc/mdstat"))
	}
	// A member that is not plugged in cannot be given.
	e.fault("unplug", diskC)
	if res, _ := e.s.sim.mdadm(e.assemble(diskA, diskB, diskC)); res.ExitCode == 0 {
		t.Fatal("assembled with a member that is unplugged")
	}
	e.fault("replug", diskC)

	// Two of three given: the array starts degraded, the third stays outside.
	e.ok(e.s.sim.mdadm, e.assemble(diskA, diskB)...)
	mdstat := e.read("proc/mdstat")
	if !strings.Contains(mdstat, "[3/2] [UU_]") || strings.Contains(mdstat, e.k[diskC]+"1[") {
		t.Fatalf("two members given:\n%s", mdstat)
	}
	e.ok(e.s.sim.mdadm, "--manage", tank, "--re-add", e.part(diskC))
	if !strings.Contains(e.read("proc/mdstat"), "[3/3] [UUU]") {
		t.Fatalf("after the re-add:\n%s", e.read("proc/mdstat"))
	}
}

func TestAddRefusals(t *testing.T) {
	e := newMDEnv(t)
	e.refused(1, "mdadm: Cannot open "+e.part(diskA)+": Device or resource busy", "--manage", tank, "--add", e.part(diskA))
	e.refused(1, "mdadm: stat failed for /dev/cwnsb-nosuch1: No such file or directory", "--manage", tank, "--add", "/dev/cwnsb-nosuch1")
	e.refused(1, "mdadm: --re-add for "+e.part(diskA)+" to "+tank+" is not possible", "--manage", tank, "--re-add", e.part(diskA))
	e.fault("unplug", diskC)
	e.refused(1, "mdadm: stat failed for "+e.part(diskC), "--manage", tank, "--add", e.part(diskC))
	e.refused(1, "mdadm: stat failed for "+e.part(diskC), "--manage", tank, "--re-add", e.part(diskC))
}

// Nothing runs in a stopped array: a rebuild neither goes on nor ends there,
// and starts again at the next assembly. The disk being rebuilt that goes
// away ends the rebuild.
func TestRebuildAndStoppedArray(t *testing.T) {
	e := newMDEnv(t)
	e.fault("unplug", diskC)
	e.fault("replug", diskC)
	e.ok(e.s.sim.mdadm, "--manage", tank, "--add", e.part(diskC))
	e.unmount()
	e.ok(e.s.sim.mdadm, "--stop", "/dev/md127")
	e.clock = e.clock.Add(10 * simRecoveryTime)
	e.ok(e.s.sim.mdadm, e.assemble(diskA, diskB, diskC)...)
	mdstat := e.read("proc/mdstat")
	if !strings.Contains(mdstat, "[3/2] [UU_]") || !strings.Contains(mdstat, "recovery =") {
		t.Fatalf("the rebuild ended while the array was stopped:\n%s", mdstat)
	}
	e.clock = e.clock.Add(simRecoveryTime)
	if !strings.Contains(e.read("proc/mdstat"), "[3/3] [UUU]") {
		t.Fatalf("the rebuild did not end after the assembly:\n%s", e.read("proc/mdstat"))
	}

	e.fault("unplug", diskC)
	e.fault("replug", diskC)
	e.ok(e.s.sim.mdadm, "--manage", tank, "--add", e.part(diskC))
	e.fault("unplug", diskC)
	e.clock = e.clock.Add(10 * simRecoveryTime)
	mdstat = e.read("proc/mdstat")
	if strings.Contains(mdstat, "recovery") || !strings.Contains(mdstat, "[3/2] [UU_]") {
		t.Fatalf("a rebuild went on without its disk:\n%s", mdstat)
	}
}

// The mount unit of a parity pool mounts what its array serves. Without the
// array there is no device (systemd waits, then gives up); on a broken array
// the mount itself fails. The demo used to mount both (R16): kinder than the
// kernel. Messages of systemd 257, tools/lab/probe-services.sh.
func TestMountUnitNeedsARunningArray(t *testing.T) {
	const unit = "srv-cwnsb-tank.mount"
	start := func(e *mdEnv, code int, words string) {
		t.Helper()
		res, err := e.s.sim.systemctl([]string{"start", unit})
		if err != nil || res.ExitCode != code || !strings.Contains(string(res.Stderr), words) {
			t.Fatalf("start: exit %d %q %v, want exit %d with %q", res.ExitCode, res.Stderr, err, code, words)
		}
		if mounted := e.s.sim.isMounted("tank"); mounted != (code == 0) {
			t.Fatalf("after a start that exits %d, mounted = %v", code, mounted)
		}
	}

	// Broken: two members of three are gone, the array is still there.
	e := newMDEnv(t)
	e.unmount()
	for _, id := range []string{diskB, diskC} {
		e.fault("unplug", id)
	}
	if !strings.Contains(e.read("proc/mdstat"), "md127 : broken raid5") {
		t.Fatalf("not broken: %s", e.read("proc/mdstat"))
	}
	start(e, 1, `Job failed. See "journalctl -xe" for details.`)

	// Stopped: no array, no device.
	e = newMDEnv(t)
	e.unmount()
	e.ok(e.s.sim.mdadm, "--stop", "/dev/md127")
	start(e, 1, "A dependency job for "+unit+" failed. See 'journalctl -xe' for details.")

	// Assembled again, the unit mounts; one member short too (md serves it).
	e.ok(e.s.sim.mdadm, "--assemble", "--run", tank)
	start(e, 0, "")
	e.unmount()
	e.fault("unplug", diskC)
	start(e, 0, "")

	// Stopped with two members gone: mdadm cannot start it, nothing mounts.
	e.unmount()
	e.fault("unplug", diskB)
	e.ok(e.s.sim.mdadm, "--stop", "/dev/md127")
	e.refused(1, "mdadm: "+tank+" assembled from 1 drive - not enough to start the array.", "--assemble", "--run", tank)
	start(e, 1, "A dependency job for "+unit+" failed.")
}
