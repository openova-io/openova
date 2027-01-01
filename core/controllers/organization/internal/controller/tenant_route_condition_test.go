package controller

// tenant_route_condition_test.go: the condition ConsoleRouteReady. catalyst-api
// sends a browser to the sign-in step of an Organization's console only when
// the Organization reports it, so it is True only after the route with that
// step is written in every region.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// routesTheBridgeStep reads the Organization's console route in one region and
// says whether it sends exactly /oidc/auth somewhere.
func routesTheBridgeStep(t *testing.T, r *Reconciler, c client.Client, org *orgapi.Organization) bool {
	t.Helper()
	ns, name, _ := r.tenantRouteNameNS(org)
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(httpRouteGVK)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, route); err != nil {
		return false
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	for _, rule := range rules {
		matches, _, _ := unstructured.NestedSlice(rule.(map[string]any), "matches")
		for _, m := range matches {
			kind, _, _ := unstructured.NestedString(m.(map[string]any), "path", "type")
			value, _, _ := unstructured.NestedString(m.(map[string]any), "path", "value")
			if kind == "Exact" && value == "/oidc/auth" {
				return true
			}
		}
	}
	return false
}

func TestConsoleRouteReady_SaysWhatIsServed(t *testing.T) {
	ctx := context.Background()
	t.Run("True: the route is in every region", func(t *testing.T) {
		r, org, peer := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "two"})
		conds, degraded := r.reconcileConsoleServing(ctx, org)
		if degraded || len(conds) != 1 || conds[0].Type != consoleRouteReadyType || conds[0].Status != "True" {
			t.Fatalf("conditions %+v, degraded %v", conds, degraded)
		}
		for region, c := range map[string]client.Client{"host": r.Client, "peer": peer} {
			if !routesTheBridgeStep(t, r, c, org) {
				t.Errorf("%s region: True without the sign-in step in the route", region)
			}
		}
	})
	t.Run("False: a region is not reached", func(t *testing.T) {
		r, org, _ := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "unwired"})
		conds, degraded := r.reconcileConsoleServing(ctx, org)
		if !degraded || len(conds) != 1 || conds[0].Status != "False" || conds[0].Reason != consoleRouteReasonNotServed ||
			!strings.Contains(conds[0].Message, "unwired secondary region") {
			t.Fatalf("conditions %+v, degraded %v", conds, degraded)
		}
	})
	t.Run("absent: no pool host, no route", func(t *testing.T) {
		r, _, _ := makeReconciler(t, sampleOrg())
		if conds, degraded := r.reconcileConsoleServing(ctx, sampleOrg()); degraded || len(conds) != 0 {
			t.Fatalf("conditions %+v, degraded %v", conds, degraded)
		}
	})
}

// The condition is in the status of a pass that succeeds and of one that fails
// at a later step, so a failing application step does not close the console.
func TestConsoleRouteReady_IsInEveryStatusOfAPass(t *testing.T) {
	for name, tc := range map[string]struct {
		membersErr, realmErr error
		reason               string // of Ready; "" = the pass did not fail
	}{
		"a pass that succeeds":           {},
		"a pass that fails later":        {membersErr: errors.New("HTTP 500"), reason: "KeycloakGroupMembersFailed"},
		"a pass that fails at the realm": {realmErr: errors.New("HTTP 503"), reason: "PerOrgRealmFailed"},
	} {
		t.Run(name, func(t *testing.T) {
			org := sampleOrg()
			org.Spec.TenantPublic = orgapi.OrganizationTenantPublic{ParentDomain: "pool.test"}
			r, _, kc := makeReconciler(t, org)
			r.Scheme().AddKnownTypeWithName(httpRouteGVK, &unstructured.Unstructured{})
			r.Scheme().AddKnownTypeWithName(httpRouteListGVK, &unstructured.UnstructuredList{})
			kc.membersErr, kc.realmEnsureErr = tc.membersErr, tc.realmErr
			r.PerOrgRealmEnabled = true
			for range 3 { // two of them only add a finalizer
				reconcileOnce(t, r)
			}
			got := getAcme(t, r)
			ready := conditionOf(&got, "Ready")
			if ready == nil || tc.reason != "" && ready.Reason != tc.reason || tc.reason == "" && strings.HasSuffix(ready.Reason, "Failed") {
				t.Fatalf("Ready = %+v, want the reason %q", ready, tc.reason)
			}
			if c := conditionOf(&got, consoleRouteReadyType); c == nil || c.Status != "True" {
				t.Errorf("ConsoleRouteReady = %+v in %v, want True", c, conditionTypes(got.Status.Conditions))
			}
		})
	}
}

// A held pass keeps the live status. It leaves no True behind for a route or a
// certificate that it did not find in place, and everything else as it was.
func TestServing_IsNotKeptByAHeldPassThatDidNotFindIt(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		cell tlsCell
		want string // ConsoleRouteReady; "" = absent
		tls  string // TLSReady
	}{
		"both are in place":             {tlsCell{host: "pool", cert: "issued", issuer: true, regions: "two"}, "True", "True"},
		"a region is not reached":       {tlsCell{host: "pool", cert: "issued", issuer: true, regions: "unwired"}, "False", "False"},
		"the certificate is not issued": {tlsCell{host: "pool", cert: "refused", issuer: true, regions: "two"}, "True", "False"},
		"the pool host is no more":      {tlsCell{host: "none", issuer: true, regions: "one"}, "", "Unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			r, org, _ := tlsFixture(t, tc.cell)
			r.Offer = staticOffer{err: errors.New("the committed offer is not synced yet")}
			key := client.ObjectKeyFromObject(org)
			live := &orgapi.Organization{}
			if err := r.Get(ctx, key, live); err != nil {
				t.Fatal(err)
			}
			live.Status = fullStatus()
			live.Status.Conditions = append(slices.DeleteFunc(live.Status.Conditions, func(c orgapi.Condition) bool { return c.Type == tlsReadyType }),
				orgapi.Condition{Type: tlsReadyType, Status: "True", Reason: tlsReasonIssued, LastTransitionTime: metav1.Now()},
				orgapi.Condition{Type: consoleRouteReadyType, Status: "True", Reason: consoleRouteReasonWritten, LastTransitionTime: metav1.Now()})
			if err := r.Status().Update(ctx, live); err != nil {
				t.Fatal(err)
			}
			before := statusWithout(t, live.Status, "Ready", tlsReadyType, consoleRouteReadyType)
			for range 2 { // the first pass may only add the finalizer
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Get(ctx, key, live); err != nil {
				t.Fatal(err)
			}
			if c := conditionOf(live, "Ready"); c == nil || c.Reason != "OfferUnknown" {
				t.Fatalf("Ready = %+v, want a held pass", c)
			}
			got := ""
			if c := conditionOf(live, consoleRouteReadyType); c != nil {
				got = c.Status
			}
			if got != tc.want {
				t.Errorf("ConsoleRouteReady = %q, want %q", got, tc.want)
			}
			if c := conditionOf(live, tlsReadyType); c == nil || c.Status != tc.tls {
				t.Errorf("TLSReady = %+v, want %s", c, tc.tls)
			}
			if after := statusWithout(t, live.Status, "Ready", tlsReadyType, consoleRouteReadyType); after != before {
				t.Errorf("the rest of the status changed\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}
