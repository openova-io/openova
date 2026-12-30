package binding

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
)

// contextCases is the one source of the Context rules, one file per capability: the charts' render tests read
// the same files.
var contextCases = []string{
	filepath.Join("..", "..", "..", "..", "..", "..", "..", "platform", "object-bucket", "chart", "tests", "contexts.json"),
	filepath.Join("..", "..", "..", "..", "..", "..", "..", "platform", "postgres-managed", "chart", "tests", "contexts.json"),
}

// merge is jq's object multiplication, which the render tests apply: a map merges into a map, key by key;
// any other value replaces.
func merge(base, set map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range set {
		bm, bok := out[k].(map[string]interface{})
		sm, sok := v.(map[string]interface{})
		if bok && sok {
			out[k] = merge(bm, sm)
			continue
		}
		out[k] = v
	}
	return out
}

// ruled is every implementation whose chart has Context rules, with the capability it serves, as the index of
// this binary holds them.
func ruled(t *testing.T) map[string]string {
	t.Helper()
	var f struct {
		Capabilities []struct {
			Name            string                 `json:"name"`
			Implementations []capability.Placement `json:"implementations"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(catalog.CapabilitiesJSON(), &f); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, c := range f.Capabilities {
		for _, p := range c.Implementations {
			if p.Contexts != nil {
				out[p.Blueprint] = c.Name
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("the index holds no implementation with Context rules")
	}
	return out
}

// Every case of each file meets, per implementation of its capability, the verdict its chart gives: the same
// message, or none. Every implementation with rules is read by exactly one file.
func TestCheckContextAgreesWithTheCharts(t *testing.T) {
	rules := ruled(t)
	read := map[string]int{}
	for _, path := range contextCases {
		raw, err := os.ReadFile(path) // #nosec G304 -- a fixed path of the repository
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Base  map[string]interface{}   `json:"base"`
			Cases []map[string]interface{} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		if len(file.Cases) == 0 {
			t.Fatalf("%s holds no case", path)
		}
		for impl, served := range rules {
			if served != file.Base["capability"] {
				continue
			}
			read[impl]++
			for _, c := range file.Cases {
				want, ok := c[impl].(string)
				if !ok {
					t.Fatalf("%s: case %q gives no verdict for %s", path, c["case"], impl)
				}
				set, _ := c["set"].(map[string]interface{})
				got := ""
				if err := CheckContext(impl, merge(file.Base, set)); err != nil {
					got = err.Error()
				}
				if got != want {
					t.Errorf("%s, case %q: CheckContext answers %q; the chart answers %q", impl, c["case"], got, want)
				}
			}
		}
	}
	for impl := range rules {
		if read[impl] != 1 {
			t.Errorf("%s: read by %d files of cases, want 1", impl, read[impl])
		}
	}
	if err := CheckContext("bp-postgres", map[string]interface{}{}); err != nil {
		t.Fatalf("an implementation with no such chart has no rule: %v", err)
	}
}

// The route checks a Context as the commit writes it: the pending epoch of ContextEntry becomes e<N>.
func TestCheckBeforeCommitReadsThePendingEpochAsAnEpoch(t *testing.T) {
	r := &Resolved{Requirement: capability.Requirement{Capability: "object-storage", Contract: "v1", Alias: "objects"},
		Context: map[string]interface{}{"retentionDays": float64(30)}}
	entry := ContextEntry(r, "bp-wiki", "wiki", "acme", "ObjectBucket")
	if err := CheckBeforeCommit(r, "bp-object-bucket", "acme", entry); err != nil {
		t.Fatalf("the canonical entry is refused: %v", err)
	}
	if err := CheckContext("bp-object-bucket", entry); err == nil {
		t.Fatal("the pending path itself is not an epoch the chart renders")
	}
	if b := entry["binding"].(map[string]interface{}); b["path"] != PendingPath("acme", "", "objects", "object-storage") {
		t.Fatalf("the check changed the entry: %v", b["path"])
	}
	r.Context["retentionDays"] = float64(256)
	entry = ContextEntry(r, "bp-wiki", "wiki", "acme", "ObjectBucket")
	if err := CheckBeforeCommit(r, "bp-object-bucket", "acme", entry); err == nil {
		t.Fatal("a retention of 256 days passes")
	}
}

// chartDir is the chart of an implementation with Context rules: platform/<name without bp->/chart.
func chartDir(implementation string) string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "..", "platform", strings.TrimPrefix(implementation, "bp-"), "chart")
}

// casesFile is a file of contextCases: base, the Context cases and the whole documents.
type casesFile struct {
	Base      map[string]interface{}   `json:"base"`
	Cases     []map[string]interface{} `json:"cases"`
	Documents []map[string]interface{} `json:"documents"`
}

func readCases(t *testing.T, path string) casesFile {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	var f casesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// document is a whole organizationContexts of the documents of a cases file, built as the render tests build
// it: every map in a namespace's list is base with that map merged in; fill adds, per Organization, that many
// Contexts c<i> of alias a<i> to its own namespace's list.
func document(base, d map[string]interface{}) interface{} {
	doc, isMap := d["document"].(map[string]interface{})
	if !isMap {
		return d["document"]
	}
	out := map[string]interface{}{}
	for org, v := range doc {
		byNs, isMap := v.(map[string]interface{})
		if !isMap {
			out[org] = v
			continue
		}
		section := map[string]interface{}{}
		for ns, l := range byNs {
			list, isList := l.([]interface{})
			if !isList {
				section[ns] = l
				continue
			}
			entries := []interface{}{}
			for _, e := range list {
				if m, ok := e.(map[string]interface{}); ok {
					e = merge(base, m)
				}
				entries = append(entries, e)
			}
			section[ns] = entries
		}
		out[org] = section
	}
	fill, _ := d["fill"].(map[string]interface{})
	for _, org := range sortedKeys(fill) {
		section, _ := out[org].(map[string]interface{})
		if section == nil {
			section = map[string]interface{}{}
			out[org] = section
		}
		list, _ := section[org].([]interface{})
		n, _ := fill[org].(float64)
		for i := 1; i <= int(n); i++ {
			list = append(list, merge(base, map[string]interface{}{
				"name": fmt.Sprintf("c%d", i), "alias": fmt.Sprintf("a%d", i),
				"consumer": map[string]interface{}{"namespace": org},
				"binding":  map[string]interface{}{"path": fmt.Sprintf("mounted/data/%s/shared/binding-a%d/e1", org, i)},
			}))
		}
		section[org] = list
	}
	return out
}

// Every whole document of each file meets, per implementation of its capability, the verdict its chart gives:
// the same message, or none. Every implementation with rules is read by exactly one file.
func TestCheckDocumentAgreesWithTheCharts(t *testing.T) {
	rules := ruled(t)
	read := map[string]int{}
	for _, path := range contextCases {
		file := readCases(t, path)
		if len(file.Documents) == 0 {
			t.Fatalf("%s holds no document", path)
		}
		for impl, served := range rules {
			if served != file.Base["capability"] {
				continue
			}
			read[impl]++
			p, _, _, err := contextRule(impl)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range file.Documents {
				want, ok := d[impl].(string)
				if !ok {
					t.Fatalf("%s: document %q gives no verdict for %s", path, d["case"], impl)
				}
				release, _ := d["release"].(string)
				if release == "" {
					release = p.Namespace
				}
				got := ""
				if err := CheckDocument(impl, release, nil, document(file.Base, d)); err != nil {
					got = err.Error()
				}
				if got != want {
					t.Errorf("%s, document %q: CheckDocument answers %q; the chart answers %q", impl, d["case"], got, want)
				}
			}
		}
	}
	for impl := range rules {
		if read[impl] != 1 {
			t.Errorf("%s: read by %d files of cases, want 1", impl, read[impl])
		}
	}
	if err := CheckDocument("bp-postgres", "anywhere", nil, "not a map"); err != nil {
		t.Fatalf("an implementation with no such chart has no rule: %v", err)
	}
}

// The namespace a release with Contexts runs in is the chart's own default: the value at NamespaceValue of its
// values.yaml is the placement's namespace, the one the projection writes the release into.
func TestTheChartsNamespaceValueIsThePlacementsNamespace(t *testing.T) {
	for impl := range ruled(t) {
		p, _, _, err := contextRule(impl)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(chartDir(impl), "values.yaml")) // #nosec G304 -- a fixed path of the repository
		if err != nil {
			t.Fatal(err)
		}
		var v interface{}
		if err := yaml.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		for _, k := range strings.Split(p.Contexts.NamespaceValue, ".") {
			m, _ := v.(map[string]interface{})
			v = m[k]
		}
		if v != p.Namespace {
			t.Errorf("%s: values.yaml %s is %v; the placement's namespace is %s", impl, p.Contexts.NamespaceValue, v, p.Namespace)
		}
	}
}

var (
	failFormat = regexp.MustCompile(`fail \(?(?:printf )?"((?:[^"\\]|\\.)*)"`)
	failVerb   = regexp.MustCompile(`%[sqdv]`)
)

