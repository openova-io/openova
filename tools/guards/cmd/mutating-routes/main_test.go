package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// row is one entry in the order of keys, as the file writes it.
type row [10]string

var (
	remove = row{"catalyst-api", "DELETE", "/api/x/{id}", "K", "git", `""`, "migrate", "A", "ABC-001", "false"}
	create = row{"catalyst-api", "POST", "/api/x", "N", "none", `""`, "keep", `"-"`, `"-"`, "true"}
	meterY = row{"chargeback", "POST", "/v1/y", "D", "database", `""`, "keep", `"-"`, `"-"`, "true"}
	tool   = row{"openova-mcp", "TOOL", "make_thing", "C", "git", `""`, "migrate", "A", "ABC-002", "true"}
	// base is valid but not in its order; inForm is.
	base   = []row{remove, create, meterY, tool}
	inForm = []row{create, remove, meterY, tool}
)

// change is base with one field of one entry changed.
func change(n int, field, to string) []row {
	out := slices.Clone(base)
	out[n][slices.Index(keys, field)] = to
	return out
}

func with(more ...row) []row { return append(slices.Clone(base), more...) }

func kept(component, path string) row {
	return row{component, "POST", path, "X", "external", `""`, "keep", `"-"`, `"-"`, "true"}
}

func tableText(top, schema, operations string, rows []row, tail string) string {
	text := header + top + "schema: " + schema + "\noperations: " + operations + "\nroutes:\n"
	for _, r := range rows {
		text += fmt.Sprintf("  - {component: %s, method: %s, path: \"%s\", today: %s, writeClass: %s, operation: %s, "+
			"disposition: %s, batch: %s, package: %s, done: %s}\n", r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8], r[9])
	}
	return text + tail
}

func plain(rows []row) string { return tableText("", schema, "[restart, exec]", rows, "") }

func ratchet(count int, allow string) string {
	counts := "{}"
	if count > 0 {
		counts = fmt.Sprintf(`{"%s": {"%s": %d}}`, metric, table, count)
	}
	return fmt.Sprintf(`{"schema": "openova.io/guard-baseline/v1", "counts": %s, "allow": [%s]}`, counts, allow)
}

func allowed(reason string) string {
	return fmt.Sprintf(`{"metric": "%s", "path": "%s", "count": 1, "owner": "ABC", "reason": "%s"}`, metric, table, reason)
}

const absent = "\x00"

