package gitops

import (
	"strings"
	"testing"
)

// CTL-122 — the Organization intent path in the Org repo: the Role and
// RoleBinding of the impersonated account in the boundary tree, and the
// placeholder of intent/. The expected bytes are written out from the
// objects of contract C4 (Flux objects that read intent), not read from a
// render.

func wantIntentRBAC(slug string) string {
	return `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: org-intent
  namespace: ` + slug + `
  labels:
    openova.io/organization: ` + slug + `
    openova.io/managed-by: catalyst
rules:
  - apiGroups: ["apps.openova.io"]
    resources: ["applications"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["create"]
  - apiGroups: [""]
    resources: ["configmaps"]
    resourceNames: ["org-intent-root"]
    verbs: ["get", "list", "watch", "update", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: org-intent
  namespace: ` + slug + `
  labels:
    openova.io/organization: ` + slug + `
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: org-intent
subjects:
  - kind: ServiceAccount
    name: org-intent-` + slug + `
    namespace: flux-system
`
}

func wantIntentKeep(slug string) string {
	return `apiVersion: v1
kind: ConfigMap
metadata:
  name: org-intent-root
  namespace: ` + slug + `
  labels:
    app.kubernetes.io/managed-by: flux
    openova.io/organization: ` + slug + `
`
}

// Both files render for every plan, byte for byte as written above, each at
// exactly one path; the boundary index lists the Role file and no other
// index does.
func TestIntentPath_RoleAndPlaceholderForEveryPlan(t *testing.T) {
	t.Parallel()
	rbacPath, keepPath := "vcluster/"+intentRBACDoc, IntentDir+"/"+intentKeepDoc
	if rbacPath != "vcluster/intent-rbac.yaml" || keepPath != "intent/.keep.yaml" {
		t.Fatalf("paths are %s and %s, want vcluster/intent-rbac.yaml and intent/.keep.yaml", rbacPath, keepPath)
	}
	for _, slug := range []string{"acme", "globex"} {
		for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
			out := esoRender(t, slug, plan)
			if got, want := string(out[rbacPath]), wantIntentRBAC(slug); got != want {
				t.Errorf("slug %s plan %s: %s:\n got %q\nwant %q", slug, plan, rbacPath, got, want)
			}
			if got, want := string(out[keepPath]), wantIntentKeep(slug); got != want {
				t.Errorf("slug %s plan %s: %s:\n got %q\nwant %q", slug, plan, keepPath, got, want)
			}
			for path := range out {
				if (strings.HasSuffix(path, "/"+intentRBACDoc) && path != rbacPath) || (strings.HasSuffix(path, "/"+intentKeepDoc) && path != keepPath) {
					t.Errorf("slug %s plan %s: %s renders outside its one path", slug, plan, path)
				}
			}
			if _, ok := parseKustomizationResources(string(out["vcluster/kustomization.yaml"]))[intentRBACDoc]; !ok {
				t.Errorf("slug %s plan %s: vcluster/kustomization.yaml does not list %s:\n%s", slug, plan, intentRBACDoc, out["vcluster/kustomization.yaml"])
			}
			for _, index := range []string{SharedAppsDir, SharedHostAppsDir, RegionBaselineAppsDir, RegionBaselineHostAppsDir} {
				if raw := string(out[index+"/kustomization.yaml"]); raw == "" || strings.Contains(raw, intentRBACDoc) {
					t.Errorf("slug %s plan %s: %s/kustomization.yaml is missing or lists %s:\n%s", slug, plan, index, intentRBACDoc, raw)
				}
			}
		}
	}
}

// The exported names the controller and the intent lock use are the names
// the two templates write.
func TestIntentPath_NamesMatchTheTemplates(t *testing.T) {
	t.Parallel()
	rbac, keep := wantIntentRBAC("acme"), wantIntentKeep("acme")
	for _, c := range []struct{ name, text, line string }{
		{"IntentRoleName", rbac, "  name: " + IntentRoleName + "\n  namespace: acme\n"},
		{"IntentAccountPrefix", rbac, "    name: " + IntentAccountPrefix + "acme\n"},
		{"IntentRootName", rbac, `resourceNames: ["` + IntentRootName + `"]`},
		{"IntentRootName", keep, "  name: " + IntentRootName + "\n"},
	} {
		if !strings.Contains(c.text, c.line) {
			t.Errorf("%s: the template holds no %q", c.name, c.line)
		}
	}
}
