package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G04, Quota comes from the offer. The organization-controller
// sizes an Organization's plan quota from the committed commerce offer, not
// from a table of its own: the package the Organization bought sets the cap.
// The check uses the Organization of the onboarding journey (onboardedOrg),
// which bought the smallest package.
//
//  1. GET https://console.<fqdn>/api/v1/commerce/offer answers 200 with the
//     committed offer, and the offer sells the package the Organization
//     bought (sku "plan.<slug>"). The check reads that package's shape.vcpu
//     and shape.memory_gb as the offer writes them.
//  2. In the region where the Organization serves, the ResourceQuota
//     plan-quota of its namespace carries the label openova.io/plan <slug> and
//     the annotation openova.io/plan-cap "cpu=<vcpu> memory=<memory_gb>Gi": the
//     quota rule of the offer contract. Its hard figures are not compared,
//     because they add the platform's credit to the plan. A change of the
//     offer reaches the quota after the controller renders it and Flux applies
//     it, so the step reads the offer and the quota again every
//     quotaFromOfferPoll and fails only after quotaFromOfferWait, naming what
//     it saw last.
//  3. In that region the Organization reports the condition PlanKnown True
//     with reason InOffer: the controller found the plan in the offer it read.
//
// The check changes nothing on the Sovereign.
const quotaFromOfferID = "BSS-G04"

const quotaFromOfferTimeout = 30 * time.Second

const (
	quotaFromOfferWait = 3 * time.Minute
	quotaFromOfferPoll = 10 * time.Second
)

// quotaFromOfferQuota is the ResourceQuota the organization-controller
// renders into every Organization's namespace (BoundaryResourceQuotaName of
// its gitops package).
const quotaFromOfferQuota = "plan-quota"

type quotaFromOfferCheck struct {
	transport   http.RoundTripper // nil: a new connection per request
	kubectl     kubectlFunc       // nil: kube.Region.Run
	onboard     func(ctx context.Context, cc *CheckContext, rec StepRecorder) (OnboardResult, bool, error)
	wait, every time.Duration // zero: quotaFromOfferWait, quotaFromOfferPoll
}

func init() { RegisterCheck(quotaFromOfferCheck{}) }

func (quotaFromOfferCheck) ID() string { return quotaFromOfferID }

// quotaFromOfferPlan is what the committed offer sells for one package.
type quotaFromOfferPlan struct {
	sku, slug, vcpu, memoryGB string
}

// planCap is the annotation openova.io/plan-cap the quota rule gives it.
func (p quotaFromOfferPlan) planCap() string {
	return "cpu=" + p.vcpu + " memory=" + p.memoryGB + "Gi"
}

func (c quotaFromOfferCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	onboard := c.onboard
	if onboard == nil {
		onboard = defaultOnboarding().onboarded
	}
	res, ran, err := onboard(ctx, cc, rec)
	if err != nil {
		if ran {
			return nil // the journey recorded the step that failed
		}
		return fmt.Errorf("the onboarding journey of an earlier check failed: %w", err)
	}
	fqdn := sovereignFQDN(cc.Prior)
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	console := "https://console." + fqdn
	if cc.API != nil && cc.API.Base != "" {
		console = cc.API.Base
	}
	url := console + "/api/v1/commerce/offer"
	transport := c.transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DisableKeepAlives = true
		transport = t
	}
	client := &http.Client{Transport: transport, Timeout: quotaFromOfferTimeout}
	kubectl := c.kubectl
	if kubectl == nil {
		kubectl = kube.Region.Run
	}
	wait, every := c.wait, c.every
	if wait == 0 {
		wait = quotaFromOfferWait
	}
	if every == 0 {
		every = quotaFromOfferPoll
	}

	if !checkStep(rec, quotaFromOfferID, 1, "the committed offer at GET /api/v1/commerce/offer sells the package the Organization bought", func(ev Evidence) error {
		ev["org_slug"], ev["package_sku"] = res.OrgSlug, res.PackageSKU
		p, err := quotaFromOfferPackage(ctx, client, url, res.PackageSKU)
		ev["package_vcpu"], ev["package_memory_gb"] = p.vcpu, p.memoryGB
		return err
	}) {
		return nil
	}
	var region kube.Region
	found := false
	for _, r := range cc.Regions {
		if res.Region != "" && r.ID == res.Region {
			region, found = r, true
			break
		}
	}
	checkStep(rec, quotaFromOfferID, 2, "the ResourceQuota "+quotaFromOfferQuota+" of the Organization's namespace carries the package's vcpu and memory_gb as its plan cap, within "+wait.String(), func(ev Evidence) error {
		ev["region"] = res.Region
		if !found {
			return fmt.Errorf("the onboarding journey names the region %q, which is not a region of the run", res.Region)
		}
		last, err := poll(ctx, wait, every, func() (bool, string, error) {
			p, err := quotaFromOfferPackage(ctx, client, url, res.PackageSKU)
			if err != nil {
				return false, err.Error(), nil
			}
			plan, planCap, err := quotaFromOfferRead(ctx, kubectl, region, res.OrgSlug)
			if err != nil {
				return false, err.Error(), nil
			}
			ev["want_plan"], ev["want_plan_cap"], ev["plan"], ev["plan_cap"] = p.slug, p.planCap(), plan, planCap
			if plan != p.slug || planCap != p.planCap() {
				return false, fmt.Sprintf("the offer sells %s with plan cap %q; ResourceQuota %s/%s has plan %q and plan cap %q",
					p.sku, p.planCap(), res.OrgSlug, quotaFromOfferQuota, plan, planCap), nil
			}
			return true, "", nil
		})
		if err != nil {
			return fmt.Errorf("%w (last: %s)", err, last)
		}
		return nil
	})
	if found {
		checkStep(rec, quotaFromOfferID, 3, "the Organization reports PlanKnown True with reason InOffer", func(ev Evidence) error {
			org, err := (onboarding{kubectl: kubectl}).organization(ctx, region, res.OrgSlug)
			if err != nil {
				return fmt.Errorf("read the Organization %s in %s: %w", res.OrgSlug, region.ID, err)
			}
			if org == nil {
				return fmt.Errorf("region %s holds no Organization %s", region.ID, res.OrgSlug)
			}
			status, reason, message, ok := org.Condition("PlanKnown")
			ev["status"], ev["reason"], ev["message"] = status, reason, message
			if !ok {
				return fmt.Errorf("the Organization %s reports no condition PlanKnown", res.OrgSlug)
			}
			if status != "True" || reason != "InOffer" {
				return fmt.Errorf("the Organization %s reports PlanKnown %s %s: %s; want True InOffer", res.OrgSlug, status, reason, message)
			}
			return nil
		})
	}
	return nil
}

