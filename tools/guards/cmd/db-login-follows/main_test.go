package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	slotFile  = kitDir + "/16-postgres.yaml"
	patchFile = kitDir + "/20-shop.yaml"
	chartFile = "platform/blog/chart/templates/db.yaml"
	codeFile  = "core/blog/db.go"
)

// tree is a repository with three workloads: the shop's core and its worker,
// which asks the core, both rolled by a patch; the blog, which reads the file
// for each connection.
func tree() map[string]string {
	return map[string]string{
		slotFile: `spec:
  values:
    databaseCredentials:
      static:
        # keycloak, commented out: - {serviceAccount: old, namespace: old, database: old}
        - {serviceAccount: shop-core, namespace: shop, database: shop, role: shop_app, setRole: shop}
    retire:
      static: shop_app
`,
		patchFile: `spec:
  postRenderers:
    - kustomize:
        patches:
          - target:
              kind: Deployment
              name: shop-core
            patch: |
              metadata:
                name: shop-core
                annotations:
                  secretproviderclass.reloader.stakater.com/reload: shop-db
              spec: |
                USER=db-username
          - target:
              kind: Deployment
              name: shop-worker
            patch: |
              metadata:
                name: shop-worker
                annotations:
                  secretproviderclass.reloader.stakater.com/reload: shop-db
              spec: |
                ASKS=db-username
  values: {}
`,
		chartFile:                                     "{{- /* the blog's login */ -}}\n{{ include \"openova.dbCredentials\" (dict \"ctx\" . \"mode\" \"static\") }}\n",
		"platform/other/chart/templates/x.yaml":       "{{- /* openova.dbCopyPath is not used here */ -}}\n# openova.dbCopyPath neither\nkind: ConfigMap\n",
		"platform/secrets-lib/chart/templates/l":      "",
		"platform/secrets-lib/chart/templates/_l.tpl": "{{- define \"openova.dbCopyPath\" -}}{{- end -}}\n",
		"products/none.yaml":                          "a: b\n",
		codeFile:                                      "package blog\n\n// the password\nvar p = os.ReadFile(passwordFile)\nvar u = os.ReadFile(userFile)\n",
	}
}

func table() []consumer {
	return []consumer{
		{workload: "shop core", logins: []string{"slot:shop/shop-core/shop"}, file: patchFile, class: "shop-db", patched: "shop-core", userFile: patchFile, user: "USER=db-username"},
		{workload: "shop worker", logins: []string{"slot:shop/shop-core/shop"}, file: patchFile, class: "shop-db", patched: "shop-worker", userFile: patchFile, user: "ASKS=db-username"},
		{workload: "blog", logins: []string{"chart:platform/blog"}, file: codeFile, reads: "os.ReadFile(passwordFile)", userFile: codeFile, user: "os.ReadFile(userFile)"},
	}
}

func judged(t *testing.T, files map[string]string, rows []consumer) (int, string) {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errw bytes.Buffer
	code := runTable([]string{"-root", root}, rows, &out, &errw)
	return code, out.String() + errw.String()
}

