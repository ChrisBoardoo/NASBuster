// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

// Disk failures for the demo and the tests (ADR-0012). The behaviours mirror
// what the lab showed on a real kernel (tools/lab/probe-degraded.sh): a Btrfs
// mirror missing a disk does not mount without -o degraded, writes made while
// degraded leave "single" chunks, a replace then a convert balance restore
// the redundancy; an md array keeps running degraded and rebuilds after --add.

// Demo durations of the background jobs.
const (
	simReplaceTime  = 90 * time.Second
	simBalanceTime  = 30 * time.Second
	simRecoveryTime = 60 * time.Second
	simRepairTime   = 45 * time.Second
	// simLastResortDelay: Debian's mdadm-last-resort@.timer (OnActiveSec=30);
	// 30 s on the Pi 5, 35 s in the lab (tools/lab/probe-lastresort.sh).
	simLastResortDelay = 30 * time.Second
)

// simRepairCheckpoint is where md/sync_min stays when a member drops during a
// repair, in sectors: md records it at its checkpoints (every 1/16 of the
// array), not at the very sector it stopped at.
const simRepairCheckpoint int64 = 2604590421

type simReplace struct {
	devid    int
	disk     string // kernel name of the new disk
	started  time.Time
	finished time.Time
}

type simRecovery struct {
	disk    string
	started time.Time
}

// Fault simulates a hardware event on a disk, named by its /dev/disk/by-id
// basename: "unplug", "unplugoff" (pulled out while the Pi was off: what the
// boot that follows finds), "replug", "errors" (I/O errors on a pool member),
// "foreign", "usbkey", or "residual" (an old file system behind a removed table).
// Three name no disk: "slowdocker" (Docker's next start outlasts the helper's
// wait), "faildocker" (its next start job fails) and "stopdocker" (Docker
// stops, its pool still mounted); they are refused without Docker. Five
// more are about updates (ADR-0041): "newupdate", "cutupdate", "failcheck",
// "lockupdate", "removeupdate".
func (s *System) Fault(kind, id string) error {
	switch kind {
	case "slowdocker", "faildocker", "stopdocker":
		if !s.apps.engineFault(kind) {
			return errors.New("demo: Docker is not installed")
		}
		return nil
	}
	if s.updateFault(kind) {
		return nil
	}
	link := "/dev/disk/by-id/" + id
	s.mu.Lock()
	k, ok := s.byID[link]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("demo: no disk %s", id)
	}
	down, up, err := s.diskFault(kind, link, k)
	// Outside the pools' lock: the applications' simulation takes it too.
	s.apps.poolsChanged(down, up)
	return err
}

