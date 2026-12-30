package handlers

// checkout_dr_offer_test.go — what the active-passive topology adds to an
// order is the package's dr_topology cell in the committed offer, and nothing
// else: included on the package whose level is active-passive, the cell's
// next-level add-on price otherwise (never charged twice), free in grow mode
// on a grow-only cell, refused where the offer does not sell it.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/packages"
)

// withoutDRTopology removes the dr_topology feature: the offer says nothing
// about any package's topology.
func withoutDRTopology(m offerTree) offerTree {
	kept := []any{}
	for _, f := range m["features"].([]any) {
		if f.(offerTree)["key"] != "dr_topology" {
			kept = append(kept, f)
		}
	}
	m["features"] = kept
	return m
}

// mDRCell is the dr_topology cell of plan.m.
func mDRCell(t *testing.T, m offerTree) offerTree {
	t.Helper()
	return offerFeature(t, m, "dr_topology")["cells"].(offerTree)["plan.m"].(offerTree)
}

// withoutMNextLevel leaves M single region with no next level, not grow-only.
func withoutMNextLevel(t *testing.T, m offerTree) offerTree {
	delete(mDRCell(t, m), "next_level_addon")
	return m
}

// withUnpricedMNextLevel leaves M naming a next-level add-on with no price.
func withUnpricedMNextLevel(t *testing.T, m offerTree) offerTree {
	delete(mDRCell(t, m)["next_level_addon"].(offerTree), "price_month")
	return m
}

// Where the offer sells no priced next level on a package that is neither
// active-passive nor grow-only, the topology is refused as not offered: an
// unpriced next-level add-on is never charged at 0.
func TestPriceOrder_DRTopology_NotOfferedWithoutAPricedNextLevel(t *testing.T) {
	for name, edit := range map[string]func(*testing.T, offerTree) offerTree{
		"no next level":       withoutMNextLevel,
		"unpriced next level": withUnpricedMNextLevel,
	} {
		t.Run(name, func(t *testing.T) {
			h := &Handler{Packages: offerClient(t, edit(t, readOfferTree(t)))}
			p, err := h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.m", Topology: topologyActiveHotStandby})
			var refused *packages.RefusedError
			if !errors.As(err, &refused) || refused.PackageSKU != "plan.m" {
				t.Fatalf("priceOrder = %+v, %v; want a refusal naming plan.m", p, err)
			}
			if want := `the active-passive topology is not offered on package "plan.m"`; !strings.Contains(refused.Error(), want) {
				t.Fatalf("refusal %q does not say %q", refused.Error(), want)
			}
		})
	}
}

