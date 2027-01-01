package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rows is a register of two services: one judged by its audience, one not by a
// token.
func rows() []row {
	return []row{
		{
			paths:    []string{"/api/v1/internal/things"},
			audience: "things",
			server:   place{"core/server.go", "Audience"},
			callers:  []place{{file: "products/a/chart/templates/pod.yaml"}},
		},
		{paths: []string{"/internal/events"}, judgedBy: "nothing is changed there"},
	}
}

// files is a tree that agrees with rows.
func files() map[string]string {
	return map[string]string{
		"core/server.go": `package core

const Audience = "things"

func routes(r router) {
	r.Post("/api/v1/internal/things/{id}", nil)
	r.HandleFunc("GET /internal/events/{id}", nil)
	_ = v1.TokenReviewSpec{Token: "t", Audiences: []string{Audience}}
	_, _ = sacaller.Validate(ctx, core, Audience, bearer)
}
`,
		"core/client.go":                      "package core\n\nconst url = \"http://api/api/v1/internal/things/%s\"\n",
		"products/a/chart/templates/pod.yaml": "- serviceAccountToken:\n    audience: things\n    path: token\n",
	}
}

func guard(t *testing.T, tree map[string]string, rows []row) (int, string) {
	t.Helper()
	root := t.TempDir()
	if _, err := git(root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for p, text := range tree {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	code := run([]string{"-root", root}, rows, &out, &out)
	return code, out.String()
}

func TestGuard(t *testing.T) {
	add := func(body string) func(map[string]string, []row) []row {
		return func(tree map[string]string, r []row) []row {
			tree["products/b/b.go"] = "package b\n\nfunc f() {\n\t" + body + "\n}\n"
			return r
		}
	}
	in := func(file, old, next string) func(map[string]string, []row) []row {
		return func(tree map[string]string, r []row) []row {
			if !strings.Contains(tree[file], old) {
				panic("the text to replace is not in " + file)
			}
			tree[file] = strings.Replace(tree[file], old, next, 1)
			return r
		}
	}
	for title, c := range map[string]struct {
		change func(map[string]string, []row) []row
		code   int
		want   string
	}{
		"good": {func(_ map[string]string, r []row) []row { return r }, 0, "every audience agrees"},
		"good: a source path is no route": {
			add(`_ = "products/x/api/internal/things.go"; _ = module + "/internal/other"`), 0, "every audience agrees"},
		"good: a test file is not read": {func(tree map[string]string, r []row) []row {
			tree["core/x_test.go"] = "package core\n\nconst p = \"/api/v1/internal/unknown\"\n"
			return r
		}, 0, "every audience agrees"},
		"bad: a new route": {add(`r.Get("/api/v1/internal/new", h)`), 1, "FAIL unregistered products/b/b.go:4: /api/v1/internal/new"},
		"bad: a new route under a prefix nobody knows": {
			add(`r.Handle("POST /billing/internal/refund", h)`), 1, "FAIL unregistered products/b/b.go:4: /billing/internal/refund"},
		"bad: a new call":                   {add(`_ = "https://%s/api/v1/internal/new?x=1"`), 1, "FAIL unregistered products/b/b.go:4: /api/v1/internal/new"},
		"bad: a prefix ends at a segment":   {add(`_ = "/api/v1/internal/things-old"`), 1, "FAIL unregistered"},
		"bad: a review without an audience": {add(`_ = v1.TokenReviewSpec{Token: t}`), 1, "FAIL no-audience products/b/b.go:4"},
		"bad: a review with an empty list":  {add(`_ = tokenReviewSpec{Token: t, Audiences: []string{}}`), 1, "FAIL no-audience"},
		"bad: a review with nil":            {add(`_ = v1.TokenReviewSpec{Token: t, Audiences: nil}`), 1, "FAIL no-audience"},
		"bad: Validate with a string":       {add(`_, _ = sacaller.Validate(ctx, core, "", bearer)`), 1, "FAIL no-audience"},
		"bad: Validate without an audience": {add(`_, _ = sacaller.Validate(ctx, core)`), 1, "FAIL no-audience"},
		"bad: the server has another value": {in("core/server.go", `Audience = "things"`, `Audience = "other"`), 1, "FAIL server"},
		"bad: the caller asks for another":  {in("products/a/chart/templates/pod.yaml", "audience: things", "audience: things-old"), 1, "FAIL caller"},
		"bad: the caller asks in a comment": {in("products/a/chart/templates/pod.yaml", "    audience: things", "    # audience: things"), 1, "FAIL caller"},
		"bad: the caller asks for none":     {in("products/a/chart/templates/pod.yaml", "    audience: things\n", ""), 1, "FAIL caller"},
		"bad: the caller's file is gone": {func(tree map[string]string, r []row) []row {
			delete(tree, "products/a/chart/templates/pod.yaml")
			return r
		}, 1, "FAIL caller"},
		"bad: a row without a caller":  {func(_ map[string]string, r []row) []row { r[0].callers = nil; return r }, 1, "the row names no caller"},
		"bad: a row that says nothing": {func(_ map[string]string, r []row) []row { r[1].judgedBy = " "; return r }, 1, "FAIL unjudged"},
		"bad: a row for a path that is gone": {func(_ map[string]string, r []row) []row {
			return append(r, row{paths: []string{"/internal/v1/old"}, judgedBy: "x"})
		}, 1, "FAIL stale /internal/v1/old"},
		"bad: two services with one audience": {func(_ map[string]string, r []row) []row {
			again := r[0]
			again.paths = []string{"/internal/v1/x"}
			return append(r, again)
		}, 1, "FAIL shared"},
		"no route at all measures nothing": {func(tree map[string]string, r []row) []row { clear(tree); return r }, 2, "nothing was measured"},
	} {
		tree := files()
		code, out := guard(t, tree, c.change(tree, rows()))
		if code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s: want exit %d with %q, got %d:\n%s", title, c.code, c.want, code, out)
		}
	}
}

// The longest prefix decides: the stream of an Organization is its own route.
func TestCovers(t *testing.T) {
	for _, c := range []struct {
		prefix, path string
		want         int
	}{
		{"/api/v1/internal/organizations", "/api/v1/internal/organizations/{id}/stream", 4},
		{"/api/v1/internal/organizations/*/stream", "/api/v1/internal/organizations/%s/stream", 6},
		{"/api/v1/internal/organizations/*/stream", "/api/v1/internal/organizations/{id}/applications", 0},
		{"/internal/v1/sessions", "/internal/v1/sessions/", 3},
		{"/internal/v1/sessions", "/internal/v1", 0},
	} {
		if got := covers(c.prefix, c.path); got != c.want {
			t.Errorf("covers(%q, %q) = %d, want %d", c.prefix, c.path, got, c.want)
		}
	}
}
