package main

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const rightsInForce = `{"products":[{"name":"maps","organization":"globex","environment":"globex-prod"},{"name":"shop","organization":"acme","environment":"acme-prod"}]}`

// objects are the objects of an installation that is in order; a case changes
// one word of them or adds one object.
const objects = `
apiVersion: v1
kind: List
items:
  - kind: Deployment
    metadata: {name: catalyst-api, namespace: catalyst-system}
    spec:
      template:
        spec:
          containers:
            - name: catalyst-api
              env:
                - {name: CATALYST_AGENT_TOKEN_CALLERS, value: '[]'}
                - {name: CATALYST_PRODUCT_RIGHTS, value: 'RIGHTS'}
  - kind: ServiceAccount
    metadata: {name: catalyst-product-door, namespace: catalyst-system}
  - kind: RoleBinding
    metadata: {name: other, namespace: catalyst-system}
    roleRef: {kind: Role, name: other}
    subjects: [{kind: ServiceAccount, name: other, namespace: catalyst-system}]
  - kind: ClusterRoleBinding
    metadata: {name: wide}
    roleRef: {kind: ClusterRole, name: wide}
    subjects: [{kind: ServiceAccount, name: other, namespace: catalyst-system}]
`

func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			if os.Getenv("PRODUCT_RIGHTS_TOOLS") == "required" {
				t.Fatalf("%s is not on PATH and PRODUCT_RIGHTS_TOOLS=required", n)
			}
			t.Skipf("%s is not on PATH", n)
		}
	}
}

func TestAnInstallation(t *testing.T) {
	needTools(t, "yq")
	none := "productDoor: {products: []}\n"
	noAccount := strings.Replace(objects, "{name: catalyst-product-door,", "{name: some-other,", 1)
	for name, c := range map[string]struct {
		file, objects string
		code          int
		says          string
	}{
		"equal, in another order":  {twoProducts, objects, 0, "OK, 1 comparisons"},
		"nobody listed, none made": {none, strings.Replace(noAccount, "RIGHTS'}", `{"products":[]}'}`, 1), 0, "OK"},
		"R1 listed twice": {twoProducts + "    - {name: shop, organization: acme, environment: acme-prod}\n",
			objects, 1, `R1 product "shop" is listed twice`},
		"R1 a third right": {strings.Replace(twoProducts, "{name: shop,", "{name: shop, delete: true,", 1),
			objects, 1, `R1 the line of product "shop"`},
		"R1 no environment": {strings.Replace(twoProducts, ", environment: acme-prod", "", 1),
			objects, 1, `R1 the line of product "shop"`},
		"R1 another key": {twoProducts + "  admins: [someone]\n", objects, 1, "R1 productDoor has another key"},
		"R2 one product more in force": {strings.Replace(twoProducts, "    - {name: shop, organization: acme, environment: acme-prod}\n", "", 1),
			objects, 1, `in force and not in the file: {"environment":"acme-prod","name":"shop"`},
		"R2 another Organization in force": {twoProducts, strings.Replace(objects, "RIGHTS'}", strings.Replace(rightsInForce, `"acme"`, `"globex"`, 1)+"'}", 1),
			1, "in the file and not in force"},
		"R2 rights that do not parse": {twoProducts, strings.Replace(objects, "RIGHTS'}", "{'}", 1), 1, "do not parse"},
		"R2 another key in force": {twoProducts, strings.Replace(objects, "RIGHTS'}", strings.Replace(rightsInForce, "{", `{"admins":[],`, 1)+"'}", 1),
			1, "R2 Deployment catalyst-system/catalyst-api: the rights in force have another key"},
		"R3 no account": {twoProducts, noAccount, 1, "R3 products are listed"},
		"R3 an account for nobody": {none, strings.Replace(objects, "RIGHTS'}", `{"products":[]}'}`, 1),
			1, "R3 no product is listed"},
		"R3 a second account": {twoProducts, objects + "  - {kind: ServiceAccount, metadata: {name: catalyst-product-door, namespace: elsewhere}}\n",
			1, "R3 ServiceAccount elsewhere/"},
		"R4 a Role": {twoProducts, strings.Replace(objects, "subjects: [{kind: ServiceAccount, name: other,", "subjects: [{kind: ServiceAccount, name: catalyst-product-door,", 1),
			1, "R4 RoleBinding catalyst-system/other gives the account of the door the rights of Role other"},
		"R4 by the user name": {twoProducts, objects + "  - {kind: ClusterRoleBinding, metadata: {name: x}, roleRef: {kind: ClusterRole, name: admin}, subjects: [{kind: User, name: 'system:serviceaccount:catalyst-system:catalyst-product-door'}]}\n",
			1, "the rights of ClusterRole admin"},
		"R4 by the group": {twoProducts, objects + "  - {kind: ClusterRoleBinding, metadata: {name: x}, roleRef: {kind: ClusterRole, name: admin}, subjects: [{kind: Group, name: 'system:serviceaccounts:catalyst-system'}]}\n",
			1, "the rights of ClusterRole admin"},
		"R5 a fixed token": {twoProducts, objects + "  - {kind: Secret, type: kubernetes.io/service-account-token, metadata: {name: x, namespace: catalyst-system, annotations: {kubernetes.io/service-account.name: catalyst-product-door}}}\n",
			1, "R5 Secret catalyst-system/x"},
		"R6 another list": {twoProducts, strings.Replace(objects, "value: '[]'", `value: '[{"caller":"system:serviceaccount:catalyst-system:catalyst-product-door"}]'`, 1),
			1, "R6 Deployment catalyst-system/catalyst-api: the setting CATALYST_AGENT_TOKEN_CALLERS"},
		"no rights file":     {"other: 1\n", objects, 2, "no value productDoor"},
		"no API":             {twoProducts, strings.Replace(objects, "CATALYST_PRODUCT_RIGHTS", "OTHER", 1), 2, "no Deployment carries"},
		"bindings left out":  {twoProducts, strings.Replace(objects, "kind: ClusterRoleBinding", "kind: Other", 1), 2, "hold no ClusterRoleBinding"},
		"no object whatever": {twoProducts, "", 2, "hold no Deployment"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file, inForce := filepath.Join(dir, "values.yaml"), filepath.Join(dir, "objects.yaml")
			for path, text := range map[string]string{file: c.file, inForce: strings.Replace(c.objects, "RIGHTS'}", rightsInForce+"'}", 1)} {
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if code := run([]string{"-rights", file, "-in-force", inForce}, &out, &out); code != c.code || !strings.Contains(out.String(), c.says) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, c.code, c.says, out.String())
			}
		})
	}
}

