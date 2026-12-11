// SPDX-License-Identifier: AGPL-3.0-or-later

package updates

import (
	"strconv"
	"strings"
)

// CompareVersions orders two Debian package versions as dpkg does: -1 when a
// is older than b, 0 when they are the same version, 1 when a is newer.
// "Available" means "newer", not "different": apt proposes an older version
// only when a pin above 1000 asks for it, and NasBuster never installs one.
func CompareVersions(a, b string) int {
	ea, ua, ra := splitVersion(a)
	eb, ub, rb := splitVersion(b)
	switch {
	case ea < eb:
		return -1
	case ea > eb:
		return 1
	}
	if c := compareParts(ua, ub); c != 0 {
		return c
	}
	return compareParts(ra, rb)
}

// Newer tells whether a is a newer version than b. A version dpkg would not
// read is never newer, and nothing is newer than it (R43): CompareVersions
// reads a bad epoch as 0, which is fine for ordering what apt gave, not for
// deciding to install.
func Newer(a, b string) bool {
	return readable(a) && readable(b) && CompareVersions(a, b) > 0
}

// readable is what dpkg's parseversion accepts: an epoch, when there is one,
// that is a number it can hold, an upstream version that is not empty, and a
// revision, when there is a hyphen, that is not empty either.
func readable(v string) bool {
	if e, rest, ok := strings.Cut(v, ":"); ok {
		if n, err := strconv.ParseInt(e, 10, 32); err != nil || n < 0 {
			return false
		}
		v = rest
	}
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		return i > 0 && i < len(v)-1
	}
	return v != ""
}

// splitVersion cuts [epoch:]upstream[-revision].
func splitVersion(v string) (epoch int, upstream, revision string) {
	if e, rest, ok := strings.Cut(v, ":"); ok {
		epoch, _ = strconv.Atoi(e)
		v = rest
	}
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		return epoch, v[:i], v[i+1:]
	}
	return epoch, v, ""
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// order weighs one character outside a run of digits: "~" before the end of
// the string, the end before letters, letters before everything else.
func order(s string, i int) int {
	if i >= len(s) {
		return 0
	}
	c := s[i]
	switch {
	case isDigit(c):
		return 0
	case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		return int(c)
	case c == '~':
		return -1
	}
	return int(c) + 256
}

// compareParts is dpkg's verrevcmp: runs of other characters compared one
// character at a time, then runs of digits compared as numbers.
func compareParts(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for (i < len(a) && !isDigit(a[i])) || (j < len(b) && !isDigit(b[j])) {
			if ac, bc := order(a, i), order(b, j); ac != bc {
				return sign(ac - bc)
			}
			i++
			j++
		}
		for i < len(a) && a[i] == '0' {
			i++
		}
		for j < len(b) && b[j] == '0' {
			j++
		}
		first := 0
		for i < len(a) && isDigit(a[i]) && j < len(b) && isDigit(b[j]) {
			if first == 0 {
				first = int(a[i]) - int(b[j])
			}
			i++
			j++
		}
		if i < len(a) && isDigit(a[i]) {
			return 1
		}
		if j < len(b) && isDigit(b[j]) {
			return -1
		}
		if first != 0 {
			return sign(first)
		}
	}
	return 0
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}
