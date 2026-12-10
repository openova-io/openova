package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Check BSS-G05, Order is priced from the offer. The money on an order comes
// from the committed commerce offer and from nothing else: billing reads the
// offer catalyst-api serves at GET /api/v1/commerce/offer, serves the copy it
// prices from at GET /api/billing/offer on the storefront, and a quote names
// the offer's version as its price source.
//
//  1. GET https://console.<fqdn>/api/v1/commerce/offer answers 200 with the
//     committed offer: its ETag is the hash of its body and X-Offer-Version is
//     its version. The check reads the cheapest package and its monthly price
//     from that body.
//  2. GET https://marketplace.<fqdn>/api/billing/offer, with no session,
//     answers 200 with the same ETag, the same version and a body of the same
//     hash: billing holds the committed offer. Billing keeps its copy for up
//     to 60 s (packages.DefaultTTL of core/services/billing), so in the first
//     minute after a commit it still serves the older copy: while it answers
//     200 with another ETag or version, the step reads again every 5 s and
//     fails only after 70 s.
//  3. POST https://marketplace.<fqdn>/api/billing/quote for that package, in
//     one region, with no application and no add-on, answers 200 with
//     price_source "offer:<version>", offer_version <version>, and the
//     package's price from step 1 as plan_amount_baisa and amount_baisa.
//
// The quote creates nothing; the check changes nothing on the Sovereign.
const orderPriceID = "BSS-G05"

const orderPriceTimeout = 30 * time.Second

// orderPriceCopyWait bounds step 2's wait for billing's 60 s copy, read
// again every orderPriceCopyPoll.
const (
	orderPriceCopyWait = 70 * time.Second
	orderPriceCopyPoll = 5 * time.Second
)

type orderPriceCheck struct {
	transport          http.RoundTripper // nil: a new connection per request
	copyWait, copyPoll time.Duration     // zero: orderPriceCopyWait, orderPriceCopyPoll
}

func init() { RegisterCheck(orderPriceCheck{}) }

func (orderPriceCheck) ID() string { return orderPriceID }

// orderPriceOffer is what step 1 read of the committed offer.
type orderPriceOffer struct {
	etag, hash, version string
	sku, priceMonth     string // the cheapest package and its price as the offer writes it
	minor               int64  // that price in thousandths of the offer's currency, as billing answers it
}

func (c orderPriceCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := sovereignFQDN(cc.Prior)
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	console := "https://console." + fqdn
	if cc.API != nil && cc.API.Base != "" {
		console = cc.API.Base
	}
	storefront := "https://marketplace." + fqdn
	transport := c.transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DisableKeepAlives = true
		transport = t
	}
	client := &http.Client{Transport: transport, Timeout: orderPriceTimeout}

	var offer orderPriceOffer
	ok := checkStep(rec, orderPriceID, 1, "the console serves the committed offer at GET /api/v1/commerce/offer, and it sells a package", func(ev Evidence) error {
		var err error
		offer, err = orderPriceCommitted(ctx, client, console+"/api/v1/commerce/offer", ev)
		return err
	})
	ok = ok && checkStep(rec, orderPriceID, 2, "billing serves the same offer at GET /api/billing/offer on the storefront", func(ev Evidence) error {
		return c.billingHolds(ctx, client, storefront+"/api/billing/offer", offer, ev)
	})
	if ok {
		checkStep(rec, orderPriceID, 3, "POST /api/billing/quote prices the cheapest package at its price in the offer, with price source offer:<version>", func(ev Evidence) error {
			return orderPriceQuote(ctx, client, storefront+"/api/billing/quote", offer, ev)
		})
	}
	return nil
}

