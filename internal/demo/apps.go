// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/storage"
	"github.com/crosswax/nasbuster/internal/sysexec"
)

// appsSim emulates Docker, Compose and the transient units the helper uses
// for long jobs (ADR-0013), with the formats seen in the lab.
type appsSim struct {
	sys *System

	mu        sync.Mutex
	installed bool
	// invocations counts the runs of job units a caller asked about.
	invocations int
	// docker.service, which requires the mount of the pool that holds Docker's
	// data (the helper's RequiresMountsFor drop-in). stopped: installed, yet
	// "inactive" (systemd stopped it with that mount, or it failed with it at
	// boot). readyAt: the end of a slow start, "activating" until then.
	// slowNext: the next start is a slow one (the "slowdocker" fault).
	// failed: the last start job failed ("failed" rather than "inactive").
	// failNext: the next start fails (the "faildocker" fault). armedAt: when
	// one of the two was asked for; it is forgotten after simFaultArmedFor.
	// starts, startsFrom: the starts counted against the unit's limit, and
	// when the first of them was. result: systemd's Result of the unit.
	stopped    bool
	readyAt    time.Time
	slowNext   bool
	failed     bool
	failNext   bool
	armedAt    time.Time
	starts     int
	startsFrom time.Time
	result     string
	jobs       map[string]*simJob     // unit name (cwnsb-job-…) -> job
	projects   map[string]*simProject // compose project -> state
	// dormant: the projects left in Docker's data folder of a pool by an
	// uninstallation that kept the data (pool -> project -> state).
	dormant map[string]map[string]*simProject
	// btrfs runs the long pool operations started in units (ADR-0026): the
	// pool simulation keeps their progress.
	btrfs func([]string) (sysexec.Result, error)
	// mdadm runs the parity repair after a reassembly (ADR-0032).
	mdadm func([]string) (sysexec.Result, error)
	// upd: apt, dpkg and the kernels, for the updates (ADR-0041).
	upd simUpdates
}

type simJob struct {
	started  time.Time
	length   time.Duration
	done     func() // applied once when the job ends
	ended    bool
	failed   bool // its command exits with 100: the unit ends "failed"
	log      []string
	desc     string
	progress func(frac float64) // optional, called on every tick
	// invocation names this run in the journal, as systemd does: a unit
	// started again under the same name is another run.
	invocation string
}

type simProject struct {
	file     string
	running  bool
	started  time.Time // last start of its containers
	services []simService
}

type simService struct {
	name, image string
	ports       []int
	binds       []string // host paths as written ("./data", "/var/run/docker.sock")
}

// Demo durations.
const (
	simInstallTime   = 20 * time.Second
	simDeployTime    = 15 * time.Second
	simInitramfsTime = 30 * time.Second
	// simDockerSlowStart: a Docker that brings many containers back, longer
	// than the helper waits for a service.
	simDockerSlowStart = 30 * time.Second
	// The start limit of Debian's docker.service (StartLimitBurst=3,
	// StartLimitInterval=60s, read in the lab).
	simStartLimitBurst    = 3
	simStartLimitInterval = time.Minute
	// simFaultArmedFor: how long "slow next start" and "next start fails"
	// wait for that start. A fault asked for and forgotten would otherwise
	// spoil a start made days later.
	simFaultArmedFor = time.Hour
)

const dockerUnit = "docker.service"

// dockerDropIn is where the helper writes the drop-in of docker.service (its
// unit folder in the demo is systemd's).
const dockerDropIn = "/etc/systemd/system/" + apps.DropInName

// initramfsTool rebuilds the initramfs on Raspberry Pi OS: on -u, every
// flavour of the latest kernel (ADR-0033).
const initramfsTool = "/usr/sbin/update-initramfs"

// initramfsLog is what the rebuild wrote on the Pi 5 (13 s, 2026-10-27).
var initramfsLog = []string{
	"update-initramfs: Generating /boot/initrd.img-6.18.50+rpt-rpi-v8",
	"'/boot/initrd.img-6.18.50+rpt-rpi-v8' -> '/boot/firmware/initramfs8'",
	"update-initramfs: Generating /boot/initrd.img-6.18.50+rpt-rpi-2712",
	"'/boot/initrd.img-6.18.50+rpt-rpi-2712' -> '/boot/firmware/initramfs_2712'",
}

