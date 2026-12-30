// Command product-reads-only holds guard rule G-P6 of the products (ADR-0034,
// row X15): a pod of a product writes no cluster object. Its chart grants read
// verbs only, and only in its own namespace; the screens of a product change
// the product through the Application route, never by a write from a pod.
//
// It judges what the chart RENDERS, never its template text: a condition, a
// value or a named template can only hide a grant from a reader of the text.
// Each product chart it holds (charts below) is rendered by
// `helm template` once with the chart's default values and once with each test
// value set of its ci folder (ci/*.yaml), as release g-p6 in namespace default,
// on a cluster with Cilium as a Sovereign is one (some charts refuse to render
// a grant without its rules); yq reads every document of the output. Every Role, ClusterRole, RoleBinding
// and ClusterRoleBinding, also an item of a List, is judged, and these fail,
// hard zero:
//
//	render           a render that fails: what was not rendered was not judged
//	cluster-kind     a ClusterRole or a ClusterRoleBinding: a grant that reaches
//	                 past the release's namespace
//	cluster-ref      a RoleBinding whose roleRef names anything but a Role (a
//	                 ClusterRole) of the namespace
//	other-namespace  a Role or RoleBinding in a namespace that is not the
//	                 release's
//	wildcard         a "*" in a verb, a resource or an API group of a rule
//	escalation-verb  the verb escalate, bind or impersonate
//	write-verb       any other verb than get, list and watch, but create and
//	                 delete in a rule on resource jobs of group batch alone:
//	                 the Jobs a product starts to fetch from the outside
//	unread-rule      a rule, or its verbs, resources or API groups, that is not
//	                 a list of words, and a rule with no verb: it is not judged
//	                 read-only unread
//	unseen-grant     a template that names one of the four kinds at the start of
//	                 a line (a file whose name begins with _ aside) and renders
//	                 it with no value set: a grant behind a switch that is off
//	                 is read only when a value set of the ci folder turns it on
//	exact-role       in a chart of exactRoles below, a Role that is not the one
//	                 Role of its record, or a second Role or RoleBinding
//	separate-holder  in such a chart, a binding that gives the Role to anything
//	                 but the account of the one workload made for it
//
// There is no baseline: a finding fails until the chart is changed.
//
// One write is admitted, and only as written in admitted below: the partner
// registrar of bp-fingate keeps the PartnerClient records of its own namespace,
// so the Role fingate-registrar of products/fingate/chart may hold the one rule
// of its Go RoleRules (products/fingate/internal/registrar) that writes them,
// rendered exactly so; the chart's render test compares the whole Role with
// RoleRules. Any other write, the same verbs in another role or chart, or a
// rule that differs in one word, is a write-verb finding.
//
// One chart has a whole Role instead (exactRoles below): the agent workspace
// may start the pods of its agents through a separate spawner (ADR-0051,
// condition 2). A Role of products/agenity/chart holds that one rule and
// nothing beside it, a read included. The workload that talks to a person never
// holds it: the binding names one service account with the ending -pods, by
// which the admission policy agent-pods knows it, which runs one workload of
// the chart, no StatefulSet, and is none of the accounts of the workspace, of
// its sign-in gate or of the namespace's default.
//
// A product whose chart this rule holds adds its folder to charts below in the
// change that publishes the chart.
//
// Usage, from tools/guards:
//
//	go run ./cmd/product-reads-only   exit 1 on a finding, a failed render
//	                                  included; 2 when helm or yq is missing, a
//	                                  held chart has no Chart.yaml or its renders
//	                                  hold no object: nothing was measured
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// charts are the folders of the product charts rule G-P6 holds.
var charts = []string{"products/cortex/chart", "products/fingate/chart", "products/fingate-sandbox/chart", "products/agenity/chart"}

