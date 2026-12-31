package main

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestInternalRoutesAreClosedOrDeclared: every public route closes the whole
// prefix /api/v1/internal and opens single paths. Each registered route under
// the prefix needs exactly one line in testdata/internal-routes.txt: `closed`
// (called inside the cluster only) or `outside` (the tests of the public routes
// then want this path opened on the kind of host the line names, and on no
// other). A line without a route is red too.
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
		closed := len(f) >= 3 && f[0] == "closed"
		outside := len(f) >= 4 && f[0] == "outside" && (f[2] == "api" || f[2] == "console")
		if !closed && !outside {
			t.Fatalf("line %q: want `closed <prefix> <caller>` or `outside <path> <api|console> <caller>`", line)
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
			t.Errorf("%s %s has the lines %v in testdata/internal-routes.txt, want exactly one: say who calls it, and whether a public host opens it", method, path, lines)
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
