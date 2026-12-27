package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const installationDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: localhost, authURL: "", insecureTLS: true}
  regions:
    - {code: region-a, label: Region A, location: Test, zones: [region-a1], defaultZone: region-a1}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: s7n.large.4, vcpu: 2, memoryGiB: 8, roles: [control-plane, worker]}
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
`

// parentHolds makes docs the installation documents of the parent for one test.
func parentHolds(t *testing.T, docs ...string) {
	t.Helper()
	dir, list, read := provisioner.ProvidersDir, provisioner.ListInstallations, provisioner.ReadInstallation
	t.Cleanup(func() {
		provisioner.ProvidersDir, provisioner.ListInstallations, provisioner.ReadInstallation = dir, list, read
	})
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) {
		var out [][]byte
		for _, d := range docs {
			out = append(out, []byte(d))
		}
		return out, nil
	}
	provisioner.ReadInstallation = provisioner.InstallationByName(provisioner.ListInstallations)
}

// TestDeliverCloudInstallation: every cluster of the deployment gets the
// document's ConfigMap and nothing else in it, the primary first; a cluster
// that refuses it does not stop the next one.
func TestDeliverCloudInstallation(t *testing.T) {
	parentHolds(t, installationDoc)
	clusters := &fakeClusters{ids: []string{"0123456789abcdef-region-c-2", "fedcba9876543210", "0123456789abcdef-region-b-1",
		"0123456789abcdef", "0123456789abcdef-region-d-3"}, broken: map[string]bool{"0123456789abcdef-region-d-3": true}}
	calls := 0
	apply := func(_ context.Context, _ dynamic.Interface, cm *unstructured.Unstructured) error {
		calls++
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		if cm.GetKind() != "ConfigMap" || cm.GetNamespace() != "catalyst-system" || cm.GetName() != "cloud-installation-test-installation" ||
			cm.GetLabels()["catalyst.openova.io/cloud-installation"] != "true" ||
			!reflect.DeepEqual(data, map[string]string{"profile.yaml": installationDoc}) {
			t.Errorf("ConfigMap %v", cm.Object)
		}
		if calls == 2 {
			return errors.New("connection refused")
		}
		return nil
	}
	const done = ": cloud-installation-test-installation delivered (the deployment record)"
	got := DeliverCloudInstallation(context.Background(), "huawei", "test-installation", "0123456789abcdef", clusters, apply)
	want := []string{"0123456789abcdef" + done, "0123456789abcdef-region-b-1: connection refused",
		"0123456789abcdef-region-c-2" + done, "0123456789abcdef-region-d-3: not registered"}
	if !reflect.DeepEqual(got, want) || calls != 3 {
		t.Fatalf("%d calls, report %q\nwant %q", calls, got, want)
	}
}

// TestDeliverCloudInstallationWithoutADocument: a pack that requires no
// document has none to deliver, and one that cannot be named, read or placed
// is said in one line and written nowhere.
func TestDeliverCloudInstallationWithoutADocument(t *testing.T) {
	second := strings.Replace(installationDoc, "name: test-installation", "name: second-installation", 1)
	one := &fakeClusters{ids: []string{"0123456789abcdef"}}
	for _, row := range []struct {
		name, provider, stored string
		docs                   []string
		clusters               Clusters
		want                   string
	}{
		{"the pack requires none", "hetzner", "", nil, one, "none to deliver: "},
		{"no document on the parent", "huawei", "", nil, one, "not delivered: "},
		{"two documents and a record that names none", "huawei", "", []string{installationDoc, second}, one, "not delivered: "},
		{"the record names an absent one", "huawei", "gone", []string{installationDoc}, one, "not delivered: "},
		{"no cluster of the deployment", "huawei", "", []string{installationDoc}, &fakeClusters{}, "not delivered: "},
	} {
		t.Run(row.name, func(t *testing.T) {
			parentHolds(t, row.docs...)
			got := DeliverCloudInstallation(context.Background(), row.provider, row.stored, "0123456789abcdef", row.clusters,
				func(context.Context, dynamic.Interface, *unstructured.Unstructured) error {
					t.Error("a ConfigMap was written")
					return nil
				})
			if len(got) != 1 || !strings.HasPrefix(got[0], row.want) {
				t.Fatalf("report %q, want one line that begins %q", got, row.want)
			}
		})
	}
}
