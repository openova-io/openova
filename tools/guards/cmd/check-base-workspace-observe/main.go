// Command check-base-workspace-observe holds the rule that the base Workspace of a
// Sovereign only observes in the tree.
//
// The base Workspace (the OpenTofu Workspace labelled
// compose.openova.io/workspace-class: base, named sovereign-base) owns the network, the
// nodes and the load balancers of a Sovereign. Every copy of it in this repository must
// carry managementPolicies exactly [Observe] and no maintenance-window annotation
// (catalyst.openova.io/maintenance-window-until). The base becomes managed only on the
// Sovereign itself, through the maintenance-window route of catalyst-api, which commits
// the wider policies with an end at most 8 hours ahead into the Sovereign's own Git and
// closes the window again; the admission rule of bp-kyverno-policies refuses a managed
// base outside such a window.
//
// The guard reads every YAML file Git tracks under the root. A document is a base
// Workspace when its top-level kind is Workspace, its apiVersion is of an upbound.io
// group, and it carries the base label or the name sovereign-base. A document without
// managementPolicies is a finding (the provider then manages everything), so is any other
// list, a list the guard cannot read as literal text, and the window annotation.
//
// Files under a tests/ or testdata/ folder are fixtures (the admission rule's suite holds
// managed bases on purpose) and are not read. A tree with no base Workspace at all is a
// finding: the guard then reads nothing and would pass blind.
//
// Known limits: the reading is by lines, not a YAML parser. It reads block and flow lists
// of plain or quoted words; a templated value is reported, never guessed.
//
// Usage:
//
//	go run ./cmd/check-base-workspace-observe [--root <repository root>]
//
// Exit 0 when every base Workspace observes, 1 on a finding, 2 on a usage error or a file
// or listing that cannot be read.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	me             = "check-base-workspace-observe: "
	usageText      = "usage: go run ./cmd/check-base-workspace-observe [--root <repository root>]"
	baseLabel      = "compose.openova.io/workspace-class"
	baseName       = "sovereign-base"
	windowNotation = "catalyst.openova.io/maintenance-window-until"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("check-base-workspace-observe", flag.ContinueOnError)
	fl.SetOutput(stderr)
	root := fl.String("root", "", "the repository root (default: git rev-parse --show-toplevel)")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		say(stderr, "%s\n", usageText)
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(stderr, "%sthe repository root cannot be found: %v\n", me, err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	files, err := tracked(*root)
	if err != nil {
		say(stderr, "%sFAIL, %v\n", me, err)
		return 2
	}
	findings, bases, err := Check(*root, files)
	if err != nil {
		say(stderr, "%sFAIL, %v\n", me, err)
		return 2
	}
	for _, f := range findings {
		say(stdout, "%sFAIL, %s\n", me, f)
	}
	if len(findings) > 0 {
		say(stdout, "%s%d findings in %d base Workspaces\n", me, len(findings), bases)
		return 1
	}
	say(stdout, "%sok; %d base Workspaces, each [Observe] with no window\n", me, bases)
	return 0
}

// tracked lists the YAML files Git tracks under root, fixtures left out.
func tracked(root string) ([]string, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached").Output() // #nosec G204 -- fixed arguments but the root the caller names
	if err != nil {
		return nil, fmt.Errorf("git ls-files under %s: %v", root, err)
	}
	var list []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" || fixture(p) {
			continue
		}
		if strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml") {
			list = append(list, p)
		}
	}
	sort.Strings(list)
	return list, nil
}

// fixture says whether a path lies under a tests/ or testdata/ folder.
func fixture(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == "tests" || seg == "testdata" {
			return true
		}
	}
	return false
}

// Check reads the files (paths relative to root) and returns the findings and the number
// of base Workspaces read. A file that cannot be read is an error, never a pass.
func Check(root string, files []string) ([]string, int, error) {
	var findings []string
	bases := 0
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, rel)) // #nosec G304 -- a tracked file of the tree under judgement
		if err != nil {
			return nil, 0, fmt.Errorf("%s cannot be read: %v", rel, err)
		}
		for i, doc := range documents(string(b)) {
			if !isBase(doc) {
				continue
			}
			bases++
			where := fmt.Sprintf("%s (document %d)", rel, i+1)
			findings = append(findings, judge(where, doc)...)
		}
	}
	if bases == 0 {
		findings = append(findings, fmt.Sprintf("no base Workspace (kind Workspace, label %s: base or name %s) in %d YAML files; the guard read nothing", baseLabel, baseName, len(files)))
	}
	return findings, bases, nil
}

