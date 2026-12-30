package binding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

// projectedCheck is the --check mode of the generator of the projected documents, on by default: the test fails
// when the projection differs from the committed file. `go test ./internal/capability/binding -run
// TestProjectedDocumentsAreCommitted -args -check=false` writes platform/<chart>/chart/tests/projected.json.
var projectedCheck = flag.Bool("check", true, "fail on a projected document that differs from the committed one; false rewrites the files")

// ProjectedFile is the committed file of the documents the API projects for every shared case, which the
// chart's render test renders whole.
const ProjectedFile = "projected.json"

// projection is one Organization's Project with its Contexts, as the API runs it on a commit of that Organization.
type projection struct {
	org      string
	contexts []map[string]interface{}
}

// caseApp is an Application of org with one binding of the implementation, whose Context is c as it stands.
func caseApp(org, capName, impl string, i int, c map[string]interface{}) *unstructured.Unstructured {
	name, _ := c["name"].(string)
	if name == "" {
		name = fmt.Sprintf("probe%d", i)
	}
	alias, _ := c["alias"].(string)
	if alias == "" {
		alias = "binding"
	}
	path := ""
	if b, ok := c["binding"].(map[string]interface{}); ok {
		path, _ = b["path"].(string)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": org},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			alias: map[string]interface{}{"capability": capName, "implementation": impl, "path": path, "context": c},
		}}},
	}}
}

// contextOf is base as the Context of Application name of org under alias at epoch e.
func contextOf(base map[string]interface{}, org, name, alias string, e int) map[string]interface{} {
	return merge(base, map[string]interface{}{"name": name, "alias": alias,
		"consumer": map[string]interface{}{"namespace": org},
		"binding":  map[string]interface{}{"path": fmt.Sprintf("mounted/data/%s/shared/binding-%s/e%d", org, alias, e)}})
}

func many(base map[string]interface{}, org string, n, from int) []map[string]interface{} {
	var out []map[string]interface{}
	for i := 0; i < n; i++ {
		out = append(out, contextOf(base, org, fmt.Sprintf("%s%02d", org[:1], i), fmt.Sprintf("a%02d", i), from+i))
	}
	return out
}

// sharedCases is every case of the shared file of a capability as the API meets it: each Context case committed
// by acme; each whole document committed Organization by Organization; and the adversarial ones.
func sharedCases(f casesFile) ([]string, [][]projection) {
	var names []string
	var runs [][]projection
	for _, c := range f.Cases {
		set, _ := c["set"].(map[string]interface{})
		names = append(names, fmt.Sprintf("the Context case %q", c["case"]))
		runs = append(runs, []projection{{org: "acme", contexts: []map[string]interface{}{merge(f.Base, set)}}})
	}
	for _, d := range f.Documents {
		doc, _ := document(f.Base, d).(map[string]interface{})
		var run []projection
		for _, org := range sortedKeys(doc) {
			p := projection{org: org}
			byNs, _ := doc[org].(map[string]interface{})
			for _, ns := range sortedKeys(byNs) {
				list, _ := byNs[ns].([]interface{})
				for _, e := range list {
					if m, ok := e.(map[string]interface{}); ok {
						p.contexts = append(p.contexts, m)
					}
				}
			}
			run = append(run, p)
		}
		names = append(names, fmt.Sprintf("the document case %q", d["case"]))
		runs = append(runs, run)
	}
	b := f.Base
	names = append(names, "two Contexts of one Organization with one alias",
		"33 + 32 Contexts of two Organizations", "33 + 32 Contexts, acme first", "the last removal")
	runs = append(runs,
		[]projection{{org: "acme", contexts: []map[string]interface{}{contextOf(b, "acme", "blog", "database", 2), contextOf(b, "acme", "site", "database", 1)}}},
		[]projection{{org: "bravo", contexts: many(b, "bravo", 32, 1)}, {org: "acme", contexts: many(b, "acme", 33, 1)}},
		[]projection{{org: "acme", contexts: many(b, "acme", 33, 1)}, {org: "bravo", contexts: many(b, "bravo", 32, 1)}},
		[]projection{{org: "acme", contexts: many(b, "acme", 2, 1)}, {org: "acme"}})
	return names, runs
}

// projectRun runs the projections of one case on a fresh repository and answers the document the API wrote.
func projectRun(t *testing.T, p capability.Placement, capName string, run []projection) interface{} {
	t.Helper()
	w := newSharedTest(t)
	for _, pr := range run {
		var apps []*unstructured.Unstructured
		for i, c := range pr.contexts {
			apps = append(apps, caseApp(pr.org, capName, p.Blueprint, i, c))
		}
		_, err := Project(context.Background(), w, sharedFQDN, pr.org, []capability.Placement{p}, map[string]string{p.Blueprint: "1.0.0"}, Fixed(apps), sharedAuthor)
		var full *FullError
		if err != nil && !errors.As(err, &full) {
			t.Fatalf("Project of %s: %v", pr.org, err)
		}
	}
	doc, err := firstDocument(context.Background(), w, sharedFQDN, p.Module)
	if err != nil {
		t.Fatal(err)
	}
	if doc.sections == nil {
		doc.sections = map[string]interface{}{}
	}
	if err := CheckDocument(p.Blueprint, p.Namespace, nil, doc.sections); err != nil {
		t.Fatalf("the projected document does not render: %v", err)
	}
	return doc.sections
}

// TestProjectedDocumentsAreCommitted — for every case of the shared file of each implementation with Context
// rules, the document the API projects is the committed one of platform/<chart>/chart/tests/projected.json, and
// the chart's render test renders every one of them: a document the API can write that the chart refuses has a
// red test on one side.
func TestProjectedDocumentsAreCommitted(t *testing.T) {
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]casesFile{}
	for _, path := range contextCases {
		f := readCases(t, path)
		c, _ := f.Base["capability"].(string)
		files[c] = f
	}
	rules := map[string]interface{}{}
	for impl, c := range ruled(t) {
		rules[impl] = c
	}
	for _, impl := range sortedKeys(rules) {
		capName, _ := rules[impl].(string)
		p, ok := idx.Placement(capName, impl)
		f, has := files[capName]
		if !ok || !has {
			t.Fatalf("%s: no placement or no shared file of %s", impl, capName)
		}
		names, runs := sharedCases(f)
		var buf bytes.Buffer
		buf.WriteString("{\n  \"about\": \"Written by TestProjectedDocumentsAreCommitted of products/catalyst/bootstrap/api/internal/capability/binding (go test -run TestProjectedDocumentsAreCommitted -args -check=false; by default it checks): per case of the shared file, the organizationContexts the API projects. tests/render.sh renders every one.\",\n  \"documents\": [\n")
		for i, run := range runs {
			raw, err := json.Marshal(map[string]interface{}{"case": names[i], "organizationContexts": projectRun(t, p, capName, run)})
			if err != nil {
				t.Fatal(err)
			}
			sep := ",\n"
			if i == len(runs)-1 {
				sep = "\n"
			}
			buf.WriteString("    " + string(raw) + sep)
		}
		buf.WriteString("  ]\n}\n")
		path := filepath.Join(chartDir(impl), "tests", ProjectedFile)
		if !*projectedCheck {
			if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path) // #nosec G304 -- a fixed path of the repository
		if err != nil || !bytes.Equal(got, buf.Bytes()) {
			t.Errorf("%s differs from the projection (%v): run the test with -args -check=false and commit the file", path, err)
		}
	}
}
