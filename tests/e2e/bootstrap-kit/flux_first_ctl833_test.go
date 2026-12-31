package bootstrapkit

// CTL-833: an upgrade moves the installation's Flux before the kit that needs
// the newer one. Two halves hold the order, and each is read here as Flux reads
// it: the Kustomization bootstrap-kit depends on bootstrap-secrets from the same
// source, so kustomize-controller applies no slot of a new revision until
// bootstrap-secrets is Ready at that revision; and bootstrap-secrets waits for
// the Job flux-first, whose document is the bp-flux slot of the same release.

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
)

const (
	ffRoot  = ppTree + "/root/base-primary/"
	ffImage = "ghcr.io/openova-io/openova/sovereign-ops:"
)

// ffFind is the one document of kind and name in docs.
func ffFind(t *testing.T, docs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, d := range docs {
		if d["kind"] == kind && ppGet(d, "metadata", "name") == name {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s %s: %d documents, want 1", kind, name, len(found))
	}
	return found[0]
}

func TestFluxFirst_TheKitWaitsForTheMove(t *testing.T) {
	tree := ppRead(t)
	stage := func(name string) map[string]any {
		docs, err := ppDocs(tree[ffRoot+name+".yaml"].Data)
		if err != nil {
			t.Fatal(err)
		}
		return ffFind(t, docs, "Kustomization", name)
	}
	first, kit := stage("bootstrap-secrets"), stage("bootstrap-kit")
	if ppNamed(ppGet(kit, "spec", "dependsOn"), "bootstrap-secrets") == nil {
		t.Error("bootstrap-kit does not depend on bootstrap-secrets: the kit is applied while Flux still moves")
	}
	if !reflect.DeepEqual(ppGet(first, "spec", "sourceRef"), ppGet(kit, "spec", "sourceRef")) {
		t.Error("bootstrap-secrets and bootstrap-kit read two sources: Flux then does not compare their revisions")
	}
	if ppGet(first, "spec", "wait") != true {
		t.Error("bootstrap-secrets does not wait: it is Ready before the Job has ended")
	}

	dir, _ := ppGet(first, "spec", "path").(string)
	docs, err := ppFluxBuild(ppMem(t, tree), dir, nil, types.LoadRestrictionsNone)
	if err != nil {
		t.Fatal(err)
	}
	job := ffFind(t, docs, "Job", "flux-first")
	if ppGet(job, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/force") != "enabled" {
		t.Error("the Job has no force annotation: the next release cannot change its template")
	}
	pod := ppGet(job, "spec", "template", "spec")
	container := ppNamed(ppGet(job, "spec", "template", "spec", "containers"), "flux-first")
	image, _ := container["image"].(string)
	if tag, ok := strings.CutPrefix(image, ffImage); !ok || tag == "" {
		t.Errorf("the Job's image is %q: not pinned", image)
	}
	if !reflect.DeepEqual(container["args"], []any{"flux-first"}) {
		t.Errorf("the Job runs %v", container["args"])
	}

	volume := ppNamed(pod.(map[string]any)["volumes"], "release")
	name, _ := ppGet(volume, "configMap", "name").(string)
	release := ffFind(t, docs, "ConfigMap", name)
	if ppGet(release, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/substitute") != "disabled" {
		t.Error("Flux would substitute inside the bp-flux slot the Job reads")
	}
	if got := ppGet(release, "data", "03-flux.yaml"); got != string(tree[ppKit+"/03-flux.yaml"].Data) {
		t.Error("the Job does not read the bp-flux slot of the kit")
	}

	// The account the Pod runs as holds the rights the folder grants.
	account, _ := ppGet(job, "spec", "template", "spec", "serviceAccountName").(string)
	ffFind(t, docs, "ServiceAccount", account)
	for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
		subjects := ppGet(ffFind(t, docs, kind, "flux-first"), "subjects")
		if ppNamed(subjects, account) == nil {
			t.Errorf("the %s does not name the account %s", kind, account)
		}
	}
	rules, _ := ppGet(ffFind(t, docs, "ClusterRole", "flux-first"), "rules").([]any)
	for _, r := range rules {
		rule := r.(map[string]any)
		if reflect.DeepEqual(rule["apiGroups"], []any{"apiextensions.k8s.io"}) {
			if names, _ := rule["resourceNames"].([]any); len(names) != 14 {
				t.Errorf("the rule on %v names %d definitions, want 14", rule["resources"], len(names))
			}
		}
	}
}
