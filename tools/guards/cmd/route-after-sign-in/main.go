// Command route-after-sign-in holds that no application a customer can install opens to
// the public before it is installed and its sign-in is set.
//
// A public route exists from the first second of an installation: Helm applies it with
// everything else, long before a hook has installed the application or the sign-in client
// has its secret. An application that shows its installer meanwhile gives itself to
// whoever comes first. So the application itself, or the gate before it, has to stay
// closed until then, and a test of its chart has to prove that.
//
// The rule: every Blueprint of class application, ai-service or data-service whose chart
// renders a public route (HTTPRoute, GRPCRoute, TLSRoute, TCPRoute or Ingress) from a
// template of its own has exactly one entry in register.json, and the entry names either
//
//	test    the test of that chart that proves it, a script that renders the chart, or
//	public  that the application has no sign-in by design,
//
// and says why in one sentence. An entry without such a chart is stale and red as well.
//
// What it does not see: a route of a subchart, and whether the named test is a good one.
// A Blueprint served through platform/oidc-gate has no route of its own; the gate is what
// is reachable there, and it lets nobody pass without a sign-in.
//
// Run: cd tools/guards && go run ./cmd/route-after-sign-in
//
// Exit 0: the rule holds. Exit 1: a finding. Exit 2: the tree could not be read.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/publishedcharts"
)

const (
	catalogFile  = "products/catalyst/bootstrap/api/internal/catalog/blueprints.json"
	registerFile = "tools/guards/cmd/route-after-sign-in/register.json"
)

var (
	// installable are the classes a customer can install.
	installable = map[string]bool{"application": true, "ai-service": true, "data-service": true}

	routeKind = regexp.MustCompile(`(?m)^\s*kind:\s*["']?(HTTPRoute|GRPCRoute|TLSRoute|TCPRoute|Ingress)["']?\s*$`)
	renders   = regexp.MustCompile(`(?m)^[^#\n]*(helm|HELM[A-Z_]*)["}]*\s+template\b`)
)

type entry struct {
	Blueprint string `json:"blueprint"`
	Test      string `json:"test,omitempty"`
	Public    bool   `json:"public,omitempty"`
	Why       string `json:"why"`
}

type register struct {
	Comment string  `json:"comment"`
	Entries []entry `json:"entries"`
}

type catalog struct {
	Blueprints []struct {
		ID    string `json:"id"`
		Class string `json:"class"`
	} `json:"blueprints"`
}

func readJSON(root, name string, into any) error {
	text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 -- a fixed file of the tree
	if err != nil {
		return err
	}
	if err := json.Unmarshal(text, into); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// routeOf is the first template of the chart that renders a public route, "" without one.
// The chart's Helm test hooks are no part of an installation.
func routeOf(root, chart string) (string, error) {
	templates := filepath.Join(root, filepath.FromSlash(chart), "templates")
	found := ""
	err := filepath.WalkDir(templates, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			if name == templates && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			if d.Name() == "tests" {
				return filepath.SkipDir
			}
			return nil
		}
		text, err := os.ReadFile(name) // #nosec G304 -- a file below the chart
		if err != nil {
			return err
		}
		if found == "" && routeKind.Match(text) {
			rel, err := filepath.Rel(root, name)
			if err != nil {
				return err
			}
			found = filepath.ToSlash(rel)
		}
		return nil
	})
	return found, err
}

// check returns the findings and the number of charts the rule was held against.
func check(root string) ([]string, int, error) {
	var cat catalog
	if err := readJSON(root, catalogFile, &cat); err != nil {
		return nil, 0, err
	}
	var reg register
	if err := readJSON(root, registerFile, &reg); err != nil {
		return nil, 0, err
	}
	folders, err := publishedcharts.Folders(root)
	if err != nil {
		return nil, 0, err
	}

	var findings []string
	entries := map[string]entry{}
	for _, e := range reg.Entries {
		if _, twice := entries[e.Blueprint]; twice {
			findings = append(findings, e.Blueprint+": two entries in "+registerFile)
		}
		entries[e.Blueprint] = e
	}

	held := 0
	routed := map[string]bool{}
	for _, b := range cat.Blueprints {
		chart, published := folders[b.ID]
		if !installable[b.Class] || !published {
			continue
		}
		route, err := routeOf(root, chart)
		if err != nil {
			return nil, 0, err
		}
		if route == "" {
			continue
		}
		held++
		routed[b.ID] = true
		e, ok := entries[b.ID]
		if !ok {
			findings = append(findings, fmt.Sprintf("%s: %s opens a public route, and no entry in %s names the test that proves the application is closed until it is installed and its sign-in is set", b.ID, route, registerFile))
			continue
		}
		if f := checkEntry(root, chart, e); f != "" {
			findings = append(findings, b.ID+": "+f)
		}
	}
	for id := range entries {
		if !routed[id] {
			findings = append(findings, id+": the entry in "+registerFile+" is stale, no installable Blueprint of this name renders a public route")
		}
	}
	if held == 0 {
		return nil, 0, errors.New("no installable Blueprint with a public route was found: the guard reads the wrong tree")
	}
	sort.Strings(findings)
	return findings, held, nil
}

// checkEntry says what is wrong with one entry, "" when nothing is.
func checkEntry(root, chart string, e entry) string {
	if strings.TrimSpace(e.Why) == "" {
		return "the entry does not say why"
	}
	if (e.Test != "") == e.Public {
		return "the entry names a test or says public, one of the two"
	}
	if e.Public {
		return ""
	}
	if path.Dir(e.Test) != chart+"/tests" || path.Ext(e.Test) != ".sh" {
		return fmt.Sprintf("the test %s is not a script in %s/tests, where the release of the chart runs it", e.Test, chart)
	}
	text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(e.Test))) // #nosec G304 -- held below the chart above
	if err != nil {
		return "the test " + e.Test + " cannot be read"
	}
	if !renders.Match(text) {
		return "the test " + e.Test + " does not render the chart"
	}
	return ""
}

func run(root string, out, errOut io.Writer) int {
	findings, held, err := check(root)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "route-after-sign-in:", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(out, "::error::"+f)
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(out, "route-after-sign-in: %d findings in %d charts with a public route\n", len(findings), held)
		return 1
	}
	_, _ = fmt.Fprintf(out, "route-after-sign-in: %d charts with a public route, each closed until its sign-in is set\n", held)
	return 0
}

func main() { os.Exit(run(filepath.Join("..", ".."), os.Stdout, os.Stderr)) }
