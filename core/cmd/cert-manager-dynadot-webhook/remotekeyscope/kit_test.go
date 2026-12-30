package remotekeyscope

// The hand-over inputs of the kit layer clusters/_template/infrastructure/base
// (SEC-197): the ExternalSecret that fills Secret
// catalyst-infra/sovereign-base-secret-inputs, evaluated with the admission
// rule above on the files Flux applies, and the fields its reader and its
// not-ready window rest on.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	repoRoot = "../../../.."
	kitBase  = repoRoot + "/clusters/_template/infrastructure/base"
	inputs   = "sovereign-base-secret-inputs"
	infraNS  = "catalyst-infra"
	// inputsKey is the one store path of the hand-over inputs: the
	// namespace's own apps prefix, epoch 1. The ownership-pivot step of the
	// hand-over (SOV-420) writes it as sovereign-ops.
	inputsKey = "openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1"
)

// yamlDocs reads every non-empty document of a YAML file.
func yamlDocs(t *testing.T, path string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			t.Fatalf("%s is not YAML: %v", path, err)
		}
		if doc != nil {
			out = append(out, &unstructured.Unstructured{Object: doc})
		}
	}
}

// kitObjects reads the objects of every file that the layer's
// kustomization.yaml lists: what the Flux Kustomization infrastructure-config
// applies from this folder.
func kitObjects(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	k := yamlDocs(t, filepath.Join(kitBase, "kustomization.yaml"))
	if len(k) != 1 {
		t.Fatalf("%s/kustomization.yaml holds %d documents, want 1", kitBase, len(k))
	}
	files, _, err := unstructured.NestedStringSlice(k[0].Object, "resources")
	if err != nil || len(files) == 0 {
		t.Fatalf("%s/kustomization.yaml lists no resources (%v)", kitBase, err)
	}
	var out []*unstructured.Unstructured
	for _, f := range files {
		out = append(out, yamlDocs(t, filepath.Join(kitBase, f))...)
	}
	return out
}

// find returns the one object of kind, namespace and name, or fails.
func find(t *testing.T, objs []*unstructured.Unstructured, kind, ns, name string) *unstructured.Unstructured {
	t.Helper()
	var got *unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == kind && o.GetNamespace() == ns && o.GetName() == name {
			if got != nil {
				t.Fatalf("%s %s/%s is declared twice", kind, ns, name)
			}
			got = o
		}
	}
	if got == nil {
		t.Fatalf("no %s %s/%s", kind, ns, name)
	}
	return got
}

// field reads a nested field of an object, or nil.
func field(o *unstructured.Unstructured, path ...string) any {
	v, _, _ := unstructured.NestedFieldNoCopy(o.Object, path...)
	return v
}