// quotaFromOfferPackage reads the committed offer and the package sku of it.
func quotaFromOfferPackage(ctx context.Context, client *http.Client, url, sku string) (quotaFromOfferPlan, error) {
	p := quotaFromOfferPlan{sku: sku}
	slug, isPlan := strings.CutPrefix(sku, "plan.")
	if !isPlan || slug == "" {
		return p, fmt.Errorf("the Organization bought %q, which is not a package sku plan.<slug>", sku)
	}
	p.slug = slug
	status, body, _, err := offerServedGet(ctx, client, url, "")
	if err != nil {
		return p, err
	}
	if status != http.StatusOK {
		return p, fmt.Errorf("GET %s answers HTTP %d %s; want 200 and the committed offer", url, status, orderPriceSnippet(body))
	}
	var doc struct {
		Packages []struct {
			SKU   string `json:"sku"`
			Shape *struct {
				VCPU     json.RawMessage `json:"vcpu"`
				MemoryGB json.RawMessage `json:"memory_gb"`
			} `json:"shape"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return p, fmt.Errorf("the body of GET %s is not an offer document: %v", url, err)
	}
	for _, pk := range doc.Packages {
		if pk.SKU != sku {
			continue
		}
		if pk.Shape == nil {
			return p, fmt.Errorf("package %s of the offer has no shape", sku)
		}
		if p.vcpu, err = quotaFromOfferQuantity(pk.Shape.VCPU); err != nil {
			return p, fmt.Errorf("shape.vcpu of package %s: %w", sku, err)
		}
		if p.memoryGB, err = quotaFromOfferQuantity(pk.Shape.MemoryGB); err != nil {
			return p, fmt.Errorf("shape.memory_gb of package %s: %w", sku, err)
		}
		return p, nil
	}
	return p, fmt.Errorf("the offer GET %s serves does not sell %s, the package the Organization bought", url, sku)
}

// quotaFromOfferQuantity is a shape quantity as the offer writes it: the text
// of a JSON string, or of a JSON number.
func quotaFromOfferQuantity(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", errors.New("missing")
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
		if s == "" {
			return "", errors.New("empty")
		}
		return s, nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", fmt.Errorf("a quantity is a decimal string or a number, not %s", raw)
	}
	return n.String(), nil
}

// quotaFromOfferRead reads the plan label and the plan-cap annotation of the
// ResourceQuota plan-quota in namespace ns.
func quotaFromOfferRead(ctx context.Context, kubectl kubectlFunc, region kube.Region, ns string) (plan, planCap string, err error) {
	out, err := kubectl(region, ctx, nil, "get", "resourcequota", quotaFromOfferQuota, "-n", ns, "-o", "json")
	if err != nil {
		return "", "", fmt.Errorf("read ResourceQuota %s/%s in %s: %w", ns, quotaFromOfferQuota, region.ID, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return "", "", fmt.Errorf("decode ResourceQuota %s/%s: %w", ns, quotaFromOfferQuota, err)
	}
	return o.Str("metadata", "labels", "openova.io/plan"), o.Str("metadata", "annotations", "openova.io/plan-cap"), nil
}