// admitted are the write rules G-P6 admits: by chart folder and Role name, each
// rule as its rendered JSON with sorted keys, compared whole.
var admitted = map[string]map[string][]string{
	"products/fingate/chart": {"fingate-registrar": {
		`{"apiGroups":["orgs.openova.io"],"resources":["partnerclients"],"verbs":["create","get","list","watch","update","delete"]}`,
	}},
}

// exactRole is the one Role a chart may hold: its only rule, as its rendered
// JSON with sorted keys and sorted verbs, the service accounts that never hold
// it, and the ending of the name of the one that does.
type exactRole struct {
	rule   string
	never  []string
	ending string
}

// exactRoles are the charts held to one whole Role, by chart folder.
var exactRoles = map[string]*exactRole{
	"products/agenity/chart": {
		rule:   `{"apiGroups":[""],"resources":["pods"],"verbs":["create","delete","get","list","watch"]}`,
		never:  []string{"agenity", release + "-gate", "default"},
		ending: "-pods",
	},
}

// The release and namespace of every render: the namespace is helm's default,
// the one the chart's own tests render in and its test value sets name in
// their binding paths.
const release, namespace = "g-p6", "default"

var (
	// The verbs that read.
	read = map[string]bool{"get": true, "list": true, "watch": true}
	// The one write a product pod may make: it creates and ends the Jobs of
	// group batch that fetch from the outside in a sandbox (the fetch Job of
	// products/cortex, whose pod spec is fixed in the product's code), and only
	// in a rule that names that group and that resource alone.
	jobWrite = map[string]bool{"create": true, "delete": true}
	// The verbs that grant more than the role holds.
	escalation = map[string]bool{"escalate": true, "bind": true, "impersonate": true}
	// The fields of a rule a wildcard is refused in.
	wildcardFields = []string{"verbs", "resources", "apiGroups"}
	// A grant object of a template or of a render, by its kind line.
	grantKind = regexp.MustCompile(`(?m)^kind:[ \t]*["']?((?:Cluster)?Role(?:Binding)?)["']?[ \t]*(?:#.*)?\r?$`)
)

type obj = map[string]any

