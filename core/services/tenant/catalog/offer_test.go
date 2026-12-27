package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// The offer writes shapes as JSON numbers that may be decimals; each axis
// becomes an integer cap, and an axis left out is unmetered. 2.01 vCPU is
// 2009.99… millicores in floating point: the cap is rounded to 2010, never
// cut to 2009.
func TestPackageLimits_DecimalShapes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"packages":[
 {"sku":"plan.xs","shape":{"vcpu":2.01,"memory_gb":1.5}},
 {"sku":"plan.s","shape":{"vcpu":2,"memory_gb":4,"disk_gb":50}}]}`))
	}))
	defer srv.Close()
	o := NewOffer(srv.URL + "/")

	p, err := o.PlanBySlug(context.Background(), "XS")
	if err != nil || p == nil {
		t.Fatalf("PlanBySlug(XS) = %v, %v", p, err)
	}
	if got, want := p.Limits(), (Limits{CpuMilli: 2010, RamMB: 1536, DiskGB: 0}); got != want {
		t.Fatalf("Limits(plan.xs) = %+v, want %+v", got, want)
	}
	if p.Slug() != "xs" {
		t.Fatalf("Slug(plan.xs) = %q, want xs", p.Slug())
	}
	if p, err := o.PlanBySlug(context.Background(), "l"); err != nil || p != nil {
		t.Fatalf("PlanBySlug(l) = %v, %v, want nil, nil", p, err)
	}
}

// The add-ons of a plan are those the offer's feature matrix sells or includes
// with it; an add-on of another plan, a cell without an add-on and a feature
// that is not available are not among them.
func TestPlanBySlug_AddonsAreThoseOfThePlansCells(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"currency":"OMR","packages":[{"sku":"plan.s"},{"sku":"plan.xl"}],"features":[
		 {"key":"backup","addon_sku":"addon.backup","cells":{
		   "plan.s":{"state":"optional","addon_sku":"addon.backup"},
		   "plan.xl":{"state":"included","next_level_addon":{"addon_sku":"addon.backup-plus"}}}},
		 {"key":"ip","addon_sku":"addon.dedicated-ip","cells":{
		   "plan.s":{"state":"optional"},"plan.xl":{"state":"unavailable"}}},
		 {"key":"grow","cells":{"plan.s":{"state":"optional","grow_only":true}}}
		]}`))
	}))
	defer srv.Close()

	for slug, want := range map[string][]string{
		"s":  {"addon.backup", "addon.dedicated-ip"},
		"xl": {"addon.backup", "addon.backup-plus"},
	} {
		p, err := NewOffer(srv.URL).PlanBySlug(context.Background(), slug)
		if err != nil || p == nil {
			t.Fatalf("PlanBySlug(%q) = %v, %v", slug, p, err)
		}
		if !slices.Equal(p.Addons, want) {
			t.Errorf("add-ons of %q = %v, want %v", slug, p.Addons, want)
		}
	}
}