func newAppsSim(s *System) *appsSim {
	return &appsSim{sys: s, jobs: map[string]*simJob{}, projects: map[string]*simProject{}, dormant: map[string]map[string]*simProject{},
		upd: newSimUpdates()}
}

func (a *appsSim) register(f *sysexec.Fake, poolSystemctl, poolBtrfs, poolMdadm func([]string) (sysexec.Result, error)) {
	a.btrfs, a.mdadm = poolBtrfs, poolMdadm
	f.Handle("dpkg-query", a.dpkgQuery)
	f.Handle("systemd-run", a.systemdRun)
	f.Handle("journalctl", a.journalctl)
	f.Handle("docker", a.docker)
	f.Handle("apt-get", a.aptGet)
	f.Handle("apt-cache", a.aptCache)
	f.Handle("dpkg", a.dpkg)
	f.Handle("dpkg-deb", a.dpkgDeb)
	f.Handle("rm", a.rm)
	f.Handle("systemctl", func(args []string) (sysexec.Result, error) {
		a.sys.lastResort() // before any lock: it takes the applications' one
		if len(args) == 2 && args[0] == "start" && args[1] == dockerUnit {
			return a.startEngine()
		}
		if res, ok := a.systemctl(args); ok {
			return res, nil
		}
		return poolSystemctl(args)
	})
}

// tick ends the jobs whose time has come.
func (a *appsSim) tick() {
	now := a.sys.Clock()
	for _, j := range a.jobs {
		if !j.ended && now.Sub(j.started) >= j.length {
			j.ended = true
			if j.done != nil {
				j.done()
			}
		} else if !j.ended && j.progress != nil {
			j.progress(now.Sub(j.started).Seconds() / j.length.Seconds())
		}
	}
}

func (a *appsSim) dpkgQuery(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if !a.installed {
		return sysexec.Result{ExitCode: 1, Stderr: []byte("dpkg-query: no packages found matching docker.io\n")}, nil
	}
	return sysexec.Result{Stdout: []byte("docker.io installed 26.1.5+dfsg1-9+deb13u1\ndocker-cli installed 26.1.5+dfsg1-9+deb13u1\ndocker-compose installed 2.26.1-4\n")}, nil
}