type finding struct {
	Rule  string
	Where string
	Text  string
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("product-reads-only", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := tool(nil, ".", "git", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "product-reads-only: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	for _, t := range []string{"helm", "yq"} {
		if _, err := exec.LookPath(t); err != nil {
			say(errw, "product-reads-only: %s is not on PATH: nothing was measured\n", t)
			return 2
		}
	}
	renders, judged, bad := 0, 0, 0
	for _, c := range charts {
		dir := filepath.Join(*root, c)
		if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err != nil {
			say(errw, "product-reads-only: %s has no Chart.yaml: nothing was measured\n", c)
			return 2
		}
		sets, err := valueSets(dir)
		if err != nil {
			say(errw, "product-reads-only: %v\n", err)
			return 2
		}
		objects, failed := 0, 0
		seen := map[string]bool{}
		for _, set := range sets {
			with := "the default values"
			if set != "" {
				with = set
			}
			docs, err := render(dir, set, seen)
			if err != nil {
				bad++
				failed++
				say(out, "FAIL render %s with %s: %v\n", c, with, err)
				continue
			}
			renders++
			objects += len(docs)
			var found []finding
			for _, o := range docs {
				f, n := judge(o, admitted[c], exactRoles[c])
				found, judged = append(found, f...), judged+n
			}
			if e := exactRoles[c]; e != nil {
				found = append(found, judgeHolder(docs, e)...)
			}
			for _, f := range found {
				bad++
				say(out, "FAIL %s %s with %s: %s: %s\n", f.Rule, c, with, f.Where, f.Text)
			}
		}
		if failed == 0 {
			unseen, err := unseenGrants(dir, seen)
			if err != nil {
				say(errw, "product-reads-only: %v\n", err)
				return 2
			}
			for _, u := range unseen {
				bad++
				say(out, "FAIL unseen-grant %s: %s: no value set renders it; add one to the chart's ci folder that does\n", c, u)
			}
		}
		if objects == 0 && failed == 0 {
			say(errw, "product-reads-only: the renders of %s hold no object: nothing was measured\n", c)
			return 2
		}
	}
	if bad > 0 {
		say(out, "product-reads-only: %d findings in %d renders. A pod of a product writes no cluster object: grant get, list and watch on named resources in a Role of the release's namespace, bound by a RoleBinding; a change to the product goes through the Application route (ADR-0034, row X15).\n", bad, renders)
		return 1
	}
	say(out, "product-reads-only: OK, %d renders of %d product charts, %d Role, ClusterRole, RoleBinding and ClusterRoleBinding objects judged: none cluster-wide, no binding to a ClusterRole, no wildcard, no verb but get, list and watch, beside create and delete on batch jobs alone and the writes admitted by name\n", renders, len(charts), judged)
	return 0
}

// valueSets returns "" for the chart's default values, then each test value
// set of its ci folder, by name.
func valueSets(dir string) ([]string, error) {
	sets := []string{""}
	entries, err := os.ReadDir(filepath.Join(dir, "ci"))
	if os.IsNotExist(err) {
		return sets, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && (strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			names = append(names, filepath.Join("ci", e.Name()))
		}
	}
	sort.Strings(names)
	return append(sets, names...), nil
}

// render runs helm template on the chart with one value set and reads every
// document of the output through yq; an empty document is skipped, any other
// that is not an object fails the render. It marks in seen each grant kind a
// template rendered.
func render(dir, set string, seen map[string]bool) ([]obj, error) {
	args := []string{"template", release, ".", "--namespace", namespace, "--api-versions", "cilium.io/v2"}
	if set != "" {
		args = append(args, "-f", set)
	}
	rendered, err := tool(nil, dir, "helm", args...)
	if err != nil {
		return nil, err
	}
	// Helm heads each document with "# Source: <chart name>/<template>".
	for _, part := range strings.Split(string(rendered), "\n# Source: ")[1:] {
		source, body, _ := strings.Cut(part, "\n")
		_, source, _ = strings.Cut(source, "/")
		for _, m := range grantKind.FindAllStringSubmatch(body, -1) {
			seen[grantAt(source, m[1])] = true
		}
	}
	b, err := tool(rendered, "", "yq", "-o=json", "-I=0", ".", "-")
	if err != nil {
		return nil, err
	}
	var docs []obj
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var o obj
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("a rendered document is not an object: %v", err)
		}
		docs = append(docs, o)
	}
	return docs, sc.Err()
}

func grantAt(template, kind string) string { return template + " kind " + kind }

// unseenGrants returns each grant kind a template of the chart names and no
// render held.
func unseenGrants(dir string, seen map[string]bool) ([]string, error) {
	var unseen []string
	err := filepath.WalkDir(filepath.Join(dir, "templates"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "_") || d.Name() == "NOTES.txt" {
			return err
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a template of a held chart
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		for _, m := range grantKind.FindAllStringSubmatch(string(b), -1) {
			if g := grantAt(filepath.ToSlash(rel), m[1]); !seen[g] && !slices.Contains(unseen, g) {
				unseen = append(unseen, g)
			}
		}
		return nil
	})
	return unseen, err
}

