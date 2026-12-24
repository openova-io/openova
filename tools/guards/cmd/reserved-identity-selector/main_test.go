package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const namespacedHead = "apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: p\nspec:\n"
const clusterHead = "apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: p\nspec:\n"

func TestScan(t *testing.T) {
	for _, c := range []struct {
		name, text string
		code       bool
		want       string // the rules, joined with a comma
	}{
		// The three forms the product held.
		{"dotted peer of a namespaced policy", namespacedHead + "  ingress:\n    - fromEndpoints:\n        - matchLabels:\n            reserved.ingress: \"\"\n", false, "dot"},
		{"dotted endpointSelector, namespaced", namespacedHead + "  endpointSelector:\n    matchLabels:\n      reserved.ingress: \"\"\n", false, "dot"},
		{"dotted endpointSelector, cluster-wide", clusterHead + "  endpointSelector:\n    matchLabels:\n      reserved.ingress: \"\"\n", false, "dot"},
		// Other spellings of the dotted form.
		{"dotted behind a source", namespacedHead + "  egress:\n    - toEndpoints:\n        - matchLabels: {\"any:reserved.host\": \"\"}\n", false, "dot"},
		{"dotted key of an expression", namespacedHead + "  ingress:\n    - fromEndpoints:\n        - matchExpressions:\n            - key: k8s:reserved.remote-node\n              operator: Exists\n", false, "dot"},
		{"dotted in Go code", "package p\n\nvar x = map[string]any{\n\t\"reserved.world\": \"\",\n}\n", true, "dot"},
		// The colon form.
		{"colon peer", namespacedHead + "  ingress:\n    - fromEndpoints:\n        - matchLabels:\n            reserved:ingress: \"\"\n", false, "peer"},
		{"colon peer, the list at the depth of its key", namespacedHead + "  ingress:\n  - fromEndpoints:\n    - matchLabels:\n        reserved:ingress: \"\"\n", false, "peer"},
		{"colon peer of a cluster-wide policy", clusterHead + "  egress:\n    - toEndpoints: [{matchLabels: {\"reserved:world\": \"\"}}]\n", false, "peer"},
		{"colon peer in Go code", "package p\n\nvar x = map[string]any{\n\t\"fromEndpoints\": []any{\n\t\tmap[string]any{\"reserved:ingress\": \"\"},\n\t},\n}\n", true, "peer"},
		{"colon endpointSelector, namespaced", namespacedHead + "  endpointSelector:\n    matchExpressions:\n      - key: reserved:ingress\n        operator: Exists\n", false, "namespaced"},
		{"colon endpointSelector without a kind", "endpointSelector:\n  matchLabels:\n    reserved:ingress: \"\"\n", false, "namespaced"},
		{"cluster-wide selector of no endpoint", clusterHead + "  endpointSelector:\n    matchLabels:\n      reserved:world: \"\"\n", false, "endpoint"},
		{"cluster-wide selector behind a source", clusterHead + "  endpointSelector:\n    matchLabels:\n      k8s:reserved:ingress: \"\"\n", false, "endpoint"},
		{"the kind of the document, not of its neighbour", clusterHead + "  endpointSelector: {}\n---\n" + namespacedHead + "  endpointSelector:\n    matchLabels:\n      reserved:ingress: \"\"\n", false, "namespaced"},
		{"a comment beside the fault hides nothing", namespacedHead + "  ingress:\n    # {{/* x\n    - fromEndpoints:\n        - matchLabels:\n            reserved.ingress: \"\" # the gateway\n", false, "dot"},
		// What must pass.
		{"the entity", namespacedHead + "  ingress:\n    - fromEntities:\n        - ingress\n", false, ""},
		{"the supported selector", clusterHead + "  endpointSelector:\n    matchExpressions:\n      - key: reserved:ingress\n        operator: Exists\n", false, ""},
		{"comments", "# reserved.ingress: \"\"\n{{- /*\nreserved.ingress: \"\"\n*/}}\n" + namespacedHead, false, ""},
		{"comments of code", "package p\n\n// reserved.ingress\n/*\nreserved.host\n*/\n", true, ""},
		{"a text that names the identity", "text: the identity reserved:ingress is the gateway\n", false, ""},
		{"another label", namespacedHead + "  endpointSelector:\n    matchLabels:\n      reserved.ingress.example: x\n", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _ := scan(c.text, c.code)
			var rules []string
			for _, f := range got {
				rules = append(rules, f.Rule)
			}
			if s := strings.Join(rules, ","); s != c.want {
				t.Errorf("rules %q, want %q (%v)", s, c.want, got)
			}
		})
	}
}

func TestScanGivesTheLineOfTheFile(t *testing.T) {
	got, policies := scan("{{- /*\none\ntwo\n*/}}\n"+namespacedHead+"  endpointSelector:\n    matchLabels:\n      reserved.ingress: \"\"\n", false)
	if len(got) != 1 || got[0].Line != 12 || policies != 1 {
		t.Errorf("findings %v, policies %d; want one finding on line 12 and one policy", got, policies)
	}
}

