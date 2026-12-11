// SPDX-License-Identifier: AGPL-3.0-or-later

// Package updates reads what apt and dpkg say, for the updates made from the
// interface (ADR-0041). It runs nothing: the helper does, with fixed commands.
// Every format here was read from the real tools first (tools/lab/probe-apt.sh,
// and the test Pi 5); testdata/apt.txtar keeps those outputs word for word.
package updates

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Package is NasBuster's Debian package (ADR-0040).
const Package = "nasbuster"

// What an update does. The API passes one of these words and nothing else: no
// package name ever comes from the caller.
const (
	ActionNasBuster = "nasbuster" // apt-get install --only-upgrade nasbuster
	ActionSystem    = "system"    // apt-get upgrade --with-new-pkgs: never removes
	ActionConfigure = "configure" // dpkg --configure -a, after an interruption
)

// ValidAction tells whether a is one of the three actions.
func ValidAction(a string) bool {
	return a == ActionNasBuster || a == ActionSystem || a == ActionConfigure
}

// Change is one package apt would install or upgrade.
type Change struct {
	Name   string `json:"name"`
	From   string `json:"from"` // "" for a package that is not installed yet
	To     string `json:"to"`
	Origin string `json:"origin"` // "Raspberry Pi Foundation:stable"
}

// Plan is what a simulated apt-get run would do.
type Plan struct {
	Changes  []Change `json:"changes"`
	KeptBack []string `json:"keptBack"` // upgradable, but not by this command
	Removes  []string `json:"removes"`
	// Unfinished counts the packages dpkg left half installed: an installation
	// still running, or one that was cut.
	Unfinished int `json:"unfinished"`
}

var (
	// "1 upgraded, 1 newly installed, 0 to remove and 1 not upgraded."
	summaryLine = regexp.MustCompile(`^\d+ upgraded, \d+ newly installed, \d+ to remove and \d+ not upgraded\.$`)
	// "1 not fully installed or removed."
	unfinishedLine = regexp.MustCompile(`^(\d+) not fully installed or removed\.$`)
	// "Inst nbprobe [1.0] (1.1 stable [all])", "Inst nbdep (1.0 stable [all]) []":
	// the name, the installed version if any, then the new version, where it
	// comes from (free text) and the architecture.
	instLine = regexp.MustCompile(`^Inst (\S+) (?:\[([^\]\s]+)\] )?\((\S+) (.+) \[[^\]\s]+\]\)(?: \[[^\]]*\])?$`)
	// "Remv nbold [1.0]", "Remv libcamera0.7 [0.7.2-1] [libcamera-ipa:arm64 ]"
	remvLine = regexp.MustCompile(`^Remv (\S+)(?: \[[^\]]*\])*$`)
)

const keptBackTitle = "The following packages have been kept back:"

// ParseSimulation reads the output of `apt-get -s upgrade` (or dist-upgrade,
// or install). A line it does not understand is an error: a list read by
// halves would hide an update, or a removal.
func ParseSimulation(out string) (Plan, error) {
	p := Plan{Changes: []Change{}, KeptBack: []string{}, Removes: []string{}}
	summary, inKept := false, false
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if inKept && strings.HasPrefix(line, "  ") {
			p.KeptBack = append(p.KeptBack, strings.Fields(line)...)
			continue
		}
		inKept = line == keptBackTitle
		switch {
		case summaryLine.MatchString(line):
			summary = true
		case strings.HasPrefix(line, "Inst "):
			m := instLine.FindStringSubmatch(line)
			if m == nil {
				return Plan{}, fmt.Errorf("apt line not understood: %q", line)
			}
			p.Changes = append(p.Changes, Change{Name: m[1], From: m[2], To: m[3], Origin: m[4]})
		case strings.HasPrefix(line, "Remv "):
			m := remvLine.FindStringSubmatch(line)
			if m == nil {
				return Plan{}, fmt.Errorf("apt line not understood: %q", line)
			}
			p.Removes = append(p.Removes, m[1])
		default:
			if m := unfinishedLine.FindStringSubmatch(line); m != nil {
				p.Unfinished, _ = strconv.Atoi(m[1])
			}
		}
	}
	if !summary {
		return Plan{}, errors.New("apt's summary line is missing")
	}
	// apt lists packages in the order it would install them: by name, a
	// reader finds one, and two readings compare.
	sort.Slice(p.Changes, func(i, j int) bool { return p.Changes[i].Name < p.Changes[j].Name })
	sort.Strings(p.KeptBack)
	sort.Strings(p.Removes)
	return p, nil
}

// ParsePolicy reads `apt-cache policy <package>`: the installed version ("" if
// none) and the one apt would install. known is false for a package apt does
// not know (it prints nothing, and exits 0) or an answer cut short.
func ParsePolicy(out string) (installed, candidate string, known bool) {
	var hasInstalled, hasCandidate bool
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Installed: "); ok && !hasInstalled {
			installed, hasInstalled = v, true
		}
		if v, ok := strings.CutPrefix(line, "Candidate: "); ok && !hasCandidate {
			candidate, hasCandidate = v, true
		}
	}
	if !hasInstalled || !hasCandidate {
		return "", "", false
	}
	if installed == "(none)" {
		installed = ""
	}
	if candidate == "(none)" {
		candidate = ""
	}
	return installed, candidate, true
}

// Why `apt-get update` failed.
const (
	RefreshSignature   = "signature"   // an index whose signature apt refused
	RefreshUnreachable = "unreachable" // a source that did not answer
	RefreshOther       = "other"
)

// maxLine bounds what is kept of one line of a tool's output.
const maxLine = 300