// diskFault applies a disk event, and names the mirrors it took down or
// brought back ("as after the reboot that follows").
func (s *System) diskFault(kind, link, k string) (down, up []string, err error) {
	p := s.sim
	p.mu.Lock()
	defer p.mu.Unlock()
	switch kind {
	case "unplug", "unplugoff":
		p.unplugged[k] = true
		s.setDevice(link, false)
		if kind == "unplugoff" {
			// A running array lost the disk with the Pi on: the others noted it,
			// and the next boot runs it degraded at once. Pulled while the Pi
			// is off, the boot finds members that expect it: udev leaves the
			// array inactive, and Debian's mdadm-last-resort timer runs it
			// degraded 30 s later (the Pi 5, 2026-12-09). Its mount and the
			// services that need it wait for it meanwhile.
			for md, a := range p.arrays {
				if !contains(a.members, k) || a.stopped {
					continue
				}
				a.stopped, a.inactive, a.lastResort = true, true, p.sys.Clock()
				a.repair, a.repairFrom, a.syncMin, a.syncMax = time.Time{}, 0, 0, 0
				p.sys.Files.Remove(md)
				for _, pool := range p.pools {
					if pool.md == md && pool.mounted {
						pool.mounted, pool.degraded = false, false
						down = append(down, pool.name)
					}
				}
			}
		}
		for _, a := range p.arrays {
			if contains(a.members, k) && !a.repair.IsZero() {
				// md stops a repair when a member drops, and keeps its last
				// checkpoint in md/sync_min (a third of the way here).
				a.repair, a.syncMin = time.Time{}, simRepairCheckpoint
			}
			if a.recovery != nil && a.recovery.disk == k {
				a.recovery = nil // the disk being rebuilt is gone: nothing left to rebuild
			}
		}
		for _, pool := range p.pools {
			if pool.md == "" && contains(pool.members, k) {
				// What the user meets after the reboot that follows: the
				// mount unit fails, the pool waits for a decision.
				pool.mounted, pool.degraded = false, false
				down = append(down, pool.name)
			}
		}
	case "replug":
		delete(p.unplugged, k)
		s.setDevice(link, true)
		for _, pool := range p.pools {
			if a := p.arrays[pool.md]; a != nil && contains(a.members, k) && a.inactive {
				// udev's mdadm --incremental adds it to the array the boot left
				// inactive; with every member there, it runs at once, complete,
				// and Debian's timer stops with it (it conflicts with the md
				// device). Otherwise the array keeps waiting.
				if p.active(a) == a.expected {
					a.stopped, a.inactive, a.lastResort = false, false, time.Time{}
					p.sys.Files.WriteFile(pool.md, nil, 0)
					if !pool.mounted {
						pool.mounted, pool.degraded = true, false
						up = append(up, pool.name)
					}
				}
				continue
			}
			if a := p.arrays[pool.md]; a != nil && contains(a.members, k) {
				// udev's mdadm --incremental does not put it back into the
				// running array: the page offers "Take the disk back" (ADR-0030).
				if a.out == nil {
					a.out = map[string]bool{}
				}
				a.out[k] = true
				continue
			}
			if pool.md != "" || !contains(pool.members, k) {
				continue
			}
			switch {
			case !pool.mounted && p.complete(pool):
				pool.mounted = true
				up = append(up, pool.name)
			case pool.mounted && pool.degraded:
				// Mounted without it: Btrfs does not reopen it (ADR-0027),
				// the page offers "Take the disk back".
				if pool.unused == nil {
					pool.unused = map[string]bool{}
				}
				pool.unused[k] = true
			}
		}
	case "usbkey":
		p.usbKey(k)
	case "foreign":
		// The disk joins an old mirror "oldnas" from another CWNSB NAS (or
		// from before a reinstall): partitioned and formatted, unknown here.
		pool := p.pools["oldnas"]
		if pool == nil {
			pool = &simPool{name: "oldnas", layout: storage.LayoutMirror, uuid: uuidFor("oldnas"), errs: map[string]int64{}}
			p.pools["oldnas"] = pool
		}
		if !contains(pool.members, k) {
			pool.members = append(pool.members, k)
		}
		p.partitioned[k] = "cwnsb-oldnas"
	case "residual":
		// Another tool removed only the partition table (OMV's quick wipe,
		// sgdisk --zap-all): blank for every probe of the disk, but the old
		// NTFS reappears inside a new partition that starts at the same place.
		if node := s.baseNode(k); node != nil {
			delete(node, "children")
			node["pttype"] = nil
		}
		p.residual[k] = "ntfs"
	case "errors":
		for _, pool := range p.pools {
			if contains(pool.members, k) {
				pool.errs[k] += 4096
			}
		}
	default:
		return nil, nil, fmt.Errorf("demo: unknown fault %q", kind)
	}
	return down, up, nil
}

// lastResort runs what Debian's mdadm-last-resort timers do once due: `mdadm
// --run` on the inactive array, which starts degraded when enough members are
// there (and stays inactive otherwise); the pool's mount unit, waiting for its
// device, then mounts it, and the services that need it start. Called before
// the demo answers a tool or a file: the timer fires between two looks.
func (s *System) lastResort() {
	p := s.sim
	p.mu.Lock()
	var up []string
	now := p.sys.Clock()
	for md, a := range p.arrays {
		if !a.inactive || a.lastResort.IsZero() || now.Sub(a.lastResort) < simLastResortDelay {
			continue
		}
		a.lastResort = time.Time{}
		if p.arrayBroken(a) {
			continue // "not enough to start the array": it stays inactive
		}
		a.stopped, a.inactive = false, false
		p.sys.Files.WriteFile(md, nil, 0)
		for _, pool := range p.pools {
			if pool.md == md && !pool.mounted {
				pool.mounted, pool.degraded, pool.unused = true, false, nil
				up = append(up, pool.name)
			}
		}
	}
	p.mu.Unlock()
	// Outside the pools' lock: the applications' simulation takes it too.
	if len(up) > 0 {
		s.apps.poolsChanged(nil, up)
	}
}

