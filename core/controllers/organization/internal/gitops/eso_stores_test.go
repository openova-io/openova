package gitops

import (
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// SEC-205 — the External Secrets reader of an Organization namespace
// (esoStoresTemplate): ServiceAccount eso-reader and SecretStore openbao in
// the host-applied tree. Each object is decoded strictly, so a field the
// objects must not carry fails the decode, and compared whole with the value
// written out below.

type esoMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels"`
}

type esoServiceAccount struct {
	APIVersion                   string  `json:"apiVersion"`
	Kind                         string  `json:"kind"`
	Metadata                     esoMeta `json:"metadata"`
	AutomountServiceAccountToken *bool   `json:"automountServiceAccountToken"`
}

type esoServiceAccountRef struct {
	Name string `json:"name"`
}

type esoKubernetesAuth struct {
	MountPath         string               `json:"mountPath"`
	Role              string               `json:"role"`
	ServiceAccountRef esoServiceAccountRef `json:"serviceAccountRef"`
}

type esoAuth struct {
	Kubernetes esoKubernetesAuth `json:"kubernetes"`
}

type esoCAProvider struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Key  string `json:"key"`
}

type esoVault struct {
	Server     string         `json:"server"`
	CAProvider *esoCAProvider `json:"caProvider"`
	Path       string         `json:"path"`
	Version    string         `json:"version"`
	Auth       esoAuth        `json:"auth"`
}

type esoProvider struct {
	Vault esoVault `json:"vault"`
}

type esoStoreSpec struct {
	Provider esoProvider `json:"provider"`
}

type esoSecretStore struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   esoMeta      `json:"metadata"`
	Spec       esoStoreSpec `json:"spec"`
}

type esoTrustMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// esoTrustConfigMap is the mirror of the listener CA: no data field, so a
// strict decode fails on any key the render would write itself.
type esoTrustConfigMap struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   esoTrustMeta `json:"metadata"`
}

func esoRender(t *testing.T, slug, plan string) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: slug, DisplayName: "Org " + slug, Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(%s, %s): %v", slug, plan, err)
	}
	return out
}

// esoDocs splits the rendered file into its YAML documents.
func esoDocs(t *testing.T, out map[string][]byte, path string) []string {
	t.Helper()
	raw, ok := out[path]
	if !ok {
		t.Fatalf("missing %s", path)
	}
	return strings.Split(string(raw), "\n---\n")
}

func wantESOReader(slug string) esoServiceAccount {
	no := false
	return esoServiceAccount{
		APIVersion: "v1",
		Kind:       "ServiceAccount",
		Metadata: esoMeta{Name: "eso-reader", Namespace: slug, Labels: map[string]string{
			"openova.io/organization":     slug,
			"openova.io/managed-by":       "catalyst",
			"app.kubernetes.io/component": "eso-reader",
		}},
		AutomountServiceAccountToken: &no,
	}
}

func wantOpenBaoStore(slug string) esoSecretStore {
	return esoSecretStore{
		APIVersion: "external-secrets.io/v1",
		Kind:       "SecretStore",
		Metadata: esoMeta{Name: "openbao", Namespace: slug, Labels: map[string]string{
			"openova.io/organization": slug,
			"openova.io/managed-by":   "catalyst",
		}},
		Spec: esoStoreSpec{Provider: esoProvider{Vault: esoVault{
			Server:     "https://openbao.openbao.svc.cluster.local:8202",
			CAProvider: &esoCAProvider{Type: "ConfigMap", Name: "openbao-listener-trust", Key: "ca.crt"},
			Path:       "secret",
			Version:    "v2",
			Auth: esoAuth{Kubernetes: esoKubernetesAuth{
				MountPath:         "kubernetes",
				Role:              "eso-ns",
				ServiceAccountRef: esoServiceAccountRef{Name: "eso-reader"},
			}},
		}}},
	}
}

func wantListenerTrust(slug string) esoTrustConfigMap {
	return esoTrustConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Metadata: esoTrustMeta{Name: "openbao-listener-trust", Namespace: slug, Labels: map[string]string{
			"openova.io/organization":     slug,
			"openova.io/managed-by":       "catalyst",
			"app.kubernetes.io/component": "openbao-listener-trust",
		}, Annotations: map[string]string{
			"reflector.v1.k8s.emberstack.com/reflects": "openbao/openbao-listener-ca",
		}},
	}
}