func (a *appsSim) systemctl(args []string) (sysexec.Result, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	// The answers about docker.service are those of systemd 257 for a service
	// that requires a mount (tools/lab/probe-services.sh).
	switch {
	case len(args) == 2 && args[0] == "is-active" && args[1] == dockerUnit:
		switch {
		case !a.installed: // a unit systemd does not know
			return sysexec.Result{ExitCode: 4, Stdout: []byte("inactive\n")}, true
		case a.stopped && a.failed: // its own start job failed
			return sysexec.Result{ExitCode: 3, Stdout: []byte("failed\n")}, true
		case a.stopped: // stopped with its mount, or a dependency failed at boot
			return sysexec.Result{ExitCode: 3, Stdout: []byte("inactive\n")}, true
		case a.sys.Clock().Before(a.readyAt):
			return sysexec.Result{ExitCode: 3, Stdout: []byte("activating\n")}, true
		}
		return sysexec.Result{Stdout: []byte("active\n")}, true
	case len(args) == 2 && args[0] == "is-enabled" && args[1] == dockerUnit:
		if !a.installed {
			return sysexec.Result{ExitCode: 4, Stdout: []byte("not-found\n")}, true
		}
		return sysexec.Result{Stdout: []byte("enabled\n")}, true
	case len(args) == 5 && args[0] == "show" && args[1] == dockerUnit && args[3] == "Result" && args[4] == "--value":
		// "success" for a unit systemd does not know, too.
		if !a.installed || a.result == "" {
			return sysexec.Result{Stdout: []byte("success\n")}, true
		}
		return sysexec.Result{Stdout: []byte(a.result + "\n")}, true
	case len(args) == 5 && args[0] == "show" && args[1] == dockerUnit && args[3] == "RequiresMountsFor" && args[4] == "--value":
		// What the helper's drop-in asks for (it ties Docker to the pool of its
		// data); an empty line for a unit without the requirement, or one
		// systemd does not know (tools/lab/probe-services.sh).
		if b, err := a.sys.Files.ReadFile(dockerDropIn); a.installed && err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if paths, ok := strings.CutPrefix(line, "RequiresMountsFor="); ok {
					return sysexec.Result{Stdout: []byte(paths + "\n")}, true
				}
			}
		}
		return sysexec.Result{Stdout: []byte("\n")}, true
	case len(args) == 5 && args[0] == "show" && args[2] == "-p" && args[3] == "RequiredBy":
		if a.installed && args[1] == a.engineMount() {
			return sysexec.Result{Stdout: []byte(dockerUnit + "\n")}, true
		}
		return sysexec.Result{Stdout: []byte("\n")}, true
	case a.installed && (len(args) == 2 && args[0] == "stop" && args[1] == a.engineMount() ||
		len(args) == 3 && args[0] == "disable" && args[1] == "--now" && args[2] == a.engineMount()):
		// systemd stops what requires a mount before it unmounts, whichever
		// way the unit is stopped.
		a.stopEngine()
		return sysexec.Result{}, false // the pool simulation unmounts
	case len(args) == 5 && args[0] == "show" && args[3] == "Description":
		if j, ok := a.jobs[args[1]]; ok {
			return sysexec.Result{Stdout: []byte(j.desc + "\n")}, true
		}
		return sysexec.Result{Stdout: []byte("\n")}, true
	case len(args) >= 2 && args[0] == "list-units":
		// The units of a pattern ("cwnsb-job-import-*") that still run.
		prefix := strings.TrimSuffix(args[1], "*")
		var lines []string
		for unit, j := range a.jobs {
			if strings.HasPrefix(unit, prefix) && !j.ended {
				lines = append(lines, unit+" loaded activating start "+j.desc)
			}
		}
		sort.Strings(lines)
		return sysexec.Result{Stdout: []byte(strings.Join(lines, "\n") + "\n")}, true
	case len(args) == 2 && args[0] == "--no-block" && args[1] == "reboot":
		a.reboot()
		return done, true
	case len(args) >= 2 && args[0] == "show" && strings.HasPrefix(args[1], "cwnsb-job-"):
		j, ok := a.jobs[args[1]]
		if !ok {
			return sysexec.Result{Stdout: []byte("Result=success\nExecMainStatus=0\nLoadState=not-found\nActiveState=inactive\nInvocationID=\n")}, true
		}
		if j.invocation == "" {
			a.invocations++
			j.invocation = fmt.Sprintf("%032x", a.invocations)
		}
		id := "InvocationID=" + j.invocation + "\n"
		switch {
		case !j.ended:
			return sysexec.Result{Stdout: []byte("Result=success\nExecMainStatus=0\nLoadState=loaded\nActiveState=activating\n" + id)}, true
		case j.failed:
			return sysexec.Result{Stdout: []byte("Result=exit-code\nExecMainStatus=100\nLoadState=loaded\nActiveState=failed\n" + id)}, true
		default:
			return sysexec.Result{Stdout: []byte("Result=success\nExecMainStatus=0\nLoadState=loaded\nActiveState=active\n" + id)}, true
		}
	case len(args) == 2 && (args[0] == "stop" || args[0] == "reset-failed") && strings.HasPrefix(args[1], "cwnsb-job-"):
		if j, ok := a.jobs[args[1]]; ok && (args[0] == "stop" || j.ended) {
			delete(a.jobs, args[1])
		}
		return done, true
	}
	return sysexec.Result{}, false
}

