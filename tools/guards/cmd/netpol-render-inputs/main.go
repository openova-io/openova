// Command netpol-render-inputs holds the data file of the egress-completeness
// guard, scripts/netpol-render-inputs.json, before
// scripts/check-netpol-egress-completeness.py reads it. The script renders each
// chart with its entry: `set` turns the chart's policy templates on, `release`
// names the release its kit slot gives it, `why` says why. The script reads the
// file with json.load and .get(...) with a default, so a misspelt chart key or
// a misspelt field falls back to the default values in silence and the guard
// passes with the policies of that chart unjudged (AIP-204).
//
// Each entry is judged, and each of these is a finding that names the entry:
// a key with no <key>/Chart.yaml in the tree (a path that leaves the tree
// names none); a field other than set, release or why; a set that is not a
// non-empty list of strings; a release that is not a non-empty string; a key,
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
	"strings"
)

// inputsFile is the data file, relative to the root of a tree.
const inputsFile = "scripts/netpol-render-inputs.json"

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
			}
		}
	}
	if len(findings) > 0 {
		return findings, 1
	}
	return []string{fmt.Sprintf("%d entr(ies) of %s name a chart of the tree and hold only a set (a non-empty list of strings), a release (a non-empty string) and a why.", len(entries), inputsFile)}, 0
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
	case "release":
		if s, ok := v.(string); !ok || s == "" {
			return "has a release that is not a non-empty string"
		}
	case "why":
	default:
		return fmt.Sprintf("has the field %q, which the script does not read (only set, release and why)", f.key)
	}
	return ""
}