// failsOnTheContexts answers the format of every fail the chart of implementation can raise on its Contexts: the
// fails of its defines <chart>.entries and <chart>.contexts in templates/_helpers.tpl.
func failsOnTheContexts(t *testing.T, implementation string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chartDir(implementation), "templates", "_helpers.tpl")) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	in := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "{{- define ") {
			in = strings.Contains(line, `.entries"`) || strings.Contains(line, `.contexts"`)
		}
		if !in {
			continue
		}
		for _, m := range failFormat.FindAllStringSubmatch(line, -1) {
			out = append(out, strings.ReplaceAll(m[1], `\"`, `"`))
		}
	}
	return out
}

// failPattern is every message a fail's format can raise: a leading %s is the place of the Context
// (bp-<chart>: <list or section>[<i>]), another %s one word without a dot or a bracket, %q a quoted value, %d a
// number and %v one word.
func failPattern(implementation, format string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	if strings.HasPrefix(format, "%s") {
		b.WriteString(regexp.QuoteMeta(implementation+": ") + `[^ ]*\[[0-9]+\]`)
		format = format[2:]
	}
	last := 0
	for _, loc := range failVerb.FindAllStringIndex(format, -1) {
		b.WriteString(regexp.QuoteMeta(format[last:loc[0]]))
		switch format[loc[0]+1] {
		case 's':
			b.WriteString(`[^ .\[\]]*`)
		case 'q':
			b.WriteString(`"[^"]*"`)
		case 'd':
			b.WriteString(`-?[0-9]+`)
		default:
			b.WriteString(`[^ ]*`)
		}
		last = loc[1]
	}
	b.WriteString(regexp.QuoteMeta(format[last:]) + "$")
	return regexp.MustCompile(b.String())
}

