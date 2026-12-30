// Command mutating-routes is the guard G7 of contract C9, the mutating-route table (CTL-045, FND-635).
//
// It reads docs/contracts/C9-mutating-routes.yaml (the table), scripts/baselines/mutating-routes.json
// (the ratchet of rule 5), products/catalyst/bootstrap/api/cmd/api/testdata/routes.golden (the routes
// of catalyst-api), the Go files of the components in folders (their routes) and docs/ledger/plan/done/
// (the packages that merged). It writes the table, sorted and formatted.
//
// Usage, in tools/guards of a full checkout:
//
//	go run ./cmd/mutating-routes         write the table in its form, then judge it
//	go run ./cmd/mutating-routes -check  write nothing; judge the table and its form
//
// Exit codes: 0 every rule holds (and, with -check, the file is in its form); 1 a rule fails, or the
// file differs from the form this guard writes; 2 an input is missing or cannot be read (no judgement).
// A person edits an entry, then runs the guard with no argument: it sorts the entries by component,
// path and method and writes each entry on one line.
//
// The table, exactly:
//
//	schema: openova.io/mutating-routes/v1
//	operations: [restart, exec, job-retry, reconcile]
//	routes:
//	  - {component: catalyst-api, method: POST, path: "/api/v1/...", today: C, writeClass: git,
//	     operation: "", disposition: migrate, batch: A, package: CTL-162, done: false}
//
// This form, comment lines and empty lines are all of YAML that is read; anything else cannot be
// read, exit 2.
//
// Rule 1, form: the keys schema, operations and routes, and no other. schema is
// openova.io/mutating-routes/v1. operations is a list of distinct names [a-z][a-z0-9-]*, not empty;
// a package that adds an operation adds it to this list. routes is a list, not empty, of entries
// with exactly the ten keys above, one per mutating route or tool.
//
// Rule 2, values:
//
//	component    one of components.
//	method       POST, PUT, PATCH or DELETE; TOOL for a tool, and only for component openova-mcp.
//	path         for a route, a path that starts with "/" and has no blank; for a tool, its name.
//	today        the class of the write today: G (a Git commit that a reconciler reads), G-no-reader
//	             (a Git commit that nothing reads), C (a custom resource written to the cluster),
//	             C-dead (a custom resource that no chart installs), K (a workload or core object
//	             written to the cluster), X (an outside API), D (a database, map or file), N (no
//	             durable change).
//	writeClass   where the durable effect goes in the target: git (the route commits intent),
//	             database, external (identity provider, DNS, registrar, cloud API, and the event bus
//	             for a route whose only durable effect is the event it publishes) or none.
//	operation    "" or a value of operations; not "" only with writeClass none.
//	disposition  keep, migrate, refuse or delete.
//	batch        "-" or one capital letter (the batch of the migration); "-" with keep.
//	package      the package that carries the disposition (ABC-123 or ABC-S1), the area that owns
//	             it (ABC), or "-" when nothing is left to do; "-" only with keep.
//	done         true or false. true when package is "-". true with a package identifier only when
//	             docs/ledger/plan/done/<package>.yaml exists: the package that sets it has merged.
//
// Rule 3: no (component, method, path) is listed twice.
//
// Rule 4, completeness: for a component that this guard reads from code, the table lists exactly
// its routes. catalyst-api: the lines of routes.golden whose method is POST, PUT, PATCH or DELETE
// (TestRoutesGolden keeps that file equal to the router; a route served for every method is ANY
// there, a mount, and is not listed). The components of folders: every HandleFunc("<METHOD> <path>"
// or Handle("<METHOD> <path>" with one of those four methods, in a .go file under the folder that
// is not a _test.go file, on a line that does not start with //. A folder that is absent has no
// routes. The components of methodInHandler register a path without a method and choose the
// method inside the handler, so in their folders a path registered without a method counts as POST
// (but not the paths of probes), and so does a prefix that a handler serves itself, read from
// strings.HasPrefix(<request>.URL.Path, "/<prefix>/"). There the path of a registration is a string
// or a string constant of the folder; one that cannot be read is an input that cannot be read, exit
// 2, so that no route goes unseen. marketplace-api, openova-mcp and continuum-worker choose the
// method inside a handler, so their entries are written by hand and only rules 1 to 3 judge them.
// The components of everyRegistration are read more strictly: each registration in their folders is
// read or is named in handled, and any other fails. Read there, besides the form above:
// "<METHOD> <path>" as a whole string; "<METHOD> "+<string constant of the component>;
// {http.Method<M>, "<path>"; http.Method<M>+" "+options.BaseURL+"<path>" of generated code (listed by
// its path below the base, which is a setting); and in a file that imports chi r.<Method>("<path>"
// below the r.Route("<path>" calls around it. handled names, by file and by the text in it, a
// registration or a handler that chooses the method or the path itself, with its routes (none when it
// changes nothing or is read elsewhere) and the reason; a text that the file no longer holds fails.
// Not seen: a new method branch inside a handler that handled already names, and a server in another
// language than Go.
//
// Rule 5, ratchet: open_cluster_writers, the entries with today C or K and done false, less the
// allow entries, is at most its count in the baseline (form openova.io/guard-baseline/v1, metric
// open_cluster_writers, path docs/contracts/C9-mutating-routes.yaml). Above it: exit 1. Below it:
// exit 0, and one line "slack ..." says by how much (cmd/ratchet-slack keeps that room short).
//
// Rule 6, every server is known: a folder under serverTrees whose Go code starts an HTTP server or
// makes a router belongs to a component of folders or is named in otherServers with the reason why
// its routes are not listed. A folder of otherServers that has no server any more fails too.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "../.."
	}
	return filepath.Join(wd, "..", "..")
}

