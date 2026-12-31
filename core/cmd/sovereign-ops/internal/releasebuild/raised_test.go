package releasebuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
)

const (
	gammaChart    = "platform/gamma/chart"
	gammaBuild    = "platform/gamma/Containerfile"
	gammaWorkflow = ".github/workflows/build-gamma.yaml"
	gammaList     = "ghcr.io/openova-io/gamma\t" + gammaWorkflow + "\t" + gammaBuild + "\n" +
		"ghcr.io/openova-io/model@" + modelDigest + "\t" + modelWorkflow + "\t" + modelFile + "\n"

	// An image whose digest its build file states.
	modelDigest   = "sha256:7777777777777777777777777777777777777777777777777777777777777777"
	modelWorkflow = ".github/workflows/mirror-models.yaml"
	modelFile     = "tools/models/models.json"
)

func write(t *testing.T, tree, name, text string) {
	t.Helper()
	p := filepath.Join(tree, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// raisedTree is the fixture tree with the chart gamma in it. The chart's image
// is ours, at the chart's appVersion, and a workflow builds that version.
func raisedTree(t *testing.T) string {
	t.Helper()
	tree := fixtureTree(t)
	if err := copyTree(filepath.Join(fixture, "charts", "bp-gamma-0.3.0"), filepath.Join(tree, gammaChart), ""); err != nil {
		t.Fatal(err)
	}
	change(t, filepath.Join(tree, gammaChart, "Chart.yaml"), "version: 0.3.0", "version: 0.3.0\nappVersion: 0.3.0")
	change(t, filepath.Join(tree, gammaChart, "templates/deployment.yaml"), "ghcr.io/fixture/gamma:0.3.0", "ghcr.io/openova-io/gamma:{{ .Values.tag | default .Chart.AppVersion }}")
	write(t, tree, gammaChart+"/values.yaml", "tag: \"\"\n")
	write(t, tree, gammaBuild, "FROM scratch\n")
	write(t, tree, gammaWorkflow, "on:\n  push:\n    paths:\n      - '"+gammaChart+"/Chart.yaml'\n")
	return tree
}

func commit(t *testing.T, tree string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "--all", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "t"}} {
		git := exec.Command("git", append([]string{"-C", tree}, args...)...) // #nosec G204 -- git with the arguments of the test
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

func TestChartCheckOfAPullRequest(t *testing.T) {
	raiseApp := func(tree string) {
		change(t, filepath.Join(tree, gammaChart, "Chart.yaml"), "appVersion: 0.3.0", "appVersion: 0.3.1")
	}
	image := func(old, text string) func(string) {
		return func(tree string) {
			raiseApp(tree)
			change(t, filepath.Join(tree, gammaChart, "templates/deployment.yaml"), old, text)
		}
	}
	// model makes the chart name the image model by digest, and lists it.
	model := func(digest string) func(string) {
		return func(tree string) {
			change(t, filepath.Join(tree, gammaChart, "templates/deployment.yaml"), "ghcr.io/openova-io/gamma:{{ .Values.tag | default .Chart.AppVersion }}", "ghcr.io/openova-io/model@"+digest)
			write(t, tree, modelFile, `{"digest": "`+modelDigest+`"}`)
			write(t, tree, modelWorkflow, "on:\n  push:\n    paths:\n      - 'tools/models/**'\n")
		}
	}
	and := func(edits ...func(string)) func(string) {
		return func(tree string) {
			for _, edit := range edits {
				edit(tree)
			}
		}
	}
	refused := errors.New("the token service https://ghcr.io/token answered 403 Forbidden")
	aside := filepath.Join(t.TempDir(), "chart")
	move := func(from, to string) {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	const passes = ": is built after the merge (" + gammaWorkflow + ", from " + gammaBuild + ")"
	for _, c := range []struct {
		name              string
		base, head, later func(tree string) // what the base, the change and a step after the checkout make of the tree
		answer            error             // what the registry answers, 404 by default
		pass              bool
		want              string
	}{
		{name: "the appVersion is raised", head: raiseApp, pass: true, want: "ghcr.io/openova-io/gamma:0.3.1" + passes},
		{name: "a value is raised, to the version the workflow states", pass: true, want: "ghcr.io/openova-io/gamma:v0.4.0-idc.1" + passes, head: func(tree string) {
			write(t, tree, gammaChart+"/values.yaml", "tag: v0.4.0-idc.1\n")
			write(t, tree, gammaWorkflow, "env:\n  GAMMA: v0.4.0-idc.1\n")
		}},
		{name: "the chart is new", pass: true, want: "ghcr.io/openova-io/gamma:0.3.0" + passes,
			base: func(tree string) { move(filepath.Join(tree, gammaChart), aside) },
			head: func(tree string) { move(aside, filepath.Join(tree, gammaChart)) }},
		{name: "the base names a longer version", pass: true, want: "ghcr.io/openova-io/gamma:0.3.1" + passes, head: raiseApp,
			base: func(tree string) { write(t, tree, "clusters/other.yaml", "image: ghcr.io/openova-io/gamma:0.3.10\n") }},
		{name: "a digest its build file states", pass: true, want: "ghcr.io/openova-io/model@" + modelDigest + ": is built after the merge (" + modelWorkflow + ", from " + modelFile + ")",
			head: model(modelDigest)},
		{name: "the package was never published, so the registry refuses it", pass: true, want: "ghcr.io/openova-io/model@" + modelDigest + ": is built after the merge", head: model(modelDigest), answer: refused},

		{name: "a digest with a typing mistake", want: "no build file of the tree states this one", head: model(dg("8"))},
		{name: "a refused digest that no build file states", want: "answered 403 Forbidden (and it is not built after the merge: a digest", head: model(dg("8")), answer: refused},
		{name: "the base states the digest", want: "the base names this digest already", head: model(modelDigest),
			base: func(tree string) { write(t, tree, modelFile, modelDigest) }},
		{name: "a list written after the checkout", want: "the change does not state this digest in " + modelFile,
			head:  and(model(modelDigest), func(tree string) { write(t, tree, modelFile, "{}") }),
			later: func(tree string) { write(t, tree, modelFile, modelDigest) }},
		{name: "a merge does not start the workflow of the digest", want: "a push that changes " + modelFile + " does not start " + modelWorkflow,
			head: and(model(modelDigest), func(tree string) {
				write(t, tree, modelWorkflow, "on:\n  pull_request:\n    paths:\n      - 'tools/models/**'\n  push:\n    paths:\n      - 'other/**'\n")
			})},
		{name: "a refused read of a package the base names", want: "ghcr.io/openova-io/gamma:0.3.1: the token service https://ghcr.io/token answered 403 Forbidden", head: raiseApp, answer: refused},
		{name: "the chart has the version at the base", want: "the base has this version already",
			head: func(tree string) { write(t, tree, "platform/gamma/main.go", "package main\n") }},
		{name: "another file of the base names the version", want: "the base names it already", head: raiseApp,
			base: func(tree string) { write(t, tree, "clusters/other.yaml", "image: ghcr.io/openova-io/gamma:0.3.1\n") }},
		{name: "a foreign image", want: "ghcr.io/fixture/gamma:0.3.1: the registry answered 404 Not Found (and it is not built after the merge: no workflow",
			head: image("ghcr.io/openova-io/gamma", "ghcr.io/fixture/gamma")},
		{name: "an image of ours no workflow builds", want: "ghcr.io/openova-io/delta:0.3.1: the registry answered 404 Not Found (and it is not built after the merge: no workflow",
			head: image("ghcr.io/openova-io/gamma", "ghcr.io/openova-io/delta")},
		{name: "a digest", want: "a digest is known only after its build", head: image(".Chart.AppVersion }}", ".Chart.AppVersion }}@"+dg("9"))},
		{name: "a version the template alone states", want: "the change does not raise the chart's appVersion or a value",
			head: image("{{ .Values.tag | default .Chart.AppVersion }}", "0.3.2")},
		{name: "a pin written after the checkout", want: "the change does not raise the chart's appVersion or a value", later: raiseApp},
		{name: "the build file is not in the tree", want: gammaBuild + ", from which " + gammaWorkflow + " builds it, is not in the tree", head: func(tree string) {
			raiseApp(tree)
			move(filepath.Join(tree, gammaBuild), filepath.Join(tree, "platform/gamma/Dockerfile"))
		}},
		{name: "the workflow takes its version from elsewhere", want: gammaWorkflow + " does not take this version from the chart", head: func(tree string) {
			raiseApp(tree)
			write(t, tree, gammaWorkflow, "on:\n  push:\n    paths: # not "+gammaChart+"/Chart.yaml\n      - 'other/"+gammaChart+"/Chart.yaml'\n")
		}},
		{name: "an answer that is not 404", want: "ghcr.io/openova-io/gamma:0.3.1: the registry answered 403 Forbidden", head: raiseApp, answer: errors.New("the registry answered 403 Forbidden")},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree, list := raisedTree(t), filepath.Join(t.TempDir(), "builds")
			for i, edit := range []func(string){c.base, c.head, c.later} {
				if edit != nil {
					edit(tree)
				}
				if i < 2 {
					commit(t, tree)
				}
			}
			if err := os.WriteFile(list, []byte(gammaList), 0o600); err != nil {
				t.Fatal(err)
			}
			d := testDeps(nil, "")
			if c.answer != nil {
				d.resolve = func(_ context.Context, r ref) (string, error) { return "", fmt.Errorf("%s: %w", r, c.answer) }
			}
			args := []string{"--tree", tree, "--chart", filepath.Join(tree, gammaChart)}
			ev, err := chartCheck(t.Context(), append(args, "--base", "HEAD^1", "--builds", list), io.Discard, d)
			got := strings.Join(ev, "\n")
			if c.pass && (err != nil || !strings.Contains(got, "0 image(s), each with a digest") || !strings.Contains(got, c.want)) {
				t.Errorf("got %q, %v; want %q", got, err, c.want)
			}
			if !c.pass && (err == nil || !strings.Contains(err.Error(), "the release cannot take the chart bp-gamma, 1 problems") || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("got %q, %v; want the error %q", got, err, c.want)
			}
			// Without a base the image must stand at its registry, whatever the change.
			if _, err := chartCheck(t.Context(), args, io.Discard, d); err == nil || !strings.Contains(err.Error(), "answered 40") || strings.Contains(err.Error(), "merge") {
				t.Errorf("without --base: %v", err)
			}
		})
	}
}

// A base or a list that cannot be read is an error, never an image that passes.
func TestChartCheckNeedsItsBaseAndTheBuilds(t *testing.T) {
	tree := raisedTree(t)
	commit(t, tree)
	list := func(text string) string {
		p := filepath.Join(t.TempDir(), "builds")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	outside := filepath.Join(fixture, "charts", "bp-gamma-0.3.0")
	for _, c := range []struct{ name, chart, base, builds, want string }{
		{"no such commit", filepath.Join(tree, gammaChart), "HEAD^1", list(gammaList), "HEAD^1"},
		{"an empty list", filepath.Join(tree, gammaChart), "HEAD", list(""), "is no line of image, workflow and build file"},
		{"a line without its build file", filepath.Join(tree, gammaChart), "HEAD", list("ghcr.io/openova-io/gamma\t" + gammaWorkflow + "\t\n"), "is no line of image, workflow and build file"},
		{"no list", filepath.Join(tree, gammaChart), "HEAD", filepath.Join(tree, "none"), "no such file"},
		{"a chart outside the tree", outside, "HEAD", list(gammaList), "is not in the tree"},
	} {
		ev, err := chartCheck(t.Context(), []string{"--tree", tree, "--chart", c.chart, "--base", c.base, "--builds", c.builds}, io.Discard, testDeps(registry(), ""))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, %v; want %q", c.name, ev, err, c.want)
		}
	}
}

// A registry that refuses the token of a package gives the answer that notHeld
// reads: the words are those of the package imageorigin.
func TestARefusedPackageIsReadFromTheAnswerOfTheAsker(t *testing.T) {
	tree := raisedTree(t)
	commit(t, tree)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="s",scope="p"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	rs := &resolver{imageorigin.New(imageorigin.Transport{Parent: "parent.invalid"}, nil)}
	rs.Base = func(string) string { return srv.URL }
	c := raise{tree: tree, base: "HEAD"}
	for repo, want := range map[string]bool{"openova-io/model": true, "openova-io/gamma": false} {
		r := ref{Host: "ghcr.io", Repo: repo, Tag: "1"}
		_, err := rs.Resolve(t.Context(), r)
		if err == nil || c.notHeld(t.Context(), r, err) != want {
			t.Errorf("%s: %v; want not held: %v", repo, err, want)
		}
	}
}