// SEC-330: the store of an Organization namespace dials the address the
// controller is given, or the address of the stage when it is given the
// stage alone; given neither, the render fails (no default).
func TestStoreDialsTheStageAddress(t *testing.T) {
	t.Parallel()
	const tls = "https://openbao.openbao.svc.cluster.local:8202"
	const plain = "http://openbao.openbao.svc.cluster.local:8200"
	for _, tc := range []struct{ stage, given, want string }{
		{"", tls, tls},
		{"", plain, plain},
		{"tls", "", tls},
		{"both-clients-tls", "", tls},
		{"both-clients-plain", "", plain},
	} {
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Org acme", Tier: "org", PlanSlug: "m",
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
			OpenBaoAddr: tc.given, OpenBaoListenerStage: tc.stage})
		if err != nil {
			t.Fatalf("Render(stage %q, OpenBaoAddr %q): %v", tc.stage, tc.given, err)
		}
		docs := esoDocs(t, out, SharedHostAppsDir+"/"+esoStoresDoc)
		var store esoSecretStore
		if err := yaml.UnmarshalStrict([]byte(docs[1]), &store); err != nil {
			t.Fatalf("stage %q, OpenBaoAddr %q: second document does not decode strictly as a SecretStore: %v", tc.stage, tc.given, err)
		}
		if got := store.Spec.Provider.Vault.Server; got != tc.want {
			t.Errorf("stage %q, OpenBaoAddr %q: the store dials %q, want %q", tc.stage, tc.given, got, tc.want)
		}
	}
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Org acme", Tier: "org", PlanSlug: "m",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4"})
	if !errors.Is(err, storetls.ErrNoListener) {
		t.Fatalf("Render with neither the stage nor the address = %d files, %v; want storetls.ErrNoListener", len(out), err)
	}
}

// SEC-330: the store of an Organization namespace dials the TLS listener and
// trusts the listener CA. Its caProvider names the ConfigMap rendered beside
// it, the reflector's mirror of openbao/openbao-listener-ca, so the CA it
// reads exists in the same namespace and no certificate of the listener's
// issuer is held there; no store of the tree dials plain http.
func TestStoreManifestsCarryTheListenerCA(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{"acme", "globex"} {
		out := esoRender(t, slug, "m")
		docs := esoDocs(t, out, SharedHostAppsDir+"/"+esoStoresDoc)
		if len(docs) != 4 {
			t.Fatalf("slug %s: %s holds %d documents, want 4", slug, esoStoresDoc, len(docs))
		}
		var store esoSecretStore
		if err := yaml.UnmarshalStrict([]byte(docs[1]), &store); err != nil {
			t.Fatalf("slug %s: second document does not decode strictly as a SecretStore: %v", slug, err)
		}
		vault := store.Spec.Provider.Vault
		if !strings.HasPrefix(vault.Server, "https://") || !strings.HasSuffix(vault.Server, ":8202") {
			t.Errorf("slug %s: the store dials %q, want the TLS listener https://...:8202", slug, vault.Server)
		}
		var trust esoTrustConfigMap
		if err := yaml.UnmarshalStrict([]byte(docs[2]), &trust); err != nil {
			t.Fatalf("slug %s: third document does not decode strictly as the mirror ConfigMap: %v", slug, err)
		}
		if vault.CAProvider == nil {
			t.Fatalf("slug %s: the store carries no caProvider", slug)
		}
		if trust.Kind != "ConfigMap" || vault.CAProvider.Type != "ConfigMap" || vault.CAProvider.Name != trust.Metadata.Name || vault.CAProvider.Key != "ca.crt" {
			t.Errorf("slug %s: caProvider %+v does not read ca.crt of the mirror %s %q", slug, *vault.CAProvider, trust.Kind, trust.Metadata.Name)
		}
		if trust.Metadata.Namespace != slug || trust.Metadata.Annotations["reflector.v1.k8s.emberstack.com/reflects"] != "openbao/openbao-listener-ca" {
			t.Errorf("slug %s: the ConfigMap is not the namespace's mirror of openbao/openbao-listener-ca: %+v", slug, trust)
		}
		for path, raw := range out {
			if strings.Contains(string(raw), "name: openbao-listener-ca") {
				t.Errorf("slug %s: %s references the listener's issuer outside the store's namespace", slug, path)
			}
		}
		for path, raw := range out {
			if strings.Contains(string(raw), "http://openbao.") {
				t.Errorf("slug %s: %s dials the store over plain http", slug, path)
			}
		}
	}
}

