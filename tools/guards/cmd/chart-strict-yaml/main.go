// Command chart-strict-yaml refuses a published chart that renders a manifest in
// which a mapping key stands twice (FND-611).
//
// Helm renders such a manifest without a word, and a test that reads it with a
// lenient parser keeps the last value. The delivery engine does not: Flux's
// helm-controller passes every render through its post-renderer, whose YAML
// parse stops with `mapping key "x" already defined at line n`, so the release
// fails on the installation, after the chart was published.
//
// Charts: every chart a release publishes, by the list the release cut itself
// uses (internal/publishedcharts). Each is rendered, hooks, tests and crds/
// included, at these value sets:
//
//   - its defaults, in the form of the smoke render of blueprint-release.yaml;
//   - the settings scripts/netpol-render-inputs.json records for it (an entry
//     that names a kit release is rendered with the kit);
//   - every values file it carries (ci/*-values.yaml, values-*.yaml);
//   - what each kit release of it hands it (spec.values and the ConfigMaps of
//     spec.valuesFrom), for the shared kit and each pack's own, at the values of
//     each pack (internal/kitunits), for one region and for the primary and the
//     secondary of two regions, each with the zone of the provider and with a
//     zone of its own (ownZone).
//
// A render that fails is a finding too, with one exception: a chart that asks
// for a value its defaults leave empty may fail at its defaults when it renders
// at another set; the guard prints it as a note.
//
// allowed.json beside this file lists the known findings, each with what removes
// it. An entry that matches no finding fails the guard, so the list only shrinks.
//
// The guard is stricter than the engine at one place: it refuses a key that stands
// twice in an object's own metadata.annotations, where the engine keeps the last.
//
// Not read: a value that exists only on an installation (a `lookup`, a Secret of
// spec.valuesFrom), a value set only a chart's test script writes, and a release
// suspended in a value set.
//
// Usage, from tools/guards (it needs git, bash, Go, helm and yq, mikefarah v4):
//
//	go run ./cmd/chart-strict-yaml [-root <tree>] [-allowed <file>]
//
// Exit codes: 0 no finding beyond the list; 1 a finding or a stale entry; 2
// nothing could be judged (a tool, the kit, a value set or a dependency is missing).
package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

//go:embed allowed.json
var allowedHere []byte

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, "chart-strict-yaml: "+format+"\n", args...)
}

// finding is one key that stands twice, or one render that fails (problem).
type finding struct {
	Chart    string `json:"chart"`
	Document string `json:"document"` // Kind/name, the release's name as <release>
	Key      string `json:"key"`
	Removes  string `json:"removedBy,omitempty"`

	source, problem string
}