// systemdRun starts a transient unit: the engine installation or a deployment.
func (a *appsSim) systemdRun(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	unit, desc, workDir := "", "", ""
	var cmd, pre, post []string
	for i, arg := range args {
		if v, ok := strings.CutPrefix(arg, "--unit="); ok {
			unit = v + ".service"
		}
		if v, ok := strings.CutPrefix(arg, "--description="); ok {
			desc = v
		}
		if v, ok := strings.CutPrefix(arg, "ExecStartPre="); ok {
			pre = append(pre, v)
		}
		if v, ok := strings.CutPrefix(arg, "ExecStartPost="); ok {
			post = append(post, v)
		}
		if v, ok := strings.CutPrefix(arg, "WorkingDirectory="); ok {
			workDir = v
		}
		if strings.HasPrefix(arg, "/usr/bin/") || strings.HasPrefix(arg, "/usr/sbin/") {
			cmd = args[i:]
			break
		}
	}
	if unit == "" || len(cmd) == 0 {
		return fail("unsupported systemd-run call")
	}
	now := a.sys.Clock()
	defer func() {
		if j := a.jobs[unit]; j != nil {
			j.desc = desc
		}
	}()
	switch {
	case cmd[0] == "/usr/bin/btrfs" && a.btrfs != nil:
		for _, line := range pre {
			if f := strings.Fields(line); len(f) > 1 && f[0] == "/usr/bin/btrfs" {
				if res, err := a.btrfs(f[1:]); err != nil || res.ExitCode != 0 {
					return res, err
				}
			}
		}
		if res, err := a.btrfs(cmd[1:]); err != nil || res.ExitCode != 0 {
			return res, err
		}
		// The pool simulation carries the operation's progress. The unit
		// lasts as long: the helper runs them in the foreground (-B, or a
		// balance that returns at its end), and an update or a restart is
		// refused while it runs. A scrub ends at once here: nothing refuses
		// anything for it.
		length := time.Duration(0)
		switch {
		case len(cmd) > 2 && cmd[1] == "replace" && cmd[2] == "start":
			length = simReplaceTime
		case len(cmd) > 2 && cmd[1] == "balance" && cmd[2] == "start":
			length = simBalanceTime
		}
		a.jobs[unit] = &simJob{started: now, length: length}
	case cmd[0] == "/usr/sbin/mdadm" && a.mdadm != nil:
		// Like `mdadm --action=repair`: md runs the repair after the unit ends.
		if res, err := a.mdadm(cmd[1:]); err != nil || res.ExitCode != 0 {
			return res, err
		}
		a.jobs[unit] = &simJob{started: now}
	case cmd[0] == initramfsTool && len(cmd) == 2 && cmd[1] == "-u":
		a.jobs[unit] = &simJob{started: now, length: simInitramfsTime, log: initramfsLog, done: func() { a.moveFiles(post) }}
	case cmd[0] == "/usr/bin/timeout":
		a.jobs[unit] = &simJob{started: now, length: 30 * time.Second}
	case cmd[0] == "/usr/bin/rsync":
		a.jobs[unit] = a.importJob(cmd, now)
	case unit == apps.JobUnit(apps.UpdateJob) || unit == apps.JobUnit(apps.UpdateRefreshJob) || unit == apps.JobUnit(apps.UpdateNotesJob):
		j, ok := a.updateJob(cmd, workDir, now)
		if !ok {
			return fail("unsupported update command")
		}
		a.jobs[unit] = j
	case cmd[0] == "/usr/bin/apt-get":
		a.jobs[unit] = &simJob{started: now, length: simInstallTime, done: a.engineInstalled,
			log: []string{"Reading package lists...", "Setting up containerd (1.7.24~ds1-6+deb13u1) ...", "Setting up docker.io (26.1.5+dfsg1-9+deb13u1) ...",
				"Created symlink '/etc/systemd/system/multi-user.target.wants/docker.service'.", "Setting up docker-compose (2.26.1-4) ..."}}
	case cmd[0] == "/usr/bin/docker" && len(cmd) >= 6 && cmd[1] == "compose":
		project, file := cmd[3], cmd[5]
		services := a.parseServices(file)
		a.jobs[unit] = &simJob{started: now, length: simDeployTime, done: func() {
			a.projects[project] = &simProject{file: file, running: true, started: a.sys.Clock(), services: services}
			a.writeContainers(project)
		}, log: []string{"Pulling images (demo)...", " Network " + project + "_default  Created", " Container " + project + "-1  Started"}}
	default:
		return fail("unsupported systemd-run command")
	}
	return sysexec.Result{Stderr: []byte("Running as unit: " + unit + "\n")}, nil
}

func (a *appsSim) journalctl(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if len(args) == 1 && args[0] == "--flush" { // the persistent journal (ADR-0031)
		return done, nil
	}
	// One run of a unit, by its invocation: `-u` would also give the lines
	// of the earlier runs under the same name (tools/lab/probe-services.sh,
	// section 13).
	id, ok := strings.CutPrefix(args[0], "_SYSTEMD_INVOCATION_ID=")
	if !ok || id == "" || len(args) < 3 || args[1] != "+" || args[2] != "INVOCATION_ID="+id {
		return fail("unsupported journalctl call")
	}
	var j *simJob
	for _, job := range a.jobs {
		if job.invocation == id {
			j = job
		}
	}
	if j == nil {
		return sysexec.Result{}, nil // with -o cat, nothing at all
	}
	// The log grows with the job's progress.
	n := len(j.log)
	if !j.ended {
		n = 1 + int(float64(len(j.log)-1)*a.sys.Clock().Sub(j.started).Seconds()/j.length.Seconds())
	}
	return sysexec.Result{Stdout: []byte(strings.Join(j.log[:min(n, len(j.log))], "\n") + "\n")}, nil
}