// judge returns the findings of one rendered object and how many grant
// objects it holds; the items of a List are judged each. admit holds the write
// rules admitted in the chart, by Role name; exact, when set, is the one whole
// Role the chart may hold.
func judge(o obj, admit map[string][]string, exact *exactRole) ([]finding, int) {
	kind, _ := o["kind"].(string)
	if kind == "List" {
		var found []finding
		judged := 0
		items, _ := o["items"].([]any)
		for _, it := range items {
			if item, ok := it.(obj); ok {
				f, n := judge(item, admit, exact)
				found, judged = append(found, f...), judged+n
			}
		}
		return found, judged
	}
	switch kind {
	case "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding":
	default:
		return nil, 0
	}
	meta, _ := o["metadata"].(obj)
	name, _ := meta["name"].(string)
	where := kind + " " + name
	var found []finding
	if strings.HasPrefix(kind, "Cluster") {
		found = append(found, finding{"cluster-kind", where, "a grant that reaches past the release's namespace"})
	}
	if ns, _ := meta["namespace"].(string); ns != "" && ns != namespace {
		found = append(found, finding{"other-namespace", where, fmt.Sprintf("namespace %q, not the release's %q", ns, namespace)})
	}
	switch kind {
	case "RoleBinding":
		ref, _ := o["roleRef"].(obj)
		if rk, _ := ref["kind"].(string); rk != "Role" {
			found = append(found, finding{"cluster-ref", where, fmt.Sprintf("roleRef kind %q, not a Role of the namespace", rk)})
		}
	case "Role", "ClusterRole":
		rules, ok := o["rules"].([]any)
		if kind == "Role" && exact != nil {
			if len(rules) != 1 || !exact.is(rules[0]) {
				found = append(found, finding{"exact-role", where, "its rules are not the one rule " + exact.rule})
			}
			break
		}
		if !ok && o["rules"] != nil {
			found = append(found, finding{"unread-rule", where, "rules is not a list"})
		}
		for i, r := range rules {
			if kind == "Role" && isAdmitted(r, admit[name]) {
				continue
			}
			found = append(found, judgeRule(fmt.Sprintf("%s rule %d", where, i+1), r)...)
		}
	}
	return found, 1
}

// is reports whether a rendered rule is, whole, the rule of the Role. The
// order of its verbs grants nothing and is not compared.
func (e *exactRole) is(r any) bool {
	rule, ok := r.(obj)
	if !ok {
		return false
	}
	verbs, ok := words(rule["verbs"])
	if !ok {
		return false
	}
	slices.Sort(verbs)
	same := obj{}
	for k, v := range rule {
		same[k] = v
	}
	same["verbs"] = verbs
	return isAdmitted(same, []string{e.rule})
}

// judgeHolder returns the findings of who holds the exact Role in one render:
// one Role, bound once, to the account of the one workload made for it.
func judgeHolder(docs []obj, e *exactRole) []finding {
	var roles, bindings []obj
	runs := map[string][]string{} // the workloads that run as an account
	var read func(o obj)
	read = func(o obj) {
		if items, ok := o["items"].([]any); ok && o["kind"] == "List" {
			for _, it := range items {
				if item, ok := it.(obj); ok {
					read(item)
				}
			}
			return
		}
		switch o["kind"] {
		case "Role":
			roles = append(roles, o)
		case "RoleBinding":
			bindings = append(bindings, o)
		default:
			if account, ok := runsAs(o); ok {
				runs[account] = append(runs[account], fmt.Sprintf("%v %s", o["kind"], text(o, "metadata", "name")))
			}
		}
	}
	for _, o := range docs {
		read(o)
	}
	var found []finding
	if len(roles) > 1 || len(bindings) > 1 {
		found = append(found, finding{"exact-role", "the chart", fmt.Sprintf("%d Roles and %d RoleBindings, not one of each", len(roles), len(bindings))})
	}
	for _, b := range bindings {
		where := "RoleBinding " + text(b, "metadata", "name")
		add := func(format string, args ...any) {
			found = append(found, finding{"separate-holder", where, fmt.Sprintf(format, args...)})
		}
		ref := text(b, "roleRef", "name")
		if !slices.ContainsFunc(roles, func(r obj) bool { return text(r, "metadata", "name") == ref }) {
			add("the Role %q is not in the chart: it was not judged", ref)
		}
		subjects, _ := b["subjects"].([]any)
		if len(subjects) != 1 {
			add("%d subjects, not the one account of the workload made for the Role", len(subjects))
		}
		for _, s := range subjects {
			subject, _ := s.(obj)
			account, ns := text(subject, "name"), text(subject, "namespace")
			switch by := runs[account]; {
			case text(subject, "kind") != "ServiceAccount" || (ns != "" && ns != namespace):
				add("the subject %s %q is no service account of the release's namespace", text(subject, "kind"), account)
			case slices.Contains(e.never, account):
				add("the account %q never holds the Role", account)
			case !strings.HasSuffix(account, e.ending):
				add("the account %q does not end in %q: the admission policy would not know it", account, e.ending)
			case len(by) != 1 || strings.HasPrefix(by[0], "StatefulSet "):
				add("the account %q runs %q, not one separate workload", account, by)
			}
		}
	}
	return found
}