// Every fail a chart can raise on its Contexts, per Context and over the whole document, is carried by a case of
// the shared file, and every refusal of a case is one fail of the chart: a fail added on one side only fails here.
func TestEveryChartFailOnTheContextsHasASharedCase(t *testing.T) {
	for impl, served := range ruled(t) {
		p, _, _, err := contextRule(impl)
		if err != nil {
			t.Fatal(err)
		}
		fails := failsOnTheContexts(t, impl)
		if len(fails) == 0 {
			t.Fatalf("%s: the chart's helper holds no fail on its Contexts", impl)
		}
		var messages []string
		for _, path := range contextCases {
			file := readCases(t, path)
			if file.Base["capability"] != served {
				continue
			}
			for _, c := range file.Cases {
				if v, _ := c[impl].(string); v != "" {
					messages = append(messages, fmt.Sprintf("%s: %s[0]: %s", impl, p.Contexts.List, v))
				}
			}
			for _, d := range file.Documents {
				if v, _ := d[impl].(string); v != "" {
					messages = append(messages, impl+": "+v)
				}
			}
		}
		carried := make([]int, len(fails))
		for _, m := range messages {
			var hit []int
			for i, f := range fails {
				if failPattern(impl, f).MatchString(m) {
					hit = append(hit, i)
				}
			}
			if len(hit) != 1 {
				t.Errorf("%s: the case's refusal %q is %d fails of the chart, want 1", impl, m, len(hit))
				continue
			}
			carried[hit[0]]++
		}
		for i, f := range fails {
			if carried[i] == 0 {
				t.Errorf("%s: the chart fails with %q and no case of the shared file carries it", impl, f)
			}
		}
		t.Logf("%s: %d fails on the Contexts, %d refusals of the shared cases", impl, len(fails), len(messages))
	}
}