func main() { os.Exit(run(os.Args[1:], repoRoot(), os.Stdout, os.Stderr)) }

func run(args []string, root string, stdout, stderr io.Writer) int {
	check := len(args) == 1 && (args[0] == "-check" || args[0] == "--check")
	if len(args) > 0 && !check {
		_, _ = fmt.Fprintln(stderr, "usage: go run ./cmd/mutating-routes [-check]")
		return 2
	}
	failures, counts, err := judge(root, check)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", source, err)
		return 2
	}
	for _, line := range append(failures, counts...) {
		_, _ = fmt.Fprintln(stdout, line)
	}
	if len(failures) > 0 {
		return 1
	}
	return 0
}

// judge returns the failures and the two counts. With check it writes nothing.
func judge(root string, check bool) (failures, counts []string, err error) {
	text, err := readText(root, table)
	if err != nil {
		return nil, nil, err
	}
	t, err := parse(text)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range formErrors(t) {
		failures = append(failures, "FAIL rule 1: "+f)
	}
	if len(failures) > 0 {
		return failures, nil, nil
	}
	found, failures, err := codeRoutes(root)
	if err != nil {
		return nil, nil, err
	}
	servers, err := unknownServers(root)
	if err != nil {
		return nil, nil, err
	}
	allowed, allowance, wrong, err := baselineCount(root)
	if err != nil {
		return nil, nil, err
	}
	failures = append(append(failures, servers...), wrong...)
	if want := render(t); want != text {
		if check {
			failures = append(failures, fmt.Sprintf("FAIL form: %s is not in the form this guard writes; run %s and commit the file", table, command))
		} else if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(table)), []byte(want), 0o600); err != nil {
			return nil, nil, unreadable("%s: cannot be written: %v", table, err)
		}
	}
	open, seen, listed := 0, map[string]bool{}, map[string]routeSet{}
	for component := range found {
		listed[component] = routeSet{}
	}
	for _, e := range t.routes {
		component, r := e["component"].text, route{e["method"].text, e["path"].text}
		name := component + " " + r.method + " " + r.path
		for _, f := range valueErrors(e, t.operations, root) {
			failures = append(failures, "FAIL rule 2: "+name+": "+f)
		}
		if seen[name] {
			failures = append(failures, "FAIL rule 3: "+name+" is listed twice")
		}
		seen[name] = true
		if listed[component] != nil {
			listed[component][r] = true
		}
		if slices.Contains([]string{"C", "K"}, e["today"].text) && e["done"] == (value{"false", true}) {
			open++
		}
	}
	for _, component := range sortedKeys(found) {
		for _, r := range found[component].sorted() {
			if !listed[component][r] {
				failures = append(failures, fmt.Sprintf("FAIL rule 4: %s %s %s is registered in the code and has no entry", component, r.method, r.path))
			}
		}
		for _, r := range listed[component].sorted() {
			if !found[component][r] {
				failures = append(failures, fmt.Sprintf("FAIL rule 4: %s %s %s has an entry and is not registered in the code", component, r.method, r.path))
			}
		}
	}
	if counted := open - allowance; counted > allowed {
		failures = append(failures, fmt.Sprintf("FAIL rule 5: %s=%d is above the baseline %d of %s", metric, counted, allowed, baseline))
	} else if counted < allowed {
		counts = append(counts, fmt.Sprintf("mutating-routes: slack %s: %s: %s: at %d, baseline %d, room %d",
			baseline, metric, table, counted, allowed, allowed-counted))
	}
	return failures, append(counts, fmt.Sprintf("routes=%d", len(t.routes)), fmt.Sprintf("%s=%d", metric, open)), nil
}

// whole is a JSON number that is an integer of 1 or more, or 0.
func whole(v any) int {
	if n, ok := v.(float64); ok && n >= 1 && n == float64(int(n)) {
		return int(n)
	}
	return 0
}

// baselineCount is rule 5: the allowed count, and the sum of the allow entries.
func baselineCount(root string) (allowed, allowance int, failures []string, err error) {
	text, err := readText(root, baseline)
	if err != nil {
		return 0, 0, nil, err
	}
	var data any
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		return 0, 0, nil, unreadable("%s: is not valid JSON: %v", baseline, err)
	}
	top, _ := data.(map[string]any)
	counts, isObject := top["counts"].(map[string]any)
	allow, isList := top["allow"].([]any)
	if len(top) != 3 || top["schema"] != "openova.io/guard-baseline/v1" || !isObject || !isList {
		return 0, 0, []string{"FAIL rule 5: " + baseline + " must have exactly schema openova.io/guard-baseline/v1, counts and allow"}, nil
	}
	if len(counts) > 0 {
		files, ok := counts[metric].(map[string]any)
		allowed = whole(files[table])
		if !ok || len(counts) > 1 || len(files) > 1 || len(files) == 1 && allowed == 0 {
			return 0, 0, []string{fmt.Sprintf(`FAIL rule 5: the counts of %s must be {"%s": {"%s": <1 or more>}}`, baseline, metric, table)}, nil
		}
	}
	for _, item := range allow {
		a, _ := item.(map[string]any)
		count := whole(a["count"])
		owner, _ := a["owner"].(string)
		reason, _ := a["reason"].(string)
		if len(a) != 5 || a["metric"] != metric || a["path"] != table || count == 0 || !areaName.MatchString(owner) ||
			len(strings.TrimSpace(reason)) < 10 {
			failures = append(failures, fmt.Sprintf("FAIL rule 5: an allow entry of %s needs metric %s, path %s, a count of 1 or more, "+
				"an owner area and a reason of ten characters or more", baseline, metric, table))
			continue
		}
		allowance += count
	}
	return allowed, allowance, failures, nil
}
