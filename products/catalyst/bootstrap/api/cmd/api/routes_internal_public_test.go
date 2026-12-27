package main

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestInternalRoutesAreClosedOrDeclared: the public hosts send /api/ to this
// API, so a new internal route is reachable from outside unless every public
// route closes its path. Each registered route under /api/v1/internal/ needs
// exactly one line in testdata/internal-routes.txt: `closed` (the tests of the
// public routes then want the rule without a backend) or `outside` (who calls
// it over a public host). A line without a route is red too.
func TestInternalRoutesAreClosedOrDeclared(t *testing.T) {
	raw, err := os.ReadFile("testdata/internal-routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	used := map[string]int{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 3 || (f[0] != "closed" && f[0] != "outside") {
			t.Fatalf("line %q: want `closed <prefix> <caller>` or `outside <path> <caller>`", line)
		}
		if kind[f[1]] != "" {
			t.Fatalf("%s has two lines", f[1])
		}
		kind[f[1]] = f[0]
	}
	err = chi.Walk(buildRouter(goldenDeps()), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(path, "/api/v1/internal/") {
			return nil
		}
		var lines []string
		for p, k := range kind {
			if path == p || (k == "closed" && strings.HasPrefix(path, p+"/")) {
				lines = append(lines, p)
				used[p]++
			}
		}
		if len(lines) != 1 {
			t.Errorf("%s %s has the lines %v in testdata/internal-routes.txt, want exactly one: an internal route is open to the internet unless the public routes close it", method, path, lines)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for p := range kind {
		if used[p] == 0 {
			t.Errorf("testdata/internal-routes.txt names %s, which the API does not register", p)
		}
	}
}
