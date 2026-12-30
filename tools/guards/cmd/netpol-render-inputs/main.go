// Command netpol-render-inputs holds the data file of the egress-completeness
// guard, scripts/netpol-render-inputs.json, before
// scripts/check-netpol-egress-completeness.py reads it. The script renders each
// chart with its entry: `set` turns the chart's policy templates on, `release`
// names the release its kit slot gives it, `namespace` names the namespace of a
// platform chart whose kit slot is still to come, `why` says why. The script reads the
// file with json.load and .get(...) with a default, so a misspelt chart key or
// a misspelt field falls back to the default values in silence and the guard
// passes with the policies of that chart unjudged (AIP-204).
//
// Each entry is judged, and each of these is a finding that names the entry:
// a key with no <key>/Chart.yaml in the tree (a path that leaves the tree
// names none); a field other than set, release, namespace or why; a set that
// is not a non-empty list of strings; a release or a namespace that is not a
// non-empty string; a namespace for which the platform's network policies hold
// no allow file, or of a chart that has its kit slot; a key,
// or a field of one entry, written twice (the file is read token by token, so
// a duplicate is seen, where json.load keeps the last in silence).
//
// Run from tools/guards: go run ./cmd/netpol-render-inputs [-root <tree>]; it
// needs git when -root is not given. Exit 0 every entry holds, 1 a finding
// (each is named), 2 nothing was judged (the file cannot be read, or is not a
// JSON object of objects).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// inputsFile is the data file, relative to the root of a tree.
const inputsFile = "scripts/netpol-render-inputs.json"

// kitFiles are the slots of the kit, the files the script reads for the
// namespace of a chart.
const kitFiles = "clusters/_template/bootstrap-kit/*.yaml"

func main() {
	root := flag.String("root", "", "the tree to judge (default: the top of the Git work tree)")
	flag.Parse()
	if *root == "" {
		b, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Println("netpol-render-inputs: the top of the Git work tree cannot be read:", err)
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(b))
	}
	lines, code := judge(*root)
	for _, l := range lines {
		fmt.Println("netpol-render-inputs: " + l)
	}
	os.Exit(code)
}

// judge reads the data file of root and returns the lines to print and the
// exit code.
func judge(root string) ([]string, int) {
	b, err := os.ReadFile(filepath.Join(root, inputsFile)) // #nosec G304 -- the guard's own input
	if err != nil {
		return []string{fmt.Sprintf("%s cannot be read: %v", inputsFile, err)}, 2
	}
	entries, err := members(b)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", inputsFile, err)}, 2
	}
	var findings []string
	seen := map[string]bool{}
	for _, e := range entries {
		at := fmt.Sprintf("%s: entry %q", inputsFile, e.key)
		if seen[e.key] {
			findings = append(findings, at+" is written twice; the script would keep the last in silence")
		}
		seen[e.key] = true
		if !chart(root, e.key) {
			findings = append(findings, fmt.Sprintf("%s names no chart: %s/Chart.yaml is not in the tree", at, e.key))
		}
		fields, err := members(e.value)
		if err != nil {
			return []string{fmt.Sprintf("%s: %v", at, err)}, 2
		}
		had := map[string]bool{}
		for _, f := range fields {
			if had[f.key] {
				findings = append(findings, fmt.Sprintf("%s writes the field %q twice; the script would keep the last in silence", at, f.key))
			}
			had[f.key] = true
			if l := field(f); l != "" {
				findings = append(findings, at+" "+l)
			} else if f.key == "namespace" {
				l, err := declared(root, e.key, f)
				if err != nil {
					return []string{fmt.Sprintf("%s: %v", at, err)}, 2
				}
				for _, s := range l {
					findings = append(findings, at+" "+s)
				}
			}
		}
	}
	if len(findings) > 0 {
		return findings, 1
	}
	return []string{fmt.Sprintf("%d entr(ies) of %s name a chart of the tree and hold only a set (a non-empty list of strings), a release (a non-empty string), a namespace (of the platform, for a chart with no kit slot yet) and a why.", len(entries), inputsFile)}, 0
}