// TestKitExternalSecretsAdmitted: every ExternalSecret and PushSecret of the
// layer is admitted by the rule as the chart renders it by default and with
// an empty legacyKeyMap, so none rests on a legacy prefix; the namespace of
// the hand-over inputs is one the binding judges; and the same object with
// its key under the legacy prefix catalyst/tofu/, or in a neighbouring
// namespace, is refused, so the admission is the rule's, not the harness's.
func TestKitExternalSecretsAdmitted(t *testing.T) {
	objs := kitObjects(t)
	es := find(t, objs, "ExternalSecret", infraNS, inputs)

	pol, bind := renderDefault(t)
	empty, _ := renderEmptyMap(t)

	nsObj := find(t, yamlDocs(t, repoRoot+"/clusters/_template/bootstrap-kit/64-bp-machine-operations.yaml"), "Namespace", "", infraNS)
	sel, err := metav1.LabelSelectorAsSelector(bind.Spec.MatchResources.NamespaceSelector)
	if err != nil {
		t.Fatalf("the binding's namespace selector: %v", err)
	}
	if !sel.Matches(labels.Set(nsObj.GetLabels())) {
		t.Fatalf("the binding does not judge namespace %s (labels %v): the rule would not see the hand-over inputs", infraNS, nsObj.GetLabels())
	}

	var cases []evalCase
	for _, o := range objs {
		if o.GetKind() == "ExternalSecret" || o.GetKind() == "PushSecret" {
			cases = append(cases, evalCase{o.GetKind() + " " + o.GetNamespace() + "/" + o.GetName() + " of the kit is admitted", o, true})
		}
	}
	legacy := es.DeepCopy()
	data, _, _ := unstructured.NestedSlice(legacy.Object, "spec", "data")
	if len(data) != 1 {
		t.Fatalf("ExternalSecret %s/%s has %d data entries, want 1", infraNS, inputs, len(data))
	}
	entry, ok := data[0].(map[string]any)
	if !ok || unstructured.SetNestedField(entry, "catalyst/tofu/sovereign-base-inputs", "remoteRef", "key") != nil ||
		unstructured.SetNestedSlice(legacy.Object, data, "spec", "data") != nil {
		t.Fatalf("ExternalSecret %s/%s: its data entry has no remoteRef to move", infraNS, inputs)
	}
	neighbour := es.DeepCopy()
	neighbour.SetNamespace("catalyst")
	cases = append(cases,
		evalCase{"the hand-over inputs under the legacy prefix catalyst/tofu/ are refused", legacy, false},
		evalCase{"the hand-over inputs' key in a neighbouring namespace is refused", neighbour, false})

	check(t, compile(pol, false), cases, pol.Spec.Validations[0].Message)
	check(t, compile(pol, true), cases, pol.Spec.Validations[0].Message)
	check(t, compile(empty, true), cases[:len(cases)-2], empty.Spec.Validations[0].Message)
}

