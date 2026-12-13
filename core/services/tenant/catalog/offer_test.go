package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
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