// runsAs returns the service account the pods of a workload run as.
func runsAs(o obj) (string, bool) {
	spec, _ := o["spec"].(obj)
	if job, ok := spec["jobTemplate"].(obj); ok {
		spec, _ = job["spec"].(obj)
	}
	if t, ok := spec["template"].(obj); ok {
		spec, _ = t["spec"].(obj)
	}
	if _, ok := spec["containers"]; !ok {
		return "", false
	}
	for _, field := range []string{"serviceAccountName", "serviceAccount"} {
		if a := text(spec, field); a != "" {
			return a, true
		}
	}
	return "default", true
}

// text reads the word at a path of an object; "" when there is none.
func text(o obj, path ...string) string {
	for _, p := range path[:len(path)-1] {
		o, _ = o[p].(obj)
	}
	s, _ := o[path[len(path)-1]].(string)
	return s
}

// isAdmitted reports whether a rendered rule is, whole, one of the admitted
// rules of its Role.
func isAdmitted(r any, rules []string) bool {
	b, err := json.Marshal(r)
	if err != nil {
		return false
	}
	for _, a := range rules {
		if string(b) == a {
			return true
		}
	}
	return false
}

// judgeRule returns the findings of one rule of a role.
func judgeRule(at string, r any) []finding {
	rule, ok := r.(obj)
	if !ok {
		return []finding{{"unread-rule", at, "the rule is not an object"}}
	}
	var found []finding
	for _, field := range wildcardFields {
		vals, ok := words(rule[field])
		if !ok {
			found = append(found, finding{"unread-rule", at, field + " is not a list of words"})
		}
		for _, v := range vals {
			if strings.Contains(v, "*") {
				found = append(found, finding{"wildcard", at, fmt.Sprintf("%s %q", field, v)})
			}
		}
	}
	verbs, ok := words(rule["verbs"])
	if ok && len(verbs) == 0 {
		found = append(found, finding{"unread-rule", at, "no verb"})
	}
	groups, _ := words(rule["apiGroups"])
	resources, _ := words(rule["resources"])
	jobsAlone := len(groups) == 1 && groups[0] == "batch" && len(resources) == 1 && resources[0] == "jobs"
	for _, v := range verbs {
		switch {
		case strings.Contains(v, "*"):
			// the wildcard finding above
		case escalation[v]:
			found = append(found, finding{"escalation-verb", at, fmt.Sprintf("verb %q", v)})
		case jobsAlone && jobWrite[v]:
			// the fetch Jobs of a product
		case !read[v]:
			found = append(found, finding{"write-verb", at, fmt.Sprintf("verb %q", v)})
		}
	}
	return found
}

// words reads a list of strings; an absent field is an empty list, and
// anything else is not read.
func words(v any) ([]string, bool) {
	if v == nil {
		return nil, true
	}
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, it := range list {
		s, ok := it.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// tool runs a program in dir with stdin and returns its standard output; a
// failure carries the first line of its error output.
func tool(stdin []byte, dir, name string, args ...string) ([]byte, error) {
	c := exec.Command(name, args...) // #nosec G204 -- the guard's own tools
	c.Dir = dir
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, firstLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "WARNING") {
			return l
		}
	}
	return "(no error output)"
}
