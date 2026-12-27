package main

// The render check, -render <dir>: the same rules on the objects a fresh
// install applies, so a label a template computes is judged too.
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one *.jsonl file a release, one JSON object a line. A policy is judged by
// its structure; every text inside another object (a ConfigMap that carries
// manifests) is judged like a file of the tree. It stops (exit 2) when the
// render cannot be read or holds no network policy.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	labelKey   = regexp.MustCompile(`^((?:any:|k8s:)?)reserved([.:])(` + identities + `)$`)
	policyKind = regexp.MustCompile(`^(CiliumClusterwideNetworkPolicy|CiliumNetworkPolicy|NetworkPolicy)$`)
	selectors  = regexp.MustCompile(`^(endpointSelector|fromEndpoints|toEndpoints|fromRequires|toRequires|podSelector|namespaceSelector)$`)
)

func runRender(dir string, out, errw io.Writer) int {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err == nil && len(files) == 0 {
		err = errors.New("no release render (*.jsonl)")
	}
	if err != nil {
		say(errw, "%s: cannot read the render %s: %v\n", name, dir, err)
		return 2
	}
	sort.Strings(files)
	objects, policies := 0, 0
	var findings []string
	for _, f := range files {
		err := eachObject(f, func(o map[string]any) {
			objects++
			got, n := judgeObject(o)
			policies += n
			for _, g := range got {
				findings = append(findings, fmt.Sprintf("%s in %s", g, filepath.Base(f)))
			}
		})
		if err != nil {
			say(errw, "%s: cannot read the render: %s: %v\n", name, f, err)
			return 2
		}
	}
	if policies == 0 {
		say(errw, "%s: the render %s holds no network policy: nothing was measured\n", name, dir)
		return 2
	}
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	if len(findings) > 0 {
		say(out, "%s: %d findings in the render of the kit (%d objects, %d network policies). %s\n", name, len(findings), objects, policies, remedy)
		return 1
	}
	say(out, "%s: OK, the render of the kit (%d objects, %d network policies) names no reserved identity by a label\n", name, objects, policies)
	return 0
}

func eachObject(file string, do func(map[string]any)) (err error) {
	f, err := os.Open(file) // #nosec G304 -- a file of the render the caller names
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	dec := json.NewDecoder(f)
	for {
		var o map[string]any
		switch err := dec.Decode(&o); {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		do(o)
	}
}

// judgeObject gives the findings of one object and the number of policies it
// holds.
func judgeObject(o map[string]any) ([]string, int) {
	kind, _ := o["kind"].(string)
	meta, _ := o["metadata"].(map[string]any)
	id := fmt.Sprintf("%s %v", kind, meta["name"])
	var found []string
	policies := 0
	if policyKind.MatchString(kind) {
		policies++
		check := func(key, where string) {
			if m := labelKey.FindStringSubmatch(key); m != nil {
				if rule := judge(m[1], m[2], m[3], where, kind == "CiliumClusterwideNetworkPolicy"); rule != "" {
					found = append(found, fmt.Sprintf("%s %s: %s under %s", rule, id, key, where))
				}
			}
		}
		walkSelectors(o["spec"], "", check)
		walkSelectors(o["specs"], "", check)
		sort.Strings(found)
		return found, policies
	}
	if items, ok := o["items"].([]any); ok && strings.HasSuffix(kind, "List") {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				got, n := judgeObject(m)
				found = append(found, got...)
				policies += n
			}
		}
		return found, policies
	}
	walkStrings(o, func(s string) {
		got, n := scan(s, false)
		policies += n
		for _, g := range got {
			found = append(found, fmt.Sprintf("%s %s: a text of the object, its line %d: %s", g.Rule, id, g.Line, g.Text))
		}
	})
	sort.Strings(found)
	return found, policies
}

// walkSelectors calls check for every label key of every selector below v,
// with the key of the selector that holds it.
func walkSelectors(v any, where string, check func(key, where string)) {
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			walkSelectors(x, where, check)
		}
	case map[string]any:
		for k, x := range t {
			switch {
			case selectors.MatchString(k):
				walkSelectors(x, k, check)
			case where != "" && k == "matchLabels":
				labels, _ := x.(map[string]any)
				for l := range labels {
					check(l, where)
				}
			case where != "" && k == "key":
				if s, ok := x.(string); ok {
					check(s, where)
				}
			default:
				walkSelectors(x, where, check)
			}
		}
	}
}

// walkStrings calls do for every string below v that is more than one line.
func walkStrings(v any, do func(string)) {
	switch t := v.(type) {
	case string:
		if strings.Contains(t, "\n") {
			do(t)
		}
	case []any:
		for _, x := range t {
			walkStrings(x, do)
		}
	case map[string]any:
		for _, x := range t {
			walkStrings(x, do)
		}
	}
}
