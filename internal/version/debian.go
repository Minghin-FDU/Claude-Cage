package version

import "strings"

// CompareDebian orders two versions as dpkg --compare-versions does: -1, 0 or
// 1. The environment's tools update decides with dpkg whether a tool needs
// installing, so a check that predicts that decision orders the same way: a
// suffix after the last "-" is a Debian revision, not a prerelease, and "+"
// or "~" compare as dpkg orders them. An epoch that is not a number counts
// as 0, where dpkg would refuse the version.
func CompareDebian(a, b string) int {
	ae, au, ar := debianParts(a)
	be, bu, br := debianParts(b)
	if c := compareDigits(ae, be); c != 0 {
		return c
	}
	if c := debianCompare(au, bu); c != 0 {
		return c
	}
	return debianCompare(ar, br)
}

func debianParts(v string) (epoch, upstream, revision string) {
	upstream = v
	if e, rest, ok := strings.Cut(upstream, ":"); ok {
		epoch, upstream = e, rest
		if strings.Trim(epoch, "0123456789") != "" {
			epoch = ""
		}
	}
	if i := strings.LastIndexByte(upstream, '-'); i >= 0 {
		upstream, revision = upstream[:i], upstream[i+1:]
	}
	return epoch, upstream, revision
}

// debianOrder is dpkg's order(): "~" before the end, the end before letters,
// letters before every other character.
func debianOrder(s string, i int) int {
	if i >= len(s) {
		return 0
	}
	c := s[i]
	switch {
	case c >= '0' && c <= '9':
		return 0
	case c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		return int(c)
	case c == '~':
		return -1
	}
	return int(c) + 256
}

func isDigit(s string, i int) bool { return i < len(s) && s[i] >= '0' && s[i] <= '9' }

// debianCompare is dpkg's verrevcmp(): alternating runs of non-digits, in
// debianOrder, and digits, as numbers.
func debianCompare(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for i < len(a) && !isDigit(a, i) || j < len(b) && !isDigit(b, j) {
			if x, y := debianOrder(a, i), debianOrder(b, j); x != y {
				return sign(x - y)
			}
			i, j = i+1, j+1
		}
		start := i
		for isDigit(a, i) {
			i++
		}
		x := a[start:i]
		start = j
		for isDigit(b, j) {
			j++
		}
		if c := compareDigits(x, b[start:j]); c != 0 {
			return c
		}
	}
	return 0
}

// compareDigits orders two runs of digits as numbers of any length.
func compareDigits(x, y string) int {
	x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
	if len(x) != len(y) {
		return sign(len(x) - len(y))
	}
	return strings.Compare(x, y)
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
