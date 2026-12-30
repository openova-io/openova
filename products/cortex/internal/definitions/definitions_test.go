package definitions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/cortex/internal/ingest/web"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

const doc = `models: {embed: {alias: embed-default, dimensions: 1024}, chat: {alias: agent-fast}}
sources:
  - id: hr-policies
    title: HR policies
    connector: {type: upload}
    access: {readers: ["org:members"], managers: ["group:hr-admins"]}
  - id: board-papers
    title: Board papers
    connector: {type: upload}
    access: {readers: [], managers: ["user:secretary@acme.example"]}
`

func TestParse(t *testing.T) {
	defs, err := Parse([]byte(doc))
	if err != nil || len(defs) != 2 {
		t.Fatalf("got %+v, %v", defs, err)
	}
	if d := defs[0]; d.ID != "hr-policies" || d.Title != "HR policies" || !reflect.DeepEqual(d.Readers, []string{"org:members"}) ||
		!reflect.DeepEqual(d.Managers, []string{"group:hr-admins"}) || len(d.Digest) != 64 || d.Digest == defs[1].Digest {
		t.Fatalf("got %+v", defs)
	}
	// The same entries as JSON, keys in another order: the same digests.
	same, err := Parse([]byte(`{"sources":[{"access":{"managers":["group:hr-admins"],"readers":["org:members"]},"connector":{"type":"upload"},"title":"HR policies","id":"hr-policies"}]}`))
	if err != nil || same[0].Digest != defs[0].Digest {
		t.Fatalf("a change of layout changed the digest: %+v, %v", same, err)
	}
	changed, _ := Parse([]byte(strings.Replace(doc, "{type: upload}", "{type: upload}\n    chunk: {tokens: 256}", 1)))
	if changed[0].Digest == defs[0].Digest || changed[1].Digest != defs[1].Digest {
		t.Fatal("a change of one entry did not change its digest alone")
	}
	if defs, err := Parse([]byte("sources: []")); err != nil || len(defs) != 0 {
		t.Errorf("sources: []: %v, %v", defs, err)
	}
}

func TestParseRefuses(t *testing.T) {
	entry := func(s string) string {
		return "sources:\n  - " + strings.ReplaceAll(s, "\n", "\n    ") + "\n"
	}
	ok := "id: hr\ntitle: HR\nconnector: {type: upload}\naccess: {readers: [\"org:members\"], managers: [\"group:hr\"]}"
	var many strings.Builder
	many.WriteString("sources:\n")
	for i := 0; i <= MaxSources; i++ {
		fmt.Fprintf(&many, "  - {id: s%d, title: S, connector: {type: upload}, access: {readers: [], managers: [\"group:a\"]}}\n", i)
	}
	for what, d := range map[string]string{
		"a list":                   "- a",
		"an empty object":          "{}",
		"sources null":             "sources: null",
		"sources with no value":    "sources:",
		"models only":              "models: []",
		"a misspelt sources":       strings.Replace(entry(ok), "sources:", "source:", 1),
		"not YAML":                 "sources: [",
		"sources is an object":     "sources: {a: 1}",
		"an id of another form":    entry(strings.Replace(ok, "id: hr", "id: HR", 1)),
		"an id twice":              entry(ok) + "  - " + strings.ReplaceAll(ok, "\n", "\n    ") + "\n",
		"no title":                 entry(strings.Replace(ok, "title: HR", "title: \"\"", 1)),
		"a connector of no type":   entry(strings.Replace(ok, "{type: upload}", "{type: ftp}", 1)),
		"no connector":             entry(strings.Replace(ok, "connector: {type: upload}\n", "", 1)),
		"no readers":               entry(strings.Replace(ok, "readers: [\"org:members\"], ", "", 1)),
		"no manager":               entry(strings.Replace(ok, "[\"group:hr\"]", "[]", 1)),
		"org:members as manager":   entry(strings.Replace(ok, "group:hr\"]", "org:members\"]", 1)),
		"a reader with a space":    entry(strings.Replace(ok, "org:members", "group:a b", 1)),
		"a reader of another kind": entry(strings.Replace(ok, "org:members", "role:admin", 1)),
		"an agent of no org":       entry(strings.Replace(ok, "org:members", "agent:bot", 1)),
		"more than 500 sources":    many.String(),
	} {
		if defs, err := Parse([]byte(d)); err == nil {
			t.Errorf("%s: accepted %+v", what, defs)
		}
	}
	if _, err := Parse([]byte(entry(ok))); err != nil {
		t.Fatalf("the valid entry of this test was refused: %v", err)
	}
}

// applier records each version and fails while fail is above zero.
type applier struct {
	mu   sync.Mutex
	fail int
	got  chan []store.SourceDefinition
}

func (a *applier) ApplyDefinitions(_ context.Context, defs []store.SourceDefinition) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail > 0 {
		a.fail--
		return errors.New("the database is away")
	}
	a.got <- defs
	return nil
}

