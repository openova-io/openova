package controller

// tenant_route_condition_test.go: the condition ConsoleRouteReady. catalyst-api
// sends a browser to the sign-in step of an Organization's console only when
// the Organization reports it, so it is True only after the route with that
// step is written in every region.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	for name, membersErr := range map[string]error{"a pass that succeeds": nil, "a pass that fails later": errors.New("HTTP 500")} {
		t.Run(name, func(t *testing.T) {
			org := sampleOrg()
			org.Spec.TenantPublic = orgapi.OrganizationTenantPublic{ParentDomain: "pool.test"}
			r, _, kc := makeReconciler(t, org)
			r.Scheme().AddKnownTypeWithName(httpRouteGVK, &unstructured.Unstructured{})
			r.Scheme().AddKnownTypeWithName(httpRouteListGVK, &unstructured.UnstructuredList{})
			kc.membersErr = membersErr
			reconcileTwice(t, r, "acme")
			got := getAcme(t, r)
			ready := conditionOf(&got, "Ready")
			if failed := ready != nil && ready.Reason == "KeycloakGroupMembersFailed"; failed != (membersErr != nil) {
				t.Fatalf("Ready = %+v", ready)
			}
			if c := conditionOf(&got, consoleRouteReadyType); c == nil || c.Status != "True" {
				t.Errorf("ConsoleRouteReady = %+v in %v, want True", c, conditionTypes(got.Status.Conditions))
			}
		})
	}
}