// TestKitHandOverInputsShape: the ExternalSecret reads exactly the one store
// path, with the namespace's own store, and writes the one key the base
// Workspace of every pack reads; it has the fields under which External
// Secrets, at the pinned release, leaves it not ready and writes no Secret
// while the path is absent (default deletionPolicy Retain, data entries, no
// dataFrom: case T6 of platform/secrets-lib/chart/tests/eso-takeover/
// x3_test.go); its register entry is class K; and nothing in the kit waits
// for it.
func TestKitHandOverInputsShape(t *testing.T) {
	objs := kitObjects(t)
	es := find(t, objs, "ExternalSecret", infraNS, inputs)

	want := map[string]any{
		"refreshInterval": "1h",
		"secretStoreRef":  map[string]any{"kind": "SecretStore", "name": "openbao"},
		"target": map[string]any{
			"name":           inputs,
			"creationPolicy": "Owner",
			"template": map[string]any{
				"engineVersion": "v2",
				"data":          map[string]any{"secret.auto.tfvars.json": "{{ .password }}"},
			},
		},
		"data": []any{map[string]any{
			"secretKey": "password",
			"remoteRef": map[string]any{"key": inputsKey, "property": "password"},
		}},
	}
	if got := field(es, "spec"); !reflect.DeepEqual(got, want) {
		t.Errorf("ExternalSecret %s/%s spec:\n got  %#v\n want %#v", infraNS, inputs, got, want)
	}
	ann := es.GetAnnotations()
	if ann["secrets.openova.io/register-id"] != inputs {
		t.Errorf("register-id %q, want %q", ann["secrets.openova.io/register-id"], inputs)
	}
	if w := ann["secrets.openova.io/writer"]; !strings.Contains(w, "ownership-pivot") || !strings.Contains(w, "SOV-420") {
		t.Errorf("writer %q does not name the ownership-pivot step of SOV-420", w)
	}

	store := find(t, objs, "SecretStore", infraNS, "openbao")
	// The address and the CA follow the listener stage of OpenBao (SEC-330).
	wantStore := map[string]any{"provider": map[string]any{"vault": map[string]any{
		"server": "${OPENBAO_CLIENT_ADDRESS}", "path": "secret", "version": "v2",
		"caProvider": map[string]any{"type": "ConfigMap", "name": "openbao-listener-ca", "key": "ca.crt"},
		"auth": map[string]any{"kubernetes": map[string]any{
			"mountPath": "kubernetes", "role": "eso-ns", "serviceAccountRef": map[string]any{"name": "eso-reader"},
		}},
	}}}
	if got := field(store, "spec"); !reflect.DeepEqual(got, wantStore) {
		t.Errorf("SecretStore %s/openbao spec:\n got  %#v\n want %#v", infraNS, got, wantStore)
	}
	find(t, objs, "ServiceAccount", infraNS, "eso-reader")

	// The register entry the annotation names: class K, this namespace, a
	// name pattern that matches the target Secret and nothing longer.
	reg := yamlDocs(t, repoRoot+"/scripts/secret-guard-baselines/secret-object-register.yaml")
	entries, _, _ := unstructured.NestedSlice(reg[0].Object, "entries")
	hits := 0
	for _, e := range entries {
		m, _ := e.(map[string]any)
		if m["id"] != inputs {
			continue
		}
		hits++
		re, err := regexp.Compile(fmt.Sprint(m["name"]))
		if m["namespace"] != infraNS || m["class"] != "K" || m["removal"] != "none" || err != nil ||
			!re.MatchString(inputs) || re.MatchString(inputs+"-x") || re.MatchString("x-"+inputs) {
			t.Errorf("register entry %s: namespace %v, class %v, removal %v, name %v (%v); want %s, K, none and exactly %s",
				inputs, m["namespace"], m["class"], m["removal"], m["name"], err, infraNS, inputs)
		}
	}
	if hits != 1 {
		t.Errorf("the secret-object register holds %d entries %s, want 1", hits, inputs)
	}

	// The one reader: the second varFile of the base Workspace of every pack.
	packs, err := filepath.Glob(repoRoot + "/infra/providers/*/workspaces/base.yaml")
	if err != nil || len(packs) == 0 {
		t.Fatalf("no base Workspace in infra/providers/*/workspaces (%v)", err)
	}
	for _, p := range packs {
		ws := find(t, yamlDocs(t, p), "Workspace", infraNS, "sovereign-base")
		vf, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "varFiles")
		n := 0
		for _, v := range vf {
			m, _ := v.(map[string]any)
			ref, _ := m["secretKeyRef"].(map[string]any)
			if m["source"] == "SecretKey" && ref["name"] == inputs {
				n++
				if ref["key"] != "secret.auto.tfvars.json" {
					t.Errorf("%s reads key %v of Secret %s, which the ExternalSecret does not write", p, ref["key"], inputs)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s reads Secret %s %d times, want 1", p, inputs, n)
		}
	}

	// Nothing waits for the layer: the Flux Kustomization that applies it does
	// not wait and has no health check, and no Kustomization depends on it.
	ic := find(t, yamlDocs(t, repoRoot+"/clusters/_template/infrastructure/providers/infrastructure-config-kustomization.yaml"),
		"Kustomization", "flux-system", "infrastructure-config")
	if field(ic, "spec", "wait") != false || field(ic, "spec", "healthChecks") != nil || field(ic, "spec", "healthCheckExprs") != nil {
		t.Errorf("Kustomization infrastructure-config waits for its objects (wait %v, healthChecks %v, healthCheckExprs %v)",
			field(ic, "spec", "wait"), field(ic, "spec", "healthChecks"), field(ic, "spec", "healthCheckExprs"))
	}
	err = filepath.WalkDir(repoRoot+"/clusters/_template", func(p string, d os.DirEntry, err error) error {
		if ext := filepath.Ext(p); err != nil || d.IsDir() || (ext != ".yaml" && ext != ".yml") {
			return err
		}
		for _, o := range yamlDocs(t, p) {
			deps, _, _ := unstructured.NestedSlice(o.Object, "spec", "dependsOn")
			for _, dep := range deps {
				if m, _ := dep.(map[string]any); m["name"] == "infrastructure-config" {
					t.Errorf("%s: %s %s depends on infrastructure-config, which holds the not-ready hand-over inputs until the hand-over", p, o.GetKind(), o.GetName())
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk clusters/_template: %v", err)
	}
}