// moveFiles runs the "/usr/bin/mv -f <from> <to>" lines a unit runs after a
// success (the initramfs rebuild records the mdadm.conf it was built with).
func (a *appsSim) moveFiles(lines []string) {
	for _, line := range lines {
		f := strings.Fields(line)
		if len(f) != 4 || f[0] != "/usr/bin/mv" || f[1] != "-f" {
			continue
		}
		if b, err := a.sys.Files.ReadFile(f[2]); err == nil {
			_ = a.sys.Files.WriteFile(f[3], b, 0o600)
			_ = a.sys.Files.Remove(f[2])
		}
	}
}

// parseServices reads service names, images and published ports with a
// naive line scan: enough for the demo, never used outside it.
func (a *appsSim) parseServices(file string) []simService {
	b, err := a.sys.Files.ReadFile(file)
	if err != nil {
		return nil
	}
	var out []simService
	inServices := false
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case line == "services:":
			inServices = true
		case inServices && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(trimmed, ":"):
			out = append(out, simService{name: strings.TrimSuffix(trimmed, ":")})
		case len(out) > 0 && strings.HasPrefix(trimmed, "image:"):
			out[len(out)-1].image = strings.TrimSpace(strings.TrimPrefix(trimmed, "image:"))
		case len(out) > 0 && strings.HasPrefix(trimmed, "source:"):
			out[len(out)-1].binds = append(out[len(out)-1].binds, strings.TrimSpace(strings.TrimPrefix(trimmed, "source:")))
		case len(out) > 0 && (strings.HasPrefix(trimmed, "- ./") || strings.HasPrefix(trimmed, "- /")) && strings.Contains(trimmed, ":"):
			host, _, _ := strings.Cut(strings.TrimPrefix(trimmed, "- "), ":")
			out[len(out)-1].binds = append(out[len(out)-1].binds, host)
		case len(out) > 0 && strings.HasPrefix(trimmed, "- \"") && strings.Contains(trimmed, ":"):
			var host int
			fmt.Sscanf(strings.TrimPrefix(trimmed, "- \""), "%d", &host)
			if host > 0 {
				out[len(out)-1].ports = append(out[len(out)-1].ports, host)
			}
		case line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#"):
			inServices = line == "services:"
		}
	}
	return out
}

// composeConfig prints what `docker compose config --format json` prints
// (Compose 2.26.1): bind sources absolute, relative ones resolved from the
// compose file's folder.
func composeConfig(project, file string, services []simService) []byte {
	svcs := map[string]any{}
	for _, s := range services {
		vols := []map[string]any{}
		for _, src := range s.binds {
			if !path.IsAbs(src) {
				src = path.Join(path.Dir(file), src)
			}
			vols = append(vols, map[string]any{"type": "bind", "source": src, "target": "/data", "bind": map[string]any{}})
		}
		svcs[s.name] = map[string]any{"image": s.image, "volumes": vols}
	}
	b, _ := json.MarshalIndent(map[string]any{"name": project, "services": svcs}, "", "  ")
	return b
}