// The file holds exactly four documents, the ServiceAccount, the SecretStore,
// the ConfigMap that mirrors the listener CA and the SecretStore of the keys of
// the backup buckets, each equal to its expected value, in the namespace named
// by the slug.
func TestESOStores_ExactObjects(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{"acme", "globex"} {
		out := esoRender(t, slug, "m")
		docs := esoDocs(t, out, SharedHostAppsDir+"/"+esoStoresDoc)
		if len(docs) != 4 {
			t.Fatalf("slug %s: %s holds %d documents, want 4 (ServiceAccount eso-reader, SecretStore openbao, ConfigMap openbao-listener-trust, SecretStore openbao-backup)\n%s",
				slug, esoStoresDoc, len(docs), out[SharedHostAppsDir+"/"+esoStoresDoc])
		}
		var sa esoServiceAccount
		if err := yaml.UnmarshalStrict([]byte(docs[0]), &sa); err != nil {
			t.Fatalf("slug %s: first document does not decode strictly as a ServiceAccount: %v\n%s", slug, err, docs[0])
		}
		if want := wantESOReader(slug); !reflect.DeepEqual(sa, want) {
			t.Errorf("slug %s: ServiceAccount:\n got %+v\nwant %+v", slug, sa, want)
		}
		if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
			t.Errorf("slug %s: eso-reader must set automountServiceAccountToken: false", slug)
		}
		var store esoSecretStore
		if err := yaml.UnmarshalStrict([]byte(docs[1]), &store); err != nil {
			t.Fatalf("slug %s: second document does not decode strictly as a SecretStore: %v\n%s", slug, err, docs[1])
		}
		if want := wantOpenBaoStore(slug); !reflect.DeepEqual(store, want) {
			t.Errorf("slug %s: SecretStore:\n got %+v\nwant %+v", slug, store, want)
		}
		var trust esoTrustConfigMap
		if err := yaml.UnmarshalStrict([]byte(docs[2]), &trust); err != nil {
			t.Fatalf("slug %s: third document does not decode strictly as the mirror ConfigMap: %v\n%s", slug, err, docs[2])
		}
		if want := wantListenerTrust(slug); !reflect.DeepEqual(trust, want) {
			t.Errorf("slug %s: ConfigMap:\n got %+v\nwant %+v", slug, trust, want)
		}
		var backup esoSecretStore
		if err := yaml.UnmarshalStrict([]byte(docs[3]), &backup); err != nil {
			t.Fatalf("slug %s: fourth document does not decode strictly as a SecretStore: %v\n%s", slug, err, docs[3])
		}
		want := wantOpenBaoStore(slug)
		want.Metadata.Name, want.Spec.Provider.Vault.Path = "openbao-backup", "mounted"
		if !reflect.DeepEqual(backup, want) {
			t.Errorf("slug %s: SecretStore of the backups:\n got %+v\nwant %+v", slug, backup, want)
		}
	}
}