// member is one member of a JSON object: its key and its raw value.
type member struct {
	key   string
	value json.RawMessage
}

// members reads b as one JSON object, token by token, and returns its members
// in order, duplicates kept.
func members(b []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("it is not a JSON object")
	}
	var out []member
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("it is not valid JSON: %v", err)
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("the value of %q is not valid JSON: %v", k, err)
		}
		out = append(out, member{key: k, value: v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("it is not valid JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("it holds more than one JSON value")
	}
	return out, nil
}

// chart says whether key names a chart folder of the tree: a path inside the
// tree that holds a Chart.yaml.
func chart(root, key string) bool {
	if key == "" || !filepath.IsLocal(key) {
		return false
	}
	st, err := os.Stat(filepath.Join(root, key, "Chart.yaml"))
	return err == nil && st.Mode().IsRegular()
}

var (
	nameLine  = regexp.MustCompile(`(?m)^name:\s*(\S+)`)
	slotChart = regexp.MustCompile(`(?m)^      chart:\s*(\S+)`)
	nsName    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// declared judges the namespace an entry declares for its chart. The script
// takes a chart without a kit slot for one an Organization installs, and holds
// it to the stricter rule of an Organization's namespace. The field moves a
// platform chart out of that class before its slot is there, so it holds only
// for a namespace the network policies of the platform know, and only until
// the kit holds the slot.
func declared(root, key string, f member) ([]string, error) {
	var ns string
	if err := json.Unmarshal(f.value, &ns); err != nil {
		return nil, err
	}
	var out []string
	allow := "platform/network-policies/chart/templates/allow/" + ns + ".yaml"
	if st, err := os.Stat(filepath.Join(root, allow)); !nsName.MatchString(ns) || err != nil || !st.Mode().IsRegular() {
		out = append(out, fmt.Sprintf("declares the namespace %q, which is no namespace of the platform: %s is not in the tree", ns, allow))
	}
	b, err := os.ReadFile(filepath.Join(root, key, "Chart.yaml")) // #nosec G304 -- a chart of the tree, judged by chart()
	if err != nil {
		return out, nil // the entry names no chart: found already
	}
	m := nameLine.FindSubmatch(b)
	if m == nil {
		return nil, fmt.Errorf("%s/Chart.yaml holds no name", key)
	}
	slots, err := filepath.Glob(filepath.Join(root, kitFiles))
	if err != nil {
		return nil, err
	}
	if len(slots) == 0 {
		return nil, fmt.Errorf("no kit slot was read: %s matches no file", kitFiles)
	}
	for _, p := range slots {
		s, err := os.ReadFile(p) // #nosec G304 -- a kit file of the tree
		if err != nil {
			return nil, err
		}
		for _, c := range slotChart.FindAllSubmatch(s, -1) {
			if bytes.Equal(c[1], m[1]) {
				out = append(out, fmt.Sprintf("declares a namespace, but %s holds the slot of %s: remove the field, the slot names the namespace", filepath.Base(p), m[1]))
			}
		}
	}
	return out, nil
}

// field judges one field of an entry and returns its finding, or "".
func field(f member) string {
	var v any
	if err := json.Unmarshal(f.value, &v); err != nil {
		return fmt.Sprintf("has a field %q that is not valid JSON: %v", f.key, err)
	}
	switch f.key {
	case "set":
		l, ok := v.([]any)
		if !ok || len(l) == 0 {
			return "has a set that is not a non-empty list of strings; the script would render the chart with its default values"
		}
		for i, s := range l {
			if _, ok := s.(string); !ok {
				return fmt.Sprintf("has a set whose item %d is not a string", i)
			}
		}
	case "release", "namespace":
		if s, ok := v.(string); !ok || s == "" {
			return fmt.Sprintf("has a %s that is not a non-empty string", f.key)
		}
	case "why":
	default:
		return fmt.Sprintf("has the field %q, which the script does not read (only set, release, namespace and why)", f.key)
	}
	return ""
}