// tree is a throw-away checkout with a valid table; files changes or adds a file, absent removes one.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	all := map[string]string{
		table:                                plain(base),
		baseline:                             ratchet(1, ""),
		golden:                               "ANY /metrics x 1\nDELETE /api/x/{id} h 1\nGET /api/x h 1\nPOST /api/x h 1\n",
		"products/chargeback/server.go":      "mux.HandleFunc(\"POST /v1/y\", h.y)\nmux.HandleFunc(\"GET /v1/y\", h.z)\n",
		"products/chargeback/server_test.go": "mux.HandleFunc(\"POST /v1/test\", h.t)\n",
		"products/catalyst/bootstrap/api/main.go":   "srv := &http.Server{\n",
		done + "/ABC-002.yaml":                      "id: ABC-002\n",
		"platform/none/chart/files/not-a-server.go": "package main\n",
	}
	for path, content := range files {
		all[path] = content
	}
	root := t.TempDir()
	for path, content := range all {
		if content == absent {
			continue
		}
		file := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func guard(root string, args ...string) (int, string) {
	var out strings.Builder
	code := run(args, root, &out, &out)
	return code, out.String()
}

func TestEveryRuleCanFail(t *testing.T) {
	const (
		service = "products/chargeback/server.go"
		relay   = "core/services/alert-relay/relay/relay.go"
		meter   = "core/services/model-meter/meter/meter.go"
		cortex  = "products/cortex/a.go"
		gate    = "products/fingate/a.go"
		pool    = "core/pool-domain-manager/a.go"
		broker  = "core/controllers/access/internal/broker/mcp.go"
		frame   = "core/controllers/access/internal/frame/server.go"
		known   = "core/cmd/projector/main.go"

		relayGo = "const HookPath = \"/hook\"\nmux.Handle(HookPath, r)\nmux.HandleFunc(\"/healthz\", h)\nmux.HandleFunc(\"GET /list\", l)\n"
		meterGo = "case !strings.HasPrefix(r.URL.Path, \"/v1/\"):\nif strings.HasPrefix(name, \"/other/\") {\n"
		poolGo  = "import \"github.com/go-chi/chi/v5\"\nr.Get(\"/healthz\", h)\nr.Route(\"/api\", func(r chi.Router) {\n" +
			"\tr.Route(\"/pool/{d}\", func(r chi.Router) {\n\t\tr.Post(\"/take\", h)\n\t})\n\tr.Delete(\"/give\", h)\n})\n"
	)
	of := func(rows []row) map[string]string { return map[string]string{table: plain(rows)} }
	form := func(top, schema, operations string, rows []row, tail string) map[string]string {
		return map[string]string{table: tableText(top, schema, operations, rows, tail)}
	}
	count := func(baselineText string) map[string]string {
		return map[string]string{table: plain(inForm), baseline: baselineText}
	}
	code := func(path, text string) map[string]string { return map[string]string{path: text} }
	handlers := plain(with(kept("alert-relay", "/hook"), kept("model-meter", "/v1/")))

	for _, c := range []struct {
		name  string
		files map[string]string
		check bool
		exit  int
		text  string
	}{
		{"a valid table passes", of(inForm), true, 0, "open_cluster_writers=1"},
		{"a table out of order is not in its form", nil, true, 1, "FAIL form:"},
		{"an entry on two lines is read, and is not in its form",
			code(table, strings.Replace(plain(inForm), ", today:", ",\n     today:", 1)), true, 1, "FAIL form:"},
		{"a key that stands twice in an entry", code(table, strings.Replace(plain(inForm), "today: N", "today: N, today: N", 1)), true, 2, "line 7 cannot be read"},
		{"rule 1: an unknown top key", form("extra: 1\n", schema, "[exec]", inForm, ""), true, 1, "FAIL rule 1: the keys"},
		{"rule 1: operations empty", form("", schema, "[]", inForm, ""), true, 1, "FAIL rule 1: operations"},
		{"rule 1: operations not distinct", form("", schema, "[exec, exec]", inForm, ""), true, 1, "FAIL rule 1: operations"},
		{"rule 1: another schema", form("", "openova.io/mutating-routes/v2", "[exec]", inForm, ""), true, 1, "FAIL rule 1: schema"},
		{"rule 1: no routes", of(nil), true, 1, "FAIL rule 1: routes must be"},
		{"rule 1: an entry without done", form("", schema, "[exec]", inForm, "  - {component: auth, method: POST, path: \"/a\"}\n"),
			true, 1, "FAIL rule 1: entry 5 must have"},
		{"rule 2: an unknown component", of(change(2, "component", "nowhere")), false, 1, "component 'nowhere'"},
		{"rule 2: an unknown method", of(change(1, "method", "GET")), false, 1, "method 'GET'"},
		{"rule 2: TOOL outside openova-mcp", of(change(1, "method", "TOOL")), false, 1, "method TOOL is for"},
		{"rule 2: openova-mcp with an HTTP method", of(change(3, "method", "POST")), false, 1, "has tools only"},
		{"rule 2: a tool name with a slash", of(change(3, "path", "/make")), false, 1, "the path of a tool"},
		{"rule 2: a path without a leading slash", of(change(1, "path", "api/x")), false, 1, "must start with /"},
		{"rule 2: an unknown today", of(change(1, "today", "Q")), false, 1, "today 'Q'"},
		{"rule 2: an unknown writeClass", of(change(1, "writeClass", "disk")), false, 1, "writeClass 'disk'"},
		{"rule 2: an operation not in the list", of(change(1, "operation", "scale")), false, 1, "operation 'scale' is not"},
		{"rule 2: an operation with writeClass git", of(change(0, "operation", "exec")), false, 1, "needs writeClass none"},
		{"rule 2: an unknown disposition", of(change(1, "disposition", "move")), false, 1, "disposition 'move'"},
		{"rule 2: a batch of two letters", of(change(0, "batch", "AB")), false, 1, "batch 'AB'"},
		{"rule 2: a batch letter with keep", of(change(2, "batch", "B")), false, 1, "with disposition keep"},
		{"rule 2: a package in no known form", of(change(0, "package", "ctl-1")), false, 1, "package 'ctl-1'"},
		{"rule 2: package - with migrate", of(change(0, "package", `"-"`)), false, 1, "with disposition keep only"},
		{"rule 2: done false with package -", of(change(2, "done", "false")), false, 1, "done must be true"},
		{"rule 2: done true before the package merged", map[string]string{table: plain(change(0, "done", "true")), baseline: ratchet(0, "")},
			false, 1, "ABC-001.yaml does not exist"},
		{"rule 2: done that is no boolean", of(change(2, "done", `"yes"`)), false, 1, "done 'yes'"},
		{"rule 3: an entry listed twice", of(with(meterY)), false, 1, "FAIL rule 3: chargeback POST /v1/y"},
		{"rule 4: a golden route without an entry", code(golden, "POST /api/new h 1\nDELETE /api/x/{id} h 1\nPOST /api/x h 1\n"),
			false, 1, "catalyst-api POST /api/new is registered"},
		{"rule 4: an entry without a golden route", code(golden, "POST /api/x h 1\n"), false, 1, "catalyst-api DELETE /api/x/{id} has an entry"},
		{"rule 4: a service route without an entry", code(service, "mux.HandleFunc(\"POST /v1/y\", a)\nmux.Handle(\"PUT /v1/z\", b)\n"),
			false, 1, "chargeback PUT /v1/z is registered"},
		{"rule 4: an entry without a service route", code(service, "// mux.HandleFunc(\"POST /v1/y\", a)\n"), false, 1, "chargeback POST /v1/y has an entry"},
		{"rule 4: a path constant and a served prefix with their entries",
			map[string]string{table: handlers, relay: relayGo, meter: meterGo}, false, 0, "routes=6"},
		{"rule 4: a path constant without an entry", code(relay, relayGo), false, 1, "alert-relay POST /hook is registered"},
		{"rule 4: a served prefix without an entry", code(meter, meterGo), false, 1, "model-meter POST /v1/ is registered"},
		{"rule 4: an entry without its path constant", map[string]string{table: handlers, meter: meterGo}, false, 1, "alert-relay POST /hook has an entry"},
		{"rule 4: an entry without its served prefix", map[string]string{table: handlers, relay: relayGo}, false, 1, "model-meter POST /v1/ has an entry"},
		{"rule 4: a path that is no constant of the folder", code(relay, "mux.Handle(other.Path, r)\n"), false, 2, "other.Path is not one string constant"},
		{"rule 4: a path that is put together", code(relay, "mux.Handle(base+\"/hook\", r)\n"), false, 2, "the path of this registration cannot be read"},
		{"rule 4: a wrapped registration without an entry", code(cortex, "s.route(\"POST /v1/a\", h)\n"), false, 1, "cortex POST /v1/a is registered"},
		{"rule 4: a wrapped registration with its entry",
			map[string]string{table: plain(with(kept("cortex", "/v1/a"))), cortex: "s.route(\"POST /v1/a\", h)\n"}, false, 0, "routes=5"},
		{"rule 4: a method and a constant", code(cortex, "const P = \"/v1/b\"\nmux.Handle(\"POST \"+api.P, h)\n"), false, 1, "cortex POST /v1/b is registered"},
		{"rule 4: a method and an unknown name", code(cortex, "mux.Handle(\"POST \"+api.P, h)\n"), false, 2, "P is not one string constant of cortex"},
		{"rule 4: a list of routes", code(gate, "{http.MethodPut, \"/v1/c\", s.c},\n"), false, 1, "fingate PUT /v1/c is registered"},
		{"rule 4: generated code", code(gate, "m.HandleFunc(http.MethodPatch+\" \"+options.BaseURL+\"/d/{Id}\", w.D)\n"),
			false, 1, "fingate PATCH /d/{Id} is registered"},
		{"rule 4: a nested chi route", code(pool, poolGo), false, 1, "pool-domain-manager POST /api/pool/{d}/take is registered"},
		{"rule 4: a chi route after a nested block", code(pool, poolGo), false, 1, "pool-domain-manager DELETE /api/give is registered"},
		{"rule 4: a chi mount that is not named", code(pool, poolGo+"r.Mount(\"/x\", other)\n"), false, 1,
			"pool-domain-manager: core/pool-domain-manager/a.go has a registration that this guard cannot read"},
		{"rule 4: a pattern without a method that is not named", code(cortex, "mux.Handle(\"/v1/any\", h)\n"), false, 1,
			"cortex: products/cortex/a.go has a registration that this guard cannot read"},
		{"rule 4: reads, probes and job handlers are no routes", code(cortex, "mux.HandleFunc(\"GET /v1/a\", h)\n"+
			"mux.Handle(http.MethodGet+\" \"+P, h)\nmux.Handle(\"/healthz\", h)\nerr := s.jobs.Handle(ctx, j)\n"), false, 0, "routes=4"},
		{"rule 4: a route that handled names", code(broker, "if r.URL.Path != \"/mcp\" {\n"), false, 1, "access-controller POST /mcp is registered"},
		{"rule 4: a text of handled that is gone",
			map[string]string{table: plain(with(kept("access-controller", "/mcp"))), broker: "package broker\n"},
			false, 1, `mcp.go no longer holds r.URL.Path != "/mcp"`},
		{"rule 4: a file belongs to the longest folder", code(frame, "mux.HandleFunc(\"POST /v1/e\", h)\n"), false, 1, "frame-renderer POST /v1/e is registered"},
		{"rule 6: an unknown folder with a server", code("core/services/new/main.go", "mux := http.NewServeMux()\n"),
			false, 1, "FAIL rule 6: core/services/new has an HTTP server"},
		{"rule 6: a known folder with a server", code(known, "srv := &http.Server{\n"), false, 0, "routes=4"},
		{"rule 6: a known folder without a server", code(known, "package main\n"), false, 1,
			"FAIL rule 6: core/cmd/projector has no HTTP server any more"},
		{"rule 5: above the baseline", count(ratchet(0, "")), true, 1, "is above the baseline 0"},
		{"rule 5: below the baseline", count(ratchet(2, "")), true, 0, table + ": at 1, baseline 2, room 1"},
		{"rule 5: an allow entry is subtracted", count(ratchet(0, allowed("kept on purpose for a test"))), true, 0, "open_cluster_writers=1"},
		{"rule 5: an allow entry needs a reason", count(ratchet(0, allowed("short"))), true, 1, "an allow entry of"},
		{"rule 5: a baseline of another form", count(`{"counts": {}, "allow": []}`), true, 1, "must have exactly schema"},
		{"rule 5: a count for another file", count(strings.Replace(ratchet(1, ""), table, "other.yaml", 1)), true, 1, "the counts of"},
		{"an added operation is accepted", form("", schema, "[restart, exec, machine-run]", change(1, "operation", "machine-run"), ""),
			false, 0, "routes=4"},
		{"a missing table is no judgement", code(table, absent), true, 2, table},
		{"a missing route file is no judgement", map[string]string{table: plain(inForm), golden: absent}, true, 2, golden},
		{"a table that is not YAML is no judgement", code(table, "routes: [\n"), true, 2, "line 1 cannot be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := []string{}
			if c.check {
				args = append(args, "-check")
			}
			exit, out := guard(tree(t, c.files), args...)
			if exit != c.exit || !strings.Contains(out, c.text) {
				t.Fatalf("exit %d, want %d with %q; output:\n%s", exit, c.exit, c.text, out)
			}
		})
	}
}

func TestWritingPutsTheTableInItsForm(t *testing.T) {
	root := tree(t, nil)
	if exit, out := guard(root); exit != 0 {
		t.Fatalf("writing: exit %d\n%s", exit, out)
	}
	text, err := readText(root, table)
	if err != nil {
		t.Fatal(err)
	}
	if text != plain(inForm) {
		t.Fatalf("the written table is not in its order and form:\n%s", text)
	}
	if exit, out := guard(root, "-check"); exit != 0 {
		t.Fatalf("-check after writing: exit %d\n%s", exit, out)
	}
}

func TestAnUnknownArgumentIsRefused(t *testing.T) {
	if exit, out := guard(t.TempDir(), "-write"); exit != 2 || !strings.Contains(out, "usage:") {
		t.Fatalf("exit %d\n%s", exit, out)
	}
}