// The file renders for every plan, in the shared host-apps tree and in its
// region-baseline copy, byte for byte the same; both host-apps indexes list
// exactly their nine documents; the boundary index and the apps tree (which
// is applied inside the vCluster) never name it.
func TestESOStores_RenderedHostSideForEveryPlan(t *testing.T) {
	t.Parallel()
	wantIndex := []string{"agenity-model-trial-fence.yaml", "agent-pod-fence.yaml", "agent-pod-workspace.yaml", "ciliumnetworkpolicy.yaml", "database-archive.yaml", "eso-stores.yaml", "org-fence-api.yaml", "org-fence.yaml", "provisioning-rbac.yaml"}
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := esoRender(t, "acme", plan)
		shared, ok := out[SharedHostAppsDir+"/"+esoStoresDoc]
		if !ok {
			t.Fatalf("plan %s: missing %s/%s", plan, SharedHostAppsDir, esoStoresDoc)
		}
		copied, ok := out[RegionBaselineHostAppsDir+"/"+esoStoresDoc]
		if !ok {
			t.Fatalf("plan %s: missing %s/%s", plan, RegionBaselineHostAppsDir, esoStoresDoc)
		}
		if string(copied) != string(shared) {
			t.Errorf("plan %s: %s/%s differs from the shared copy:\n%s", plan, RegionBaselineHostAppsDir, esoStoresDoc, copied)
		}
		for _, index := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
			raw, ok := out[index+"/kustomization.yaml"]
			if !ok {
				t.Fatalf("plan %s: missing %s/kustomization.yaml", plan, index)
			}
			var got []string
			for name := range parseKustomizationResources(string(raw)) {
				got = append(got, name)
			}
			sort.Strings(got)
			if !reflect.DeepEqual(got, wantIndex) {
				t.Errorf("plan %s: %s/kustomization.yaml lists %v, want %v", plan, index, got, wantIndex)
			}
		}
		for _, index := range []string{"vcluster/kustomization.yaml", SharedAppsDir + "/kustomization.yaml", RegionBaselineAppsDir + "/kustomization.yaml"} {
			raw, ok := out[index]
			if !ok {
				t.Fatalf("plan %s: missing %s", plan, index)
			}
			if strings.Contains(string(raw), esoStoresDoc) {
				t.Errorf("plan %s: %s lists %s", plan, index, esoStoresDoc)
			}
		}
		for path := range out {
			if strings.HasSuffix(path, "/"+esoStoresDoc) && path != SharedHostAppsDir+"/"+esoStoresDoc && path != RegionBaselineHostAppsDir+"/"+esoStoresDoc {
				t.Errorf("plan %s: %s renders outside the host-apps trees", plan, path)
			}
		}
	}
}

// No rendered object of an Organization carries the label
// secrets.openova.io/legacy-store, names the cluster-wide store, or is a
// store of any kind other than the SecretStores openbao and openbao-backup: an Organization
// namespace never gets the cluster-wide store (ADR-0018 S10).
func TestESOStores_NoLegacyOrClusterStore(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := esoRender(t, "acme", plan)
		stores := 0
		for path, raw := range out {
			s := string(raw)
			for _, banned := range []string{"secrets.openova.io/legacy-store", "ClusterSecretStore", "vault-region1", "openbao-mounted"} {
				if strings.Contains(s, banned) {
					t.Errorf("plan %s: %s carries %q", plan, path, banned)
				}
			}
			stores += strings.Count(s, "\nkind: SecretStore\n")
		}
		// Two SecretStores in the shared host-apps tree and two in its
		// region-baseline copy: the scan above read the file it judges.
		if stores != 4 {
			t.Errorf("plan %s: the rendered tree holds %d SecretStore documents, want 4 (host-apps and its region-baseline copy)", plan, stores)
		}
	}
}

// An Organization whose host-apps index was written before this file existed
// (and that the funnel extended with a route) gains the entry on the next
// reconcile, and keeps the funnel's entry.
func TestESOStores_MergedIntoAnExistingIndex(t *testing.T) {
	t.Parallel()
	existing := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n" +
		"  - app-wordpress-hostroute.yaml\n  - ciliumnetworkpolicy.yaml\n  - org-fence-api.yaml\n  - org-fence.yaml\n  - provisioning-rbac.yaml\n"
	out := esoRender(t, "acme", "m")
	merged, changed := MergeHostAppsIndexWithout(existing, string(out[SharedHostAppsDir+"/kustomization.yaml"]), nil)
	if !changed {
		t.Fatalf("merge into an index without %s reported no change", esoStoresDoc)
	}
	var got []string
	for name := range parseKustomizationResources(merged) {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"agenity-model-trial-fence.yaml", "agent-pod-fence.yaml", "agent-pod-workspace.yaml", "app-wordpress-hostroute.yaml", "ciliumnetworkpolicy.yaml", "database-archive.yaml", "eso-stores.yaml", "org-fence-api.yaml", "org-fence.yaml", "provisioning-rbac.yaml"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged index lists %v, want %v\n%s", got, want, merged)
	}
}
