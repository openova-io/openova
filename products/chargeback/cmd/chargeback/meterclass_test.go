package main

import (
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/huawei"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The backfill classifies a stored line by the collector of its source's
// kind; a kind no collector claims gets the engine's class of its own SKUs
// and otherwise "other", never a class guessed from the shape of the SKU.
func TestMeterClassAsksTheCollectorOfTheKind(t *testing.T) {
	p := &huawei.Plugin{}
	if _, ok := collector.Get(p.Kind()); !ok {
		collector.Register(p)
	}
	for _, c := range []struct{ kind, sku, want string }{
		{p.Kind(), "ecs.s6.large.2", store.MeterClassComputeInstance},
		{p.Kind(), "evs.ssd.gb", store.MeterClassStorageBlock},
		{"no-such-kind", store.PlanSKUPrefix + "s", store.MeterClassPlatformPlan},
		{"no-such-kind", "ecs.s6.large.2", store.MeterClassOther},
	} {
		if got := meterClass(c.kind, c.sku); got != c.want {
			t.Errorf("meterClass(%q, %q) = %q, want %q", c.kind, c.sku, got, c.want)
		}
	}
}
