package capabilityapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// siteA is an installation document over the huawei pack.
const siteA = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata: {name: site-a}
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: cloud.example.test, authURL: "", insecureTLS: false}
  network: {apiCIDRs: ["192.0.2.0/24"]}
  regions:
    - {code: region-1, label: Region 1, location: Example City, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: 00000000-0000-0000-0000-000000000000
    flavors:
      - {name: example.xlarge, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: example.xlarge, workerFlavor: example.xlarge}
  registry: {mirrorEndpoint: "https://mirror.example.test"}
`

// The read route and the install route (binding.Resolve) read one cluster and one cloud profile, so they
// name the same default and agree on the managed implementation. The sovereign-admin's default is the managed
// one: it is the default where the cloud of the Sovereign offers the service, and nowhere else.
func TestReadRouteAndInstallRouteNameTheSameDefault(t *testing.T) {
	prev := binding.ProvidersDir
	t.Cleanup(func() { binding.ProvidersDir = prev })
	binding.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")

	const inCluster, managed = "bp-object-bucket", "bp-object-bucket-managed"
	bps := []*unstructured.Unstructured{provider(inCluster, "in-cluster", "", ""), provider(managed, "cloud-native", "", "")}
	sov := PolicyObject("t01.example.test", []Choice{{Name: "object-storage", Offered: []string{inCluster, managed},
		Default: managed, OrganizationChoice: "allowed"}})
	doc := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": cloudprofile.InstallationConfigMapPrefix + "site-a", "namespace": cloudprofile.InstallationNamespace},
		"data":     map[string]interface{}{cloudprofile.InstallationKey: siteA}}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "catalyst.openova.io", Version: "v1", Resource: "blueprints"}: "BlueprintList",
	}, bps[0], bps[1], sov, doc)

	for _, tc := range []struct {
		name, pack, installation string
		noClient                 bool
		def, reason              string // reason: a part of the managed implementation's unavailableReason
	}{
		{name: "the pack offers the service", pack: "huawei", def: managed},
		{name: "the installation document is read from the home cluster", pack: "huawei", installation: "site-a", def: managed},
		{name: "the pack does not offer the service", pack: "hetzner", def: inCluster, reason: "the cloud profile hetzner has no spec.services.objectbuckets"},
		{name: "no installation document of that name", pack: "huawei", installation: "site-b", def: inCluster, reason: `installation "site-b"`},
		{name: "the home cluster has no client", pack: "huawei", installation: "site-a", noClient: true, def: inCluster, reason: errNoClient.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cloudprofile.ProviderEnv, tc.pack)
			t.Setenv(cloudprofile.InstallationEnv, tc.installation)
			cache := syncedCache()
			cache.objects[testCluster] = bps
			cache.sovs = map[string][]*unstructured.Unstructured{testCluster: {sov}}
			if !tc.noClient {
				cache.dyn = map[string]*dynamicfake.FakeDynamicClient{testCluster: client}
			}
			// The production constructor: only the cache and the Sovereign check are replaced.
			rt := New(func() *k8scache.Factory { return nil }, nil)
			rt.cache = func() lister { return cache }
			rt.onSovereign = func() bool { return true }

			rec := serve(rt, "/api/v1/catalog/capabilities/object-storage", owner)
			var it Item
			if err := json.Unmarshal(rec.Body.Bytes(), &it); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("status %d, %v; body %s", rec.Code, err, rec.Body.String())
			}
			if it.Default != tc.def {
				t.Errorf("the read route names the default %q, want %q", it.Default, tc.def)
			}
			found := false
			for _, im := range it.Implementations {
				if im.Blueprint != managed {
					continue
				}
				found = true
				usable := tc.reason == ""
				if im.Available != usable || im.Offered != usable || (im.UnavailableReason == "") != usable || !strings.Contains(im.UnavailableReason, tc.reason) {
					t.Errorf("managed: offered %v, available %v, reason %q; want %v and a reason with %q", im.Offered, im.Available, im.UnavailableReason, usable, tc.reason)
				}
			}
			if !found {
				t.Errorf("the read route does not list %s", managed)
			}

			if tc.noClient {
				return // the install route has no cluster to read either
			}
			req := capability.Requirement{Capability: "object-storage", Contract: "v1", Alias: "objects"}
			got, refusal := binding.Resolve(context.Background(), client, nil, "bp-wiki", []capability.Requirement{req},
				[]instances.BackingSelection{{Capability: req.Capability, Alias: req.Alias}})
			if refusal != nil {
				t.Fatalf("the install route refuses: %+v", refusal)
			}
			if d := got[0].Implementation.Blueprint; d != it.Default {
				t.Errorf("the install route takes the default %q, the read route names %q", d, it.Default)
			}
		})
	}
}

var errNoClient = errors.New("the cluster has no dynamic client")
