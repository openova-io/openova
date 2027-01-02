package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// readersFile holds the list of the readers of an Organization's Secrets,
// between the two marks; organizationTree is the package whose templates are the
// objects the organization controller writes for each Organization.
const (
	readersFile      = "docs/SECURITY.md"
	readersBegin     = "<!-- secret-readers:begin -->"
	readersEnd       = "<!-- secret-readers:end -->"
	templateDir      = "clusters/_template"
	organizationTree = "core/controllers/organization/internal/gitops"
)

// An Application's chart is rendered under these two names, and the list shows
// them as <slug> and <application>.
const (
	anOrganization = "an-organization"
	anApplication  = "an-application"
)

var placeholders = strings.NewReplacer(anOrganization, "<slug>", anApplication, "<application>")

// organizationValues are the values without which a chart that the kit installs
// for the whole installation does not render an Organization's part.
var organizationValues = map[string]obj{"bp-kagent": {"cluster": false}}

// readerLine is one line of the list: who, which Secrets ("" = all), and the
// verbs of get, list and watch.
type readerLine struct{ reader, names, verbs string }

// readReaders reads the list of a tree.
func readReaders(root string) ([]readerLine, error) {
	b, err := os.ReadFile(filepath.Join(root, readersFile)) // #nosec G304 -- a document of the tree
	if err != nil {
		return nil, err
	}
	_, rest, ok := strings.Cut(string(b), readersBegin)
	table, _, closed := strings.Cut(rest, readersEnd)
	if !ok || !closed {
		return nil, fmt.Errorf("%s has no list between %s and %s", readersFile, readersBegin, readersEnd)
	}
	var out []readerLine
	seen := map[readerLine]bool{}
	for i, l := range strings.Split(strings.TrimSpace(table), "\n") {
		if i < 2 { // the head and the rule below it
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(l), "|"), "|")
		if len(cells) != 4 {
			return nil, fmt.Errorf("%s: the line %q has %d cells, want reader, Secrets, verbs and purpose", readersFile, l, len(cells))
		}
		for j := range cells {
			cells[j] = strings.TrimSpace(strings.ReplaceAll(cells[j], "`", ""))
		}
		line := readerLine{reader: cells[0], names: cells[1], verbs: cells[2]}
		switch line.names {
		case "all":
			line.names = ""
		case "":
			return nil, fmt.Errorf("%s: the line of %s names no Secret", readersFile, line.reader)
		}
		key := readerLine{reader: line.reader, names: line.names}
		if line.verbs != verbList(strings.Fields(line.verbs)) || line.verbs == "" || cells[3] == "" || seen[key] {
			return nil, fmt.Errorf("%s: the line of %s is a second one, has no purpose or does not name its verbs as \"get list watch\"", readersFile, line.reader)
		}
		seen[key] = true
		out = append(out, line)
	}
	return out, nil
}

// verbList keeps get, list and watch, in this order.
func verbList(verbs []string) string {
	var out []string
	for _, v := range read {
		if contains(verbs, v) {
			out = append(out, v)
		}
	}
	return strings.Join(out, " ")
}

// checkReaders compares the rights to read a Secret in an Organization's
// namespace with the list: every right has its line with the same Secrets and
// verbs. whole says that sources hold everything the tree can install; then
// every line has its right as well. It returns the number of readers.
func checkReaders(sources []release, lines []readerLine, whole bool) (findings []string, readers int) {
	type origin struct{ verbs, from []string }
	found := map[readerLine]*origin{}
	add := func(reader, names, verbs, from string) {
		k := readerLine{reader: placeholders.Replace(reader), names: placeholders.Replace(names)}
		if found[k] == nil {
			found[k] = &origin{}
		}
		found[k].verbs = append(found[k].verbs, strings.Fields(verbs)...)
		if !contains(found[k].from, from) {
			found[k].from = append(found[k].from, from)
		}
	}
	for _, r := range secretRights(sources) {
		if r.scope == everyNamespace || placeholders.Replace(r.scope) == "<slug>" {
			add(r.subject, r.names, r.verbs, r.binding+", "+r.where)
		}
	}
	for _, r := range unboundRoles(sources) {
		add(r.subject, r.names, r.verbs, r.where)
	}
	listed := map[readerLine]string{}
	for _, l := range lines {
		listed[readerLine{reader: l.reader, names: l.names}] = l.verbs
	}
	show := func(k readerLine) string {
		if k.names == "" {
			return "every Secret"
		}
		return "the Secrets " + k.names
	}
	who := map[string]bool{}
	for k, o := range found {
		who[k.reader] = true
		verbs := verbList(o.verbs)
		line, ok := listed[k]
		more := false
		for _, v := range strings.Fields(verbs) {
			more = more || !contains(strings.Fields(line), v)
		}
		sort.Strings(o.from)
		switch {
		case !ok:
			findings = append(findings, fmt.Sprintf("kit-policies: SECRET READER %s may %s %s of an Organization's namespace, and the list in %s has no such line: give the right by name in the one namespace, or write the line; from %s",
				k.reader, verbs, show(k), readersFile, strings.Join(o.from, "; ")))
		case more || whole && line != verbs:
			findings = append(findings, fmt.Sprintf("kit-policies: SECRET READER %s may %s %s of an Organization's namespace, and its line in %s says %s; from %s",
				k.reader, verbs, show(k), readersFile, line, strings.Join(o.from, "; ")))
		}
	}
	for k := range listed {
		if whole && found[k] == nil {
			findings = append(findings, fmt.Sprintf("kit-policies: SECRET READER LINE %s, %s: nothing in the tree gives this right; delete the line from %s", k.reader, show(k), readersFile))
		}
	}
	sort.Strings(findings)
	return findings, len(who)
}

