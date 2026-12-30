package handler

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// factsRegion is a fake region cluster whose sovereign-variables names its
// mesh, and whose server-side apply of a ConfigMap creates or replaces it.
func factsRegion(t *testing.T, meshName, meshID string) *dynamicfake.FakeDynamicClient {
	t.Helper()
	vars := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "sovereign-variables", "namespace": "flux-system"},
		"data": map[string]any{"SOVEREIGN_DEPLOYMENT_ID": "0123456789abcdef", "SOVEREIGN_FQDN": "t99.example.test",
			"CLUSTER_MESH_NAME": meshName, "CLUSTER_MESH_ID": meshID}}}
	c := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), vars)
	c.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.PatchAction)
		if p.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(p.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		if _, err := c.Tracker().Get(a.GetResource(), a.GetNamespace(), p.GetName()); err != nil {
			return true, obj, c.Tracker().Create(a.GetResource(), obj, a.GetNamespace())
		}
		return true, obj, c.Tracker().Update(a.GetResource(), obj, a.GetNamespace())
	})
	return c
}

// factsState puts the working directory of a two-region deployment, with the
// outputs the facts and the registry are read from, where the engine keeps it.
func factsState(t *testing.T, depID string) {
	t.Helper()
	work := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	registry, err := os.ReadFile(filepath.Clean("../../../../../../scripts/tests/check-network-registry/valid-two-regions.json"))
	if err != nil {
		t.Fatal(err)
	}
	facts := map[string]string{
		"network_ids_json": `{"region-a":"net-a","region-b":"net-b"}`, "subnet_ids_json": `{"region-a":"subnet-a","region-b":"subnet-b"}`,
		"security_group_ids_json": `{"region-a":"sg-a","region-b":"sg-b"}`, "k3s_server_url": `{"region-a":"https://10.127.1.2:6443","region-b":"https://10.137.1.2:6443"}`,
		"keypair_name": "catalyst-t99-key", "image_ref": "image-1", "name_prefix": "catalyst-t99",
	}
	state, err := json.Marshal(map[string]any{"version": 4, "resources": []any{}, "outputs": map[string]any{
		"day2_facts":       map[string]any{"value": facts, "type": []any{"map", "string"}},
		"network_registry": map[string]any{"value": strings.Join(strings.Fields(string(registry)), ""), "type": "string"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, depID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, depID, "terraform.tfstate"), state, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestPostHandoverDeliversTheInfrastructureFacts: the post-hand-over step
// writes ConfigMap catalyst-infra/infrastructure-facts into the cluster of
// every region of the deployment from the state of its working directory,
// each with the code of its own region (CLD-173).
func TestPostHandoverDeliversTheInfrastructureFacts(t *testing.T) {
	const depID = "0123456789abcdef"
	factsState(t, depID)
	primary, secondary := factsRegion(t, "t99-region-a", "1"), factsRegion(t, "t99-region-b", "2")
	h := &Handler{
		log:            slog.New(slog.NewJSONHandler(io.Discard, nil)),
		k8sCache:       newK8sCacheWithClusters(t, map[string]*dynamicfake.FakeDynamicClient{depID: primary, depID + "-region-b-1": secondary}),
		kubeconfigsDir: t.TempDir(),
	}
	h.runPostHandoverStateDelivery(&Deployment{ID: depID, Request: provisioner.Request{SovereignFQDN: "t99.example.test", Provider: "local"}})

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	for c, code := range map[*dynamicfake.FakeDynamicClient]string{primary: "region-a", secondary: "region-b"} {
		obj, err := c.Tracker().Get(gvr, "catalyst-infra", "infrastructure-facts")
		if err != nil {
			t.Fatalf("region %s holds no facts ConfigMap: %v", code, err)
		}
		text, _, _ := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "data", "facts.auto.tfvars.json")
		var got map[string]string
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatal(err)
		}
		if got["region_code"] != code || got["deployment_id"] != depID || got["sovereign_fqdn"] != "t99.example.test" || got["image_ref"] != "image-1" {
			t.Errorf("region %s holds %v", code, got)
		}
	}
}

// TestPostHandoverDeliversAfterAFailedVerdict: a deployment whose first Phase-1
// watch failed has its clusters in quarantine (#5285), and a retry that then
// hands over does not lift it. The delivery lifts it, waits for the clusters and
// brings every region the installation document of its cloud (CTL-612), of the
// document alone, and the infrastructure facts.
func TestPostHandoverDeliversAfterAFailedVerdict(t *testing.T) {
	const depID = "0123456789abcdef"
	factsState(t, depID)
	regions := map[string]*dynamicfake.FakeDynamicClient{
		depID:                 factsRegion(t, "t99-region-a", "1"),
		depID + "-region-b-1": factsRegion(t, "t99-region-b", "2"),
	}
	h := &Handler{
		log:            slog.New(slog.NewJSONHandler(io.Discard, nil)),
		k8sCache:       newK8sCacheWithClusters(t, regions),
		kubeconfigsDir: t.TempDir(),
	}
	h.k8sCache.QuarantineDeployment(depID)
	if left := h.k8sCache.Clusters(); len(left) != 0 {
		t.Fatalf("the quarantine left %v", left)
	}

	// The rescan of the kubeconfig directory: it offers the clusters again and
	// again, and the factory refuses them while the quarantine stands.
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for len(h.k8sCache.Clusters()) < len(regions) {
			for id, c := range regions {
				if err := h.k8sCache.AddCluster(k8scache.ClusterRef{ID: id, DynamicClient: c}); err != nil {
					t.Errorf("add %s: %v", id, err)
					return
				}
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	h.runPostHandoverStateDelivery(&Deployment{ID: depID, Request: provisioner.Request{
		SovereignFQDN: "t99.example.test", Provider: "huawei", Regions: make([]provisioner.RegionSpec, len(regions)),
	}})
	close(stop)
	<-stopped

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	for id, c := range regions {
		if _, err := c.Tracker().Get(gvr, "catalyst-infra", "infrastructure-facts"); err != nil {
			t.Errorf("%s holds no facts ConfigMap: %v", id, err)
		}
		obj, err := c.Tracker().Get(gvr, "catalyst-system", "cloud-installation-test-installation")
		if err != nil {
			t.Errorf("%s holds no installation document: %v", id, err)
			continue
		}
		data, _, _ := unstructured.NestedStringMap(obj.(*unstructured.Unstructured).Object, "data")
		if len(data) != 1 || !strings.Contains(data["profile.yaml"], "name: test-installation") {
			t.Errorf("%s holds an installation ConfigMap with the data %v, not the document alone", id, data)
		}
	}
}
