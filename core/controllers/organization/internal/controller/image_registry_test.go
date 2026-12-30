package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

const (
	originRegistry = "origin.example.org"
	localRegistry  = "registry.sovereign.example"
)

// variablesDocument is a Source over the data of the variables document.
type variablesDocument struct {
	data map[string]string
	err  error
}

func (d *variablesDocument) ImageRegistry() (upstream.ImageRegistry, error) {
	if d.err != nil {
		return upstream.ImageRegistry{}, d.err
	}
	return upstream.ImageRegistryOf(d.data, originRegistry)
}

// flip writes what the cutover step upstream-flip writes.
func (d *variablesDocument) flip() {
	d.data = map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry, "REGISTRY_HOST": localRegistry}
}

const vclusterFile = "acme/catalyst-tenant/vcluster/vcluster.yaml"

// TestReconcile_ExistingOrganizationFollowsTheRegistrySwitch: an Organization
// made before the cutover has the origin's registry in its vCluster release.
// Its next reconcile after the switch commits the release with the
// Sovereign's own, and no file of it names the origin's any more.
func TestReconcile_ExistingOrganizationFollowsTheRegistrySwitch(t *testing.T) {
	doc := &variablesDocument{data: map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": localRegistry}}
	r, gs, _ := makeReconciler(t, sampleOrg())
	r.VClusterImageRegistry, r.Registry = originRegistry, doc
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	before, ok := committedFile(gs, vclusterFile)
	if !ok || !strings.Contains(string(before.content), "registry: "+originRegistry) || strings.Contains(string(before.content), localRegistry) {
		t.Fatalf("before the switch the release must name %s:\n%s", originRegistry, before.content)
	}

	doc.flip()
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	after, _ := committedFile(gs, vclusterFile)
	want := strings.ReplaceAll(string(before.content), originRegistry, localRegistry)
	if string(after.content) != want {
		t.Fatalf("after the switch the release is\n%s\nwant\n%s", after.content, want)
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for key, f := range gs.files {
		if strings.Contains(string(f.content), originRegistry) {
			t.Errorf("%s names the origin's registry after the switch", key)
		}
	}
}

// TestReconcile_RegistryUnknownWritesNothing: a registry that cannot be known
// changes no file, so the origin's host never goes back into Git, and the
// Organization is tried again after 30 seconds.
func TestReconcile_RegistryUnknownWritesNothing(t *testing.T) {
	doc := &variablesDocument{err: errors.New("the variables document is not synced yet")}
	r, gs, _ := makeReconciler(t, sampleOrg())
	r.VClusterImageRegistry, r.Registry = originRegistry, doc
	res, err := reconcileAcmeOnce(r)
	if err != nil || res.RequeueAfter != 30*time.Second {
		t.Fatalf("reconcile = (%+v, %v), want no error and a requeue after 30s", res, err)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&got, "Ready"); c == nil || c.Status != "False" || c.Reason != "RegistryUnknown" {
		t.Fatalf("Ready = %+v, want False RegistryUnknown", c)
	}
	if n := committedUnder(gs, ""); n != 0 {
		t.Fatalf("an unknown registry wrote %d files", n)
	}

	doc.err = nil
	doc.flip()
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	if f, _ := committedFile(gs, vclusterFile); !strings.Contains(string(f.content), "registry: "+localRegistry) {
		t.Fatal("the known registry did not write the release: the fixture proves nothing")
	}
}

func TestEveryOrganizationIsReadAgain(t *testing.T) {
	second := sampleOrg()
	second.Name, second.UID, second.Spec.Slug = "beta", "00000000-0000-0000-0000-000000000002", "beta"
	r, _, _ := makeReconciler(t, sampleOrg(), second)
	reqs, err := r.everyOrganization(context.Background())
	if err != nil || len(reqs) != 2 || reqs[0].Name != "acme" || reqs[1].Name != "beta" {
		t.Fatalf("everyOrganization = %v, %v; want acme and beta", reqs, err)
	}
}