func (a *appsSim) docker(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if !a.installed {
		return sysexec.Result{ExitCode: 127, Stderr: []byte("docker: not installed\n")}, nil
	}
	if a.stopped || a.sys.Clock().Before(a.readyAt) {
		// The helper asks Docker nothing while its service does not run.
		return fail("docker: the daemon does not run")
	}
	if len(args) == 3 && args[0] == "ps" && args[1] == "--all" && args[2] == "--quiet" {
		var ids []string
		for n, p := range a.projects {
			for _, s := range p.services {
				ids = append(ids, fmt.Sprintf("%x", hash32(n+s.name))[:8])
			}
		}
		return sysexec.Result{Stdout: []byte(strings.Join(ids, "\n") + "\n")}, nil
	}
	if len(args) < 2 || args[0] != "compose" {
		return fail("unsupported docker call")
	}
	args = args[1:]
	if args[0] == "ls" {
		var out []map[string]string
		names := make([]string, 0, len(a.projects))
		for n := range a.projects {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p := a.projects[n]
			status := fmt.Sprintf("running(%d)", len(p.services))
			if !p.running {
				status = fmt.Sprintf("exited(%d)", len(p.services))
			}
			out = append(out, map[string]string{"Name": n, "Status": status, "ConfigFiles": p.file})
		}
		if out == nil {
			return sysexec.Result{Stdout: []byte("[]\n")}, nil
		}
		b, _ := json.Marshal(out)
		return sysexec.Result{Stdout: b}, nil
	}
	if len(args) < 3 || args[0] != "-p" {
		return fail("unsupported compose call")
	}
	project := args[1]
	file := ""
	rest := args[2:]
	if len(rest) >= 2 && rest[0] == "-f" {
		file, rest = rest[1], rest[2:]
	}
	if len(rest) == 0 {
		return fail("missing compose command")
	}
	p := a.projects[project]
	switch rest[0] {
	case "config":
		b, err := a.sys.Files.ReadFile(file)
		if err != nil || !strings.Contains(string(b), "services:") {
			return sysexec.Result{ExitCode: 15, Stderr: []byte("yaml: line 1: did not find expected key\n")}, nil
		}
		return sysexec.Result{Stdout: composeConfig(project, file, a.parseServices(file))}, nil
	case "ps":
		var lines []string
		if p != nil {
			for _, s := range p.services {
				state, status := "running", "Up 3 minutes"
				if !p.running {
					state, status = "exited", "Exited (0) 1 minute ago"
				}
				var pubs []map[string]any
				for _, port := range s.ports {
					pubs = append(pubs, map[string]any{"URL": "0.0.0.0", "TargetPort": port, "PublishedPort": port, "Protocol": "tcp"})
				}
				b, _ := json.Marshal(map[string]any{"Name": project + "-" + s.name + "-1", "Service": s.name, "Image": s.image,
					"State": state, "Health": "", "Status": status, "Publishers": pubs})
				lines = append(lines, string(b))
			}
		}
		return sysexec.Result{Stdout: []byte(strings.Join(lines, "\n") + "\n")}, nil
	case "start", "restart":
		if p != nil {
			if rest[0] == "restart" || !p.running {
				p.started = a.sys.Clock()
			}
			p.running = true
		}
		return done, nil
	case "stop":
		if p != nil {
			p.running = false
		}
		return done, nil
	case "down":
		a.removeContainers(project)
		delete(a.projects, project)
		return done, nil
	case "logs":
		if p == nil {
			return done, nil
		}
		var b strings.Builder
		for _, s := range p.services {
			if strings.HasPrefix(s.image, "portainer/portainer") {
				b.WriteString(portainerLogs(s.name, p.started, a.sys.Clock()))
				continue
			}
			fmt.Fprintf(&b, "%s-1  | %s demo: %s started\n", s.name, a.sys.Clock().UTC().Format(time.RFC3339), s.name)
		}
		return sysexec.Result{Stdout: []byte(b.String())}, nil
	}
	return fail("unsupported compose command " + rest[0])
}

// aptGet handles the engine's purge, and the simulations that tell what an
// upgrade would do (no lock is needed for those, even while apt installs).
func (a *appsSim) aptGet(args []string) (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if len(args) >= 2 && args[0] == "-s" && (args[1] == "upgrade" || args[1] == "dist-upgrade") {
		return sysexec.Result{Stdout: []byte(a.upd.simulation(args[1] == "dist-upgrade"))}, nil
	}
	if len(args) > 0 && args[0] == "purge" {
		a.installed, a.stopped, a.readyAt = false, false, time.Time{}
		// The containers stay in Docker's data folder on the pool (deleted
		// only with it): a reinstallation there takes them back (P9).
		if pool := a.enginePool(); pool != "" && len(a.projects) > 0 {
			a.dormant[pool] = a.projects
		}
		a.projects = map[string]*simProject{}
		return done, nil
	}
	return fail("unsupported apt-get call")
}

// engineMount is the mount unit docker.service requires: that of the pool of
// Docker's data ("" without one).
func (a *appsSim) engineMount() string {
	if pool := a.enginePool(); pool != "" {
		return storage.MountUnitName(pool)
	}
	return ""
}