// orderPriceCommitted reads the committed offer and its cheapest package.
func orderPriceCommitted(ctx context.Context, client *http.Client, url string, ev Evidence) (orderPriceOffer, error) {
	var o orderPriceOffer
	status, body, hdr, err := offerServedGet(ctx, client, url, "")
	ev["offer_status"] = status
	if err != nil {
		return o, err
	}
	if status != http.StatusOK {
		return o, fmt.Errorf("GET %s answers HTTP %d %s; want 200 and the committed offer", url, status, orderPriceSnippet(body))
	}
	if o.hash, err = offerServedHash(body); err != nil {
		return o, fmt.Errorf("the body of GET %s is not an offer document: %v", url, err)
	}
	o.etag = hdr.Get("ETag")
	ev["offer_etag"], ev["offer_hash"] = o.etag, o.hash
	if o.etag != `"`+o.hash+`"` {
		return o, fmt.Errorf("GET %s answers ETag %s and its body hashes to %s", url, o.etag, o.hash)
	}
	var doc struct {
		Version          json.Number `json:"version"`
		CurrencyDecimals *int        `json:"currency_decimals"`
		Packages         []struct {
			SKU        string `json:"sku"`
			PriceMonth string `json:"price_month"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return o, fmt.Errorf("the body of GET %s is not an offer document: %v", url, err)
	}
	o.version = doc.Version.String()
	ev["offer_version"] = o.version
	switch {
	case o.version == "":
		return o, fmt.Errorf("the offer GET %s serves names no version", url)
	case hdr.Get("X-Offer-Version") != o.version:
		return o, fmt.Errorf("GET %s answers X-Offer-Version %q for an offer of version %s", url, hdr.Get("X-Offer-Version"), o.version)
	case doc.CurrencyDecimals == nil:
		return o, fmt.Errorf("the offer GET %s serves states no currency_decimals: its prices cannot be read", url)
	case len(doc.Packages) == 0:
		return o, fmt.Errorf("the offer GET %s serves sells no package: there is nothing to order", url)
	}
	for i, p := range doc.Packages {
		minor, err := orderPriceMinor(p.PriceMonth, *doc.CurrencyDecimals)
		if err != nil {
			return o, fmt.Errorf("package %q of the offer: %w", p.SKU, err)
		}
		if p.SKU == "" {
			return o, fmt.Errorf("package %d of the offer has no sku", i+1)
		}
		if i == 0 || minor < o.minor {
			o.sku, o.priceMonth, o.minor = p.SKU, p.PriceMonth, minor
		}
	}
	ev["package_sku"], ev["package_price_month"], ev["package_price_minor"] = o.sku, o.priceMonth, o.minor
	return o, nil
}

// billingHolds reads billing's copy until it is the committed one: an older
// copy is read again every copyPoll until copyWait; others fail at once.
func (c orderPriceCheck) billingHolds(ctx context.Context, client *http.Client, url string, o orderPriceOffer, ev Evidence) error {
	wait, poll := c.copyWait, c.copyPoll
	if wait == 0 {
		wait = orderPriceCopyWait
	}
	if poll == 0 {
		poll = orderPriceCopyPoll
	}
	deadline := time.Now().Add(wait)
	for reads := 1; ; reads++ {
		ev["billing_offer_reads"] = reads
		stale, err := orderPriceBillingOffer(ctx, client, url, o, ev)
		if err == nil || !stale {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w, still after %s and %d reads (billing keeps a copy for 60 s)", err, wait, reads)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w; the run ended while waiting for billing's copy: %v", err, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// orderPriceBillingOffer reads billing's copy through the storefront, no
// session, against the committed one; stale: another ETag or version.
func orderPriceBillingOffer(ctx context.Context, client *http.Client, url string, o orderPriceOffer, ev Evidence) (stale bool, err error) {
	status, body, hdr, err := offerServedGet(ctx, client, url, "")
	ev["billing_offer_status"] = status
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("GET %s answers HTTP %d %s; want 200 and the offer billing prices from", url, status, orderPriceSnippet(body))
	}
	etag, version := hdr.Get("ETag"), hdr.Get("X-Offer-Version")
	ev["billing_offer_etag"], ev["billing_offer_version"] = etag, version
	if etag != o.etag {
		return true, fmt.Errorf("billing serves the offer with ETag %s and the console the committed offer with ETag %s", etag, o.etag)
	}
	if version != o.version {
		return true, fmt.Errorf("billing serves offer version %q and the console the committed offer of version %s", version, o.version)
	}
	h, err := offerServedHash(body)
	if err != nil {
		return false, fmt.Errorf("the body of GET %s is not an offer document: %v", url, err)
	}
	if h != o.hash {
		return false, fmt.Errorf("the body billing serves hashes to %s and the committed offer to %s", h, o.hash)
	}
	return false, nil
}

// orderPriceQuote quotes the package against step 1's price.
func orderPriceQuote(ctx context.Context, client *http.Client, url string, o orderPriceOffer, ev Evidence) error {
	order := map[string]any{"package_sku": o.sku, "apps": []string{}, "addons": []string{},
		"topology": "single-region", "overage_mode": "capped"}
	status, body, err := priceListCall(ctx, client, http.MethodPost, url, order)
	ev["quote_status"] = status
	if err != nil {
		return err
	}
	var q struct {
		Error           string `json:"error"`
		PriceSource     string `json:"price_source"`
		OfferVersion    *int64 `json:"offer_version"`
		PackageSKU      string `json:"package_sku"`
		PlanAmountBaisa *int64 `json:"plan_amount_baisa"`
		AmountBaisa     *int64 `json:"amount_baisa"`
	}
	if status != http.StatusOK {
		_ = json.Unmarshal(body, &q)
		return fmt.Errorf("POST %s for package %s answers HTTP %d %q; want 200 and the price of the package", url, o.sku, status, q.Error)
	}
	if err := json.Unmarshal(body, &q); err != nil {
		return fmt.Errorf("POST %s answers a body that is not a quote: %v", url, err)
	}
	ev["quote_price_source"], ev["quote_package_sku"] = q.PriceSource, q.PackageSKU
	if q.AmountBaisa != nil {
		ev["quote_amount_baisa"] = *q.AmountBaisa
	}
	switch want := "offer:" + o.version; {
	case q.PriceSource != want:
		return fmt.Errorf("the quote names the price source %q; want %s, the committed offer", q.PriceSource, want)
	case q.OfferVersion == nil || strconv.FormatInt(*q.OfferVersion, 10) != o.version:
		return fmt.Errorf("the quote names offer version %s; want %s", orderPriceInt(q.OfferVersion), o.version)
	case q.PackageSKU != o.sku:
		return fmt.Errorf("the quote is for package %q; the order was for %s", q.PackageSKU, o.sku)
	case q.PlanAmountBaisa == nil || *q.PlanAmountBaisa != o.minor:
		return fmt.Errorf("the quote prices package %s at %s and the committed offer at %s (%d)", o.sku, orderPriceInt(q.PlanAmountBaisa), o.priceMonth, o.minor)
	case q.AmountBaisa == nil || *q.AmountBaisa != o.minor:
		return fmt.Errorf("the quote totals %s for package %s alone and the committed offer prices it at %s (%d)", orderPriceInt(q.AmountBaisa), o.sku, o.priceMonth, o.minor)
	}
	return nil
}

// orderPriceStorageDecimals is the scale of plan_amount_baisa and amount_baisa.
const orderPriceStorageDecimals = 3

// orderPriceMinor is an offer price ("2.490") in thousandths, checked
// against the currency's decimals.
func orderPriceMinor(s string, decimals int) (int64, error) {
	whole, frac, dot := strings.Cut(s, ".")
	if whole == "" || (dot && frac == "") || len(frac) > decimals || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, fmt.Errorf("price %q is not an amount with at most %d decimals", s, decimals)
	}
	if len(frac) > orderPriceStorageDecimals {
		return 0, fmt.Errorf("price %q is not an amount with at most %d decimals: billing stores thousandths", s, orderPriceStorageDecimals)
	}
	n, err := strconv.ParseInt(whole+frac+strings.Repeat("0", orderPriceStorageDecimals-len(frac)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("price %q: %w", s, err)
	}
	return n, nil
}

// orderPriceInt is a number from an answer, or "none" when it was absent.
func orderPriceInt(n *int64) string {
	if n == nil {
		return "none"
	}
	return strconv.FormatInt(*n, 10)
}

// orderPriceSnippet is the start of an answer's body, for a reason.
func orderPriceSnippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return strconv.Quote(s)
}
