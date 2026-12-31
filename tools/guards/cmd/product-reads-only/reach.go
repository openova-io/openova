package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template/parse"
)

var (
	// The text of a grant object: its kind, or the verbs of a rule.
	grantText = regexp.MustCompile(`\b(?:kind["']?[ \t]*:[ \t]*["']?(?:Cluster)?Role(?:Binding)?\b|verbs["']?[ \t]*:)`)
	// A kind whose name, or the rest of it, comes from what follows the text.
	kindFromBelow = regexp.MustCompile(`\bkind["']?[ \t]*:[ \t]*["']?[A-Za-z]*$`)
	// The name of a grant kind, alone in a string of the template language.
	grantName = regexp.MustCompile(`^(?:Cluster)?Role(?:Binding)?$`)
	// The line between two documents.
	nextDocument = "\n---"
	// The marker a stopped render reports.
	stop = `{{ fail "product-reads-only was here" }}`
)

// place is a point of a template that a render must pass: the text of a grant,
// or the start of a branch inside one.
type place struct {
	file   string
	offset int
	what   string
}

// unreached returns the places of the chart that no value set renders. It asks
// Helm itself: each place in turn gets a call that stops the render there, in a
// copy of the chart, and the place is reached when a value set stops at it.
// Named templates are read too, so a grant is found wherever it is written.
func unreached(dir string, sets []string) ([]string, error) {
	tmp, err := os.MkdirTemp("", "product-reads-only")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := copyChart(tmp, dir); err != nil {
		return nil, err
	}
	var missed []string
	err = filepath.WalkDir(filepath.Join(tmp, "templates"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "NOTES.txt" {
			return err
		}
		b, err := os.ReadFile(p) // #nosec G304 G122 -- a template of a held chart, in this run's own copy
		if err != nil {
			return err
		}
		src := string(b)
		rel, err := filepath.Rel(tmp, p)
		if err != nil {
			return err
		}
		places, err := placesOf(filepath.ToSlash(rel), src)
		if err != nil {
			return err
		}
		for _, at := range places {
			if err := os.WriteFile(p, []byte(src[:at.offset]+stop+src[at.offset:]), 0o600); err != nil { // #nosec G703 G122 -- as above
				return err
			}
			if !slices.ContainsFunc(sets, func(set string) bool {
				_, err := helmTemplate(tmp, set)
				return err != nil && strings.Contains(err.Error(), "product-reads-only was here")
			}) {
				missed = append(missed, fmt.Sprintf("%s line %d (%s)", at.file, 1+strings.Count(src[:at.offset], "\n"), at.what))
			}
		}
		return os.WriteFile(p, b, 0o600) // #nosec G703 G122 -- as above
	})
	return missed, err
}

// copyChart copies a chart folder.
func copyChart(to, from string) error {
	return filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		}
		b, err := os.ReadFile(p) // #nosec G304 G122 -- a file of a held chart
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), b, 0o600) // #nosec G703 G122 -- into this run's own folder
	})
}

// placesOf returns the places of one template file, in its order.
func placesOf(file, src string) ([]place, error) {
	tree := parse.New(file)
	tree.Mode = parse.SkipFuncCheck
	set := map[string]*parse.Tree{}
	if _, err := tree.Parse(src, "", "", set); err != nil {
		return nil, err
	}
	var found []place
	for _, t := range set {
		if t.Root == nil {
			continue
		}
		grants, branches := walk(src, t.Root)
		found = append(found, grants...)
		for _, b := range branches {
			// In the document of a grant, and in the same named template.
			if slices.ContainsFunc(grants, func(g place) bool {
				lo, hi := min(g.offset, b.offset), max(g.offset, b.offset)
				return !strings.Contains(src[lo:hi], nextDocument)
			}) {
				found = append(found, b)
			}
		}
	}
	for i := range found {
		found[i].file = file
	}
	slices.SortFunc(found, func(a, b place) int { return cmp.Compare(a.offset, b.offset) })
	return slices.CompactFunc(found, func(a, b place) bool { return a.offset == b.offset }), nil
}

// walk returns the text of grants in a list of nodes and the start of every
// branch in it.
func walk(src string, list *parse.ListNode) (grants, branches []place) {
	if list == nil {
		return nil, nil
	}
	for i, n := range list.Nodes {
		if text, ok := n.(*parse.TextNode); ok {
			t := string(text.Text)
			for _, m := range grantText.FindAllStringIndex(t, -1) {
				grants = append(grants, place{offset: int(text.Pos) + m[0], what: t[m[0]:m[1]]})
			}
			if m := kindFromBelow.FindStringIndex(t); m != nil && i+1 < len(list.Nodes) {
				grants = append(grants, place{offset: int(text.Pos) + m[0], what: "a kind the template computes"})
			}
			continue
		}
		start := startOf(src, n)
		var pipe *parse.PipeNode
		var inner []*parse.ListNode
		switch b := n.(type) {
		case *parse.ActionNode:
			pipe = b.Pipe
		case *parse.TemplateNode:
			pipe = b.Pipe
		case *parse.IfNode:
			pipe, inner = b.Pipe, []*parse.ListNode{b.List, b.ElseList}
		case *parse.WithNode:
			pipe, inner = b.Pipe, []*parse.ListNode{b.List, b.ElseList}
		case *parse.RangeNode:
			pipe, inner = b.Pipe, []*parse.ListNode{b.List, b.ElseList}
		}
		if pipe != nil && writesGrant(pipe) {
			grants = append(grants, place{offset: start, what: "a grant in the template language"})
		}
		for _, l := range inner {
			if l == nil || len(l.Nodes) == 0 {
				continue
			}
			// "else if" is a branch of its own: its list is walked below.
			if at := startOf(src, l.Nodes[0]); !strings.HasPrefix(strings.TrimLeft(src[at:], "{- \t\r\n"), "else") {
				branches = append(branches, place{offset: at, what: "a branch inside a grant"})
			}
			g, b := walk(src, l)
			grants, branches = append(grants, g...), append(branches, b...)
		}
	}
	return grants, branches
}

// startOf is the offset where a node begins in the source.
func startOf(src string, n parse.Node) int {
	at := int(n.Position())
	if _, ok := n.(*parse.TextNode); ok {
		return at
	}
	return max(0, strings.LastIndex(src[:at], "{{"))
}

// writesGrant reports whether a pipeline holds the name of a grant kind, or the
// text of a grant, as a string.
func writesGrant(n parse.Node) bool {
	switch v := n.(type) {
	case *parse.PipeNode:
		return slices.ContainsFunc(v.Cmds, func(c *parse.CommandNode) bool {
			return slices.ContainsFunc(c.Args, writesGrant)
		})
	case *parse.StringNode:
		return grantName.MatchString(v.Text) || grantText.MatchString(v.Text)
	}
	return false
}
