package releasesync

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	// semverRe is a semantic version; the build after + is read and ignored.
	semverRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)
	// candidateRe is a candidate id, a build no release is ordered against.
	candidateRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)
	// comparatorRe is one comparator of an upgradeFrom range.
	comparatorRe = regexp.MustCompile(`^(>=|<=|>|<|=)?(.+)$`)
	// kubeRe is a Kubernetes version once the build after + (k3s1) is cut off.
	kubeRe = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)$`)
)

// version is a parsed semantic version.
type version struct {
	core [3]string
	pre  []string
}

func parseVersion(s string) (version, error) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return version{}, fmt.Errorf("%q is not a semantic version", s)
	}
	v := version{core: [3]string{m[1], m[2], m[3]}}
	if m[4] != "" {
		v.pre = strings.Split(m[4], ".")
		for _, id := range v.pre {
			if id == "" {
				return version{}, fmt.Errorf("%q is not a semantic version: an identifier of its pre-release is empty", s)
			}
		}
	}
	return v, nil
}

// compare orders v and w by the precedence of semantic versioning.
func (v version) compare(w version) int {
	for i := range v.core {
		if c := compareNumbers(v.core[i], w.core[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.pre) == 0 && len(w.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1
	case len(w.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(w.pre); i++ {
		a, b := v.pre[i], w.pre[i]
		var c int
		switch an, bn := isNumber(a), isNumber(b); {
		case an && bn:
			c = compareNumbers(a, b)
		case an:
			c = -1
		case bn:
			c = 1
		default:
			c = strings.Compare(a, b)
		}
		if c != 0 {
			return c
		}
	}
	return compareInts(len(v.pre), len(w.pre))
}

// compareNumbers orders two strings of digits by value, of any length.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if c := compareInts(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func compareInts(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func isNumber(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// inRange reports whether v meets every space-joined comparator (>=, <=, >, <,
// = or none) of the upgradeFrom range r; a range that does not parse holds nothing.
func inRange(r string, v version) bool {
	for _, p := range strings.Split(r, " ") {
		m := comparatorRe.FindStringSubmatch(p)
		if m == nil {
			return false
		}
		w, err := parseVersion(m[2])
		if err != nil {
			return false
		}
		c := v.compare(w)
		var ok bool
		switch m[1] {
		case ">=":
			ok = c >= 0
		case "<=":
			ok = c <= 0
		case ">":
			ok = c > 0
		case "<":
			ok = c < 0
		default:
			ok = c == 0
		}
		if !ok {
			return false
		}
	}
	return true
}

// kubeVersion reads v1.31.4 or a kubelet's v1.31.4+k3s1 as its three numbers.
func kubeVersion(s string) ([3]string, error) {
	core, _, _ := strings.Cut(s, "+")
	m := kubeRe.FindStringSubmatch(core)
	if m == nil {
		return [3]string{}, fmt.Errorf("%q is not a Kubernetes version v<major>.<minor>.<patch>", s)
	}
	return [3]string{m[1], m[2], m[3]}, nil
}

// compareKube orders two Kubernetes versions by their three numbers.
func compareKube(a, b [3]string) int {
	for i := range a {
		if c := compareNumbers(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}