// startEngine handles `systemctl start docker.service`.
func (a *appsSim) startEngine() (sysexec.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tick()
	if !a.installed {
		return fail("no unit " + dockerUnit)
	}
	if !a.stopped {
		return done, nil // running, or already starting
	}
	// RequiresMountsFor: systemd starts the mount first, and gives up with it.
	if pool := a.enginePool(); pool != "" && !a.sys.sim.isMounted(pool) {
		if res, err := a.sys.sim.systemctl([]string{"start", storage.MountUnitName(pool)}); err != nil || res.ExitCode != 0 {
			return sysexec.Result{ExitCode: 1, Stderr: []byte("A dependency job for " + dockerUnit + " failed. See 'journalctl -xe' for details.\n")}, nil
		}
	}
	if a.sys.Clock().Sub(a.armedAt) > simFaultArmedFor {
		a.slowNext, a.failNext = false, false // asked for too long ago
	}
	if !a.startAllowed() {
		// The fourth start of the minute: what systemd 257 prints, and the
		// unit is "failed" with the Result start-limit-hit
		// (tools/lab/probe-services.sh). The faults armed stay armed.
		a.failed, a.result = true, "start-limit-hit"
		return sysexec.Result{ExitCode: 1, Stderr: []byte("Job for " + dockerUnit + " failed because start of the service was attempted too often.\n" +
			"See \"systemctl status " + dockerUnit + "\" and \"journalctl -xeu " + dockerUnit + "\" for details.\n" +
			"To force a start use \"systemctl reset-failed " + dockerUnit + "\"\n" +
			"followed by \"systemctl start " + dockerUnit + "\" again.\n")}, nil
	}
	if a.failNext {
		// What systemd 257 prints when a service's start job fails
		// (tools/lab/probe-services.sh); the unit is then "failed".
		a.failNext, a.failed, a.result = false, true, "exit-code"
		return sysexec.Result{ExitCode: 1, Stderr: []byte("Job for " + dockerUnit + " failed because the control process exited with error code.\n" +
			"See \"systemctl status " + dockerUnit + "\" and \"journalctl -xeu " + dockerUnit + "\" for details.\n")}, nil
	}
	a.stopped, a.failed, a.result = false, false, "success"
	a.containersBack()
	if a.slowNext {
		// The caller's wait ends before Docker is ready: systemd goes on with
		// the start, and the runner answers that its time is up.
		a.slowNext, a.readyAt = false, a.sys.Clock().Add(simDockerSlowStart)
		return sysexec.Result{ExitCode: -1}, fmt.Errorf("systemctl: %w", context.DeadlineExceeded)
	}
	return done, nil
}

// startAllowed counts a start of docker.service against the limit of Debian's
// unit: 3 starts a minute, the ones that succeed too, counted from the first
// of them. It tells whether this one is within the limit.
func (a *appsSim) startAllowed() bool {
	now := a.sys.Clock()
	if a.startsFrom.IsZero() || now.Sub(a.startsFrom) > simStartLimitInterval {
		a.startsFrom, a.starts = now, 0
	}
	if a.starts >= simStartLimitBurst {
		return false
	}
	a.starts++
	return true
}

// freshUnit forgets the starts counted: systemd keeps them with the loaded
// unit, and a boot or a new installation loads it anew. started: that boot or
// installation started Docker, the first start of a new minute.
func (a *appsSim) freshUnit(started bool) {
	a.startsFrom, a.starts, a.result = time.Time{}, 0, "success"
	if started {
		a.startAllowed()
	}
}

// containersBack: Docker starts again the containers that ran when it stopped
// (restart: unless-stopped). Portainer then prints a new setup token.
func (a *appsSim) containersBack() {
	now := a.sys.Clock()
	for _, p := range a.projects {
		if p.running {
			p.started = now
		}
	}
}

// poolsChanged follows a disk fault that took pools down or brought them
// back "as after the reboot that follows": Docker failed at that boot with
// the mount of its data, or started with it.
func (a *appsSim) poolsChanged(down, up []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pool := a.enginePool()
	if !a.installed || pool == "" {
		return
	}
	if contains(down, pool) {
		a.stopped, a.failed, a.readyAt = true, false, time.Time{}
		a.freshUnit(false) // a boot: the start was given up with the mount
	}
	if contains(up, pool) && a.stopped {
		a.stopped, a.failed = false, false
		a.freshUnit(true)
		a.containersBack()
	}
}

// engineFault applies a fault that is about Docker, and tells whether there
// is a Docker to break. "slowdocker" and "faildocker" arm its next start, and
// the last one asked for wins; "stopdocker" stops Docker while its pool stays
// mounted, as `systemctl stop docker.service` or a crash would.
func (a *appsSim) engineFault(kind string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.installed {
		return false
	}
	switch kind {
	case "slowdocker":
		a.slowNext, a.failNext, a.armedAt = true, false, a.sys.Clock()
	case "faildocker":
		a.failNext, a.slowNext, a.armedAt = true, false, a.sys.Clock()
	case "stopdocker":
		a.stopEngine()
	}
	return true
}