func TestLoader(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ConfigMapName, Namespace: "acme-cortex"}, Data: map[string]string{DataKey: doc}}
	client := fake.NewClientset(cm)
	a := &applier{fail: 2, got: make(chan []store.SourceDefinition, 10)}
	var mu sync.Mutex
	var lines []string
	l := NewLoader(client, "acme-cortex", ConfigMapName, a, func(f string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(f, v...))
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- l.Run(ctx) }()
	wait := func(what string) []store.SourceDefinition {
		t.Helper()
		select {
		case defs := <-a.got:
			return defs
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: nothing was applied", what)
			return nil
		}
	}
	if defs := wait("a version that failed twice"); len(defs) != 2 {
		t.Fatalf("applied %+v", defs)
	}
	<-l.Applied()
	update := func(data map[string]string) {
		cm = cm.DeepCopy()
		cm.Data = data
		if _, err := client.CoreV1().ConfigMaps("acme-cortex").Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	logged := func(want string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			mu.Lock()
			text := strings.Join(lines, "\n")
			mu.Unlock()
			if strings.Contains(text, want) {
				return
			}
		}
		t.Fatalf("no log line with %q", want)
	}
	update(map[string]string{DataKey: "sources: [{id: BAD}]"})
	logged("id does not match")
	update(map[string]string{"other": doc})
	logged("it has no key definitions.yaml")
	update(map[string]string{DataKey: "sources: []"})
	if defs := wait("the empty list after two refused versions"); len(defs) != 0 {
		t.Fatalf("applied %+v", defs)
	}
	if err := client.CoreV1().ConfigMaps("acme-cortex").Delete(context.Background(), ConfigMapName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	logged("was deleted; the sources in use stay")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case defs := <-a.got:
		t.Fatalf("a refused version or the deletion applied %+v", defs)
	default:
	}
	mu.Lock()
	defer mu.Unlock()
	text := strings.Join(lines, "\n")
	for _, want := range []string{"was not applied: the database is away; it is tried again", "refused ConfigMap acme-cortex/cortex-definitions",
		"it has no key definitions.yaml", "applied ConfigMap acme-cortex/cortex-definitions"} {
		if !strings.Contains(text, want) {
			t.Errorf("the log has no line with %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "HR policies") {
		t.Errorf("the log holds the document:\n%s", text)
	}
}

// TestParseChunkAndConnector reads the connector type and the chunk settings: a missing object
// or key takes the schema's default, null and values out of range are refused.
func TestParseChunkAndConnector(t *testing.T) {
	src := func(chunk string) string {
		return "sources:\n  - {id: hr, title: HR, connector: {type: git, git: {url: \"https://git.example.com/a/b.git\"}}, access: {readers: [], managers: [\"group:a\"]}" + chunk + "}\n"
	}
	for chunk, want := range map[string]store.ChunkSettings{"": {Tokens: 512, Overlap: 64}, ", chunk: {}": {Tokens: 512, Overlap: 64},
		", chunk: {tokens: 256}": {Tokens: 256, Overlap: 64}, ", chunk: {tokens: 2048, overlap: 0}": {Tokens: 2048, Overlap: 0}} {
		defs, err := Parse([]byte(src(chunk)))
		if err != nil || defs[0].Chunk != want || defs[0].Connector != "git" {
			t.Errorf("%q: %+v, %v; want %+v and connector git", chunk, defs, err, want)
		}
	}
	for _, chunk := range []string{", chunk: null", ", chunk: {tokens: null}", ", chunk: {overlap: null}", ", chunk: []", ", chunk: {tokens: 64}",
		", chunk: {tokens: 4096}", ", chunk: {tokens: 128, overlap: 128}", ", chunk: {overlap: 300}", ", chunk: {tokens: 12.5}", ", chunk: {size: 512}"} {
		if defs, err := Parse([]byte(src(chunk))); err == nil {
			t.Errorf("%q: accepted %+v", chunk, defs)
		}
	}
}

// TestGitBlock reads the git block of a git source into Config, with the ref's default, and
// refuses an address or a ref the connector's rules refuse, a userinfo, a missing block, a block
// on another connector and a credential that is not a secret's name.
func TestGitBlock(t *testing.T) {
	src := func(conn string) string {
		return "sources:\n  - {id: hr, title: HR, connector: " + conn + ", access: {readers: [], managers: [\"group:a\"]}}\n"
	}
	defs, err := Parse([]byte(src(`{type: git, credential: hr-git, git: {url: "https://git.example.com/a/b.git", paths: ["docs/**"]}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"url":"https://git.example.com/a/b.git","ref":"main","paths":["docs/**"],"credential":"hr-git"}`; string(defs[0].Config) != want {
		t.Errorf("config %s; want %s", defs[0].Config, want)
	}
	if defs, err := Parse([]byte(src(`{type: upload}`))); err != nil || defs[0].Config != nil {
		t.Errorf("upload: %+v, %v; want no config", defs, err)
	}
	for _, conn := range []string{`{type: git}`, `{type: git, git: {url: "http://git.example.com/a.git"}}`,
		`{type: git, git: {url: "https://u:p@git.example.com/a.git"}}`, `{type: git, git: {url: "https://10.0.0.1/a.git"}}`,
		`{type: git, git: {url: "https://git.example.com/a.git", ref: "--upload-pack=x"}}`,
		`{type: git, git: {url: "https://git.example.com/a.git", paths: ["../x"]}}`,
		`{type: git, credential: "A b", git: {url: "https://git.example.com/a.git"}}`,
		`{type: git, git: {url: "https://git.example.com/a.git", credential: "x"}}`,
		`{type: upload, git: {url: "https://git.example.com/a.git"}}`, `{type: web, credential: x}`} {
		if defs, err := Parse([]byte(src(conn))); err == nil {
			t.Errorf("%s: accepted %+v", conn, defs)
		}
	}
}

// TestWebBlockAndSchedule reads the web block of a web source into Config and admits a schedule
// on a git or web source; it refuses a web source without addresses, addresses the connector's
// rules refuse, two addresses of one item, a block of another connector, a schedule on an upload
// source and a schedule Kubernetes would not read the same way.
func TestWebBlockAndSchedule(t *testing.T) {
	src := func(conn string) string {
		return "sources:\n  - {id: hr, title: HR, connector: " + conn + ", access: {readers: [], managers: [\"group:a\"]}}\n"
	}
	block := `web: {urls: ["https://docs.example.com/guide/", "https://docs.example.com/"]}`
	defs, err := Parse([]byte(src(`{type: web, schedule: "* * * * *", ` + block + `}`)))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"urls":["https://docs.example.com/guide/","https://docs.example.com/"]}`; defs[0].Connector != "web" || string(defs[0].Config) != want {
		t.Errorf("%s config %s; want web and %s", defs[0].Connector, defs[0].Config, want)
	}
	manual, err := Parse([]byte(src(`{type: web, ` + block + `}`)))
	if err != nil || manual[0].Digest == defs[0].Digest {
		t.Errorf("a source without a schedule: %v; its digest must differ from the scheduled one", err)
	}
	for _, s := range []string{"*/15 * * * *", "0 2 * * 1-5", "5,35 0-23/2 1,15 1-12 0", "59 23 31 12 6"} {
		if _, err := Parse([]byte(src(`{type: git, schedule: "` + s + `", git: {url: "https://git.example.com/a.git"}}`))); err != nil {
			t.Errorf("schedule %q: %v", s, err)
		}
	}
	many := make([]string, web.MaxURLs+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"https://docs.example.com/p%d"`, i)
	}
	const urls = `: connector.web.urls: connector: refused by rule `
	for conn, want := range map[string]string{
		`{type: web}`:                  `: a web source needs connector.web with its urls`,
		`{type: web, web: {urls: []}}`: urls + "8: a web source names at least one address",
		`{type: web, web: {}}`:         urls + "8: a web source names at least one address",
		`{type: web, web: {urls: ["http://docs.example.com/a"]}}`:                                 urls + "1: ",
		`{type: web, web: {urls: ["https://10.0.0.1/a"]}}`:                                        urls + "2: ",
		`{type: web, web: {urls: ["https://docs.example.com/a?b=c"]}}`:                            urls + "6: ",
		`{type: web, web: {urls: ["https://u@docs.example.com/a"]}}`:                              urls + "1: ",
		`{type: web, web: {urls: ["https://docs.example.com/a", "https://docs.example.com/a/"]}}`: urls + "7: two addresses name the item docs.example.com/a",
		`{type: web, web: {urls: [` + strings.Join(many, ", ") + `]}}`:                            urls + fmt.Sprintf("8: a web source names at most %d addresses", web.MaxURLs),
		`{type: web, git: {url: "https://git.example.com/a.git"}, ` + block + `}`:                 `: connector.git and connector.credential are for a git source, not web`,
		`{type: web, credential: x, ` + block + `}`:                                               `: connector.git and connector.credential are for a git source, not web`,
		`{type: git, git: {url: "https://git.example.com/a.git"}, ` + block + `}`:                 `: connector.web is for a web source, not git`,
		`{type: upload, ` + block + `}`:                                                           `: connector.git, connector.web and connector.credential are not for a source of type upload`,
		`{type: upload, schedule: "* * * * *"}`:                                                   `: connector.schedule is for a git or web source, not upload`,
	} {
		defs, err := Parse([]byte(src(conn)))
		if err == nil || !strings.HasPrefix(err.Error(), `definitions: sources[0] "hr"`+want) {
			t.Errorf("%.80s: gave %+v, %v; want the refusal %q", conn, defs, err, want)
		}
	}
	for _, s := range []string{"* * * *", "* * * * * *", "@hourly", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 7", "* * * * MON", "*/0 * * * *", "5-1 * * * *", "*  * * * *", " * * * * *", "TZ=UTC * * * * *", "1,,2 * * * *"} {
		if defs, err := Parse([]byte(src(`{type: web, schedule: "` + s + `", ` + block + `}`))); err == nil {
			t.Errorf("schedule %q: accepted %+v", s, defs)
		}
	}
}