// TestTheTree runs the guard on the chart, then on copies of the chart that
// break a rule in the tree.
func TestTheTree(t *testing.T) {
	needTools(t, "yq", "helm", "git")
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	top := strings.TrimSpace(string(root))
	for name, c := range map[string]struct {
		file, old, new string
		says           string
	}{
		"as it is": {},
		"the API gets no list": {"templates/api-deployment.yaml", "{{ .Values.productDoor | toJson | quote }}", `'{"products":[]}'`,
			"the chart with two products: R2"},
		"the Kustomize copy lists one": {"templates/api-deployment-kustomize.yaml", `'{"products":[]}'`, `'{"products":[{"name":"shop"}]}'`,
			"the Kustomize copy: R2"},
		"the account always exists": {"templates/product-door-account.yaml", "if .Values.productDoor.products", "if true",
			"the chart with its default: R3"},
		"the account gets a binding": {"templates/product-door-account.yaml", "automountServiceAccountToken: false",
			"---\nkind: ClusterRoleBinding\nmetadata: {name: x}\nroleRef: {kind: ClusterRole, name: admin}\nsubjects: [{kind: ServiceAccount, name: catalyst-product-door, namespace: catalyst-system}]",
			"the chart with two products: R4"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, p := range []string{chart, "platform/secrets-lib/chart", "scripts"} {
				if err := copyFolder(filepath.Join(top, p), filepath.Join(dir, p)); err != nil {
					t.Fatal(err)
				}
			}
			want := 0
			if c.file != "" {
				want = 1
				path := filepath.Join(dir, chart, c.file)
				text, err := os.ReadFile(path) // #nosec G304 -- a file of the test's own copy
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(string(text), c.old) != 1 {
					t.Fatalf("%s holds %q %d times, not once", c.file, c.old, strings.Count(string(text), c.old))
				}
				if err := os.WriteFile(path, []byte(strings.Replace(string(text), c.old, c.new, 1)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if code := run([]string{"-root", dir}, &out, &out); code != want || !strings.Contains(out.String(), c.says) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, want, c.says, out.String())
			}
		})
	}
}

// copyFolder copies the regular files of a folder of the repository.
func copyFolder(from, to string) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o750)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		text, err := os.ReadFile(path) // #nosec G304 G122 -- a file of this repository
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), text, 0o600)
	})
}
