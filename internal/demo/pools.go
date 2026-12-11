// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

// poolSim emulates the pool tools so the real helper code (sgdisk, mdadm,
// mkfs.btrfs, systemctl, findmnt, btrfs, blkid…) runs unchanged in demo mode.
type poolSim struct {
	sys *System

	mu          sync.Mutex
	partitioned map[string]string    // disk kernel name -> partition label
	arrays      map[string]*simArray // md path (/dev/md/cwnsb-x) -> array
	pools       map[string]*simPool  // pool name -> pool
	nextMD      int
	unplugged   map[string]bool   // disk kernel names pulled out (Fault)
	residual    map[string]string // disk kernel name -> file system left where a partition starts (Fault)
}

type simArray struct {
	kernel   string // md127
	level    int
	members  []string // disk kernel names
	expected int
	recovery *simRecovery
	out      map[string]bool // came back after udev removed it: outside until --re-add (ADR-0030)
	stopped  bool            // mdadm --stop by kernel name, until --assemble (ADR-0032)
	// inactive: stopped by a boot without one of its disks, it still holds the
	// members udev found, as spares ("inactive" in /proc/mdstat, no /dev/md
	// link); lastResort is when Debian armed mdadm-last-resort@<md>.timer for
	// it (zero: none), which runs it degraded simLastResortDelay later.
	inactive   bool
	lastResort time.Time
	repair     time.Time // parity repair start (zero: none)
	// repairFrom is md/sync_min when that repair started: it only covers the
	// array from there on.
	repairFrom int64
	// syncMin is md/sync_min, in sectors: the last checkpoint of a check or a
	// repair that stopped before its end, 0 once one completes and on an array
	// just assembled. syncMax is md/sync_max, 0 for "max".
	syncMin, syncMax int64
	// unchecked: assembled by force, the parity may not match the data. Only
	// a repair that started at sector 0 and reached its end clears it: md
	// itself forgets the window once a repair ends (ParityUnchecked).
	unchecked bool
}

func (a *simArray) levelName() string { return fmt.Sprintf("raid%d", a.level) }

// busy: md is rebuilding a member or repairing the parity.
func (a *simArray) busy() bool { return a.recovery != nil || !a.repair.IsZero() }

// arrayUUID is the demo's UUID for an array (mdadm --detail, --examine).
func arrayUUID(md string) string {
	return fmt.Sprintf("%08x:%08x:%08x:%08x", hash32(md), hash32(md+"1"), hash32(md+"2"), hash32(md+"3"))
}

// writeSysfs takes the md attributes the helper writes before a repair.
func (p *poolSim) writeSysfs(path string, value []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	rest, ok := strings.CutPrefix(path, "/sys/block/")
	kernel, attr, _ := strings.Cut(rest, "/md/")
	if !ok || (attr != "sync_min" && attr != "sync_max") {
		return fmt.Errorf("demo: cannot write %s", path)
	}
	for _, a := range p.arrays {
		if a.kernel != kernel || a.stopped {
			continue
		}
		// As the kernel (tools/lab/probe-mdrepair.sh): the window cannot move
		// while md works, sync_min takes sectors only, sync_max also "max".
		if a.busy() {
			return &fs.PathError{Op: "write", Path: path, Err: syscall.EBUSY}
		}
		v := strings.TrimSpace(string(value))
		if attr == "sync_max" && v == "max" {
			a.syncMax = 0
			return nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("write %s: invalid argument", path)
		}
		if attr == "sync_min" {
			a.syncMin = n
		} else {
			a.syncMax = n
		}
		return nil
	}
	return fmt.Errorf("write %s: no such file or directory", path)
}

// arrayAt finds an array by the name it was given (/dev/md/cwnsb-x) or by its
// kernel device (/dev/md127); md is its name.
func (p *poolSim) arrayAt(dev string) (md string, a *simArray) {
	if a, ok := p.arrays[dev]; ok {
		return dev, a
	}
	for md, a := range p.arrays {
		if "/dev/"+a.kernel == dev {
			return md, a
		}
	}
	return "", nil
}

// memberDisk maps the member mdadm is given (/dev/sdc1, or a by-id partition
// path) to its disk kernel name, "" when there is no such partition.
func (p *poolSim) memberDisk(part string) string {
	if k := p.partDisk(part); k != "" {
		return k
	}
	if k, ok := strings.CutPrefix(part, "/dev/"); ok && strings.HasSuffix(k, "1") {
		k = strings.TrimSuffix(k, "1")
		if _, partitioned := p.partitioned[k]; partitioned {
			return k
		}
	}
	return ""
}

// What mdadm 4.4 prints, word for word (tools/lab/probe-mdrepair.sh).

func mdFail(code int, format string, args ...any) (sysexec.Result, error) {
	return sysexec.Result{ExitCode: code, Stderr: []byte(fmt.Sprintf(format, args...))}, nil
}

// mdNoDevice: an array that does not run, by any name.
func mdNoDevice(dev string) (sysexec.Result, error) {
	return mdFail(1, "mdadm: error opening %s: No such file or directory\n", dev)
}

// mdActionBusy: the kernel refuses a sync action while another one runs (the
// typo is mdadm's own).
func mdActionBusy(dev, kernel, action string) (sysexec.Result, error) {
	return mdFail(1, "mdadm: failed to write '%s' to '/sys/block/%s/md//sync_action' (Device or resource busy)\n"+
		"mdadm: Count not set action for %s to %s: Device or resource busy\n", action, kernel, dev, action)
}

// active counts the members running in the array.
func (p *poolSim) active(a *simArray) int {
	n := 0
	for _, k := range a.members {
		if !p.unplugged[k] && !a.out[k] {
			n++
		}
	}
	return n
}

type simPool struct {
	name, layout, uuid string
	md                 string   // md path for parity layouts
	members            []string // disk kernel names
	mounted            bool
	scrubbed           time.Time
	scrubAborted       bool // stopped by "scrub cancel": resumable

	degraded  bool             // mounted with -o degraded
	unused    map[string]bool  // plugged back while mounted degraded: unused until remounted (ADR-0027)
	mixed     bool             // single chunks written while degraded
	replace   *simReplace      // btrfs replace
	balance   time.Time        // convert balance start (zero: none)
	errs      map[string]int64 // write errors per member
	corrected int64            // errors the last scrub repaired
}

