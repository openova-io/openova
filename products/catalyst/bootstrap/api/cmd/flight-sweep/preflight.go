// preflight.go: the two outputs made of a report, the pre-flight value that
// gate check FND-G13 reads and the judgement of the headroom.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// kind is one kind of a report. Used is a pointer, so that a report read back
// tells a missing count from 0.
type kind struct {
	providers.LeftoverKind
	Used *int `json:"used"`
}

// readReport reads a report that the program printed, and refuses one whose
// numbers cannot be judged: every kind has its list of leftovers, and the count
// of a cloud is the number of its leftovers.
func readReport(path string) (*report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rep report
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, fmt.Errorf("%s is not a report: %v", path, err)
	}
	if len(rep.Clouds) == 0 || rep.DNS == nil || rep.DNS.Leftovers == nil {
		return nil, fmt.Errorf("%s has no cloud or no dns_records", path)
	}
	for _, c := range rep.Clouds {
		if c.Provider == "" || len(c.Kinds) == 0 || c.LeftoverCount == nil {
			return nil, fmt.Errorf("%s: a cloud has no provider, no kinds or no leftoverCount", path)
		}
		left := 0
		for _, k := range c.Kinds {
			if k.Kind == "" || k.Leftovers == nil {
				return nil, fmt.Errorf("%s: %s: a kind has no name or no list of leftovers", path, c.Provider)
			}
			left += len(k.Leftovers)
		}
		if left != *c.LeftoverCount {
			return nil, fmt.Errorf("%s: %s: leftoverCount is %d, the kinds list %d", path, c.Provider, *c.LeftoverCount, left)
		}
	}
	return &rep, nil
}

// allowedInLog are the checks of the pre-flight script that print the allowed
// number of a kind ("<used>/<allowed>") when they pass.
var allowedInLog = map[string]*regexp.Regexp{
	"networks": regexp.MustCompile(`✅ 3c\. [^0-9]*[0-9]+/([0-9]+)`),
	"volumes":  regexp.MustCompile(`✅ 3d\. [^0-9]*[0-9]+/([0-9]+)`),
	"buckets":  regexp.MustCompile(`✅ 3e\. [^0-9]*[0-9]+/([0-9]+)`),
}

