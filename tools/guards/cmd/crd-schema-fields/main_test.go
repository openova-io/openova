package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// good carries every construct the guard reads.
const good = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: grants.example.io
  annotations: {any.key/is-free: "yes"}
spec:
  group: example.io
  scope: Namespaced
  names: {kind: Grant, listKind: GrantList, plural: grants, singular: grant, shortNames: [gr], categories: [all]}
  conversion:
    strategy: Webhook
    webhook:
      conversionReviewVersions: [v1]
      clientConfig:
        service: {name: hook, namespace: here, path: /convert, port: 443}
  versions:
    - name: v1alpha1
      served: true
      storage: true
      additionalPrinterColumns:
        - {name: Phase, type: string, jsonPath: .status.phase, priority: 1}
      selectableFields:
        - {jsonPath: .spec.email}
      subresources:
        status: {}
        scale: {specReplicasPath: .spec.n, statusReplicasPath: .status.n}
      schema:
        openAPIV3Schema:
          type: object
          properties:
            spec:
              type: object
              x-kubernetes-validations:
                - {rule: "has(self.email)", message: "an email, always"}
              properties:
                email: {type: string, description: 'The identity, in lower case.'}
                a free name: {type: string}
                labels:
                  type: object
                  additionalProperties: {type: string}
                open:
                  type: object
                  additionalProperties: true
                  default: {any data: is free}
                list:
                  type: array
                  items:
                    type: object
                    anyOf:
                      - {required: [x]}
                    not: {required: [y]}
                    properties:
                      x: {type: string, enum: [a, b]}
`

func change(t *testing.T, old, replacement string) string {
	t.Helper()
	if strings.Count(good, old) != 1 {
		t.Fatalf("%q stands %d times in the good definition", old, strings.Count(good, old))
	}
	return strings.Replace(good, old, replacement, 1)
}

func TestTheGoodDefinitionPasses(t *testing.T) {
	findings, count, err := judgeFile("chart/crds/grant.yaml", good)
	if err != nil || count != 1 || len(findings) != 0 {
		t.Fatalf("count %d, error %v, findings %q", count, err, findings)
	}
}

func TestEveryRuleCanFail(t *testing.T) {
	for _, c := range []struct{ name, old, replacement, want string }{
		{"the comma of the fresh install", "'The identity, in lower case.'", "The identity, in lower case.",
			`properties.spec.properties.email: the key "in lower case."`},
		{"a comma in a rule's message", `"an email, always"`, "an email, always",
			`x-kubernetes-validations[0]: the key "always"`},
		{"the items of a list", "x: {type: string, enum: [a, b]}", "x: {type: string, info: a}",
			`list.items.properties.x: the key "info"`},
		{"additionalProperties", "additionalProperties: {type: string}", "additionalProperties: {typ: string}",
			`labels.additionalProperties: the key "typ"`},
		{"anyOf", "- {required: [x]}", "- {require: [x]}", `anyOf[0]: the key "require"`},
		{"not", "not: {required: [y]}", "not: {require: [y]}", `items.not: the key "require"`},
		{"a printer column", "priority: 1", "width: 1", `additionalPrinterColumns[0]: the key "width"`},
		{"a selectable field", "{jsonPath: .spec.email}", "{path: .spec.email}", `selectableFields[0]: the key "path"`},
		{"a version", "served: true", "serve: true", `spec.versions[0]: the key "serve"`},
		{"the schema holder", "openAPIV3Schema:", "openAPISchema:", `versions[0].schema: the key "openAPISchema"`},
		{"the scale subresource", "statusReplicasPath:", "replicasPath:", `subresources.scale: the key "replicasPath"`},
		{"the subresources", "status: {}", "state: {}", `subresources: the key "state"`},
		{"the names", "shortNames:", "short:", `spec.names: the key "short"`},
		{"the spec", "scope: Namespaced", "scoped: Namespaced", `spec: the key "scoped"`},
		{"the conversion", "strategy: Webhook", "way: Webhook", `spec.conversion: the key "way"`},
		{"the webhook", "conversionReviewVersions:", "reviews:", `conversion.webhook: the key "reviews"`},
		{"the webhook's service", "port: 443", "ports: 443", `clientConfig.service: the key "ports"`},
		{"the definition", "metadata:", "meta:", `definition: the key "meta"`},
		{"a schema that is no mapping", "a free name: {type: string}", "a free name: string", "a mapping belongs here"},
		{"a list that is none", "anyOf:\n                      - {required: [x]}", "anyOf: {required: [x]}", "anyOf: a list belongs here"},
		{"an old version of the definition", "apiextensions.k8s.io/v1\n", "apiextensions.k8s.io/v1beta1\n", "is not apiextensions.k8s.io/v1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			findings, _, err := judgeFile("chart/crds/grant.yaml", change(t, c.old, c.replacement))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(findings, "\n"), c.want) {
				t.Fatalf("no finding with %q in %q", c.want, findings)
			}
		})
	}
}

func TestAChartTemplateIsJudgedInBothArms(t *testing.T) {
	body := strings.Replace(good, "'The identity, in lower case.'", "The identity, in lower case.", 1)
	text := "{{/*\n  A note with {{ an action }}\nkind: CustomResourceDefinition\n*/}}\n{{- if .Values.on }}\n" +
		strings.Replace(body, "name: grants.example.io", "name: grants.{{ .Values.group }}", 1) + "{{- end }}\n"
	findings, count, err := judgeFile("platform/x/chart/templates/crds/grant.yaml", text)
	if err != nil || count != 1 || len(findings) != 1 {
		t.Fatalf("count %d, error %v, findings %q", count, err, findings)
	}
}

func TestTheExitCodesOfATree(t *testing.T) {
	bad := change(t, "'The identity, in lower case.'", "The identity, in lower case.")
	for _, c := range []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"clean", map[string]string{"a/crds/g.yaml": good}, 0, "1 definitions in 1 files, 0 findings"},
		{"one bad file among good ones", map[string]string{"a/crds/g.yaml": good, "b/x.yml": "kind: Other\n---\n" + bad}, 1, "FINDING b/x.yml: spec.versions[0]"},
		{"no definition", map[string]string{"a.yaml": "kind: Other\n"}, 2, "nothing was judged"},
		{"a file yq cannot read", map[string]string{"a/crds/g.yaml": good + "  bad: [\n"}, 2, "a/crds/g.yaml: yq"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput() // #nosec G204 -- the test's own temporary folder
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			git("init", "-q")
			for path, text := range c.files {
				full := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
				git("add", path)
			}
			var out bytes.Buffer
			if code := judge(root, &out); code != c.code || !strings.Contains(out.String(), c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, c.code, c.want, out.String())
			}
		})
	}
}