func TestLoginsFollow(t *testing.T) {
	const reload = "secretproviderclass.reloader.stakater.com/reload: shop-db"
	// swap replaces the last occurrence: in patchFile that is the worker's.
	swap := func(name, from, to string) func(map[string]string) {
		return func(f map[string]string) {
			i := strings.LastIndex(f[name], from)
			if i < 0 {
				t.Fatalf("the case changes nothing: %q is not in %s", from, name)
			}
			f[name] = f[name][:i] + to + f[name][i+len(from):]
		}
	}
	cases := []struct {
		name   string
		change func(map[string]string)
		code   int
		says   string
	}{
		{"every workload follows", func(map[string]string) {}, 0, "2 logins of static database roles, 3 workloads"},
		{"the worker without its annotation", swap(patchFile, reload, "other: x"), 1, "shop worker (rolls) keeps the old password"},
		{"the annotation as a comment", swap(patchFile, reload, "# "+reload), 1, "shop worker (rolls)"},
		{"the annotation of another class", swap(patchFile, reload, reload+"-old"), 1, "shop worker (rolls)"},
		{"the patch of another workload", swap(patchFile, "name: shop-worker\n                annotations", "name: shop-web\n                annotations"), 0, "PASS"},
		{"the patch targets another workload", func(f map[string]string) {
			f[patchFile] = strings.ReplaceAll(f[patchFile], "shop-worker", "shop-web")
		}, 1, "no patch of shop-worker"},
		{"the code reads the file once elsewhere", swap(codeFile, "var p = os", "// var p = os"), 1, "blog (per connection) keeps the old password"},
		{"the user name is written down", swap(codeFile, "os.ReadFile(userFile)", "\"blog\""), 1, "blog does not take the user name from the mounted file"},
		{"the user name is read in a comment", swap(codeFile, "var u = os", "// var u = os"), 1, "blog does not take the user name from the mounted file"},
		{"the user name of a patched workload", swap(patchFile, "USER=db-username", "USER=shop"), 1, "shop core does not take the user name"},
		{"the user name shown by another workload's patch", swap(patchFile, "ASKS=db-username", "USER=db-username"), 1, "shop worker does not take the user name"},
		{"the file of the evidence is gone", func(f map[string]string) { delete(f, codeFile) }, 1, "does not exist"},
		{"a new login of a slot", swap(slotFile, "    retire:", "        - {serviceAccount: web, namespace: web, database: web, role: web_app}\n    retire:"), 1, "slot:web/web/web"},
		{"a new chart with a static login", func(f map[string]string) {
			f["products/wiki/chart/templates/db.yaml"] = `{{ include "openova.dbBinder" (dict "static" (list $e)) }}`
		}, 1, "chart:products/wiki"},
		{"a new chart in a folder charts", func(f map[string]string) {
			f["products/wiki/charts/web/templates/db.yaml"] = `{{ include "openova.dbCopyPath" . }}`
		}, 1, "chart:products/wiki/charts/web"},
		{"a login that is gone", func(f map[string]string) { f[chartFile] = "kind: ConfigMap\n" }, 1, "chart:platform/blog is not in the tree any more"},
		{"an entry in block form", swap(slotFile, "- {serviceAccount: shop-core, namespace: shop, database: shop, role: shop_app, setRole: shop}", "- serviceAccount: shop-core\n          namespace: shop"), 2, "is not of the form"},
		{"an entry without its database", swap(slotFile, " database: shop,", ""), 2, "names no namespace"},
		{"a list on one line", swap(slotFile, "static: shop_app", "static: [{serviceAccount: a}]"), 2, "one entry a line"},
		{"no slot", func(f map[string]string) { delete(f, slotFile); delete(f, patchFile) }, 2, "no slot under"},
		{"no login at all", func(f map[string]string) { f[slotFile] = "a: b\n"; f[chartFile] = "a: b\n" }, 2, "nothing was judged"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := tree()
			c.change(files)
			code, said := judged(t, files, table())
			if code != c.code || !strings.Contains(said, c.says) {
				t.Fatalf("exit %d, want %d with %q; said:\n%s", code, c.code, c.says, said)
			}
		})
	}
}

func TestARowWithoutItsUserName(t *testing.T) {
	rows := table()
	rows[2].user = ""
	if code, said := judged(t, tree(), rows); code != 1 || !strings.Contains(said, "blog does not take the user name from the mounted file, so the other login of a change locks it out: its row does not say where") {
		t.Fatalf("exit %d; said:\n%s", code, said)
	}
}

func TestWrongCall(t *testing.T) {
	for _, args := range [][]string{{"-root", t.TempDir()}, {"more"}, {"-unknown"}} {
		var out, errw bytes.Buffer
		if code := run(args, &out, &errw); code != 2 || errw.Len() == 0 {
			t.Errorf("run(%q) = %d (%s), want 2 with a message", args, code, errw.String())
		}
	}
}

// TestTheTree judges this repository with the table of the guard.
func TestTheTree(t *testing.T) {
	var out, errw bytes.Buffer
	if code := run([]string{"-root", "../../../.."}, &out, &errw); code != 0 {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errw.String())
	}
}
