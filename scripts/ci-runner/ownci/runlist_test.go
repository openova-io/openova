package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const machineLimit = "4h"

// listView is what the two commands make of one push-run.txt text: the refusal, or the
// workflows `ownci publishes` sees run in their order and the limit the runner gives each
// workflow a line names.
type listView struct {
	err    string
	order  []string
	limits map[string]string
}

// viewBoth reads text as `ownci publishes` does (readRunList) and as the runner does
// (runTimeout, push mode, once for every workflow any line names and one no line names), and
// fails the test wherever the two differ: one refuses and the other takes it, they refuse with
// different words, or the runner gives a limit to a workflow publishes does not see run.
func viewBoth(t *testing.T, text string) listView {
	t.Helper()
	p := filepath.Join(t.TempDir(), "push-run.txt")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, order, perr := readRunList(p, map[string]bool{})
	v := listView{order: order, limits: map[string]string{}}
	if perr != nil {
		v.err = perr.Error()
	}
	names := []string{"absent.yaml"}
	for _, w := range strings.Fields(text) {
		w = strings.TrimPrefix(w, "#")
		if strings.HasSuffix(w, ".yml") || strings.HasSuffix(w, ".yaml") {
			names = append(names, w)
		}
	}
	for _, w := range names {
		var out, errb bytes.Buffer
		code := runTimeout([]string{"-list", p, "-workflow", w, "-event-name", "push", "-default", machineLimit}, &out, &errb)
		switch {
		case perr != nil:
			if code != 2 || out.Len() != 0 || errb.String() != "run-workflow: "+v.err+"\n" {
				t.Errorf("%q: publishes refuses it (%s); the runner, for %s: exit %d out %q err %q", text, v.err, w, code, out.String(), errb.String())
			}
		case code != 0:
			t.Errorf("%q: publishes takes it; the runner refuses %s: exit %d err %q", text, w, code, errb.String())
		default:
			limit := strings.TrimSpace(out.String())
			if limit != machineLimit && !slices.Contains(order, w) {
				t.Errorf("%q: the runner gives %s the limit %s, but publishes does not see it run", text, w, limit)
			}
			v.limits[w] = limit
		}
	}
	return v
}