// stopEngine stops docker.service as systemd does: a Docker that runs (or is
// starting) becomes "inactive"; one that is already down stays as it is, and
// a unit whose start failed stays "failed" with its Result
// (tools/lab/probe-services.sh, section 11).
func (a *appsSim) stopEngine() {
	if a.stopped {
		return
	}
	a.stopped, a.failed, a.readyAt = true, false, time.Time{}
}

// enginePool is the pool of Docker's data, from the daemon.json the helper wrote.
func (a *appsSim) enginePool() string {
	b, err := a.sys.Files.ReadFile(apps.DaemonJSON)
	if err != nil {
		return ""
	}
	return apps.EnginePool(b)
}

// containerDir is where Docker keeps a container, in its data folder.
func (a *appsSim) containerDir(project string, s simService) string {
	return apps.EngineDir(a.enginePool()) + "/containers/" + fmt.Sprintf("%x", hash32(project+s.name))[:8]
}

func (a *appsSim) writeContainers(project string) {
	if a.enginePool() == "" {
		return
	}
	for _, s := range a.projects[project].services {
		_ = a.sys.Files.WriteFile(a.containerDir(project, s)+"/config.v2.json", []byte("{}"), 0o600)
	}
}

func (a *appsSim) removeContainers(project string) {
	p := a.projects[project]
	if p == nil || a.enginePool() == "" {
		return
	}
	for _, s := range p.services {
		a.sys.Files.RemoveAll(a.containerDir(project, s))
	}
}

// engineInstalled ends the installation. Like Docker on a data folder kept
// from before, the containers still in it start again by themselves
// (restart: unless-stopped), with or without an application recorded.
func (a *appsSim) engineInstalled() {
	a.installed, a.stopped, a.failed, a.readyAt = true, false, false, time.Time{}
	a.freshUnit(true)
	pool := a.enginePool()
	back := map[string]*simProject{}
	for name, p := range a.dormant[pool] {
		if len(p.services) > 0 && a.sys.Files.Exists(a.containerDir(name, p.services[0])+"/config.v2.json") {
			p.running, p.started = true, a.sys.Clock()
			back[name] = p
		}
	}
	delete(a.dormant, pool)
	if len(back) > 0 {
		a.projects = back
	}
}

// portainerLogs imitates Portainer 2.45's start (a new setup token every
// time) and its lockout 5 minutes later, as `docker compose logs --no-color
// --timestamps` prints them (internal/apps/testdata/portainer-2.45.2.log).
func portainerLogs(service string, started, now time.Time) string {
	sum := sha256.Sum256([]byte("cwnsb-demo-portainer " + started.UTC().Format(time.RFC3339Nano)))
	line := func(at time.Time, text string) string {
		return "\x1b[2K" + service + "-1  | " + at.UTC().Format(time.RFC3339Nano) + " " + text + "\n"
	}
	zerolog := func(at time.Time, source, text string) string {
		return line(at, "\x1b[90m"+at.UTC().Format("2006/01/02 03:04PM")+"\x1b[0m \x1b[32mINF\x1b[0m \x1b[1mgithub.com/portainer/portainer/api/"+
			source+"\x1b[0m\x1b[36m >\x1b[0m "+text)
	}
	var b strings.Builder
	b.WriteString(zerolog(started, "http/security/setuptoken/setuptoken.go:40", ""))
	for _, text := range []string{"", "==========================", "", "setup_token=" + hex.EncodeToString(sum[:]), "",
		"Paste it into the setup screen, or send it in the X-Setup-Token header.", "Start with --no-setup-token to disable.", "",
		"========================== |"} {
		b.WriteString(line(started, text))
	}
	b.WriteString(zerolog(started, "http/server.go:371", "starting HTTPS server | \x1b[36mbind_address=\x1b[0m:9443"))
	if lock := started.Add(5 * time.Minute); !now.Before(lock) {
		b.WriteString(zerolog(lock, "adminmonitor/admin_monitor.go:60", "the Portainer instance timed out for security purposes, "+
			"to re-enable your Portainer instance, you will need to restart Portainer |"))
	}
	return b.String()
}
