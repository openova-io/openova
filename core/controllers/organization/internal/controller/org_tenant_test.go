package controller

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// The labels of the two ways an Organization is born: the console's form
// (catalyst-api org_tenant_org_cr.go) and a paid storefront order (catalyst-api
// orgintake). Nothing in the controller may read the source.
const (
	orgSourceLabel      = "openova.io/source"
	orgSourceFunnel     = "org-tenant-funnel"
	orgSourceStorefront = "tenant-created-event"
	orgTenantIDLabel    = orgsignin.TenantIDLabel
)

func funnelOrg(own string, targets ...string) *orgapi.Organization {
	org := &orgapi.Organization{}
	org.Name = "beta"
	org.Labels = map[string]string{orgSourceLabel: orgSourceFunnel, orgTenantIDLabel: "org-9c21"}
	org.Spec.SovereignRef = "t07.omani.works"
	org.Spec.DisplayName = "Beta Logistics"
	org.Spec.Owners = []orgapi.OrganizationOwner{{Email: "owner@beta.example"}}
	org.Spec.TenantPublic.ParentDomain = "omani.homes"
	org.Spec.TenantPublic.OwnDomain = own
	org.Spec.TenantPublic.OwnDomainTargets = targets
	return org
}

func TestMailRelayOf(t *testing.T) {
	cases := []struct {
		name       string
		data       map[string]string
		host, port string
		err        bool
	}{
		{"no key of the contract", map[string]string{"OTHER": "x"}, gitops.DefaultOrgRealmSMTPHost, gitops.DefaultOrgRealmSMTPPort, false},
		{"local", map[string]string{"MAIL_MODE": "local"}, "", "", false},
		{"none", map[string]string{"MAIL_MODE": "none"}, "", "", false},
		{"parent", map[string]string{"MAIL_MODE": "parent"}, "", "", false},
		{"relay, default port", map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "Smtp.Example.org."}, "smtp.example.org", "587", false},
		{"relay with port", map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.example.org", "MAIL_RELAY_PORT": "2525"}, "smtp.example.org", "2525", false},
		{"unknown mode", map[string]string{"MAIL_MODE": "smtp"}, "", "", true},
		{"bad host", map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp_relay"}, "", "", true},
		{"bad port", map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.example.org", "MAIL_RELAY_PORT": "70000"}, "", "", true},
	}
	for _, c := range cases {
		host, port, err := mailRelayOf(c.data)
		if (err != nil) != c.err || host != c.host || port != c.port {
			t.Errorf("%s: got %q %q %v", c.name, host, port, err)
		}
	}
}

func TestOrgTenantInputs(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), OrgKeycloakChartVersion: "1.5.33"}
	plain := &orgapi.Organization{}
	if in, err := r.orgTenantInputs(context.Background(), plain); in != nil || err != nil {
		t.Fatalf("an Organization the funnel did not make: %v %v", in, err)
	}
	in, err := r.orgTenantInputs(context.Background(), funnelOrg("beta.example"))
	if err != nil || in == nil {
		t.Fatalf("funnel Organization: %v %v", in, err)
	}
	if in.TenantID != "org-9c21" || in.ParentDomain != "omani.homes" || in.OwnDomain != "beta.example" ||
		in.AdminEmail != "owner@beta.example" || in.CompanyName != "Beta Logistics" ||
		in.KeycloakChartVersion != "1.5.33" ||
		in.RealmSMTPHost != gitops.DefaultOrgRealmSMTPHost || in.RealmSMTPPort != gitops.DefaultOrgRealmSMTPPort {
		t.Errorf("inputs: %+v", *in)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name},
		Data: map[string]string{"MAIL_MODE": "bogus"}}
	r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	if _, err := r.orgTenantInputs(context.Background(), funnelOrg("")); err == nil {
		t.Error("an invalid mail mode must stop the render")
	}
}

// CTL-208 — one writer: while the retired org-tenants Kustomization is present
// and not suspended, the controller renders no per-Organization object; once
// it is suspended or gone, it does.
func TestOrgTenantInputsHoldsWhileRetiredSourceLive(t *testing.T) {
	source := func(suspend bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(sourcehandover.GVK)
		u.SetNamespace(sourcehandover.Namespace)
		u.SetName(sourcehandover.Name)
		u.Object["spec"] = map[string]any{"prune": true, "suspend": suspend}
		return u
	}
	r := &Reconciler{Client: fake.NewClientBuilder().WithObjects(source(false)).Build(), OrgKeycloakChartVersion: "1.5.33"}
	if in, err := r.orgTenantInputs(context.Background(), funnelOrg("")); err == nil || in != nil ||
		!strings.Contains(err.Error(), "not suspended") {
		t.Fatalf("live source: inputs %v, err %v; want the render held back", in, err)
	}
	r.Client = fake.NewClientBuilder().WithObjects(source(true)).Build()
	if in, err := r.orgTenantInputs(context.Background(), funnelOrg("")); err != nil || in == nil {
		t.Fatalf("suspended source: inputs %v, err %v; want the render", in, err)
	}
	r.Client = fake.NewClientBuilder().Build()
	if in, err := r.orgTenantInputs(context.Background(), funnelOrg("")); err != nil || in == nil {
		t.Fatalf("no source: inputs %v, err %v; want the render", in, err)
	}
}