// id names the fault, whatever value set shows it.
func (f finding) id() string { return f.Chart + " | " + f.Document + " | " + f.Key }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("chart-strict-yaml", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the tree whose charts are judged (default: the top of the Git work tree)")
	list := flags.String("allowed", "", "the list of known findings (default: allowed.json of the guard)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	code, err := guard(*root, *list, out)
	if err != nil {
		say(errw, "%v", err)
		return 2
	}
	return code
}

func guard(root, list string, out io.Writer) (int, error) {
	text := allowedHere
	if list != "" {
		b, err := os.ReadFile(list) // #nosec G304 -- the file the caller names
		if err != nil {
			return 0, err
		}
		text = b
	}
	var allowed []finding
	if err := json.Unmarshal(text, &allowed); err != nil {
		return 0, fmt.Errorf("the list of known findings: %w", err)
	}
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return 0, fmt.Errorf("the top of the Git work tree: %w", err)
	}
	self := strings.TrimSpace(string(top))
	if root == "" {
		root = self
	}
	work, err := os.MkdirTemp("", "chart-strict-yaml-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	e := &env{root: root, self: self, work: work}
	renders, err := e.plan()
	if err != nil {
		return 0, err
	}
	if err := e.renderAll(renders); err != nil {
		return 0, err
	}
	return report(out, renders, allowed), nil
}

// report prints each fault once with the value sets that show it, holds the
// faults against the list, and returns the exit code.
func report(out io.Writer, renders []*render, allowed []finding) int {
	renderedOnce, charts, sets := map[string]bool{}, map[string]bool{}, 0
	for _, r := range renders {
		charts[r.chart] = true
		sets += len(r.sets)
		if r.failed == nil {
			renderedOnce[r.chart] = true
		}
	}
	faults, shownAt := map[string]finding{}, map[string][]string{}
	for _, r := range renders {
		found := r.found
		if r.failed != nil {
			if r.defaults && renderedOnce[r.chart] {
				say(out, "NOTE %s does not render at its defaults, and does at another value set: %v", r.chart, r.failed)
				continue
			}
			found = []finding{{Chart: r.chart, Document: "-", Key: "render", problem: r.failed.Error()}}
		}
		for _, f := range found {
			if _, seen := faults[f.id()]; !seen {
				faults[f.id()] = f
			}
			shownAt[f.id()] = append(shownAt[f.id()], r.sets...)
		}
	}
	ids := make([]string, 0, len(faults))
	for id := range faults {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	known, stale, refused := map[string]string{}, 0, 0
	for _, a := range allowed {
		if _, there := faults[a.id()]; !there || a.Removes == "" {
			stale++
			say(out, "STALE the entry %q of allowed.json matches no finding, or names nothing that removes it: delete it", a.id())
		}
		known[a.id()] = a.Removes
	}
	for _, id := range ids {
		f, word := faults[id], "FINDING"
		if by, listed := known[id]; listed {
			word = "KNOWN (" + by + ")"
		} else {
			refused++
		}
		if f.problem != "" {
			say(out, "%s %s does not render: %s [%s]", word, f.Chart, f.problem, strings.Join(shownAt[id], "; "))
			continue
		}
		say(out, "%s %s: %s: the key %s stands twice; %s [%s]", word, f.Chart, f.Document, f.Key, f.source, strings.Join(shownAt[id], "; "))
	}
	say(out, "%d chart(s) at %d value set(s), %d different render(s); %d finding(s), %d known, %d stale entry(ies).",
		len(charts), sets, len(renders), refused, len(ids)-refused, stale)
	if refused+stale > 0 {
		return 1
	}
	return 0
}

var sourceLine = regexp.MustCompile(`(?m)^# Source: (\S+)`)

// judge finds every key that stands twice in the documents of one render.
func (e *env) judge(chart, release string, text []byte) ([]finding, error) {
	all, err := e.duplicates(text)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	// Only now document by document, for the template each one comes from.
	var out []finding
	for _, part := range bytes.Split(append([]byte("\n"), text...), []byte("\n---\n")) {
		found, err := e.duplicates(part)
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			f.Chart = chart
			f.Document = strings.Replace(f.Document, "/"+release, "/<release>", 1)
			if m := sourceLine.FindSubmatch(part); m != nil {
				f.source = string(m[1])
			}
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("a key stands twice, and no single document of the render shows it")
	}
	return out, nil
}

// duplicates reads YAML through yq, which hands on a mapping as it is written:
// in its JSON a key that stands twice stands twice. encoding/json would keep the
// last one, so the objects are walked token by token.
func (e *env) duplicates(yaml []byte) ([]finding, error) {
	b, err := e.cmd(yaml, "", nil, "yq", "-o=json", "-I=0", ".", "-")
	if err != nil {
		return nil, err
	}
	var out []finding
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	for {
		w := walker{d: d, twice: map[string]bool{}}
		if err := w.value(""); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		for _, key := range w.keys {
			out = append(out, finding{Document: w.kind + "/" + w.name, Key: key})
		}
	}
}

// walker reads one JSON value and keeps the path of each key that stands twice.
type walker struct {
	d          *json.Decoder
	keys       []string
	twice      map[string]bool
	kind, name string
}

var plainKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (w *walker) value(path string) error {
	t, err := w.d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for w.d.More() {
			k, err := w.d.Token()
			if err != nil {
				return err
			}
			key := fmt.Sprint(k)
			at := key
			if !plainKey.MatchString(key) {
				at = fmt.Sprintf("%q", key)
			}
			if path != "" {
				at = path + "." + at
			}
			if seen[key] && !w.twice[at] {
				w.twice[at] = true
				w.keys = append(w.keys, at)
			}
			seen[key] = true
			if err := w.value(at); err != nil {
				return err
			}
		}
		_, err = w.d.Token()
	case json.Delim('['):
		for i := 0; w.d.More(); i++ {
			if err := w.value(fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err = w.d.Token()
	default:
		switch path {
		case "kind":
			w.kind = fmt.Sprint(t)
		case "metadata.name":
			w.name = fmt.Sprint(t)
		}
	}
	return err
}