// value prints "<time>;<kind>=<used>/<allowed>/<left>,..." for one cloud and
// "<time>;<provider>/<kind>=<used>/<allowed>/<left>,..." for more. The entry
// dns_records names no cloud in either form. "-" stands for a number that was
// not measured. The log is of the first cloud: the pre-flight script measures
// that one alone. Every other allowed number is the limit the lister read.
func value(path, logPath, at string, stdout io.Writer, fail func(int, string, ...any) int) int {
	rep, err := readReport(path)
	if err != nil {
		return fail(3, "not measured: %v", err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		return fail(2, "%v", err)
	}
	fromLog := map[string]string{}
	for lines := bufio.NewScanner(bytes.NewReader(log)); lines.Scan(); {
		for name, re := range allowedInLog {
			if m := re.FindStringSubmatch(lines.Text()); m != nil && fromLog[name] == "" {
				fromLog[name] = m[1]
			}
		}
	}
	number := func(n *int) string {
		if n == nil {
			return "-"
		}
		return strconv.Itoa(*n)
	}
	var entries []string
	for i, c := range rep.Clouds {
		for _, k := range c.Kinds {
			name, allowed := k.Kind, number(k.Limit)
			if i == 0 && fromLog[k.Kind] != "" {
				allowed = fromLog[k.Kind]
			}
			if len(rep.Clouds) > 1 {
				name = c.Provider + "/" + name
			}
			entries = append(entries, fmt.Sprintf("%s=%s/%s/%d", name, number(k.Used), allowed, len(k.Leftovers)))
		}
	}
	entries = append(entries, fmt.Sprintf("dns_records=-/-/%d", len(rep.DNS.Leftovers)))
	_, _ = fmt.Fprintf(stdout, "%s;%s\n", at, strings.Join(entries, ","))
	return 0
}

// bound is the most of one kind that may remain after the wipe.
type bound struct {
	kind string
	max  int
	why  string
}

// headroom judges, cloud by cloud, whether the counts that remain once the
// listed leftovers are gone leave the next install its room. The numbers of the
// environment, those of the pre-flight script, belong to the first cloud. In
// another cloud a kind with a limit must stay under that limit. Exit codes: 0
// there is room; 1 a cloud has none; 3 not measured.
func headroom(path string, stdout io.Writer, fail func(int, string, ...any) int) int {
	rep, err := readReport(path)
	if err != nil {
		return fail(3, "HEADROOM NOT MEASURED: %v", err)
	}
	own, err := environmentBounds()
	if err != nil {
		return fail(3, "HEADROOM NOT MEASURED: %v", err)
	}
	code := 0
	for i, c := range rep.Clouds {
		label, bounds := "", own
		if len(rep.Clouds) > 1 {
			label = c.Provider + "/"
		}
		if i > 0 {
			bounds = limitBounds(c)
			if len(bounds) == 0 {
				return fail(3, "HEADROOM NOT MEASURED: the report %s names no limit of %s", path, c.Provider)
			}
		}
		for _, b := range bounds {
			var found []kind
			for _, k := range c.Kinds {
				if k.Kind == b.kind {
					found = append(found, k)
				}
			}
			if len(found) != 1 || found[0].Used == nil {
				return fail(3, "HEADROOM NOT MEASURED: the report %s names no one kind %s%s with its count", path, label, b.kind)
			}
			after := *found[0].Used - len(found[0].Leftovers)
			if after > b.max {
				_, _ = fmt.Fprintf(stdout, "HEADROOM %s%s: %d after the wipe, more than %d (%s): the next install would find no room\n", label, b.kind, after, b.max, b.why)
				code = 1
				continue
			}
			_, _ = fmt.Fprintf(stdout, "headroom %s%s: %d after the wipe, at most %d (%s)\n", label, b.kind, after, b.max, b.why)
		}
	}
	return code
}

// limitBounds are the kinds of a cloud whose limit the lister read.
func limitBounds(c cloudReport) []bound {
	var bounds []bound
	for _, k := range c.Kinds {
		if k.Limit != nil {
			bounds = append(bounds, bound{k.Kind, *k.Limit - 1, fmt.Sprintf("one free of the %d the account may hold", *k.Limit)})
		}
	}
	return bounds
}

// environmentBounds are the numbers of the pre-flight script's check 3, read
// from the same variables with the same defaults.
func environmentBounds() ([]bound, error) {
	n := map[string]int{
		"PREFLIGHT_VPC_QUOTA": 5, "PREFLIGHT_EVS_QUOTA": 400, "PREFLIGHT_EVS_HEADROOM": 120,
		"PREFLIGHT_OBS_QUOTA": 100, "PREFLIGHT_OBS_HEADROOM": 3,
	}
	for name := range n {
		if v := os.Getenv(name); v != "" {
			i, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("%s is not a number", name)
			}
			n[name] = i
		}
	}
	kept := map[string]bool{}
	for _, a := range strings.Split(os.Getenv("PREFLIGHT_KEEP_EIPS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			kept[a] = true
		}
	}
	why := "3f, only the bastion's address"
	if len(kept) > 0 {
		why += " and the kept ones"
	}
	return []bound{
		{"networks", n["PREFLIGHT_VPC_QUOTA"] - 2, "3c, two networks free"},
		{"volumes", n["PREFLIGHT_EVS_QUOTA"] - n["PREFLIGHT_EVS_HEADROOM"], "3d, the volume headroom free"},
		{"buckets", n["PREFLIGHT_OBS_QUOTA"] - n["PREFLIGHT_OBS_HEADROOM"], "3e, the bucket headroom free"},
		{"addresses", 1 + len(kept), why},
	}, nil
}