func newPoolSim(s *System) *poolSim {
	return &poolSim{sys: s, partitioned: map[string]string{}, arrays: map[string]*simArray{}, pools: map[string]*simPool{},
		unplugged: map[string]bool{}, residual: map[string]string{}}
}

var done = sysexec.Result{} // success, no output

func fail(msg string) (sysexec.Result, error) {
	return sysexec.Result{ExitCode: 1, Stderr: []byte("demo: " + msg)}, nil
}

func (p *poolSim) register(f *sysexec.Fake) {
	f.Handle("lsblk", p.lsblk)
	f.Handle("udevadm", func([]string) (sysexec.Result, error) { return done, nil }) // settle
	f.Handle("wipefs", func([]string) (sysexec.Result, error) { return done, nil })
	f.Handle("dd", p.dd)
	f.Handle("sgdisk", p.sgdisk)
	f.Handle("blkid", p.blkid)
	f.Handle("mdadm", p.timed(p.mdadm))
	f.Handle("mkfs.btrfs", p.mkfs)
	f.Handle("systemctl", p.systemctl)
	f.Handle("findmnt", p.timed(p.findmnt))
	f.Handle("btrfs", p.btrfs)
	f.Handle("mount", p.mount)
	f.Handle("umount", p.umount)
	f.Handle("rsync", p.rsync)
}

// kname resolves a by-id path or /dev/<name> to a disk kernel name.
func (p *poolSim) kname(dev string) string {
	if k, ok := p.sys.byID[dev]; ok {
		return k
	}
	return ""
}

// partDisk maps a partition path (by-id …-part1) to its disk kernel name.
func (p *poolSim) partDisk(part string) string {
	return p.kname(strings.TrimSuffix(part, "-part1"))
}

func (p *poolSim) sgdisk(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	dev := args[len(args)-1]
	k := p.kname(dev)
	if k == "" {
		return fail("no such device " + dev)
	}
	switch args[0] {
	case "-n":
		label := ""
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				label = strings.TrimPrefix(args[i+1], "1:")
			}
		}
		p.partitioned[k] = label
		p.sys.Files.WriteFile(dev+"-part1", nil, 0)
	case "--zap-all":
		delete(p.partitioned, k)
		p.sys.Files.Remove(dev + "-part1")
		if node := p.sys.baseNode(k); node != nil { // pre-formatted disk wiped
			delete(node, "children")
			node["pttype"] = nil
		}
		for name, pool := range p.pools { // the last member erased: the filesystem is gone
			gone := true
			for _, m := range pool.members {
				if _, part := p.partitioned[m]; part {
					gone = false
				}
			}
			if gone && !pool.mounted {
				delete(p.pools, name)
			}
		}
	}
	return done, nil
}

// dd zeroes the start of a disk (erase): an old file system left there goes.
func (p *poolSim) dd(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range args {
		if dev, ok := strings.CutPrefix(a, "of="); ok {
			delete(p.residual, p.kname(dev))
		}
	}
	return done, nil
}

func (p *poolSim) blkid(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	target := args[len(args)-1]
	if part := p.basePartition(strings.TrimPrefix(target, "/dev/")); part != nil && len(args) >= 4 && args[2] == "export" {
		fstype, _ := part["fstype"].(string)
		label, _ := part["label"].(string)
		uuid, _ := part["uuid"].(string)
		if fstype == "" {
			return sysexec.Result{ExitCode: 2}, nil
		}
		return sysexec.Result{Stdout: []byte("LABEL=" + label + "\nUUID=" + uuid + "\nTYPE=" + fstype + "\n")}, nil
	}
	if len(args) >= 4 && args[1] == "-o" && args[2] == "export" && strings.HasPrefix(target, "/dev/sd") {
		k := strings.TrimSuffix(strings.TrimPrefix(target, "/dev/"), "1")
		label, part := p.partitioned[k]
		if !part || target != "/dev/"+k+"1" {
			return sysexec.Result{ExitCode: 2}, nil
		}
		pool := p.pools[strings.TrimPrefix(label, "cwnsb-")]
		switch {
		case pool == nil && p.arrayOf(k) == nil:
			return sysexec.Result{ExitCode: 2}, nil
		case pool == nil || pool.md != "":
			md := pool.md
			if pool == nil {
				for path, a := range p.arrays {
					if contains(a.members, k) {
						md = path
					}
				}
			}
			return sysexec.Result{Stdout: []byte("UUID=" + memberUUID(md) + "\nTYPE=linux_raid_member\n")}, nil
		default:
			return sysexec.Result{Stdout: []byte("LABEL=" + storage.FSLabel(pool.name) + "\nUUID=" + pool.uuid + "\nTYPE=btrfs\n")}, nil
		}
	}
	if len(args) >= 4 && args[1] == "-o" && args[2] == "export" && strings.HasSuffix(target, "-part1") { // new partition
		k := p.partDisk(target)
		label, part := p.partitioned[k]
		if !part {
			return sysexec.Result{ExitCode: 2}, nil
		}
		// As the real blkid: a partition always reports its table entry.
		entry := "PART_ENTRY_SCHEME=gpt\nPART_ENTRY_NAME=" + label + "\nPART_ENTRY_NUMBER=1\nPART_ENTRY_OFFSET=2048\n"
		if fs := p.residual[k]; fs != "" {
			return sysexec.Result{Stdout: []byte("DEVNAME=" + target + "\nUUID=5C2E8B1F2E8AF6D0\nTYPE=" + fs + "\n" + entry)}, nil
		}
		return sysexec.Result{Stdout: []byte("DEVNAME=" + target + "\n" + entry)}, nil
	}
	if len(args) >= 4 && args[1] == "-o" && args[2] == "export" { // blkid -p -o export <disk>
		k := p.kname(target)
		if _, part := p.partitioned[k]; part {
			return sysexec.Result{Stdout: []byte("PTTYPE=gpt\n")}, nil
		}
		if pt := p.sys.basePTType(k); pt != "" {
			return sysexec.Result{Stdout: []byte("PTTYPE=" + pt + "\n")}, nil
		}
		return sysexec.Result{ExitCode: 2}, nil
	}
	for _, pool := range p.pools { // blkid -p -s UUID -o value <fs device>
		if pool.md == target || (pool.md == "" && contains(pool.members, p.partDisk(target))) {
			return sysexec.Result{Stdout: []byte(pool.uuid + "\n")}, nil
		}
	}
	return sysexec.Result{ExitCode: 2}, nil
}