// TestReconcileWithoutHooksWritesNothingWhileRetiredSourceLive models an
// upgrade run without the chart's hooks (helm --no-hooks): the new controller
// starts while the retired org-tenants source is still live. For an existing
// Organization the reconcile writes nothing to Gitea (no Org, repository or
// file: the Keycloak realm values and the Certificate are files of that
// repository), and the Organization's Ready condition says why in words a
// person can act on.
func TestReconcileWithoutHooksWritesNothingWhileRetiredSourceLive(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	org.Labels = map[string]string{orgSourceLabel: orgSourceFunnel, orgTenantIDLabel: "org-9c21"}
	source := &unstructured.Unstructured{}
	source.SetGroupVersionKind(sourcehandover.GVK)
	source.SetNamespace(sourcehandover.Namespace)
	source.SetName(sourcehandover.Name)
	source.Object["spec"] = map[string]any{"prune": true, "suspend": false}
	r, gs, _ := makeReconciler(t, org, source)
	// The Organization exists from before the upgrade: its Gitea Org and
	// repository are there, so nothing has to be created.
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if gs.createOrgs+gs.createRepos+gs.createFiles+gs.updateFiles != 0 {
		t.Fatalf("writes while the retired source is live: orgs %d repos %d file creates %d file updates %d; want none",
			gs.createOrgs, gs.createRepos, gs.createFiles, gs.updateFiles)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &got); err != nil {
		t.Fatalf("get organization: %v", err)
	}
	var ready *orgapi.Condition
	for i := range got.Status.Conditions {
		if got.Status.Conditions[i].Type == "Ready" {
			ready = &got.Status.Conditions[i]
		}
	}
	if ready == nil || ready.Status != "False" || ready.Reason != retiredSourceHoldReason ||
		!strings.Contains(ready.Message, "flux-system/org-tenants is not suspended") ||
		!strings.Contains(ready.Message, "once it is suspended or gone") {
		t.Fatalf("Ready condition %+v; want False, %s, a message naming the live source and what clears it", ready, retiredSourceHoldReason)
	}
}

func TestOwnDomainValidatedCondition(t *testing.T) {
	lookup := func(cname string, err error) func(context.Context, string) (string, error) {
		return func(_ context.Context, host string) (string, error) {
			if host != "console.beta.example" {
				return "", errors.New("unexpected host " + host)
			}
			return cname, err
		}
	}
	cases := []struct {
		name   string
		org    *orgapi.Organization
		cname  string
		err    error
		ok     bool
		status string
		reason string
		says   string
	}{
		{"free subdomain", funnelOrg(""), "", nil, false, "", "", ""},
		{"sovereign", funnelOrg("beta.example"), "t07.omani.works.", nil, true, "True", "CNAMEMatches", "a name of this Sovereign"},
		{"recorded target suffix", funnelOrg("beta.example", "edge.example.net"), "lb1.edge.example.net.", nil, true, "True", "CNAMEMatches", "lb1.edge.example.net"},
		{"elsewhere", funnelOrg("beta.example"), "other.example.com.", nil, true, "False", "CNAMEMismatch", "it must point at t07.omani.works or omani.homes"},
		{"no record", funnelOrg("beta.example"), "", &net.DNSError{IsNotFound: true}, true, "False", "LookupFailed", "no such record"},
	}
	for _, c := range cases {
		r := &Reconciler{LookupCNAME: lookup(c.cname, c.err)}
		cond, ok := r.ownDomainValidatedCondition(context.Background(), c.org)
		if ok != c.ok {
			t.Errorf("%s: ok %v", c.name, ok)
			continue
		}
		if !ok {
			continue
		}
		if cond.Type != ownDomainCondition || cond.Status != c.status || cond.Reason != c.reason || !strings.Contains(cond.Message, c.says) {
			t.Errorf("%s: %+v", c.name, cond)
		}
	}
	notFunnel := funnelOrg("beta.example")
	notFunnel.Labels = nil
	if _, ok := (&Reconciler{}).ownDomainValidatedCondition(context.Background(), notFunnel); ok {
		t.Error("an Organization the funnel did not make carries no own-domain condition")
	}
}