func TestPriceOrder_DRTopology_Combinations(t *testing.T) {
	type offerOf func(t *testing.T) offerTree
	defaultOffer := func(t *testing.T) offerTree { return readOfferTree(t) }
	ladder := func(t *testing.T) offerTree { return withDRGrowOnly(t, withGrow(t, readOfferTree(t))) }
	noDR := func(t *testing.T) offerTree { return withoutDRTopology(readOfferTree(t)) }
	noNext := func(t *testing.T) offerTree { return withoutMNextLevel(t, readOfferTree(t)) }
	unpricedNext := func(t *testing.T) offerTree { return withUnpricedMNextLevel(t, readOfferTree(t)) }

	for _, tc := range []struct {
		name     string
		offer    offerOf
		pkg      string
		topology string
		mode     string
		addons   []string
		// want: the topology price and the total, or the package a refusal names.
		topologyBaisa, totalBaisa int64
		refused                   string
	}{
		{"default offer, M single region", defaultOffer, "plan.m", topologySingleRegion, "", nil, 0, 4490, ""},
		{"default offer, M hot standby = next-level add-on price", defaultOffer, "plan.m", topologyActiveHotStandby, "", nil, 5000, 9490, ""},
		{"default offer, S hot standby", defaultOffer, "plan.s", topologyActiveHotStandby, "", nil, 5000, 7490, ""},
		{"default offer, M hot standby with the add-on line: charged once", defaultOffer, "plan.m", topologyActiveHotStandby, "", []string{"addon.dr-active-passive"}, 0, 9490, ""},
		{"ladder, XL hot standby is its own level", ladder, "plan.xl", topologyActiveHotStandby, "", nil, 0, 13990, ""},
		{"ladder, S single region", ladder, "plan.s", topologySingleRegion, "", nil, 0, 2490, ""},
		{"ladder, S hot standby capped: grow only", ladder, "plan.s", topologyActiveHotStandby, "", nil, 0, 0, "plan.s"},
		{"ladder, M hot standby in grow mode: overage, not a price", ladder, "plan.m", topologyActiveHotStandby, "grow", nil, 0, 4490, ""},
		{"offer silent on topology, M hot standby", noDR, "plan.m", topologyActiveHotStandby, "", nil, 0, 0, "plan.m"},
		{"offer silent on topology, M single region", noDR, "plan.m", topologySingleRegion, "", nil, 0, 4490, ""},
		{"no next level on M, single region", noNext, "plan.m", topologySingleRegion, "", nil, 0, 4490, ""},
		{"an unpriced next level on M, single region", unpricedNext, "plan.m", topologySingleRegion, "", nil, 0, 4490, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{Packages: offerClient(t, tc.offer(t))}
			p, err := h.priceOrder(context.Background(), pricingRequest{
				PackageSKU: tc.pkg, Topology: tc.topology, OverageMode: tc.mode, Addons: tc.addons,
			})
			if tc.refused != "" {
				var refused *packages.RefusedError
				if !errors.As(err, &refused) || refused.PackageSKU != tc.refused {
					t.Fatalf("want a refusal naming %s, got %v", tc.refused, err)
				}
				if refused.Error() == "" {
					t.Fatal("the refusal carries no sentence")
				}
				return
			}
			if err != nil {
				t.Fatalf("priceOrder: %v", err)
			}
			if p.TopologyBaisa != tc.topologyBaisa || p.TotalBaisa != tc.totalBaisa {
				t.Errorf("topology %d total %d, want %d / %d", p.TopologyBaisa, p.TotalBaisa, tc.topologyBaisa, tc.totalBaisa)
			}
		})
	}
}

// withLevelBetween puts "warm standby" between single region and
// active-passive: a level-0 cell's next-level add-on now sells warm standby.
func withLevelBetween(t *testing.T, m offerTree) offerTree {
	offerFeature(t, m, "dr_topology")["levels"] = []any{"single region", "warm standby", "active-passive"}
	return m
}

// The active-passive price is the next-level add-on's only when the level
// above the package's IS active-passive: one level below, it is charged; two
// levels below, the add-on sells warm standby and the topology is refused.
func TestPriceOrder_DRTopology_OnlyTheNextLevelIsActivePassive(t *testing.T) {
	m := withLevelBetween(t, readOfferTree(t))
	mDRCell(t, m)["level"] = 1
	h := &Handler{Packages: offerClient(t, m)}

	_, err := h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.s", Topology: topologyActiveHotStandby})
	var refused *packages.RefusedError
	if !errors.As(err, &refused) || refused.PackageSKU != "plan.s" ||
		!strings.Contains(refused.Error(), `the offer sells "warm standby" above it`) {
		t.Fatalf("S two levels below: want the plain refusal, got %v", err)
	}
	p, err := h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.m", Topology: topologyActiveHotStandby})
	if err != nil || p.TopologyBaisa != 5000 || p.TotalBaisa != 9490 {
		t.Fatalf("M one level below: priceOrder = %+v, %v; want topology 5000, total 9490", p, err)
	}
}