func runIt(args ...string) (int, string) {
	var out, errw bytes.Buffer
	code := run(args, &out, &errw)
	return code, out.String() + errw.String()
}

func write(t *testing.T, dir, file, text string) {
	t.Helper()
	p := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunOnATree(t *testing.T) {
	bad := namespacedHead + "  endpointSelector:\n    matchLabels:\n      reserved.ingress: \"\"\n"
	good := namespacedHead + "  ingress:\n    - fromEntities: [ingress]\n"
	for _, c := range []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"clean", map[string]string{"a.yaml": good}, 0, "OK, 1 files read, 1 network policies"},
		{"fault", map[string]string{"a.yaml": good, "chart/templates/b.yaml": bad}, 1, "FAIL dot chart/templates/b.yaml:8"},
		{"documents and tests are not read", map[string]string{"a.yaml": good, "docs/x.yaml": bad, "b.md": bad, "x/chart/tests/t.sh": bad, "x_test.go": bad}, 0, "OK, 1 files read"},
		{"no policy", map[string]string{"a.yaml": "a: b\n"}, 2, "nothing was measured"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			b, err := exec.Command("git", "init", "-q", dir).CombinedOutput() // #nosec G204 -- the test's own temporary folder
			if err != nil {
				t.Fatalf("git init: %v: %s", err, b)
			}
			for f, text := range c.files {
				write(t, dir, f, text)
			}
			if code, text := runIt("-root", dir); code != c.code || !strings.Contains(text, c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, c.code, c.want, text)
			}
		})
	}
	if code, text := runIt("-root", filepath.Join(t.TempDir(), "none")); code != 2 {
		t.Errorf("a root that does not exist: exit %d, want 2:\n%s", code, text)
	}
}

func TestRunOnARender(t *testing.T) {
	const entity = `{"kind":"CiliumNetworkPolicy","metadata":{"name":"good"},"spec":{"ingress":[{"fromEntities":["ingress"]}]}}` + "\n"
	for _, c := range []struct {
		name, text string
		code       int
		want       string
	}{
		{"clean", entity, 0, "OK, the render of the kit (1 objects, 1 network policies)"},
		{"supported selector", `{"kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"g"},"spec":{"endpointSelector":{"matchExpressions":[{"key":"reserved:ingress","operator":"Exists"}]}}}`, 0, "OK"},
		{"dotted peer", entity + `{"kind":"CiliumNetworkPolicy","metadata":{"name":"p"},"spec":{"ingress":[{"fromEndpoints":[{"matchLabels":{"reserved.ingress":""}}]}]}}`, 1, "FAIL dot CiliumNetworkPolicy p: reserved.ingress under fromEndpoints"},
		{"colon peer in specs", `{"kind":"CiliumNetworkPolicy","metadata":{"name":"p"},"specs":[{"egressDeny":[{"toEndpoints":[{"matchExpressions":[{"key":"reserved:host","operator":"Exists"}]}]}]}]}`, 1, "FAIL peer"},
		{"namespaced selector", `{"kind":"CiliumNetworkPolicy","metadata":{"name":"p"},"spec":{"endpointSelector":{"matchLabels":{"reserved:ingress":""}}}}`, 1, "FAIL namespaced"},
		{"cluster-wide selector of no endpoint", `{"kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"p"},"spec":{"endpointSelector":{"matchLabels":{"reserved:host":""}}}}`, 1, "FAIL endpoint"},
		{"Kubernetes policy", `{"kind":"NetworkPolicy","metadata":{"name":"p"},"spec":{"ingress":[{"from":[{"podSelector":{"matchLabels":{"reserved.ingress":""}}}]}]}}`, 1, "FAIL dot"},
		{"a policy in a list", `{"kind":"List","items":[{"kind":"CiliumNetworkPolicy","metadata":{"name":"p"},"spec":{"endpointSelector":{"matchLabels":{"reserved.ingress":""}}}}]}`, 1, "FAIL dot"},
		{"a policy in a text", `{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"p.yaml":"kind: CiliumNetworkPolicy\nspec:\n  endpointSelector:\n    matchLabels:\n      reserved.ingress: \"\"\n"}}`, 1, "FAIL dot ConfigMap c: a text of the object, its line 5"},
		{"no policy", `{"kind":"ConfigMap","metadata":{"name":"c"}}`, 2, "nothing was measured"},
		{"not JSON", "nonsense", 2, "cannot read the render"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "1.c.ns.jsonl", c.text)
			if code, text := runIt("-render", dir); code != c.code || !strings.Contains(text, c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, c.code, c.want, text)
			}
		})
	}
	if code, _ := runIt("-render", t.TempDir()); code != 2 {
		t.Errorf("an empty render: exit %d, want 2", code)
	}
}