func (p *poolSim) mdadm(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch args[0] {
	case "--create":
		md := args[1]
		a := &simArray{kernel: fmt.Sprintf("md%d", 127-p.nextMD)}
		p.nextMD++
		for _, arg := range args[2:] {
			if v, found := strings.CutPrefix(arg, "--level="); found {
				fmt.Sscanf(v, "%d", &a.level)
			} else if strings.HasPrefix(arg, "/dev/") {
				a.members = append(a.members, p.partDisk(arg))
			}
		}
		a.expected = len(a.members)
		p.arrays[md] = a
		p.sys.Files.WriteFile(md, nil, 0)
	case "--detail":
		md := args[len(args)-1]
		if _, found := p.arrays[md]; !found {
			return fail("no such array")
		}
		return sysexec.Result{Stdout: []byte(fmt.Sprintf("ARRAY %s metadata=1.2 UUID=%s\n", md, arrayUUID(md)))}, nil
	case "--stop":
		if len(args) != 2 {
			return fail("mdadm --stop takes one array")
		}
		md, a := p.arrayAt(args[1])
		if a != nil && a.inactive && args[1] != md {
			// An inactive array lets its members go; Debian's timer, if still
			// armed, then finds no array to run.
			a.inactive, a.lastResort = false, time.Time{}
			break
		}
		if a == nil || a.stopped {
			return mdNoDevice(args[1])
		}
		for _, pool := range p.pools {
			if pool.md == md && pool.mounted {
				return mdFail(1, "mdadm: Cannot get exclusive access to %s:Perhaps a running process, mounted filesystem or active volume group?\n", args[1])
			}
		}
		if args[1] == md { // by its name: the pool is being destroyed, its members erased next
			delete(p.arrays, md)
			p.sys.Files.Remove(md)
			break
		}
		// By its kernel name: stopped, to be assembled again from its members'
		// superblocks. Nothing runs in a stopped array: a repair is lost (and
		// its window with it), a rebuild waits for the next assembly.
		a.stopped, a.repair, a.repairFrom, a.syncMin, a.syncMax = true, time.Time{}, 0, 0, 0
		p.sys.Files.Remove(md)
	case "--examine":
		if len(args) != 2 {
			return fail("mdadm --examine takes one device")
		}
		return p.examine(args[1])
	case "--action=repair":
		if len(args) != 2 {
			return fail("mdadm --action takes one array")
		}
		_, a := p.arrayAt(args[1])
		switch {
		case a == nil || a.stopped:
			return mdNoDevice(args[1])
		case a.busy():
			return mdActionBusy(args[1], a.kernel, "repair")
		case p.active(a) < a.expected:
			// The kernel takes the request on a degraded array, and starts nothing.
			return done, nil
		}
		// From md/sync_min, like the kernel: the helper sets the window first.
		a.repair, a.repairFrom = p.sys.Clock(), a.syncMin
	case "--manage":
		if len(args) != 4 {
			return fail("mdadm --manage takes an array, an action and a device")
		}
		_, a := p.arrayAt(args[1])
		if a == nil || a.stopped {
			return mdNoDevice(args[1])
		}
		switch args[2] {
		case "--re-add": // the bitmap catches up at once
			k := p.memberDisk(args[3])
			if k == "" || p.unplugged[k] {
				return mdFail(1, "mdadm: stat failed for %s: No such file or directory\n", args[3])
			}
			if !a.out[k] {
				return mdFail(1, "mdadm: --re-add for %s to %s is not possible\n", args[3], args[1])
			}
			delete(a.out, k)
		case "--remove": // failed, detached, or a partition
			var keep []string
			for _, k := range a.members {
				gone := p.unplugged[k] && (args[3] == "failed" || args[3] == "detached")
				if !gone && "/dev/"+k+"1" != args[3] {
					keep = append(keep, k)
				}
			}
			a.members = keep
		case "--add": // a full rebuild, from the other members
			k := p.memberDisk(args[3])
			switch {
			case k == "" || p.unplugged[k]:
				return mdFail(1, "mdadm: stat failed for %s: No such file or directory\n", args[3])
			case contains(a.members, k) && !a.out[k]:
				return mdFail(1, "mdadm: Cannot open %s: Device or resource busy\n", args[3])
			case a.recovery != nil:
				// md would keep it as a spare; the demo has none.
				return fail("cannot add " + args[3] + ": a member is already rebuilding")
			}
			a.recovery = &simRecovery{disk: k, started: p.sys.Clock()}
		default:
			return fail("unsupported mdadm --manage " + args[2])
		}
	case "--assemble":
		if len(args) < 4 || args[1] != "--force" {
			// --assemble --run <md>, the degraded mount of a parity pool. An
			// array that runs is left alone (demo arrays never stop on their
			// own); one stopped by its kernel name starts again with the
			// members that are there, if they are enough.
			if a := p.arrays[args[len(args)-1]]; a != nil && a.stopped {
				n := p.active(a)
				if n < a.expected-storage.MDTolerance(a.levelName(), a.expected) {
					plural := "s"
					if n == 1 {
						plural = ""
					}
					return mdFail(1, "mdadm: %s assembled from %d drive%s - not enough to start the array.\n", args[len(args)-1], n, plural)
				}
				a.stopped, a.inactive, a.lastResort, a.syncMin, a.syncMax = false, false, time.Time{}, 0, 0
				p.sys.Files.WriteFile(args[len(args)-1], nil, 0)
			}
			return done, nil
		}
		md, uuid := "", ""
		var parts []string
		for _, arg := range args[2:] {
			if v, ok := strings.CutPrefix(arg, "--uuid="); ok {
				uuid = v
			} else if strings.HasPrefix(arg, "/dev/md/") && md == "" {
				md = arg
			} else if strings.HasPrefix(arg, "/dev/") {
				parts = append(parts, arg)
			}
		}
		a, found := p.arrays[md]
		if !found {
			return fail("no such array")
		}
		// mdadm looks at each partition it is given, in order.
		var msg strings.Builder
		given := map[string]bool{}
		for _, part := range parts {
			k := p.memberDisk(part)
			switch {
			case k == "" || p.unplugged[k] || !contains(a.members, k):
				// Not captured on a real mdadm: the helper only passes members
				// it has just read the superblock of.
				return fail(part + " is not a member of " + md)
			case uuid != "" && uuid != arrayUUID(md):
				fmt.Fprintf(&msg, "mdadm: %s has wrong uuid.\n", part)
			case !a.stopped:
				fmt.Fprintf(&msg, "mdadm: %s is busy - skipping\n", part)
			default:
				given[k] = true
			}
		}
		need := a.expected - storage.MDTolerance(a.levelName(), a.expected)
		switch {
		case len(given) == 0:
			return mdFail(2, "%s", msg.String())
		case len(given) < need:
			// With --force too, and nothing is left running.
			plural := "s"
			if len(given) == 1 {
				plural = ""
			}
			return mdFail(1, "%smdadm: %s assembled from %d drive%s - not enough to start the array.\n", msg.String(), md, len(given), plural)
		}
		// A member it was not given stays outside; one that was rebuilding
		// goes on rebuilding, and is not in sync meanwhile.
		rebuilding := ""
		if a.recovery != nil {
			if given[a.recovery.disk] {
				rebuilding = a.recovery.disk
				a.recovery.started = p.sys.Clock()
			} else {
				a.recovery = nil
			}
		}
		if a.out == nil {
			a.out = map[string]bool{}
		}
		for _, k := range a.members {
			if !given[k] && !p.unplugged[k] {
				a.out[k] = true
			}
		}
		// mdadm forces only what the array needs to start (seen in the lab):
		// the other members stay out until --re-add.
		for _, k := range a.members {
			if p.active(a) >= need {
				break
			}
			if a.out[k] && given[k] && k != rebuilding {
				delete(a.out, k)
			}
		}
		// Forced: the parity may not match what was being written at the cut.
		a.stopped, a.inactive, a.lastResort, a.syncMin, a.syncMax, a.unchecked = false, false, time.Time{}, 0, 0, true
		p.sys.Files.WriteFile(md, nil, 0)
	}
	return done, nil
}

