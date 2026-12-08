// SPDX-License-Identifier: AGPL-3.0-or-later

package policy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// usesLine picks the reference of a "uses:" step or job.
var usesLine = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*(\S+)`)

// pinnedAction is an action taken at a full commit hash: a tag such as @v4 can
// be moved to other code by whoever controls the action's repository.
var pinnedAction = regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`)

// TestWorkflowActionsArePinned enforces ADR-0024 on every workflow: the CI
// builds what the release publishes, so it runs no action that can change
// under a tag. A workflow of this repository (./…) is not an outside action.
func TestWorkflowActionsArePinned(t *testing.T) {
	root := repoRoot(t)
	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no workflow found: the rule checks nothing")
	}
	seen := 0
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			m := usesLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			seen++
			if ref := m[1]; !strings.HasPrefix(ref, "./") && !pinnedAction.MatchString(ref) {
				t.Errorf("%s:%d: %s is not pinned to a commit hash", filepath.Base(file), i+1, ref)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no \"uses:\" line found: the pattern no longer matches the workflows")
	}
}

func TestPinnedActionPattern(t *testing.T) {
	for ref, want := range map[string]bool{
		"actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1": true,
		"actions/checkout@v4":                              false,
		"actions/checkout@main":                            false,
		"actions/checkout@3d3c42e":                         false, // a short hash can collide
		"actions/checkout":                                 false,
		"docker://alpine:3.20":                             false,
		"owner/repo/path@v1.2.3":                           false,
		"owner/repo/sub/action@" + strings.Repeat("a", 40): true,
	} {
		if got := pinnedAction.MatchString(ref); got != want {
			t.Errorf("%s: pinned = %v, want %v", ref, got, want)
		}
	}
}
