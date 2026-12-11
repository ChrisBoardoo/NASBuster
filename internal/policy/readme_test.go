// SPDX-License-Identifier: AGPL-3.0-or-later

package policy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// newestRelease is the version of the first "## X.Y.Z" section of the
// release notes.
func newestRelease(news string) (string, bool) {
	m := regexp.MustCompile(`(?m)^## (\d+\.\d+\.\d+)\s*$`).FindStringSubmatch(news)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// The READMEs are the front page of the public repository: their status line
// names the version a reader gets from apt. It is checked against
// packaging/NEWS, which both repositories hold, so that a release cannot
// leave the README one version behind.
func TestReadmesNameTheNewestRelease(t *testing.T) {
	root := repoRoot(t)
	news, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(newsPath)))
	if err != nil {
		t.Fatal(err)
	}
	version, ok := newestRelease(string(news))
	if !ok {
		t.Fatalf("%s has no \"## X.Y.Z\" section", newsPath)
	}
	for file, status := range map[string]string{
		"README.md":    "**Status: public beta, version " + version + "**",
		"README_FR.md": "**Statut : bêta publique, version " + version + "**",
	} {
		raw, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), status) {
			t.Errorf("%s: the status line must read %s (newest release in %s)", file, status, newsPath)
		}
	}
}

func TestNewestRelease(t *testing.T) {
	for name, tc := range map[string]struct {
		in, want string
		ok       bool
	}{
		"the first section wins": {"## 0.1.2\n\n- a\n\n## 0.1.1\n", "0.1.2", true},
		"Windows line ends":      {"## 0.1.2\r\n\r\n- a\r\n", "0.1.2", true},
		"a deeper title is none": {"### 0.1.2\n", "", false},
		"text after the number":  {"## 0.1.2 (beta)\n", "", false},
		"no section":             {"nothing\n", "", false},
	} {
		got, ok := newestRelease(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q, %v; want %q, %v", name, got, ok, tc.want, tc.ok)
		}
	}
}