func (s *System) setDevice(link string, present bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices[link] = present
}

// complete reports whether every member of a pool is plugged in.
func (p *poolSim) complete(pool *simPool) bool {
	for _, k := range pool.members {
		if p.unplugged[k] {
			return false
		}
	}
	return true
}

func (p *poolSim) poolByUUID(uuid string) *simPool {
	for _, pool := range p.pools {
		if pool.uuid == uuid {
			return pool
		}
	}
	return nil
}

// progress ends the background jobs whose time has come.
func (p *poolSim) progress(pool *simPool) {
	now := p.sys.Clock()
	if r := pool.replace; r != nil && r.finished.IsZero() && now.Sub(r.started) >= simReplaceTime {
		pool.members[r.devid-1] = r.disk
		r.finished = now
	}
	if !pool.balance.IsZero() && now.Sub(pool.balance) >= simBalanceTime {
		pool.balance, pool.mixed = time.Time{}, false
	}
	if pool.md != "" {
		a := p.arrays[pool.md]
		if a == nil || a.stopped {
			return // nothing runs in a stopped array
		}
		if r := a.recovery; r != nil && now.Sub(r.started) >= simRecoveryTime {
			if contains(a.members, r.disk) {
				delete(a.out, r.disk) // a member left outside, rebuilt in its place
			} else {
				a.members = append(a.members, r.disk)
			}
			a.recovery = nil
			pool.members = append([]string(nil), a.members...)
		}
		// A repair stops at md/sync_max, and stays there. At its end, the
		// kernel forgets the window, wherever the repair had started.
		if !a.repair.IsZero() && now.Sub(a.repair) >= simRepairTime && a.syncMax == 0 {
			if a.repairFrom == 0 {
				a.unchecked = false
			}
			a.repair, a.repairFrom, a.syncMin = time.Time{}, 0, 0
		}
	}
}

// ParityUnchecked tells whether the array of a parity pool was assembled by
// force and has not been repaired over its whole length since (tests). md
// forgets where a repair started once it ends, so the product cannot see a
// repair that skipped the start of the array: only the demo can.
func (s *System) ParityUnchecked(pool string) bool {
	p := s.sim
	p.mu.Lock()
	defer p.mu.Unlock()
	sp := p.pools[pool]
	if sp == nil {
		return false
	}
	p.progress(sp)
	a := p.arrays[sp.md]
	return a != nil && a.unchecked
}

// show renders `btrfs filesystem show --raw` (formats from the lab).
func (p *poolSim) show(pool *simPool) sysexec.Result {
	var b strings.Builder
	fmt.Fprintf(&b, "Label: 'cwnsb-%s'  uuid: %s\n", pool.name, pool.uuid)
	devices := pool.members
	if pool.md != "" {
		devices = []string{p.arrays[pool.md].kernel}
	}
	fmt.Fprintf(&b, "\tTotal devices %d FS bytes used %d\n", len(devices), p.used(pool))
	present, missing := 0, false
	for i, k := range devices {
		if p.unplugged[k] {
			missing = true
			if pool.mounted {
				fmt.Fprintf(&b, "\tdevid %4d size 0 used 0 path  MISSING\n", i+1)
			}
			continue
		}
		present++
		path, size := "/dev/"+k+"1", storage.PartitionBytes(p.sys.baseSize(k))
		if pool.md != "" {
			path, size = "/dev/"+k, p.usable(pool)
		}
		fmt.Fprintf(&b, "\tdevid %4d size %d used %d path %s\n", i+1, size, p.used(pool)/uint64(len(devices)), path)
	}
	if missing && !pool.mounted {
		b.WriteString("\t*** Some devices missing\n")
	}
	if present == 0 {
		return sysexec.Result{ExitCode: 1, Stderr: []byte("ERROR: no device found")}
	}
	return sysexec.Result{Stdout: []byte(b.String())}
}

