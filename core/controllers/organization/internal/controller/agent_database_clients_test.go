package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	noDatabaseClients   = "substrate-podcert:\n  postgresClients: []\n"
	acmeDatabaseClients = "substrate-podcert:\n  postgresClients:\n  - acme/kagent-controller=kagent_owner_user,kagent_readwrite_user\n"
)

func databaseClientsSeed() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "flux-system", Name: "bp-kagent-organization-database-clients",
			Labels: map[string]string{"reconcile.fluxcd.io/watch": "Enabled"},
		},
		Data: map[string]string{"values.yaml": noDatabaseClients},
	}
}

func (fx *agentSpaceFixture) databaseClients(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	var cm corev1.ConfigMap
	if err := fx.c.Get(context.Background(), types.NamespacedName{Namespace: "flux-system", Name: "bp-kagent-organization-database-clients"}, &cm); err != nil {
		t.Fatal(err)
	}
	return &cm
}

// The signer admits the kagent controller of a live Organization, and of a
// removed one no longer.
func TestDatabaseClients_FollowTheLiveOrganizations(t *testing.T) {
	ctx := context.Background()
	fx := newAgentSpaceFixture(t, orgNamespace("acme"), orgNamespace("beta"))
	acme, beta := testOrg("acme", "uid-acme"), testOrg("beta", "uid-beta")
	if _, err := fx.w.Ensure(ctx, acme); err != nil {
		t.Fatal(err)
	}
	cm := fx.databaseClients(t)
	if got := cm.Data["values.yaml"]; got != acmeDatabaseClients {
		t.Errorf("clients after Ensure = %q, want %q", got, acmeDatabaseClients)
	}
	if cm.Labels["reconcile.fluxcd.io/watch"] != "Enabled" {
		t.Error("the update dropped the label by which Flux sees a change of the list")
	}
	version := cm.ResourceVersion
	if _, err := fx.w.Ensure(ctx, acme); err != nil {
		t.Fatal(err)
	}
	if got := fx.databaseClients(t).ResourceVersion; got != version {
		t.Error("a second pass with the same Organizations wrote the list again, which would restart the signer")
	}

	if _, err := fx.w.Ensure(ctx, beta); err != nil {
		t.Fatal(err)
	}
	both := acmeDatabaseClients + "  - beta/kagent-controller=kagent_owner_user,kagent_readwrite_user\n"
	if got := fx.databaseClients(t).Data["values.yaml"]; got != both {
		t.Errorf("clients of two Organizations = %q, want %q", got, both)
	}
	if err := fx.w.Teardown(ctx, beta); err != nil {
		t.Fatal(err)
	}
	if got := fx.databaseClients(t).Data["values.yaml"]; got != acmeDatabaseClients {
		t.Errorf("clients after a removal = %q, want %q", got, acmeDatabaseClients)
	}
}

// Without the kit's seed the space and its grants are made and the missing list
// is an error, so the pass is tried again; a removal goes through.
func TestDatabaseClients_WithoutTheSeed(t *testing.T) {
	ctx := context.Background()
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	if err := fx.c.Delete(ctx, databaseClientsSeed()); err != nil {
		t.Fatal(err)
	}
	org := testOrg("acme", "uid-acme")
	_, err := fx.w.Ensure(ctx, org)
	if err == nil || !strings.HasPrefix(err.Error(), "read the agent databases' client list flux-system/bp-kagent-organization-database-clients: ") {
		t.Errorf("Ensure = %v, want the missing list named", err)
	}
	fx.assertGrants(t, "acme", true)
	if err := fx.w.Teardown(ctx, org); err != nil {
		t.Errorf("Teardown = %v, want nil: no list admits nobody", err)
	}
}
