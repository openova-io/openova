package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

// PlanPrefix is the sku prefix of a plan package in the committed commerce
// offer: the plan "m" is the package "plan.m". The slug of a plan is its sku
// without this prefix, and the slug is what an Organization's plan field
// holds.
const PlanPrefix = "plan."

// Limits is the numeric capacity of a plan. 0 in any field means "unmetered":
// a plan package whose shape leaves that axis out does not cap it.
type Limits struct {
	CpuMilli int
	RamMB    int
	DiskGB   int
}

// Shape is the part of a package's shape in the offer that caps installs.
// The offer writes the amounts as JSON numbers that may be decimals (0.5).
type Shape struct {
	VCPU     json.Number `json:"vcpu"`
	MemoryGB json.Number `json:"memory_gb"`
	DiskGB   json.Number `json:"disk_gb"`
}

// Package is the subset of an offer package this service reads.
type Package struct {
	SKU   string `json:"sku"`
	Name  string `json:"name"`
	Shape Shape  `json:"shape"`
	// Addons are the skus a customer can order on top of this package. They
	// come from the feature rows of the offer, not from the package itself.
	Addons []string `json:"-"`
}

// feature is a row of the offer's feature table: per package it says whether
// the feature is part of it and which add-on sells it.
type feature struct {
	AddonSKU string          `json:"addon_sku"`
	Cells    map[string]cell `json:"cells"`
}

type cell struct {
	State          string `json:"state"`
	AddonSKU       string `json:"addon_sku"`
	NextLevelAddon *struct {
		AddonSKU string `json:"addon_sku"`
	} `json:"next_level_addon"`
}

// addonsFor lists the add-on skus that can be ordered with the package sku:
// the add-on of an optional feature, the next level of an included one, and the
// add-on of an included feature, which the billing service takes at no price.
func addonsFor(sku string, features []feature) []string {
	var out []string
	for _, f := range features {
		c, ok := f.Cells[sku]
		if !ok {
			continue
		}
		var skus []string
		switch c.State {
		case "optional":
			skus = []string{cmp.Or(c.AddonSKU, f.AddonSKU)}
		case "included":
			skus = []string{f.AddonSKU}
			if c.NextLevelAddon != nil {
				skus = append(skus, c.NextLevelAddon.AddonSKU)
			}
		}
		for _, addon := range skus {
			if addon != "" {
				out = append(out, addon)
			}
		}
	}
	return out
}

// Slug is the package's sku without the plan prefix, lower-cased.
func (p Package) Slug() string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p.SKU), PlanPrefix))
}

// Limits converts the package's shape to the integer caps of the capacity
// check: vCPU to millicores, GB of memory to MB, GB of disk as is. An axis
// the shape leaves out, or writes as zero, is unmetered.
func (p Package) Limits() Limits {
	return Limits{
		CpuMilli: scaled(p.Shape.VCPU, 1000),
		RamMB:    scaled(p.Shape.MemoryGB, 1024),
		DiskGB:   scaled(p.Shape.DiskGB, 1),
	}
}

func scaled(n json.Number, factor float64) int {
	f, err := n.Float64()
	if err != nil || f <= 0 {
		return 0
	}
	return int(math.Round(f * factor))
}

// Offer reads the committed commerce offer from billing (GET /billing/offer),
// the one source of the plan packages and their capacity.
type Offer struct {
	BaseURL string
	HTTP    *http.Client
}

// NewOffer returns an Offer reader for the billing service at baseURL.
func NewOffer(baseURL string) *Offer {
	return &Offer{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
}

// PlanBySlug returns the plan package of the offer whose slug is slug, or nil
// when the offer has no such plan. An offer that cannot be read is an error,
// never "no plan": the caller must not install uncapped because billing was
// down.
func (o *Offer) PlanBySlug(ctx context.Context, slug string) (*Package, error) {
	want := strings.ToLower(strings.TrimSpace(slug))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.BaseURL+"/billing/offer", nil)
	if err != nil {
		return nil, err
	}
	res, err := o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("billing: read offer: status %d", res.StatusCode)
	}
	var doc struct {
		Packages []Package `json:"packages"`
		Features []feature `json:"features"`
	}
	if err := json.NewDecoder(res.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("billing: read offer: %w", err)
	}
	for i := range doc.Packages {
		p := doc.Packages[i]
		if !strings.HasPrefix(strings.TrimSpace(p.SKU), PlanPrefix) {
			continue
		}
		if p.Slug() == want {
			p.Addons = addonsFor(p.SKU, doc.Features)
			return &p, nil
		}
	}
	return nil, nil
}