// examine renders `mdadm --examine <partition>` (fields from the Pi 5): the
// member still running in a broken array noted the others' departure, so its
// event count is ahead.
func (p *poolSim) examine(part string) (sysexec.Result, error) {
	k := strings.TrimSuffix(strings.TrimPrefix(part, "/dev/"), "1")
	for md, a := range p.arrays {
		role := slices.Index(a.members, k)
		if role < 0 {
			continue
		}
		events, state := 769, strings.Repeat("A", a.expected)
		if a.out[k] {
			events = 763
		} else if p.active(a) < a.expected {
			state = ""
			for _, m := range a.members {
				if p.unplugged[m] || a.out[m] {
					state += "."
				} else {
					state += "A"
				}
			}
		}
		pool := strings.TrimPrefix(md, "/dev/md/")
		return sysexec.Result{Stdout: []byte(fmt.Sprintf(`%s:
          Magic : a92b4efc
        Version : 1.2
    Feature Map : 0x1
     Array UUID : %s
           Name : raspberrypi:%s
     Raid Level : %s
   Raid Devices : %d
         Events : %d
   Device Role : Active device %d
   Array State : %s ('A' == active, '.' == missing, 'R' == replacing)
`, part, arrayUUID(md), pool, a.levelName(), a.expected, events, role, state))}, nil
	}
	return sysexec.Result{ExitCode: 1, Stderr: []byte("mdadm: No md superblock detected on " + part + ".\n")}, nil
}

func (p *poolSim) mkfs(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var label, data string
	var targets []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-L":
			i++
			label = args[i]
		case "-d":
			i++
			data = args[i]
		case "-m":
			i++
		default:
			targets = append(targets, args[i])
		}
	}
	name := strings.TrimPrefix(label, "cwnsb-")
	if _, exists := p.pools[name]; exists {
		return fail("filesystem exists")
	}
	pool := &simPool{name: name, uuid: uuidFor(name), errs: map[string]int64{}}
	if a, isMD := p.arrays[targets[0]]; isMD {
		pool.md = targets[0]
		pool.members = a.members
		pool.layout = map[int]string{5: storage.LayoutParity1, 6: storage.LayoutParity2}[a.level]
	} else {
		for _, t := range targets {
			pool.members = append(pool.members, p.partDisk(t))
		}
		pool.layout = map[string]string{"single": storage.LayoutSingle, "raid1": storage.LayoutMirror, "raid10": storage.LayoutRAID10}[data]
	}
	p.pools[name] = pool
	return done, nil
}

// timed answers a tool once Debian's timers that came due have run.
func (p *poolSim) timed(tool func([]string) (sysexec.Result, error)) func([]string) (sysexec.Result, error) {
	return func(args []string) (sysexec.Result, error) {
		p.sys.lastResort()
		return tool(args)
	}
}

func poolFromUnit(unit string) string {
	return strings.TrimSuffix(strings.TrimPrefix(unit, "srv-cwnsb-"), ".mount")
}