// unboundRoles are the ClusterRoles that read Secrets and that no binding of
// the sources names: people get them, and the service that writes their
// bindings runs on the installation.
func unboundRoles(sources []release) []secretRight {
	every, bound := map[string]obj{}, map[string]bool{}
	for _, r := range sources {
		own := map[string]obj{}
		rolesOf(r, own, map[string]obj{})
		maps.Copy(every, own)
		for _, o := range r.objects {
			name := str(dig(o, "roleRef", "name"))
			if str(dig(o, "roleRef", "kind")) != "ClusterRole" {
				continue
			}
			if own[name] != nil {
				name = r.file + "|" + name
			}
			bound[name] = true
		}
	}
	var out []secretRight
	for _, r := range sources {
		roles, own := maps.Clone(every), map[string]obj{}
		rolesOf(r, own, map[string]obj{})
		maps.Copy(roles, own)
		for name := range own {
			if bound[name] || bound[r.file+"|"+name] {
				continue
			}
			for _, g := range clusterRoleGrants(name, roles, map[string]bool{}) {
				out = append(out, secretRight{subject: "role " + name, scope: everyNamespace, names: g[0], verbs: g[1], where: r.file})
			}
		}
	}
	return out
}

var rbacKind = regexp.MustCompile(`(?m)^kind: (Cluster)?Role(Binding)?\s*$`)

// templateRights reads the Roles and bindings that Flux applies from
// clusters/_template beside the releases, each file as it is written.
func (e *env) templateRights() ([]release, error) {
	var out []release
	dir := filepath.Join(e.root, templateDir)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".yaml" {
			return nil
		}
		b, err := os.ReadFile(path) // #nosec G304,G122 -- a file of the tree
		if err != nil || !rbacKind.Match(b) {
			return err
		}
		name, _ := filepath.Rel(e.root, path)
		objects, err := e.objects(b)
		if err != nil {
			return fmt.Errorf("%s: %v", name, err)
		}
		out = append(out, release{file: name, objects: objects})
		return nil
	})
	return out, err
}

var (
	slugField  = regexp.MustCompile(`\{\{-?\s*\.Slug\s*-?\}\}`)
	otherField = regexp.MustCompile(`\{\{[^}]*\}\}`)
	// The account of the organization controller, as its chart names it
	// (gitops.DefaultControllerServiceAccount and DefaultControllerNamespace).
	ownAccount = strings.NewReplacer("{{ .ControllerServiceAccount }}", "catalyst-organization-controller", "{{ .ControllerNamespace }}", "catalyst-system")
)

// organizationRights reads the Roles and bindings among the templates of the
// organization controller, for an Organization <slug>. A field other than the
// slug and the controller's own account reads as <field>.
func (e *env) organizationRights() ([]release, error) {
	files, err := filepath.Glob(filepath.Join(e.root, organizationTree, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []release
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		var docs [][]byte
		ast.Inspect(tree, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil || !rbacKind.MatchString(text) {
				return true
			}
			text = otherField.ReplaceAllString(slugField.ReplaceAllString(ownAccount.Replace(text), "<slug>"), "<field>")
			for _, doc := range strings.Split(text, "\n---") {
				if rbacKind.MatchString(doc) {
					docs = append(docs, []byte(strings.TrimPrefix(doc, "---")))
				}
			}
			return true
		})
		if len(docs) == 0 {
			continue
		}
		name, _ := filepath.Rel(e.root, path)
		objects, err := e.objects(bytes.Join(docs, []byte("\n---\n")))
		if err != nil {
			return nil, fmt.Errorf("the Roles of %s: %v", name, err)
		}
		out = append(out, release{file: name, objects: objects})
	}
	return out, nil
}

var libraryChart = regexp.MustCompile(`(?m)^type:\s*library\s*$`)

// applicationRights renders, in the namespace of an Organization, every chart of
// the tree that the kit does not install, and those of organizationValues, each
// with its own values.
func (e *env) applicationRights(kit []release) ([]release, error) {
	charts, err := chartDirs(e.root)
	if err != nil {
		return nil, err
	}
	installed := map[string]bool{}
	for _, r := range kit {
		installed[r.chart] = true
	}
	var names []string
	for n, dir := range charts {
		b, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- a chart of the tree
		if err != nil {
			return nil, err
		}
		if !libraryChart.Match(b) && (!installed[n] || organizationValues[n] != nil) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	// The other rules of this guard judge the kit alone.
	defer func(kit []string) { e.duplicates = kit }(e.duplicates)
	var out []release
	for _, n := range names {
		values := organizationValues[n]
		if values == nil {
			values = obj{}
		}
		file, _ := filepath.Rel(e.root, charts[n])
		r, err := e.render(file, obj{
			"metadata": obj{"name": anApplication, "namespace": anOrganization},
			"spec":     obj{"values": values, "chart": obj{"spec": obj{"chart": n}}},
		}, charts)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// secretReaders is the check of the list for the releases of the kit. whole
// adds the charts of the Applications and asks for a right behind every line.
func (e *env) secretReaders(kit []release, whole bool) (findings []string, readers int, err error) {
	lines, err := readReaders(e.root)
	if err != nil {
		return nil, 0, err
	}
	sources := append([]release{}, kit...)
	parts := []func() ([]release, error){e.templateRights, e.organizationRights}
	if whole {
		parts = append(parts, func() ([]release, error) { return e.applicationRights(kit) })
	}
	for _, part := range parts {
		more, err := part()
		if err != nil {
			return nil, 0, err
		}
		sources = append(sources, more...)
	}
	findings, readers = checkReaders(sources, lines, whole)
	return findings, readers, nil
}