// btrfsRepair handles the replace, balance and resize commands.
func (p *poolSim) btrfsRepair(pool *simPool, args []string) (sysexec.Result, bool) {
	mnt := args[len(args)-1]
	now := p.sys.Clock()
	switch {
	case len(args) >= 5 && args[0] == "replace" && args[1] == "start":
		var devid int
		fmt.Sscanf(args[len(args)-3], "%d", &devid)
		disk := p.partDisk(args[len(args)-2])
		if devid < 1 || devid > len(pool.members) || disk == "" {
			r, _ := fail("bad replace arguments")
			return r, true
		}
		pool.replace = &simReplace{devid: devid, disk: disk, started: now}
		return done, true
	case len(args) == 4 && args[0] == "replace" && args[1] == "status":
		r := pool.replace
		switch {
		case r == nil:
			return sysexec.Result{Stdout: []byte("Never started\n")}, true
		case r.finished.IsZero():
			pct := 100 * now.Sub(r.started).Seconds() / simReplaceTime.Seconds()
			return sysexec.Result{Stdout: []byte(fmt.Sprintf("%.1f%% done, 0 write errs, 0 uncorr. read errs\n", pct))}, true
		default:
			return sysexec.Result{Stdout: []byte(fmt.Sprintf("Started on %s, finished on %s, 0 write errs, 0 uncorr. read errs\n",
				r.started.Local().Format("_2.Jan 15:04:05"), r.finished.Local().Format("_2.Jan 15:04:05")))}, true
		}
	case len(args) >= 3 && args[0] == "balance" && args[1] == "start":
		if pool.mixed {
			pool.balance = now
		}
		return done, true
	case len(args) == 3 && args[0] == "balance" && args[1] == "status":
		if pool.balance.IsZero() {
			return sysexec.Result{Stdout: []byte("No balance found on '" + mnt + "'\n")}, true
		}
		left := 100 - int(100*now.Sub(pool.balance).Seconds()/simBalanceTime.Seconds())
		return sysexec.Result{ExitCode: 1, Stdout: []byte(fmt.Sprintf("Balance on '%s' is running\n%d out of about 12 chunks balanced (%d considered), %3d%% left\n",
			mnt, 12-12*left/100, 12-12*left/100+1, left))}, true
	case len(args) == 4 && args[0] == "filesystem" && args[1] == "resize":
		return done, true
	case len(args) == 4 && args[0] == "device" && args[1] == "stats" && args[2] == "-z":
		pool.errs = map[string]int64{}
		return done, true
	}
	return sysexec.Result{}, false
}

// deviceStats renders `btrfs --format json device stats`, missing and failing devices included.
func (p *poolSim) deviceStats(pool *simPool) sysexec.Result {
	var devs []map[string]any
	if pool.md != "" {
		devs = append(devs, statsEntry("/dev/"+p.arrays[pool.md].kernel, 1, 0))
	} else {
		for i, k := range pool.members {
			name := "/dev/" + k + "1"
			if p.unplugged[k] {
				name = fmt.Sprintf("devid:%d", i+1)
			}
			devs = append(devs, statsEntry(name, i+1, pool.errs[k]))
		}
	}
	b, _ := json.Marshal(map[string]any{"__header": map[string]string{"version": "1"}, "device-stats": devs})
	return sysexec.Result{Stdout: b}
}

func statsEntry(device string, devid int, writeErrs int64) map[string]any {
	return map[string]any{"device": device, "devid": devid, "write_io_errs": writeErrs, "read_io_errs": 0,
		"flush_io_errs": 0, "corruption_errs": 0, "generation_errs": 0}
}

// mount handles `mount -t btrfs -o <opts> /dev/disk/by-uuid/<uuid> <mnt>`.
func (p *poolSim) mount(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if res, handled := p.mountImport(args); handled {
		return res, nil
	}
	if len(args) != 6 || args[0] != "-t" || args[2] != "-o" {
		return fail("unsupported mount call")
	}
	pool := p.poolByUUID(strings.TrimPrefix(args[4], "/dev/disk/by-uuid/"))
	if pool == nil || storage.MountPoint(pool.name) != args[5] {
		return fail("no such filesystem")
	}
	degraded := strings.Contains(","+args[3]+",", ",degraded,")
	if !p.complete(pool) && !degraded {
		return sysexec.Result{ExitCode: 32, Stderr: []byte("mount: wrong fs type, bad option, bad superblock")}, nil
	}
	pool.mounted, pool.degraded = true, degraded
	if !p.complete(pool) {
		pool.mixed = true // writes while degraded land in "single" chunks
	}
	return done, nil
}