func (p *poolSim) systemctl(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(args) == 3 && (args[0] == "enable" || args[0] == "disable") {
		if pool, found := p.pools[poolFromUnit(args[2])]; found {
			pool.mounted = args[0] == "enable"
		}
	}
	if len(args) == 4 && args[0] == "show" && strings.HasPrefix(args[1], "mdadm-last-resort@") && args[2] == "-p" {
		// Armed: "active", "waiting". Not armed, or stopped by the md device
		// it conflicts with once the array runs: "inactive", "dead", also for
		// an instance systemd never loaded (tools/lab/probe-lastresort.sh).
		kernel := strings.TrimSuffix(strings.TrimPrefix(args[1], "mdadm-last-resort@"), ".timer")
		for _, a := range p.arrays {
			if a.kernel == kernel && a.inactive && !a.lastResort.IsZero() {
				return sysexec.Result{Stdout: []byte("ActiveState=active\nSubState=waiting\n")}, nil
			}
		}
		return sysexec.Result{Stdout: []byte("ActiveState=inactive\nSubState=dead\n")}, nil
	}
	if len(args) == 2 && args[0] == "is-active" && strings.HasSuffix(args[1], ".mount") {
		// A mount made by hand shows its unit active too (seen in the lab).
		if pool, found := p.pools[poolFromUnit(args[1])]; found && !pool.mounted {
			return sysexec.Result{ExitCode: 3, Stdout: []byte("inactive\n")}, nil
		}
		return sysexec.Result{Stdout: []byte("active\n")}, nil
	}
	if len(args) == 2 && (args[0] == "start" || args[0] == "stop") {
		if pool, found := p.pools[poolFromUnit(args[1])]; found {
			// What systemd 257 answers (tools/lab/probe-services.sh, sections 3
			// and 12). The unit mounts without "degraded": a mirror that lacks
			// a disk fails its mount. A parity pool whose array does not run
			// has no device to mount: systemd waits for it (90 s on a real
			// system, nothing here) and gives up. A broken array is there,
			// and serves nothing: the mount fails.
			if args[0] == "start" && !pool.mounted {
				a := p.arrays[pool.md]
				switch {
				case pool.md == "" && !p.complete(pool), a != nil && !a.stopped && p.arrayBroken(a):
					return sysexec.Result{ExitCode: 1, Stderr: []byte("Job failed. See \"journalctl -xe\" for details.\n")}, nil
				case pool.md != "" && (a == nil || a.stopped):
					return sysexec.Result{ExitCode: 1, Stderr: []byte("A dependency job for " + args[1] + " failed. See 'journalctl -xe' for details.\n")}, nil
				}
			}
			pool.mounted, pool.degraded = args[0] == "start", false
			pool.unused = nil // a fresh mount opens every disk present
		}
	}
	return done, nil
}

// arrayBroken tells whether an array lost more members than its level
// tolerates: md then serves no data ("broken" in /proc/mdstat).
func (p *poolSim) arrayBroken(a *simArray) bool {
	return a.expected-p.active(a) > storage.MDTolerance(a.levelName(), a.expected)
}

// isMounted tells whether a pool is mounted (for the services that need it).
func (p *poolSim) isMounted(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[name]
	return pool != nil && pool.mounted
}

// hidden tells whether a path lies under the mount point of a pool that is
// not mounted: the kernel then shows the SD card there, the mount point an
// empty folder of it. Without it, smb.apply took the share of a pool that is
// down for a folder on the SD card (R26).
func (p *poolSim) hidden(name string) bool {
	rest, ok := strings.CutPrefix(name, storage.MountRoot+"/")
	if !ok {
		return false
	}
	pool, sub, ok := strings.Cut(rest, "/")
	return ok && sub != "" && !p.isMounted(pool)
}

func (p *poolSim) mountedPool(mnt string) *simPool {
	for _, pool := range p.pools {
		if pool.mounted && storage.MountPoint(pool.name) == mnt {
			return pool
		}
	}
	return nil
}

func (p *poolSim) findmnt(args []string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mnt := args[len(args)-1]
	pool := p.mountedPool(mnt)
	if pool == nil {
		if part := p.importMount(mnt); part != nil { // a foreign disk, read-only (ADR-0015)
			b, _ := json.Marshal(map[string]any{"filesystems": []map[string]any{{"target": mnt, "source": "/dev/" + part["kname"].(string),
				"fstype": part["fstype"], "uuid": part["uuid"], "options": "ro,nosuid,nodev,noexec,relatime"}}})
			return sysexec.Result{Stdout: b}, nil
		}
		return sysexec.Result{ExitCode: 1}, nil
	}
	opts := "rw,noatime,compress=zstd:1,space_cache=v2,subvolid=5,subvol=/"
	if pool.degraded {
		opts = "rw,noatime,compress=zstd:1,degraded,space_cache=v2,subvolid=5,subvol=/"
	}
	b, _ := json.Marshal(map[string]any{"filesystems": []map[string]string{
		{"target": mnt, "source": p.fsDevices(pool)[0], "fstype": "btrfs", "uuid": pool.uuid, "options": opts}}})
	return sysexec.Result{Stdout: b}, nil
}

// fsDevices are the block devices holding the Btrfs filesystem.
func (p *poolSim) fsDevices(pool *simPool) []string {
	if pool.md != "" {
		return []string{"/dev/" + p.arrays[pool.md].kernel}
	}
	out := make([]string, len(pool.members))
	for i, k := range pool.members {
		out[i] = "/dev/" + k + "1"
	}
	return out
}

// usable is the pool's capacity as the planner computes it.
func (p *poolSim) usable(pool *simPool) uint64 {
	sizes := make([]uint64, len(pool.members))
	for i, k := range pool.members {
		sizes[i] = p.sys.baseSize(k)
	}
	plan, err := storage.PlanPool(pool.layout, sizes)
	if err != nil {
		return 0
	}
	return plan.UsableBytes
}

