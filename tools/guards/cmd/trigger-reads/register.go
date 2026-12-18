package main

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// The register (reads.yaml) has four lists, each entry a map of one-line
// values (a value may go on over more-indented lines):
//
//	runs:      workflow, scripts (a glob), reason, matrix (optional: chart)
//	reads:     workflow, path, by, reason
//	accepted:  workflow, path (a path or a filter pattern), reason
//	ignore:    path (a filter pattern), reason, workflow (optional: only
//	           that workflow's reads; such an entry that clears no read is stale)
var fields = map[string][]string{
	"runs":     {"workflow", "scripts", "reason"},
	"reads":    {"workflow", "path", "by", "reason"},
	"accepted": {"workflow", "path", "reason"},
	"ignore":   {"path", "reason"},
}

type entry struct {
	at   int
	f    map[string]string
	used bool
}

type register struct {
	sections map[string][]*entry
	accepted int
}

func parseRegister(src string) (*register, error) {
	reg := &register{sections: map[string][]*entry{}}
	section := ""
	var cur *entry
	lastKey, keyIndent := "", 0
	for _, l := range numbered(src) {
		text := stripComment(l.text)
		switch {
		case l.indent == 0:
			name, rest, ok := strings.Cut(text, ":")
			if !ok || strings.TrimSpace(rest) != "" {
				return nil, fmt.Errorf("line %d: a list name and a colon expected", l.n)
			}
			if _, known := fields[name]; !known {
				return nil, fmt.Errorf("line %d: unknown list %q (runs, reads, accepted, ignore)", l.n, name)
			}
			section, cur = name, nil
		case section == "":
			return nil, fmt.Errorf("line %d: an entry outside a list", l.n)
		case strings.HasPrefix(text, "- "):
			cur = &entry{at: l.n, f: map[string]string{}}
			reg.sections[section] = append(reg.sections[section], cur)
			k, v, ok := strings.Cut(strings.TrimPrefix(text, "- "), ":")
			if !ok {
				return nil, fmt.Errorf("line %d: key: value expected", l.n)
			}
			lastKey, keyIndent = strings.TrimSpace(k), l.indent+2
			cur.f[lastKey] = unquote(v)
		case cur == nil:
			return nil, fmt.Errorf("line %d: a value outside an entry", l.n)
		case l.indent > keyIndent:
			cur.f[lastKey] = strings.TrimSpace(cur.f[lastKey] + " " + unquote(text))
		default:
			k, v, ok := strings.Cut(text, ":")
			if !ok {
				return nil, fmt.Errorf("line %d: key: value expected", l.n)
			}
			lastKey, keyIndent = strings.TrimSpace(k), l.indent
			cur.f[lastKey] = unquote(v)
		}
	}
	return reg, nil
}

// check fails an entry without a field it needs (a reason above all), and an
// entry that names a workflow, a path or a script that is not in the tree.
func (reg *register) check(r *report, t *tree, file string) {
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, section := range names {
		for _, e := range reg.sections[section] {
			at := fmt.Sprintf("%s:%d", file, e.at)
			for _, k := range fields[section] {
				if strings.TrimSpace(e.f[k]) == "" {
					r.fail("register", at, "a %s entry needs %s: (every entry says why)", section, k)
				}
			}
			if wf := e.f["workflow"]; wf != "" {
				if ok, dir := t.stat(wf); !ok || dir {
					r.fail("stale", at, "workflow %s is not in the tree", wf)
				}
			}
			switch section {
			case "reads":
				if p := e.f["path"]; p != "" {
					if ok, _ := t.stat(path.Clean(p)); !ok {
						r.fail("stale", at, "%s is not in the tree", p)
					}
				}
			case "runs":
				if g := e.f["scripts"]; g != "" {
					if got, _ := fs.Glob(t.fsys, g); len(got) == 0 {
						r.fail("stale", at, "no script matches %s", g)
					}
				}
				if m := e.f["matrix"]; m != "" && m != "chart" {
					r.fail("register", at, "matrix: %s is not known (only chart)", m)
				}
			case "ignore", "accepted":
				if p := e.f["path"]; p != "" {
					lead := p
					if i := strings.Index(p, "*"); i >= 0 {
						lead = path.Dir(p[:i] + "x")
					}
					if ok, _ := t.stat(strings.TrimSuffix(lead, "/")); !ok && lead != "." {
						r.fail("stale", at, "%s names nothing in the tree", p)
					}
				}
			}
		}
	}
}

// ignored says whether a read of a workflow is no read that matters: an
// ignore entry without a workflow holds for every workflow, one with a
// workflow only for that workflow's reads (and is marked used).
func (reg *register) ignored(wf, p string) bool {
	for _, e := range reg.sections["ignore"] {
		if w := e.f["workflow"]; w != "" && w != wf {
			continue
		}
		if g := e.f["path"]; g != "" && (match(g, p) || match(g, p+"/")) {
			e.used = true
			return true
		}
	}
	return false
}

// accept returns the accepted entry for a read of a workflow and marks it used.
func (reg *register) accept(wf, p string) *entry {
	for _, e := range reg.sections["accepted"] {
		if e.f["workflow"] != wf || strings.TrimSpace(e.f["reason"]) == "" {
			continue
		}
		if g := e.f["path"]; g != "" && (g == p || match(g, p)) {
			e.used = true
			reg.accepted++
			return e
		}
	}
	return nil
}