// RefreshFailure reads the output of `apt-get update --error-on=any` (both
// streams). kind is "" when apt reported no problem. Warnings count: without
// --error-on=any, a refused signature is only a warning and apt exits 0. A
// refused signature wins over a source that does not answer.
func RefreshFailure(out string) (kind string, lines []string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "E: ") && !strings.HasPrefix(line, "W: ") {
			continue
		}
		if len(lines) < 6 {
			lines = append(lines, clip(line))
		}
		switch {
		case strings.Contains(line, "signature") || strings.Contains(line, "sqv") || strings.Contains(line, "NO_PUBKEY") || strings.Contains(line, "BADSIG"):
			kind = RefreshSignature
		case kind == RefreshSignature:
		case strings.Contains(line, "Failed to fetch") || strings.Contains(line, "Could not resolve") || strings.Contains(line, "Could not connect") || strings.Contains(line, "Some index files failed to download"):
			kind = RefreshUnreachable
		case kind == "":
			kind = RefreshOther
		}
	}
	return kind, lines
}

func clip(s string) string {
	if len(s) > maxLine {
		return s[:maxLine] + "…"
	}
	return s
}

// auditBusy starts dpkg --audit's answer while another dpkg holds the database.
const auditBusy = "Another process has locked the database for writing"

// ParseAudit reads `dpkg --audit`, which exits 0 whatever it finds: its output
// is the answer. broken: some package is half installed. busy: another dpkg
// is at work, and "half installed" may only be where it is (dpkg says so in
// front of the problems it lists, never alone).
func ParseAudit(out string) (broken, busy bool) {
	text := strings.TrimSpace(out)
	return text != "", strings.HasPrefix(text, auditBusy)
}

// Why an update job failed, read from its journal.
const (
	FailInterrupted = "interrupted" // dpkg was cut earlier: dpkg --configure -a first
	FailLocked      = "locked"      // another apt or dpkg held the lock all along
	FailRemoval     = "removal"     // it would have removed a package: never from here
)

// JobFailure names the known cause in an update job's journal, "" otherwise.
func JobFailure(log []string) string {
	for _, line := range log {
		switch {
		case strings.Contains(line, "dpkg was interrupted"):
			return FailInterrupted
		case strings.Contains(line, "Unable to acquire the dpkg frontend lock") || strings.Contains(line, "Unable to lock the administration directory"):
			return FailLocked
		case strings.Contains(line, "Packages need to be removed but remove is disabled"):
			return FailRemoval
		}
	}
	return ""
}

// kernelRelease splits a kernel release into its version numbers and its
// flavour: "6.18.65+rpt-rpi-2712" is 6.18.65 for "rpi-2712"; Debian's older
// "6.1.0-28-arm64" is 6.1.0.28 for "arm64" (the ABI number counts).
func kernelRelease(release string) (nums []int, flavour string, ok bool) {
	parts := strings.Split(release, "-")
	i := 0
	for ; i < len(parts) && parts[i] != "" && parts[i][0] >= '0' && parts[i][0] <= '9'; i++ {
		for _, n := range regexp.MustCompile(`\d+`).FindAllString(parts[i], -1) {
			v, err := strconv.Atoi(n)
			if err != nil {
				return nil, "", false
			}
			nums = append(nums, v)
		}
	}
	if i == 0 || i == len(parts) {
		return nil, "", false
	}
	return nums, strings.Join(parts[i:], "-"), true
}

func newer(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}

// NewerKernel tells whether a kernel of the running flavour, newer than the
// running one, is installed: the machine runs the old one until it restarts.
// installed holds the names in /lib/modules that still have their modules
// (a removed kernel may leave an empty folder). Advice only: a name it cannot
// read means no advice at all.
func NewerKernel(running string, installed []string) (string, bool) {
	best, flavour, ok := kernelRelease(running)
	if !ok {
		return "", false
	}
	newest := ""
	for _, name := range installed {
		nums, f, ok := kernelRelease(name)
		if !ok {
			return "", false
		}
		if f == flavour && newer(nums, best) {
			best, newest = nums, name
		}
	}
	return newest, newest != ""
}

var versionRE = regexp.MustCompile(`^[0-9][A-Za-z0-9.+~:-]{0,99}$`)

// ValidVersion checks a Debian package version before it is given to apt.
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// MaxNotes bounds the release notes kept and shown.
const MaxNotes = 32 << 10

var releaseRE = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

func release(v string) (nums [3]int, rest string, ok bool) {
	m := releaseRE.FindStringSubmatch(v)
	if m == nil {
		return nums, "", false
	}
	for i := range nums {
		nums[i], _ = strconv.Atoi(m[i+1])
	}
	return nums, v[len(m[0]):], true
}

// NotesSince keeps, from the package's NEWS.md (one "## X.Y.Z" section per
// release, newest first), the releases the installed version does not have.
// A build made after a release ("0.1.1+dev…") has it; one made before
// ("0.1.2~dev…") does not. An installed version nobody can read gets
// everything, and a title that is not a version is kept.
func NotesSince(news, installed string) string {
	// An installed version nobody can read counts as 0.0.0.
	have, rest, _ := release(installed)
	var b strings.Builder
	keep := true
	for _, line := range strings.Split(strings.ReplaceAll(news, "\r\n", "\n"), "\n") {
		if title, ok := strings.CutPrefix(line, "## "); ok {
			sec, _, ok := release(strings.TrimLeft(title, "[v"))
			keep = !ok || newer(sec[:], have[:]) || (sec == have && strings.HasPrefix(rest, "~"))
		}
		if keep {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > MaxNotes {
		out = strings.ToValidUTF8(out[:MaxNotes], "") + "\n…"
	}
	return out
}
