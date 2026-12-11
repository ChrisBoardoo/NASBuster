// SPDX-License-Identifier: AGPL-3.0-or-later

package updates

import "testing"

// Every answer below was given by the real `dpkg --compare-versions` of
// Debian 13 (2026-12-10), not written from memory.
func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.1", "0.1.1", 0},
		{"0.1.2", "0.1.1", 1},
		{"0.1.1", "0.1.2", -1},
		{"0.1.2~pi1", "0.1.2~pi2", -1},
		{"0.1.2~pi2", "0.1.2", -1},
		{"0.1.2~pi1", "0.1.1+dev20261208.gabc1234", 1},
		{"0.1.0~dev20261001.g4973a38", "0.1.0", -1},
		{"0.1.1+dev20261209.gb7da6e8", "0.1.1", 1},
		{"0.1.1+dev20261209.gb7da6e8", "0.1.2~dev20261210.g5ec928e", -1},
		{"1:0.1.0", "2.0", 1},
		{"1.0", "1.0-0", 0},
		{"1.0-1", "1.0-2", -1},
		{"1.0-1", "1.0-1.1", -1},
		{"1.0~rc1", "1.0~~", 1},
		{"1.0~", "1.0", -1},
		{"1.0", "1.0a", -1},
		{"1.0a", "1.0+", -1},
		{"1.0+", "1.0.", -1},
		{"1.10", "1.9", 1},
		{"1.010", "1.10", 0},
		{"1.0.0", "1.0", 1},
		{"2.0b", "2.0a", 1},
		{"0.1.2", "0.1.12", -1},
		{"1.0~rc1-1", "1.0-1", -1},
		{"0:1.0", "1.0", 0},
		{"1.2.3+deb13u1", "1.2.3", 1},
		{"1.2.3", "1.2.3+deb13u1~bpo", -1},
		{"10.1", "9.99", 1},
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := CompareVersions(c.b, c.a); got != -c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
		if got := Newer(c.a, c.b); got != (c.want > 0) {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// A version dpkg would not read is never newer, on either side (R43): an
// epoch that is not a number read as 0 would have made "x:1.0" equal "1.0",
// and "x:9.0" newer than "1.0".
func TestNewerRefusesWhatDpkgWouldNotRead(t *testing.T) {
	for _, bad := range []string{"", "x:1.0", ":1.0", "1:", "-1:1.0", "99999999999999999999:1.0", "1.0-", "-1"} {
		for _, other := range []string{"0.1.2", "0~", "99:9"} {
			if Newer(bad, other) || Newer(other, bad) {
				t.Errorf("Newer(%q, %q) or Newer(%q, %q) is true", bad, other, other, bad)
			}
		}
	}
}
