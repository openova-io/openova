package handlers

// offer_fixture_test.go — the committed offer the handler tests price from,
// changed by a test, sealed and served as catalyst-api serves it.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/openova-io/openova/core/services/billing/packages"
)

const (
	defaultOfferPath = "../../../controllers/pkg/offer/default-offer.json"
	// defaultOfferHash is written out, not computed by the code under test.
	defaultOfferHash = "sha256:3fc0a4505fe5c4f28ef455aeb04658f70af55036b34f73cd2aa810541597846a"
)

type offerTree = map[string]any

// readOfferTree is the default offer as a changeable tree (json.Number kept).
func readOfferTree(t *testing.T) offerTree {
	t.Helper()
	raw, err := os.ReadFile(defaultOfferPath)
	if err != nil {
		t.Fatalf("read the default offer: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m offerTree
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode the default offer: %v", err)
	}
	return m
}

func offerPackage(t *testing.T, m offerTree, sku string) offerTree {
	t.Helper()
	for _, p := range m["packages"].([]any) {
		if p.(offerTree)["sku"] == sku {
			return p.(offerTree)
		}
	}
	t.Fatalf("the offer has no package %q", sku)
	return nil
}

func offerFeature(t *testing.T, m offerTree, key string) offerTree {
	t.Helper()
	for _, f := range m["features"].([]any) {
		if f.(offerTree)["key"] == key {
			return f.(offerTree)
		}
	}
	t.Fatalf("the offer has no feature %q", key)
	return nil
}

func addOfferFeature(m offerTree, f offerTree) {
	m["features"] = append(m["features"].([]any), f)
}

// withBackup: the backup add-on, optional at 1.500 on S, M, L, included on XL.
func withBackup(m offerTree) offerTree {
	cells := offerTree{"plan.xl": offerTree{"state": "included"}}
	for _, sku := range []string{"plan.s", "plan.m", "plan.l"} {
		cells[sku] = offerTree{"state": "optional", "addon_sku": "addon.backup", "price_month": "1.500", "included_from": "plan.xl"}
	}
	addOfferFeature(m, offerTree{"key": "backup", "name": "Backup", "group": "resilience", "kind": "boolean",
		"teaser": false, "addon_sku": "addon.backup", "cells": cells})
	return m
}

// withDedicatedIP: not offered on S, optional at 2.000 on M, L and XL.
func withDedicatedIP(m offerTree) offerTree {
	cells := offerTree{"plan.s": offerTree{"state": "not_offered"}}
	for _, sku := range []string{"plan.m", "plan.l", "plan.xl"} {
		cells[sku] = offerTree{"state": "optional", "addon_sku": "addon.dedicated-ip", "price_month": "2.000"}
	}
	addOfferFeature(m, offerTree{"key": "dedicated_ip", "name": "Dedicated IP", "group": "network", "kind": "boolean",
		"teaser": false, "addon_sku": "addon.dedicated-ip", "cells": cells})
	return m
}

// growTable is grow mode on every package: the XL shape as ceiling, the
// bandwidth headline and overage rates per package.
var growTable = []struct {
	sku, bandwidth string
	rates          [4]string
}{
	{"plan.s", "50", [4]string{"1.992", "0.374", "0.035", "1.253"}},
	{"plan.m", "100", [4]string{"1.796", "0.337", "0.035", "1.253"}},
	{"plan.l", "250", [4]string{"1.598", "0.300", "0.035", "1.253"}},
	{"plan.xl", "1000", [4]string{"1.399", "0.263", "0.035", "1.253"}},
}

// withGrow offers grow mode on every package (growTable).
func withGrow(t *testing.T, m offerTree) offerTree {
	t.Helper()
	keys := [4][3]string{{"vcpu", "k8s.vcpu", "vCPU"}, {"memory", "k8s.mem_gb", "GB"}, {"disk", "k8s.pvc_gb", "GB"}, {"bandwidth", "eip.bandwidth_mbps", "Mbps"}}
	for _, g := range growTable {
		p := offerPackage(t, m, g.sku)
		p["includes"].(offerTree)["bandwidth_mbps"] = g.bandwidth
		rates := []any{}
		for i, k := range keys {
			rates = append(rates, offerTree{"key": k[0], "sku": k[1], "unit": k[2], "price_month": g.rates[i]})
		}
		p["grow"] = offerTree{"allowed": true,
			"ceiling":       offerTree{"vcpu": "8", "memory_gb": "16", "disk_gb": "250", "bandwidth_mbps": "1000"},
			"overage_rates": rates}
	}
	return m
}

// withDRGrowOnly: active-passive is XL's level and, on S, M and L, grow
// mode only, with no next-level add-on.
func withDRGrowOnly(t *testing.T, m offerTree) offerTree {
	t.Helper()
	cells := offerFeature(t, m, "dr_topology")["cells"].(offerTree)
	for _, sku := range []string{"plan.s", "plan.m", "plan.l"} {
		cells[sku] = offerTree{"state": "optional", "level": 0, "grow_only": true, "included_from": "plan.xl"}
	}
	cells["plan.xl"] = offerTree{"state": "included", "level": 1}
	return m
}

// sealOffer sets content_hash as the publisher does and returns the bytes.
func sealOffer(t *testing.T, m offerTree) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal the offer: %v", err)
	}
	h, err := packages.Hash(b)
	if err != nil {
		t.Fatalf("hash the offer: %v", err)
	}
	m["content_hash"] = h
	if b, err = json.Marshal(m); err != nil {
		t.Fatalf("marshal the offer: %v", err)
	}
	return b
}

// offerServer serves body as catalyst-api does, at any path, with status.
func offerServer(t *testing.T, body []byte, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			http.Error(w, `{"error":"cache-not-synced"}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// offerClient is a packages.Client reading the sealed tree m.
func offerClient(t *testing.T, m offerTree) *packages.Client {
	t.Helper()
	return packages.NewClient(offerServer(t, sealOffer(t, m), http.StatusOK).URL, nil)
}

// shopOffer is the default offer plus the backup and dedicated-IP add-ons.
func shopOffer(t *testing.T) offerTree {
	t.Helper()
	return withDedicatedIP(withBackup(readOfferTree(t)))
}
