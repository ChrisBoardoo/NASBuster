// SPDX-License-Identifier: AGPL-3.0-or-later

package policy

import (
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The package ships its release notes (packaging/NEWS, installed as
// /usr/share/doc/nasbuster/NEWS): the interface shows them before an update
// (ADR-0041), read from the package apt would install. They are the
// "## X.Y.Z" sections of CHANGELOG.md, which stays private; the file is
// committed because the public repository builds the package without it.
//
//	go test ./internal/policy/ -run TestNewsFollowsTheChangelog -update-news
var updateNews = flag.Bool("update-news", false, "rewrite packaging/NEWS from CHANGELOG.md")

const newsPath = "packaging/NEWS"

// newsFromChangelog drops what precedes the first release: the private
// notice at the top of the file.
func newsFromChangelog(changelog string) (string, bool) {
	changelog = strings.ReplaceAll(changelog, "\r\n", "\n")
	if strings.HasPrefix(changelog, "## ") {
		return changelog, true
	}
	_, rest, ok := strings.Cut(changelog, "\n## ")
	if !ok {
		return "", false
	}
	return "## " + rest, true
}

func TestNewsFollowsTheChangelog(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("no CHANGELOG.md here (public repository): packaging/NEWS is checked where it is written")
	}
	if err != nil {
		t.Fatal(err)
	}
	want, ok := newsFromChangelog(string(raw))
	if !ok {
		t.Fatal("CHANGELOG.md has no \"## X.Y.Z\" section")
	}
	path := filepath.Join(root, filepath.FromSlash(newsPath))
	if *updateNews {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (write it with -update-news)", err)
	}
	if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
		t.Errorf("%s is not the release sections of CHANGELOG.md: run this test with -update-news", newsPath)
	}
}

func TestNewsFromChangelog(t *testing.T) {
	for name, tc := range map[string]struct {
		in, want string
		ok       bool
	}{
		"the private notice is dropped": {"# Changelog\n\nPrivate file.\n\n## 0.1.1\n\n- a\n\n## 0.1.0\n\n- b\n", "## 0.1.1\n\n- a\n\n## 0.1.0\n\n- b\n", true},
		"a file that starts with one":   {"## 0.1.0\n\n- b\n", "## 0.1.0\n\n- b\n", true},
		"Windows line ends":             {"# Changelog\r\n\r\n## 0.1.0\r\n\r\n- b\r\n", "## 0.1.0\n\n- b\n", true},
		"a deeper title is no release":  {"# Changelog\n\n### 0.1.0\n", "", false},
		"no release yet":                {"# Changelog\n\nPrivate file.\n", "", false},
	} {
		got, ok := newsFromChangelog(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q, %v; want %q, %v", name, got, ok, tc.want, tc.ok)
		}
	}
}

// The notes are read where the package puts them: both ends are named here,
// so that moving one without the other fails.
func TestNewsIsPackaged(t *testing.T) {
	root := repoRoot(t)
	nfpm, err := os.ReadFile(filepath.Join(root, "packaging", "nfpm.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nfpm), "- src: ./"+newsPath+"\n    dst: /usr/share/doc/nasbuster/NEWS\n") {
		t.Errorf("packaging/nfpm.yaml does not install %s as /usr/share/doc/nasbuster/NEWS", newsPath)
	}
	helper, err := os.ReadFile(filepath.Join(root, "internal", "helper", "update_ops.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(helper), `newsFile = "/usr/share/doc/" + updates.Package + "/NEWS"`) {
		t.Error("internal/helper/update_ops.go no longer reads /usr/share/doc/nasbuster/NEWS")
	}
	news, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(newsPath)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(news), "## ") {
		t.Errorf("%s must start with its newest release (\"## X.Y.Z\")", newsPath)
	}
}