func (p *poolSim) btrfs(args []string) (sysexec.Result, error) {
	if len(args) > 0 && args[0] == "subvolume" {
		return p.sys.shares.subvolume(args)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	mnt := args[len(args)-1]
	pool := p.mountedPool(mnt)
	if pool == nil {
		if len(args) == 4 && args[0] == "filesystem" && args[1] == "show" { // by uuid, unmounted
			if byUUID := p.poolByUUID(mnt); byUUID != nil {
				return p.show(byUUID), nil
			}
			return sysexec.Result{ExitCode: 1}, nil
		}
		return fail("not a btrfs mount: " + mnt)
	}
	p.progress(pool)
	if res, handled := p.btrfsRepair(pool, args); handled {
		return res, nil
	}
	cmd := strings.Join(args[:len(args)-1], " ")
	switch cmd {
	case "filesystem show --raw":
		return p.show(pool), nil
	case "--format json device stats":
		return p.deviceStats(pool), nil
	case "--format json filesystem df":
		data, meta := "single", "DUP"
		switch pool.layout {
		case storage.LayoutMirror:
			data, meta = "RAID1", "RAID1"
			if len(pool.members) >= 3 {
				meta = "RAID1C3"
			}
		case storage.LayoutRAID10:
			data, meta = "RAID10", "RAID1C3"
		}
		used := p.used(pool)
		df := []map[string]any{
			{"bg-type": "Data", "bg-profile": data, "total": used + 1<<30, "used": used},
			{"bg-type": "System", "bg-profile": meta, "total": 8 << 20, "used": 16 << 10},
			{"bg-type": "Metadata", "bg-profile": meta, "total": 1 << 30, "used": used / 200},
			{"bg-type": "GlobalReserve", "bg-profile": "single", "total": 512 << 20, "used": 0},
		}
		if pool.mixed {
			df = append(df[:3], map[string]any{"bg-type": "Data", "bg-profile": "single", "total": 2 << 30, "used": 1 << 30},
				map[string]any{"bg-type": "Metadata", "bg-profile": "single", "total": 256 << 20, "used": 1 << 20}, df[3])
		}
		b, _ := json.Marshal(map[string]any{"__header": map[string]string{"version": "1"}, "filesystem-df": df})
		return sysexec.Result{Stdout: b}, nil
	case "filesystem usage -b":
		var raw, missing uint64
		for _, k := range pool.members {
			raw += storage.PartitionBytes(p.sys.baseSize(k))
			if p.unplugged[k] && pool.md == "" {
				missing += storage.PartitionBytes(p.sys.baseSize(k))
			}
		}
		usable, used := p.usable(pool), p.used(pool)
		return sysexec.Result{Stdout: []byte(fmt.Sprintf("Overall:\n    Device size:\t\t%d\n    Device missing:\t\t%d\n    Used:\t\t\t%d\n    Free (estimated):\t\t%d\t(min: %d)\n",
			raw, missing, used, usable-used, usable-used))}, nil
	case "scrub status -R":
		if pool.scrubbed.IsZero() {
			return sysexec.Result{Stdout: []byte("UUID:             " + pool.uuid + "\n\tno stats available\n")}, nil
		}
		if pool.scrubAborted {
			return sysexec.Result{Stdout: []byte(fmt.Sprintf("UUID:             %s\nScrub started:    %s\nStatus:           aborted\nDuration:         0:00:20\n\tcorrected_errors: 0\n\tuncorrectable_errors: 0\n\tcsum_errors: 0\n\tread_errors: 0\n",
				pool.uuid, pool.scrubbed.Local().Format("Mon Jan  2 15:04:05 2006")))}, nil
		}
		if p.sys.Clock().Sub(pool.scrubbed) < time.Minute {
			return sysexec.Result{Stdout: []byte(fmt.Sprintf("UUID:             %s\nScrub started:    %s\nStatus:           running\nDuration:         0:00:%02d\n\tcorrected_errors: 0\n\tuncorrectable_errors: 0\n\tcsum_errors: 0\n\tread_errors: 0\n",
				pool.uuid, pool.scrubbed.Local().Format("Mon Jan  2 15:04:05 2006"), int(p.sys.Clock().Sub(pool.scrubbed).Seconds())))}, nil
		}
		return sysexec.Result{Stdout: []byte(fmt.Sprintf("UUID:             %s\nScrub started:    %s\nStatus:           finished\nDuration:         0:41:07\n\tcorrected_errors: %d\n\tuncorrectable_errors: 0\n\tcsum_errors: %d\n\tread_errors: 0\n",
			pool.uuid, pool.scrubbed.Local().Format("Mon Jan  2 15:04:05 2006"), pool.corrected, pool.corrected))}, nil
	case "scrub start", "scrub start -B", "scrub resume -B":
		pool.scrubbed, pool.scrubAborted = p.sys.Clock(), false
		pool.corrected = 0
		for _, n := range pool.errs {
			pool.corrected += n // the mirror copy repairs what the failing disk lost
		}
		return done, nil
	case "scrub cancel":
		if !pool.scrubbed.IsZero() && p.sys.Clock().Sub(pool.scrubbed) < time.Minute {
			pool.scrubAborted = true
		}
		return done, nil
	}
	return fail("unsupported btrfs command: " + cmd)
}

// used grows slowly so the dashboard shows a living pool.
func (p *poolSim) used(pool *simPool) uint64 {
	return 412<<30 + uint64(p.sys.Clock().Unix()%600)<<20
}

// addFiles exposes the simulated kernel state (sysfs, /proc/mdstat, /dev/md links).
func (p *poolSim) addFiles(file func(name, content string), link func(name, target string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range p.sys.baseDisks() {
		file("sys/block/"+k+"/size", "0\n")
		for _, part := range p.sys.basePartitions(k) {
			file("sys/block/"+k+"/"+part+"/size", "0\n")
		}
	}
	for k := range p.partitioned {
		file("sys/block/"+k+"/"+k+"1/size", "0\n")
		link("sys/class/block/"+k+"1", "../../devices/platform/scb/fd500000.pcie/usb2/block/"+k+"/"+k+"1")
	}
	for _, pool := range p.pools {
		p.progress(pool)
		if !pool.mounted || pool.md != "" {
			continue
		}
		for i, k := range pool.members {
			missing := "0\n"
			if p.unplugged[k] {
				missing = "1\n"
			} else if !pool.unused[k] { // a disk back but unused has no entry, as on the Pi
				file("sys/fs/btrfs/"+pool.uuid+"/devices/"+k+"1", "")
			}
			file(fmt.Sprintf("sys/fs/btrfs/%s/devinfo/%d/missing", pool.uuid, i+1), missing)
		}
	}
	var mdstat strings.Builder
	mdstat.WriteString("Personalities : [raid1] [raid6] [raid5] [raid4] \n")
	mds := make([]string, 0, len(p.arrays))
	for md := range p.arrays {
		mds = append(mds, md)
	}
	sort.Strings(mds)
	for _, md := range mds {
		a := p.arrays[md]
		for _, pool := range p.pools {
			if pool.md == md {
				p.progress(pool)
			}
		}
		if a.stopped {
			if a.inactive {
				// What the Pi 5 showed at a boot without one of the disks: the
				// members found, as spares, and no /dev/md link.
				var held []string
				for i, k := range a.members {
					if !p.unplugged[k] {
						held = append(held, fmt.Sprintf("%s1[%d](S)", k, i))
					}
				}
				fmt.Fprintf(&mdstat, "%s : inactive %s\n      15627542528 blocks super 1.2\n\n", a.kernel, strings.Join(held, " "))
			}
			continue
		}
		link(strings.TrimPrefix(md, "/"), "../"+a.kernel)
		link("dev/disk/by-id/md-uuid-"+arrayUUID(md), "../../"+a.kernel)
		var members, up []string
		active := 0
		for i, k := range a.members {
			if p.unplugged[k] || a.out[k] {
				continue // md drops a member whose device vanished
			}
			members = append(members, fmt.Sprintf("%s1[%d]", k, i))
			active++
		}
		if a.recovery != nil {
			members = append(members, fmt.Sprintf("%s1[%d]", a.recovery.disk, a.expected+1))
		}
		for i := 0; i < a.expected; i++ {
			if i < active {
				up = append(up, "U")
			} else {
				up = append(up, "_")
			}
		}
		// More members gone than the level tolerates: "broken", as on the Pi 5.
		state := "active"
		if a.expected-active > storage.MDTolerance(a.levelName(), a.expected) {
			state = "broken"
		}
		fmt.Fprintf(&mdstat, "%s : %s raid%d %s\n      7813771264 blocks super 1.2 level %d, 512k chunk, algorithm 2 [%d/%d] [%s]\n",
			a.kernel, state, a.level, strings.Join(members, " "), a.level, a.expected, active, strings.Join(up, ""))
		action := "idle\n"
		if r := a.recovery; r != nil {
			pct := 100 * p.sys.Clock().Sub(r.started).Seconds() / simRecoveryTime.Seconds()
			fmt.Fprintf(&mdstat, "      [=>...................]  recovery = %.1f%% (0/3906885632) finish=1.0min speed=150000K/sec\n", pct)
			action = "recover\n"
		} else if !a.repair.IsZero() {
			// The kernel calls a repair "resync" here; only sysfs says "repair".
			pct := 100 * p.sys.Clock().Sub(a.repair).Seconds() / simRepairTime.Seconds()
			fmt.Fprintf(&mdstat, "      [==>..................]  resync = %.1f%% (0/3906885632) finish=0.5min speed=150000K/sec\n", pct)
			action = "repair\n"
		}
		file("sys/block/"+a.kernel+"/md/sync_action", action)
		file("sys/block/"+a.kernel+"/md/sync_min", strconv.FormatInt(a.syncMin, 10)+"\n")
		syncMax := "max"
		if a.syncMax != 0 {
			syncMax = strconv.FormatInt(a.syncMax, 10)
		}
		file("sys/block/"+a.kernel+"/md/sync_max", syncMax+"\n")
		mdstat.WriteString("      bitmap: 0/30 pages [0KB], 65536KB chunk\n\n")
	}
	mdstat.WriteString("unused devices: <none>\n")
	file("proc/mdstat", mdstat.String())
}

// lsblk renders the base tree plus what the simulation changed.
func (p *poolSim) lsblk([]string) (sysexec.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var devices []map[string]any
	for _, dev := range cloneTree(p.sys.lsblk) {
		if k, _ := dev["kname"].(string); !p.unplugged[k] {
			devices = append(devices, dev)
		}
	}
	for _, dev := range devices {
		k, _ := dev["kname"].(string)
		label, part := p.partitioned[k]
		if !part {
			continue
		}
		size, _ := dev["size"].(json.Number).Int64()
		child := map[string]any{"name": k + "1", "kname": k + "1", "path": "/dev/" + k + "1", "partlabel": label,
			"size": json.Number(fmt.Sprint(storage.PartitionBytes(uint64(size)))), "type": "part",
			"tran": nil, "rota": dev["rota"], "rm": false, "ro": false, "model": nil, "serial": nil, "wwn": nil, "vendor": nil,
			"fstype": nil, "uuid": nil, "label": nil, "pttype": "gpt", "mountpoints": []any{nil}, "pkname": k, "hotplug": dev["hotplug"]}
		dev["pttype"] = "gpt"
		dev["children"] = []any{child}
		pool := p.pools[strings.TrimPrefix(label, "cwnsb-")]
		if pool == nil {
			if a := p.arrayOf(k); a != nil { // md created, no filesystem yet
				child["fstype"] = "linux_raid_member"
			}
			continue
		}
		if pool.md != "" {
			a := p.arrays[pool.md]
			child["fstype"], child["label"], child["uuid"] = "linux_raid_member", "raspberrypi:"+label, memberUUID(pool.md)
			if a.out[k] {
				continue // outside the running array: no md below it
			}
			md := map[string]any{"name": a.kernel, "kname": a.kernel, "path": "/dev/" + a.kernel,
				"size": json.Number(fmt.Sprint(p.usable(pool))), "type": fmt.Sprintf("raid%d", a.level),
				"fstype": "btrfs", "label": label, "uuid": pool.uuid, "mountpoints": []any{nil}, "pkname": k + "1"}
			if pool.mounted {
				md["mountpoints"] = []any{storage.MountPoint(pool.name)}
			}
			child["children"] = []any{md}
			continue
		}
		child["fstype"], child["label"], child["uuid"] = "btrfs", label, pool.uuid
		if pool.mounted && pool.members[0] == k {
			child["mountpoints"] = []any{storage.MountPoint(pool.name)}
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "   ")
	if err := enc.Encode(map[string]any{"blockdevices": devices}); err != nil {
		return fail(err.Error())
	}
	return sysexec.Result{Stdout: buf.Bytes()}, nil
}

// memberUUID is the array UUID that blkid and lsblk show on the members of md,
// the one `mdadm --detail --brief` writes as 8:8:8:8.
func memberUUID(md string) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%04x%08x", hash32(md), hash32(md+"1")>>16, hash32(md+"1")&0xffff,
		hash32(md+"2")>>16, hash32(md+"2")&0xffff, hash32(md+"3"))
}

func (p *poolSim) arrayOf(k string) *simArray {
	for _, a := range p.arrays {
		if contains(a.members, k) {
			return a
		}
	}
	return nil
}

// parseLsblkTree decodes lsblk JSON keeping numbers exact (json.Number).
func parseLsblkTree(b []byte) []map[string]any {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out struct {
		BlockDevices []map[string]any `json:"blockdevices"`
	}
	if err := dec.Decode(&out); err != nil {
		panic(err) // embedded fixture
	}
	return out.BlockDevices
}

func cloneTree(devs []map[string]any) []map[string]any {
	b, _ := json.Marshal(devs)
	return parseLsblkTree([]byte(`{"blockdevices":` + string(b) + `}`))
}

func (s *System) baseDisks() []string {
	var out []string
	for _, d := range s.lsblk {
		if k, _ := d["kname"].(string); k != "" && d["type"] == "disk" {
			out = append(out, k)
		}
	}
	return out
}

func (s *System) baseNode(k string) map[string]any {
	for _, d := range s.lsblk {
		if d["kname"] == k {
			return d
		}
	}
	return nil
}

func (s *System) basePTType(k string) string {
	if d := s.baseNode(k); d != nil {
		pt, _ := d["pttype"].(string)
		return pt
	}
	return ""
}

func (s *System) basePartitions(k string) []string {
	var out []string
	if d := s.baseNode(k); d != nil {
		children, _ := d["children"].([]any)
		for _, c := range children {
			if m, ok := c.(map[string]any); ok {
				out = append(out, m["kname"].(string))
			}
		}
	}
	return out
}

func (s *System) baseSize(k string) uint64 {
	if d := s.baseNode(k); d != nil {
		if n, ok := d["size"].(json.Number); ok {
			v, _ := n.Int64()
			return uint64(v)
		}
	}
	return 0
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func hash32(s string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	return h.Sum32()
}

func uuidFor(name string) string {
	h := fnv.New64a()
	h.Write([]byte(name))
	v := h.Sum64()
	return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", hash32(name), v&0xffff, (v>>16)&0xfff, (v>>28)&0xfff, (v>>16)&0xffffffffffff)
}

// Files is an in-memory filesystem for what the helper writes in demo mode
// (same method set as helper.Files).
type Files struct {
	mu sync.Mutex
	// main is everything but what lies under the mount point of a pool that
	// is not mounted: sd holds that, as the SD card does on a real system.
	main, sd fileLayer
	// hidden tells whether a path lies under the mount point of a pool that
	// is not mounted (set once by New, before any use): every read and write
	// then goes to sd, and the pool's files are out of sight until it is
	// mounted again (R28). The mount point itself is a folder of the SD card
	// either way, in main. Called without f.mu: it takes the pools' lock,
	// and nothing calls Files while holding that one.
	hidden func(string) bool
}

type fileLayer struct {
	files map[string][]byte
	dirs  map[string]bool
}

func newFileLayer() fileLayer {
	return fileLayer{files: map[string][]byte{}, dirs: map[string]bool{"/": true}}
}

// NewFiles returns an empty in-memory filesystem.
func NewFiles() *Files { return &Files{main: newFileLayer(), sd: newFileLayer()} }

// layer is where p lies now. Call it before taking f.mu.
func (f *Files) layer(p string) *fileLayer {
	if f.hidden != nil && f.hidden(p) {
		return &f.sd
	}
	return &f.main
}

func (f *Files) Exists(p string) bool {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, file := l.files[p]
	return file || l.dirs[p]
}

func (f *Files) ReadFile(p string) ([]byte, error) {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	b, found := l.files[p]
	if !found {
		return nil, fs.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}

func (f *Files) WriteFile(p string, data []byte, _ fs.FileMode) error {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	l.files[p] = append([]byte(nil), data...)
	for d := path.Dir(p); d != "/" && d != "."; d = path.Dir(d) {
		l.dirs[d] = true
	}
	return nil
}

func (f *Files) MkdirAll(p string, _ fs.FileMode) error {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	for d := p; d != "/" && d != "."; d = path.Dir(d) {
		l.dirs[d] = true
	}
	return nil
}

// RemoveAll removes p and everything under it, as deleting a subvolume does.
func (f *Files) RemoveAll(p string) {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range l.files {
		if name == p || strings.HasPrefix(name, p+"/") {
			delete(l.files, name)
		}
	}
	for d := range l.dirs {
		if d == p || strings.HasPrefix(d, p+"/") {
			delete(l.dirs, d)
		}
	}
}

func (f *Files) MkdirAllIn(root, rel string, perm fs.FileMode) error {
	return f.MkdirAll(path.Join(root, rel), perm)
}

func (f *Files) ReadFileIn(root, rel string, max int64) ([]byte, error) {
	b, err := f.ReadFile(path.Join(root, rel))
	if err == nil && int64(len(b)) > max {
		return nil, fmt.Errorf("%s: more than %d bytes", rel, max)
	}
	return b, err
}

func (f *Files) Remove(p string) error {
	l := f.layer(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, found := l.files[p]; found {
		delete(l.files, p)
		return nil
	}
	if l.dirs[p] {
		delete(l.dirs, p)
		return nil
	}
	return fs.ErrNotExist
}

// ReadDir lists the direct children of p. Those of the mount point of a pool
// that is not mounted are the SD card's.
func (f *Files) ReadDir(p string) ([]string, error) {
	l, children := f.layer(p), f.layer(path.Join(p, "child"))
	f.mu.Lock()
	defer f.mu.Unlock()
	if !l.dirs[p] {
		return nil, fs.ErrNotExist
	}
	l = children
	set := map[string]bool{}
	for name := range l.files {
		if path.Dir(name) == p {
			set[path.Base(name)] = true
		}
	}
	for d := range l.dirs {
		if d != p && path.Dir(d) == p {
			set[path.Base(d)] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}
