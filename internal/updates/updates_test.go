// SPDX-License-Identifier: AGPL-3.0-or-later

package updates

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/crosswax/nasbuster/internal/fixture"
)

// out returns one real output from testdata/apt.txtar.
func out(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/apt.txtar")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range fixture.Sections(data) {
		if s.Name == name {
			return string(s.Data)
		}
	}
	t.Fatalf("no section %q in testdata/apt.txtar", name)
	return ""
}

func TestParseSimulation(t *testing.T) {
	rpi := "Raspberry Pi Foundation:stable"
	cases := []struct {
		section string
		want    Plan
	}{
		{"simulate: upgrade --with-new-pkgs", Plan{
			Changes:  []Change{{Name: "nbdep", To: "1.0", Origin: "stable"}, {Name: "nbprobe", From: "1.0", To: "1.1", Origin: "stable"}},
			KeptBack: []string{"nbnew"}, Removes: []string{},
		}},
		{"simulate: nothing but a package kept back", Plan{Changes: []Change{}, KeptBack: []string{"nbnew"}, Removes: []string{}}},
		{"simulate: dpkg interrupted", Plan{
			Changes:  []Change{{Name: "nbdep", To: "1.0", Origin: "stable"}, {Name: "nbprobe", From: "1.0", To: "1.1", Origin: "stable"}},
			KeptBack: []string{"nbnew"}, Removes: []string{}, Unfinished: 1,
		}},
		{"simulate: dist-upgrade removes", Plan{
			Changes: []Change{{Name: "nbdep", To: "1.0", Origin: "stable"}, {Name: "nbnew", From: "1.0", To: "1.1", Origin: "stable"},
				{Name: "nbprobe", From: "1.0", To: "1.1", Origin: "stable"}},
			KeptBack: []string{}, Removes: []string{"nbold"},
		}},
		{"pi5 simulate: upgrade --with-new-pkgs", Plan{Changes: []Change{},
			KeptBack: []string{"libcamera-ipa", "librpicam-app1", "rpicam-apps-core"}, Removes: []string{}}},
		{"pi5 simulate: full-upgrade", Plan{
			Changes: []Change{
				// By name, not in apt's order of installation.
				{Name: "libcamera-ipa", From: "0.7.2+rpt20261009-1", To: "0.8.0+rpt20261104-1", Origin: rpi},
				{Name: "libcamera0.8", To: "0.8.0+rpt20261104-1", Origin: rpi},
				{Name: "librpicam-app1", From: "1.14.0-1", To: "1.15.0-1", Origin: rpi},
				{Name: "rpicam-apps-core", From: "1.14.0-1", To: "1.15.0-1", Origin: rpi},
			},
			KeptBack: []string{}, Removes: []string{"libcamera0.7"},
		}},
	}
	for _, c := range cases {
		t.Run(c.section, func(t *testing.T) {
			got, err := ParseSimulation(out(t, c.section))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// A line the parser does not understand fails the whole reading: half a list
// shown as the whole list would hide an update, or a removal.
func TestParseSimulationRefusesWhatItDoesNotUnderstand(t *testing.T) {
	good := out(t, "simulate: upgrade --with-new-pkgs")
	for name, bad := range map[string]string{
		"Inst without a version":  "Inst nbprobe\n",
		"Inst without the arch":   "Inst nbprobe [1.0] (1.1 stable)\n",
		"Inst with an open paren": "Inst nbprobe [1.0] (1.1 stable [all]\n",
		"Inst with an open old":   "Inst nbprobe [1.0 (1.1 stable [all])\n",
		"Remv without a name":     "Remv \n",
		"no summary line":         "",
	} {
		t.Run(name, func(t *testing.T) {
			text := good + bad
			if bad == "" {
				text = strings.ReplaceAll(good, "1 upgraded, 1 newly installed, 0 to remove and 1 not upgraded.\n", "")
			}
			if p, err := ParseSimulation(text); err == nil {
				t.Errorf("accepted: %+v", p)
			}
		})
	}
}

func TestParsePolicy(t *testing.T) {
	cases := []struct {
		section, installed, candidate string
		known                         bool
	}{
		{"policy: a newer candidate", "1.0", "1.1", true},
		{"policy: not installed", "", "1.0", true},
		{"pi5 policy: a development build above the repository", "0.1.1+dev202612091132.gb7da6e8", "0.1.1+dev202612091132.gb7da6e8", true},
	}
	for _, c := range cases {
		installed, candidate, known := ParsePolicy(out(t, c.section))
		if installed != c.installed || candidate != c.candidate || known != c.known {
			t.Errorf("%s: got %q %q %v", c.section, installed, candidate, known)
		}
	}
	// A package apt does not know: no output at all, and exit 0.
	if _, _, known := ParsePolicy(""); known {
		t.Error("an empty answer was taken for a known package")
	}
	if _, _, known := ParsePolicy("nbprobe:\n  Installed: 1.0\n"); known {
		t.Error("an answer without its candidate line was taken as complete")
	}
	// Every version pinned away: apt has nothing to install.
	if installed, candidate, known := ParsePolicy("nbprobe:\n  Installed: 1.0\n  Candidate: (none)\n"); installed != "1.0" || candidate != "" || !known {
		t.Errorf("no candidate: got %q %q %v", installed, candidate, known)
	}
	// Only the first package of an answer is read: one is asked for.
	two := out(t, "policy: a newer candidate") + out(t, "policy: not installed")
	if installed, candidate, _ := ParsePolicy(two); installed != "1.0" || candidate != "1.1" {
		t.Errorf("two packages: got %q %q", installed, candidate)
	}
}

func TestRefreshFailure(t *testing.T) {
	cases := []struct{ section, kind string }{
		{"update: fine", ""},
		{"update: a source does not answer", RefreshUnreachable},
		{"update: signed by another key", RefreshSignature},
		// Without --error-on=any apt exits 0 and only warns: the warning is
		// read all the same.
		{"update: tampered index, without --error-on=any", RefreshSignature},
	}
	for _, c := range cases {
		kind, lines := RefreshFailure(out(t, c.section))
		if kind != c.kind {
			t.Errorf("%s: kind %q, want %q", c.section, kind, c.kind)
		}
		if (kind == "") != (len(lines) == 0) {
			t.Errorf("%s: kind %q with %d lines", c.section, kind, len(lines))
		}
		for _, l := range lines {
			if len(l) > 300+len("…") {
				t.Errorf("%s: a line of %d bytes", c.section, len(l))
			}
		}
	}
	if kind, _ := RefreshFailure("E: Something nobody has seen yet\n"); kind != RefreshOther {
		t.Errorf("unknown error: kind %q", kind)
	}
	// A line nobody knows after a known cause does not hide the cause.
	if kind, _ := RefreshFailure("W: Failed to fetch http://deb.debian.org/debian/dists/trixie/InRelease\nE: Something nobody has seen yet\n"); kind != RefreshUnreachable {
		t.Errorf("known cause, then an unknown line: kind %q", kind)
	}
	// Twenty sources that do not answer: six lines are kept.
	if _, lines := RefreshFailure(strings.Repeat("W: Failed to fetch http://deb.debian.org/debian/dists/trixie/InRelease\n", 20)); len(lines) != 6 {
		t.Errorf("%d lines kept", len(lines))
	}
	// A signature refused next to a source that does not answer: the
	// signature is what the administrator must hear about.
	both := out(t, "update: a source does not answer") + out(t, "update: signed by another key")
	if kind, _ := RefreshFailure(both); kind != RefreshSignature {
		t.Errorf("both failures: kind %q", kind)
	}
}

func TestParseAudit(t *testing.T) {
	cases := []struct {
		text         string
		broken, busy bool
	}{
		{"", false, false},
		{"\n", false, false},
		{out(t, "audit: half configured"), true, false},
		// dpkg --audit exits 0 in both cases: its output is the answer. While
		// another dpkg works, "half configured" is only where it is.
		{out(t, "audit: another dpkg is at work"), true, true},
	}
	for i, c := range cases {
		if broken, busy := ParseAudit(c.text); broken != c.broken || busy != c.busy {
			t.Errorf("case %d: broken %v busy %v", i, broken, busy)
		}
	}
}

func TestJobFailure(t *testing.T) {
	cases := []struct{ section, want string }{
		{"install: dpkg was interrupted", FailInterrupted},
		{"install: the lock is held", FailLocked},
		{"install: a removal is needed, --no-remove", FailRemoval},
		{"update: fine", ""},
	}
	for _, c := range cases {
		if got := JobFailure(strings.Split(out(t, c.section), "\n")); got != c.want {
			t.Errorf("%s: %q, want %q", c.section, got, c.want)
		}
	}
}

func TestNewerKernel(t *testing.T) {
	// The test Pi 5 on 2026-12-10: two kernels, each in two flavours.
	pi := []string{"6.18.50+rpt-rpi-2712", "6.18.50+rpt-rpi-v8", "6.18.65+rpt-rpi-2712", "6.18.65+rpt-rpi-v8"}
	cases := []struct {
		name      string
		running   string
		installed []string
		want      string
	}{
		{"running the newest", "6.18.65+rpt-rpi-2712", pi, ""},
		{"a newer one installed", "6.18.50+rpt-rpi-2712", pi, "6.18.65+rpt-rpi-2712"},
		{"only another flavour is newer", "6.18.65+rpt-rpi-2712", []string{"6.18.65+rpt-rpi-2712", "6.19.1+rpt-rpi-v8"}, ""},
		{"numbers, not letters", "6.18.9+rpt-rpi-2712", []string{"6.18.9+rpt-rpi-2712", "6.18.10+rpt-rpi-2712"}, "6.18.10+rpt-rpi-2712"},
		{"Debian's own kernel", "6.12.48+deb13-arm64", []string{"6.12.48+deb13-arm64", "6.12.57+deb13-arm64", "6.12.57+deb13-cloud-arm64"}, "6.12.57+deb13-arm64"},
		{"an ABI number is part of the version", "6.1.0-28-arm64", []string{"6.1.0-28-arm64", "6.1.0-31-arm64"}, "6.1.0-31-arm64"},
		{"the newest of several", "6.18.40+rpt-rpi-2712", pi, "6.18.65+rpt-rpi-2712"},
		{"nothing readable", "6.18.65+rpt-rpi-2712", nil, ""},
		{"a running kernel nobody can read", "weird", pi, ""},
		// Advice only: what cannot be read gives none, even next to a newer kernel.
		{"a folder nobody can read", "6.18.50+rpt-rpi-2712", []string{"backup", "6.18.50+rpt-rpi-2712", "6.18.65+rpt-rpi-2712"}, ""},
		{"one more number is newer", "6.18+rpt-rpi-v8", []string{"6.18+rpt-rpi-v8", "6.18.1+rpt-rpi-v8"}, "6.18.1+rpt-rpi-v8"},
	}
	for _, c := range cases {
		got, ok := NewerKernel(c.running, c.installed)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s: %q %v, want %q", c.name, got, ok, c.want)
		}
	}
}

// The API passes an action, never a package name or an option.
func TestValidAction(t *testing.T) {
	for _, a := range []string{ActionNasBuster, ActionSystem, ActionConfigure} {
		if !ValidAction(a) {
			t.Errorf("%q refused", a)
		}
	}
	for _, a := range []string{"", "dist-upgrade", "remove", "nasbuster ", "samba", "-y"} {
		if ValidAction(a) {
			t.Errorf("%q accepted", a)
		}
	}
}

func TestValidVersion(t *testing.T) {
	for _, v := range []string{"0.1.2", "0.1.1+dev202612091132.gb7da6e8", "0.1.0~dev202610101200.g04dcf52.dirty", "1:6.18.65-1+rpt1"} {
		if !ValidVersion(v) {
			t.Errorf("%q refused", v)
		}
	}
	for _, v := range []string{"", "-1", "1.0 ", "1.0;id", "1.0/../x", "v1.0", "1.0\n", "1.0%3a", strings.Repeat("1", 200)} {
		if ValidVersion(v) {
			t.Errorf("%q accepted", v)
		}
	}
}

const news = `## 0.1.3

- Updates from the interface.

## 0.1.2

- Docker can be started from the Applications page.

## 0.1.1

- Logs are kept 90 days.

## 0.1.0

- First release.
`

func TestNotesSince(t *testing.T) {
	cases := []struct {
		name, installed string
		has, hasNot     []string
	}{
		{"from the previous release", "0.1.2", []string{"## 0.1.3"}, []string{"## 0.1.2", "## 0.1.1"}},
		{"two releases behind", "0.1.1", []string{"## 0.1.3", "## 0.1.2"}, []string{"## 0.1.1", "## 0.1.0"}},
		// A development build after 0.1.1 already has what 0.1.1 has.
		{"a development build", "0.1.1+dev202612091132.gb7da6e8", []string{"## 0.1.3", "## 0.1.2"}, []string{"## 0.1.1"}},
		// One before the first release has nothing of it yet.
		{"before a release", "0.1.2~dev202612091132.gb7da6e8", []string{"## 0.1.3", "## 0.1.2"}, []string{"## 0.1.1"}},
		{"a version the notes do not know", "0.0.9", []string{"## 0.1.3", "## 0.1.0"}, nil},
		{"nothing installed", "", []string{"## 0.1.3", "## 0.1.0"}, nil},
	}
	for _, c := range cases {
		got := NotesSince(news, c.installed)
		for _, s := range c.has {
			if !strings.Contains(got, s) {
				t.Errorf("%s: %q is missing from\n%s", c.name, s, got)
			}
		}
		for _, s := range c.hasNot {
			if strings.Contains(got, s) {
				t.Errorf("%s: %q should not be in\n%s", c.name, s, got)
			}
		}
	}
	// A title that is not a version is not hidden: showing too much is the
	// safe side.
	if got := NotesSince("## Known problems\n\n- One.\n\n## 0.1.2\n\n- Old.\n", "0.1.2"); !strings.Contains(got, "Known problems") || strings.Contains(got, "Old.") {
		t.Errorf("a title that is not a version: %q", got)
	}
	long := NotesSince("## 9.9.9\n\n"+strings.Repeat("- a long line of notes\n", 10000), "0.1.0")
	if len(long) > MaxNotes+len("\n…") {
		t.Errorf("notes of %d bytes", len(long))
	}
	if got := NotesSince("## 0.1.3\r\n\r\n- CRLF notes\r\n\r\n## 0.1.2\r\n", "0.1.2"); strings.Contains(got, "\r") || !strings.Contains(got, "CRLF notes") {
		t.Errorf("CRLF notes: %q", got)
	}
}
