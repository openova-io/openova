package main

import (
	"bytes"
	"strings"
	"testing"
)

const (
	measuredAt = "2026-11-28T10:00:00Z"
	// passedChecks is what the pre-flight script prints: 3c and 3d passed, 3e did not.
	passedChecks = "  ✅ 3c. network headroom: 2/5 used (>=2 free)\n" +
		"  ✅ 3d. volume headroom: 38/400 volumes used (>=100 free)\n" +
		"  ❌ 3e. bucket headroom insufficient: used=99/100\n"
	noNames = `,"dns_records":{"kind":"dns_records","asked":3,"leftovers":[]}}`
)

// first is the report of the cloud whose numbers the environment holds.
const first = `{"provider":"a","leftoverCount":1,"kinds":[{"kind":"servers","used":1,"leftovers":[]},` +
	`{"kind":"networks","used":2,"leftovers":["n1"]},{"kind":"volumes","used":38,"leftovers":[]},` +
	`{"kind":"buckets","used":7,"leftovers":[]},{"kind":"addresses","used":1,"leftovers":[]}]}`

// second is the report of a cloud that states its own limits.
const second = `{"provider":"b","leftoverCount":0,"kinds":[{"kind":"servers","used":3,"leftovers":[]},` +
	`{"kind":"networks","used":4,"limit":5,"leftovers":[]},{"kind":"volumes","used":900,"leftovers":[]},{"kind":"addresses","used":2,"limit":5,"leftovers":[]}]}`

func runOn(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb, nil, noDNS)
	return code, out.String(), errb.String()
}

func TestPreflightValuePerCloud(t *testing.T) {
	cases := []struct {
		name, report string
		want         int
		out          string
	}{
		{"one cloud", `{"clouds":[` + first + `]` + noNames, 0,
			measuredAt + ";servers=1/-/0,networks=2/5/1,volumes=38/400/0,buckets=7/-/0,addresses=1/-/0,dns_records=-/-/0\n"},
		{"two clouds: the log is of the first, the second states its limits", `{"clouds":[` + first + `,` + second + `]` + noNames, 0,
			measuredAt + ";a/servers=1/-/0,a/networks=2/5/1,a/volumes=38/400/0,a/buckets=7/-/0,a/addresses=1/-/0," +
				"b/servers=3/-/0,b/networks=4/5/0,b/volumes=900/-/0,b/addresses=2/5/0,dns_records=-/-/0\n"},
		{"a count that is missing", `{"clouds":[{"provider":"a","leftoverCount":0,"kinds":[{"kind":"servers","leftovers":[]}]}]` + noNames, 0,
			measuredAt + ";servers=-/-/0,dns_records=-/-/0\n"},
		{"not a report", `{}`, 3, ""},
		{"leftovers that are no list", `{"clouds":[{"provider":"a","leftoverCount":0,"kinds":[{"kind":"servers","used":1,"leftovers":null}]}]` + noNames, 3, ""},
	}
	log := doc(t, passedChecks)
	for _, c := range cases {
		if code, out, errs := runOn("-value", doc(t, c.report), "-log", log, "-at", measuredAt); code != c.want || out != c.out {
			t.Errorf("%s: exit %d, want %d\n got %q\nwant %q\n%s", c.name, code, c.want, out, c.out, errs)
		}
	}
	if code, _, _ := runOn("-value", doc(t, `{}`)); code != 2 {
		t.Errorf("a value without its log and time: exit %d, want 2", code)
	}
}

func TestHeadroomPerCloud(t *testing.T) {
	one := `{"clouds":[` + first + `]` + noNames
	two := `{"clouds":[` + first + `,` + second + `]` + noNames
	change := func(s, from, to string) string {
		if !strings.Contains(s, from) {
			t.Fatalf("the report has no %s", from)
		}
		return strings.Replace(s, from, to, 1)
	}
	more := change(one, `"addresses","used":1`, `"addresses","used":4`)
	cases := []struct {
		name, report string
		env          map[string]string
		want         int
		say          string
	}{
		{"room in one cloud", one, nil, 0, "headroom networks: 1 after the wipe, at most 3 "},
		{"addresses beyond the bastion's", more, nil, 1, "HEADROOM addresses: 4 after the wipe, more than 1 "},
		{"the kept addresses count", more, map[string]string{"PREFLIGHT_KEEP_EIPS": "198.51.100.1, 198.51.100.2,198.51.100.3,"}, 0, "at most 4 "},
		{"a kept address named twice counts once", more, map[string]string{"PREFLIGHT_KEEP_EIPS": "198.51.100.1,198.51.100.2,198.51.100.1"}, 1, "more than 3 "},
		{"a smaller volume quota", one, map[string]string{"PREFLIGHT_EVS_QUOTA": "130"}, 1, "HEADROOM volumes: 38 after the wipe, more than 10 "},
		{"a quota that is no number", one, map[string]string{"PREFLIGHT_EVS_QUOTA": "many"}, 3, "PREFLIGHT_EVS_QUOTA is not a number"},
		{"a kind that is missing", change(one, `"addresses"`, `"others"`), nil, 3, "names no one kind addresses"},
		{"a kind named twice", change(one, `"servers"`, `"volumes"`), nil, 3, "names no one kind volumes"},
		{"a kind without its count", change(one, `"volumes","used":38`, `"volumes"`), nil, 3, "names no one kind volumes"},
		{"a count that is not the number of the leftovers", change(one, `"leftoverCount":1`, `"leftoverCount":2`), nil, 3, "leftoverCount is 2, the kinds list 1"},
		{"a count of null", change(one, `"leftoverCount":1`, `"leftoverCount":null`), nil, 3, "no leftoverCount"},
		{"room in two clouds", two, nil, 0, "headroom b/networks: 4 after the wipe, at most 4 "},
		{"the environment's numbers are not of the second cloud", two, map[string]string{"PREFLIGHT_VPC_QUOTA": "3"}, 0, "headroom b/networks: 4 after the wipe, at most 4 "},
		{"the second cloud is full", change(two, `"used":4,"limit":5`, `"used":5,"limit":5`), nil, 1, "HEADROOM b/networks: 5 after the wipe, more than 4 "},
		{"the second cloud frees what the wipe takes", change(change(two, `"used":4,"limit":5,"leftovers":[]`, `"used":5,"limit":5,"leftovers":["n"]`), `"provider":"b","leftoverCount":0`, `"provider":"b","leftoverCount":1`), nil, 0, "headroom b/networks: 4 "},
		{"the second cloud states no limit", strings.ReplaceAll(two, `,"limit":5`, ``), nil, 3, "names no limit of b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"PREFLIGHT_VPC_QUOTA", "PREFLIGHT_EVS_QUOTA", "PREFLIGHT_EVS_HEADROOM", "PREFLIGHT_OBS_QUOTA", "PREFLIGHT_OBS_HEADROOM", "PREFLIGHT_KEEP_EIPS"} {
				t.Setenv(k, c.env[k])
			}
			if code, out, errs := runOn("-headroom", doc(t, c.report)); code != c.want || !strings.Contains(out+errs, c.say) {
				t.Errorf("exit %d, want %d and %q\n%s%s", code, c.want, c.say, out, errs)
			}
		})
	}
}
