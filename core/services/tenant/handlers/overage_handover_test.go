package handlers

// overage_handover_test.go — the overage mode reaches the Organization
// (founder model 2026-10-10): POST /tenant/orgs and the settlement launch body
// decode overage_mode / grow_ceiling / spend_limit_month, the settled order
// wins at launch, and tenant.created carries them. A legacy record emits none.

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

var growCeil = events.GrowCeiling{VCPU: 8, MemoryGB: 16, DiskGB: 250, BandwidthMbps: 1000}

func TestCreateAndLaunchBodies_DecodeOverage(t *testing.T) {
	var c createOrgRequest
	if err := json.Unmarshal([]byte(`{"slug":"acme","package_sku":"plan.m","overage_mode":"grow",
		"grow_ceiling":{"vcpu":4,"memory_gb":16},"spend_limit_month":"25.000"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.OverageMode != "grow" || c.GrowCeiling == nil || c.GrowCeiling.VCPU != 4 || c.SpendLimitMonth != "25.000" {
		t.Errorf("create body overage: %+v ceiling=%+v", c, c.GrowCeiling)
	}
	got := decodeLaunchRequest(strings.NewReader(`{"order_id":"o1","package_sku":"plan.m","overage_mode":"grow",
		"grow_ceiling":{"vcpu":8,"memory_gb":16,"disk_gb":250,"bandwidth_mbps":1000},"spend_limit_month":"10.000"}`), "tid")
	if got.OverageMode != "grow" || got.GrowCeiling == nil || *got.GrowCeiling != growCeil || got.SpendLimitMonth != "10.000" {
		t.Errorf("launch body overage: %+v", got)
	}
}

func TestLaunchCommerce_Overage(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  launchRequest
		want store.Commerce
	}{
		{
			name: "grow order sets mode, ceiling and limit",
			req:  launchRequest{OverageMode: " Grow ", GrowCeiling: &growCeil, SpendLimitMonth: " 25.000 "},
			want: store.Commerce{OverageMode: "grow", GrowCeiling: &growCeil, SpendLimitMonth: "25.000", ClearGrow: true},
		},
		{
			name: "capped clears the grow fields of an earlier cart",
			req:  launchRequest{OverageMode: "capped", GrowCeiling: &growCeil, SpendLimitMonth: "5.000"},
			want: store.Commerce{OverageMode: "capped", ClearGrow: true},
		},
		{
			name: "no mode leaves the record alone",
			req:  launchRequest{GrowCeiling: &growCeil},
		},
		{
			name: "an unknown mode is ignored",
			req:  launchRequest{OverageMode: "unlimited", GrowCeiling: &growCeil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := launchCommerce(tc.req); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("commerce = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLaunchTenant_EmitsOverageFromPersistedTenant(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	h.launchTenant(context.Background(), &store.Tenant{
		ID: "tid", Slug: "acme", Subdomain: "acme", OwnerEmail: "o@acme.example",
		Apps: []string{"wordpress"}, PackageSKU: "plan.m",
		OverageMode: "grow", GrowCeiling: &growCeil, SpendLimitMonth: "25.000",
	})
	created := eventsByType(prod.published, "tenant.created")
	if len(created) != 1 {
		t.Fatalf("expected 1 tenant.created, got %d", len(created))
	}
	var p events.TenantCreatedPayload
	if err := json.Unmarshal(created[0].Data, &p); err != nil {
		t.Fatal(err)
	}
	if p.OverageMode != "grow" || p.GrowCeiling == nil || *p.GrowCeiling != growCeil || p.SpendLimitMonth != "25.000" {
		t.Errorf("tenant.created overage: %+v ceiling=%+v", p, p.GrowCeiling)
	}
}

func TestLaunchTenant_LegacyTenantEmitsNoOverageKeys(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	h.launchTenant(context.Background(), &store.Tenant{
		ID: "tid", Slug: "acme", Subdomain: "acme", OwnerEmail: "o@acme.example", Apps: []string{"wordpress"},
	})
	created := eventsByType(prod.published, "tenant.created")
	if len(created) != 1 {
		t.Fatalf("expected 1 tenant.created, got %d", len(created))
	}
	for _, key := range []string{"overage_mode", "grow_ceiling", "spend_limit_month"} {
		if strings.Contains(string(created[0].Data), key) {
			t.Errorf("legacy tenant leaked %s: %s", key, created[0].Data)
		}
	}
}