// The chain stops at the first workflow that fails, so the guide names each one a push starts
// behind the last image build, in push-run.txt beside that build's line and in the README.
func TestTheGuideNamesWhatAFailingLastBuildStops(t *testing.T) {
	const last = "build-projector.yaml"
	list, err := os.ReadFile("../push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _, order, err := readRunList("../push-run.txt", map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	at := slices.Index(order, last)
	if at < 0 {
		t.Fatalf("push-run.txt does not run %s", last)
	}
	comment, _, _ := strings.Cut(string(list), "\n"+last+"\n")
	comment = comment[strings.LastIndex(comment, ".yaml\n")+1:]
	_, about, _ := strings.Cut(string(readme), "`"+last+"` runs too")
	about, _, _ = strings.Cut(about, "\n  Nineteen more")
	dir := filepath.Join(repoTree(t), ".github", "workflows")
	stopped := 0
	for _, w := range order[at+1:] {
		raw, err := yqJSON(filepath.Join(dir, w))
		if err != nil {
			t.Fatal(err)
		}
		var wf workflow
		if err := json.Unmarshal(raw, &wf); err != nil {
			t.Fatal(err)
		}
		on, err := parseOn(wf.On)
		if err != nil {
			t.Fatal(err)
		}
		if _, push := on["push"]; !push {
			continue
		}
		stopped++
		for name, text := range map[string]string{"push-run.txt": comment, "README.md": about} {
			if !strings.Contains(text, w) {
				t.Errorf("%s does not say at %s that a failure of it stops %s", name, last, w)
			}
		}
	}
	if stopped == 0 && strings.Contains(comment, "stops") {
		t.Errorf("no push starts a workflow behind %s, and push-run.txt says that one is stopped", last)
	}
}

// Every line of the runner's own list, alone, and the whole list: both commands take each and
// see the same workflows run.
func TestPushRunListOneReadingForBoth(t *testing.T) {
	b, err := os.ReadFile("../push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for i, l := range strings.Split(string(b), "\n") {
		v := viewBoth(t, l+"\n")
		if v.err != "" {
			t.Errorf("push-run.txt line %d %q: %s", i+1, l, v.err)
		}
		want = append(want, v.order...)
	}
	all := viewBoth(t, string(b))
	if all.err != "" || len(all.order) == 0 || !slices.Equal(all.order, want) {
		t.Fatalf("the whole list: err %q, runs %v; line by line: %v", all.err, all.order, want)
	}
}

func TestRunListLinesBothRead(t *testing.T) {
	const takes = "a run line takes the workflow and at most one timeout=<n><s|m|h|d>"
	const form = "not a whole number followed by s, m, h or d"
	const bound = "above the tool's bound of 12h (a flight is hours, not days)"
	for _, c := range []struct {
		text, err string
		order     []string
		limits    map[string]string
	}{
		// Refused by both, in the same words.
		{text: "a.yaml timeout=1h timeout=2h\n", err: `push-run.txt line 1: "a.yaml timeout=1h timeout=2h": ` + takes},
		{text: "a.yaml extra\n", err: `push-run.txt line 1: "a.yaml extra": ` + takes},
		{text: "a.yaml retries=3\n", err: `push-run.txt line 1: "a.yaml retries=3": ` + takes},
		{text: "a.yaml # the reason\n", err: `push-run.txt line 1: "a.yaml # the reason": ` + takes},
		{text: "a.yaml TIMEOUT=1h\n", err: `push-run.txt line 1: "a.yaml TIMEOUT=1h": ` + takes},
		{text: "a.yaml timeout=\n", err: "push-run.txt line 1: timeout= for a.yaml: " + form},
		{text: "a.yaml timeout=0h\n", err: "push-run.txt line 1: timeout=0h for a.yaml: " + form},
		{text: "a.yaml timeout=1.5h\n", err: "push-run.txt line 1: timeout=1.5h for a.yaml: " + form},
		{text: "a.yaml timeout=1000h\n", err: "push-run.txt line 1: timeout=1000h for a.yaml: " + bound},
		{text: "a.yaml timeout=999999d\n", err: "push-run.txt line 1: timeout=999999d for a.yaml: " + bound},
		{text: "a.yaml timeout=99999999999999999999h\n", err: "push-run.txt line 1: timeout=99999999999999999999h for a.yaml: " + bound},
		{text: "a.yaml\nb.yaml\na.yaml timeout=1h\n", err: "push-run.txt line 3: a.yaml is listed twice (lines 1 and 3): one run line a workflow"},
		{text: "b.yaml timeout=2h\n# c.yaml why\na.yaml x\n", err: `push-run.txt line 3: "a.yaml x": ` + takes},
		// Taken by both, the same way.
		{text: "a.yaml timeout=1h\r\n", order: []string{"a.yaml"}, limits: map[string]string{"a.yaml": "1h"}},
		{text: "  a.yaml   timeout=12h  \n", order: []string{"a.yaml"}, limits: map[string]string{"a.yaml": "12h"}},
		{text: "a.yaml timeout=720m", order: []string{"a.yaml"}, limits: map[string]string{"a.yaml": "720m"}},
		{text: "#a.yaml timeout=1h\n", limits: map[string]string{"a.yaml": machineLimit}},
		{text: "# a.yaml the runner must not run it\n", limits: map[string]string{"a.yaml": machineLimit}},
		{text: "a.yaml\n\nb.yml timeout=90m\n# c.yaml why\n", order: []string{"a.yaml", "b.yml"}, limits: map[string]string{"a.yaml": machineLimit, "b.yml": "90m", "c.yaml": machineLimit}},
	} {
		v := viewBoth(t, c.text)
		if v.err != c.err {
			t.Errorf("%q: refused with %q, want %q", c.text, v.err, c.err)
			continue
		}
		if c.err != "" {
			continue
		}
		if !slices.Equal(v.order, c.order) {
			t.Errorf("%q: runs %v, want %v", c.text, v.order, c.order)
		}
		for w, want := range c.limits {
			if v.limits[w] != want {
				t.Errorf("%q: %s gets %q, want %q", c.text, w, v.limits[w], want)
			}
		}
	}
}

// The bound is one constant, read by the parser: 12h is the longest a line may state.
func TestRunListBoundIsTwelveHours(t *testing.T) {
	if maxTimeout.String() != "12h0m0s" {
		t.Fatalf("maxTimeout is %s; the design's flight (240 + 300 min) with room is 12h", maxTimeout)
	}
	for v, want := range map[string]bool{"12h": true, "720m": true, "43200s": true, "13h": false, "721m": false, "43201s": false, "1d": false} {
		if form, bound := limitOK(v); !form || bound != want {
			t.Errorf("limitOK(%s) = %v, %v; want true, %v", v, form, bound, want)
		}
	}
}