// documents splits a YAML file at its document markers.
func documents(text string) [][]string {
	var docs [][]string
	var cur []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t\r")
		if line == "---" || strings.HasPrefix(line, "--- ") {
			docs = append(docs, cur)
			cur = nil
			continue
		}
		cur = append(cur, line)
	}
	return append(docs, cur)
}

// indent is the number of leading spaces of a line.
func indent(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// unquote strips one pair of matching quotes.
func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// value is the text after "key:" on a line, comments left out, or ok false.
func value(line, key string) (string, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, key+":") {
		return "", false
	}
	v := strings.TrimSpace(strings.TrimPrefix(t, key+":"))
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v, true
}

// isBase says whether a document is a base Workspace.
func isBase(doc []string) bool {
	kind, group := false, false
	marked := false
	for _, line := range doc {
		if indent(line) == 0 {
			if v, ok := value(line, "kind"); ok && unquote(v) == "Workspace" {
				kind = true
			}
			if v, ok := value(line, "apiVersion"); ok && strings.Contains(unquote(v), "upbound.io/") {
				group = true
			}
			continue
		}
		if v, ok := value(line, baseLabel); ok && unquote(v) == "base" {
			marked = true
		}
		if v, ok := value(line, "name"); ok && indent(line) == 2 && unquote(v) == baseName {
			marked = true
		}
	}
	return kind && group && marked
}

// judge returns the findings of one base Workspace.
func judge(where string, doc []string) []string {
	var findings []string
	policies, found, literal := managementPolicies(doc)
	switch {
	case !found:
		findings = append(findings, where+": the base Workspace has no managementPolicies, so the provider manages it; it must be exactly [Observe]")
	case !literal:
		findings = append(findings, where+": the managementPolicies of the base Workspace are not a literal list; they must be exactly [Observe]")
	case len(policies) != 1 || policies[0] != "Observe":
		findings = append(findings, fmt.Sprintf("%s: the base Workspace has managementPolicies %v; it must be exactly [Observe] in the tree (a maintenance window opens only on the Sovereign)", where, policies))
	}
	for _, line := range doc {
		if _, ok := value(line, windowNotation); ok {
			findings = append(findings, where+": the base Workspace carries the annotation "+windowNotation+"; a maintenance window is never committed to this tree")
		}
	}
	return findings
}

// managementPolicies reads the list under spec: found says whether the key is there,
// literal whether every entry is a plain or quoted word.
func managementPolicies(doc []string) ([]string, bool, bool) {
	for i, line := range doc {
		v, ok := value(line, "managementPolicies")
		if !ok || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if strings.HasPrefix(v, "[") {
			if !strings.HasSuffix(v, "]") {
				return nil, true, false
			}
			var out []string
			for _, e := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(v, "["), "]"), ",") {
				if w := unquote(e); w != "" {
					out = append(out, w)
				}
			}
			return out, true, words(out)
		}
		if v != "" {
			return nil, true, false
		}
		var out []string
		for _, next := range doc[i+1:] {
			t := strings.TrimSpace(next)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if indent(next) < indent(line) || (indent(next) == indent(line) && !strings.HasPrefix(t, "- ")) {
				break
			}
			if !strings.HasPrefix(t, "- ") {
				return nil, true, false
			}
			e := strings.TrimSpace(strings.TrimPrefix(t, "- "))
			if j := strings.Index(e, " #"); j >= 0 {
				e = e[:j]
			}
			out = append(out, unquote(e))
		}
		return out, true, words(out)
	}
	return nil, false, false
}

// words says whether every entry is a single word of letters.
func words(list []string) bool {
	for _, w := range list {
		if w == "" || strings.Trim(w, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz*") != "" {
			return false
		}
	}
	return true
}