// A grow_only cell that also names a priced next-level add-on is charged
// that price in capped mode. The contract decides it: its Cell keeps no
// grow_only for the next level (core/controllers/pkg/offer/offer.go:89-92)
// and validates next_level_addon.price_month as money whatever grow_only
// says (offer.go:559-562), so the priced next level is on sale in capped
// mode; grow mode still bills the standby as overage.
func TestPriceOrder_DRTopology_GrowOnlyWithAPricedNextLevel(t *testing.T) {
	m := withGrow(t, readOfferTree(t))
	mDRCell(t, m)["grow_only"] = true
	h := &Handler{Packages: offerClient(t, m)}

	p, err := h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.m", Topology: topologyActiveHotStandby})
	if err != nil || p.TopologyBaisa != 5000 || p.TotalBaisa != 9490 {
		t.Fatalf("capped: priceOrder = %+v, %v; want the next-level price 5000, total 9490", p, err)
	}
	p, err = h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.m", Topology: topologyActiveHotStandby, OverageMode: "grow"})
	if err != nil || p.TopologyBaisa != 0 {
		t.Fatalf("grow: priceOrder = %+v, %v; want topology 0 (overage)", p, err)
	}
}

// A next-level price finer than thousandths is refused by name, never
// charged as the sentinel.
func TestPriceOrder_DRTopology_UnchargeableNextLevelIsRefused(t *testing.T) {
	m := readOfferTree(t)
	m["currency_decimals"] = 4
	mDRCell(t, m)["next_level_addon"].(offerTree)["price_month"] = "5.0001"
	h := &Handler{Packages: offerClient(t, m)}

	p, err := h.priceOrder(context.Background(), pricingRequest{PackageSKU: "plan.m", Topology: topologyActiveHotStandby})
	var refused *packages.RefusedError
	if !errors.As(err, &refused) || refused.AddonSKU != "addon.dr-active-passive" ||
		!strings.Contains(refused.Error(), "finer than thousandths") {
		t.Fatalf("priceOrder = %+v, %v; want a refusal naming addon.dr-active-passive", p, err)
	}
}

// The DR add-on bought as a line is billed on the line at 5.000, the
// topology adds nothing, and the line is part of what the order prepaid.
func TestPriceOrder_DRAddonLine_IsTheChargeAndPrepaid(t *testing.T) {
	h := &Handler{Packages: offerClient(t, readOfferTree(t))}
	p, err := h.priceOrder(context.Background(), pricingRequest{
		PackageSKU: "plan.m", Topology: topologyActiveHotStandby, Addons: []string{"addon.dr-active-passive"},
	})
	if err != nil {
		t.Fatalf("priceOrder: %v", err)
	}
	if len(p.Lines) != 1 || p.Lines[0].SKU != "addon.dr-active-passive" || p.Lines[0].AmountBaisa != 5000 || p.Lines[0].Redundant {
		t.Errorf("lines = %+v, want one addon.dr-active-passive line at 5000", p.Lines)
	}
	if p.PrepaidBaisa != 9490 {
		t.Errorf("prepaid = %d, want 9490 (plan 4490 + the add-on line 5000)", p.PrepaidBaisa)
	}
}

// A DR add-on line the package already includes through another feature is
// priced at 0, so it has not paid for the standby: the topology still adds
// the next-level price, once.
func TestPriceOrder_RedundantDRAddonLine_StillChargesTheTopology(t *testing.T) {
	m := readOfferTree(t)
	first := offerTree{"key": "standby_bundle", "name": "Standby bundle", "group": "resilience", "kind": "boolean",
		"teaser": false, "addon_sku": "addon.dr-active-passive", "cells": offerTree{"plan.m": offerTree{"state": "included"}}}
	m["features"] = append([]any{first}, m["features"].([]any)...)
	h := &Handler{Packages: offerClient(t, m)}
	p, err := h.priceOrder(context.Background(), pricingRequest{
		PackageSKU: "plan.m", Topology: topologyActiveHotStandby, Addons: []string{"addon.dr-active-passive"},
	})
	if err != nil {
		t.Fatalf("priceOrder: %v", err)
	}
	if len(p.Lines) != 1 || !p.Lines[0].Redundant || p.Lines[0].AmountBaisa != 0 {
		t.Fatalf("lines = %+v, want one redundant addon.dr-active-passive line at 0", p.Lines)
	}
	if p.TopologyBaisa != 5000 || p.TotalBaisa != 9490 {
		t.Errorf("topology %d total %d, want 5000 / 9490", p.TopologyBaisa, p.TotalBaisa)
	}
}
