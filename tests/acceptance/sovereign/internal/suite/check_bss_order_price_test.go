package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// orderPriceWorld is the Sovereign the check reads: the console's committed
// offer, billing's copy of it on the storefront, and billing's quote.
type orderPriceWorld struct {
	offerCode   int
	offerBody   []byte
	offerETag   string
	offerVer    string
	billingCode int
	billingBody []byte
	billingETag string
	billingVer  string
	// billingStale is how many of billing's reads answer the copy it held
	// before the commit (another ETag, version 4); billingReads counts them.
	billingStale, billingReads int
	quoteCode                  int
	quote                      map[string]any

	mu       sync.Mutex
	requests []string       // "METHOD host path", in order
	order    map[string]any // the body of the quote request
	sessions []string       // the Authorization and Cookie headers seen
}

type offerMap = map[string]any

// orderPriceOfferBody is the default offer, changed by tamper, with its hash.
func orderPriceOfferBody(t *testing.T, tamper func(m offerMap)) ([]byte, string) {
	t.Helper()
	body, hash := offerServedDefault(t)
	if tamper == nil {
		return body, hash
	}
	var m offerMap
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	tamper(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offerServedHash(b)
	if err != nil {
		t.Fatal(err)
	}
	return b, h
}

func orderPriceNewWorld(t *testing.T, tamper func(m offerMap)) *orderPriceWorld {
	body, hash := orderPriceOfferBody(t, tamper)
	return &orderPriceWorld{
		offerCode: http.StatusOK, offerBody: body, offerETag: `"` + hash + `"`, offerVer: "0",
		billingCode: http.StatusOK, billingBody: body, billingETag: `"` + hash + `"`, billingVer: "0",
		quoteCode: http.StatusOK,
		quote: map[string]any{"price_source": "offer:0", "offer_version": 0, "package_sku": "plan.s",
			"plan_amount_baisa": 2490, "topology_amount_baisa": 0, "amount_baisa": 2490, "amount_omr": 3, "currency": "OMR"},
	}
}

func (w *orderPriceWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	w.requests = append(w.requests, r.Method+" "+r.URL.Host+" "+r.URL.Path)
	w.sessions = append(w.sessions, r.Header.Get("Authorization")+r.Header.Get("Cookie"))
	w.mu.Unlock()
	rw := httptest.NewRecorder()
	switch r.Method + " " + r.URL.Host + r.URL.Path {
	case "GET console.sov.test/api/v1/commerce/offer":
		rw.Header().Set("ETag", w.offerETag)
		rw.Header().Set("X-Offer-Version", w.offerVer)
		rw.WriteHeader(w.offerCode)
		_, _ = rw.Write(w.offerBody)
	case "GET marketplace.sov.test/api/billing/offer":
		w.mu.Lock()
		w.billingReads++
		stale := w.billingReads <= w.billingStale
		w.mu.Unlock()
		if stale {
			rw.Header().Set("ETag", `"`+offerServedOther+`"`)
			rw.Header().Set("X-Offer-Version", "4")
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write(w.billingBody)
			break
		}
		rw.Header().Set("ETag", w.billingETag)
		rw.Header().Set("X-Offer-Version", w.billingVer)
		rw.WriteHeader(w.billingCode)
		_, _ = rw.Write(w.billingBody)
	case "POST marketplace.sov.test/api/billing/quote":
		b, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		_ = json.Unmarshal(b, &w.order)
		w.mu.Unlock()
		rw.WriteHeader(w.quoteCode)
		_ = json.NewEncoder(rw).Encode(w.quote)
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
	return rw.Result(), nil
}

func (w *orderPriceWorld) run(t *testing.T) (CheckResult, []*Step) {
	t.Helper()
	cc := &CheckContext{}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{priceListD01()}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(orderPriceID, StateExpectedFail)}},
		[]Check{orderPriceCheck{transport: w, copyWait: 30 * time.Millisecond, copyPoll: time.Millisecond}}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestOrderPriceCheck(t *testing.T) {
	const other = `"` + offerServedOther + `"`
	pkgs := func(m offerMap) []any { return m["packages"].([]any) }
	// cents is the default offer in a currency of two decimals: "2.490" is
	// written "2.49", and billing still answers it as 2490 thousandths.
	cents := func(m offerMap) {
		m["currency_decimals"] = 2
		for _, p := range pkgs(m) {
			p.(offerMap)["price_month"] = strings.TrimSuffix(p.(offerMap)["price_month"].(string), "0")
		}
	}
	for _, c := range []struct {
		name   string
		tamper func(m offerMap)
		fault  func(w *orderPriceWorld)
		want   string // "" is PASS
		quoted bool   // the check sent the quote
	}{
		{"the default offer, billed from it", nil, func(*orderPriceWorld) {}, "", true},
		{"a committed offer of version 5 with its seller, billed from it", func(m offerMap) {
			m["version"], m["seller"] = 5, "Example Trading LLC"
		}, func(w *orderPriceWorld) {
			w.offerVer, w.billingVer = "5", "5"
			w.quote["price_source"], w.quote["offer_version"] = "offer:5", 5
		}, "", true},
		{"version 5, and the quote still names the default offer", func(m offerMap) {
			m["version"], m["seller"] = 5, "Example Trading LLC"
		}, func(w *orderPriceWorld) { w.offerVer, w.billingVer = "5", "5" }, `names the price source "offer:0"; want offer:5`, true},
		{"packages listed dearest first: the cheapest is still plan.s", func(m offerMap) {
			p := pkgs(m)
			for i, j := 0, len(p)-1; i < j; i, j = i+1, j-1 {
				p[i], p[j] = p[j], p[i]
			}
		}, func(*orderPriceWorld) {}, "", true},
		{"a currency of two decimals, billed in thousandths", cents, func(*orderPriceWorld) {}, "", true},
		{"a currency of two decimals, the quote in cents", cents, func(w *orderPriceWorld) {
			w.quote["plan_amount_baisa"], w.quote["amount_baisa"] = 249, 249
		}, "prices package plan.s at 249 and the committed offer at 2.49 (2490)", true},
		{"the console answers 503", nil, func(w *orderPriceWorld) {
			w.offerCode, w.offerBody = http.StatusServiceUnavailable, []byte(`{"error":"cache-not-synced"}`)
		},
			`answers HTTP 503 "{\"error\":\"cache-not-synced\"}"; want 200 and the committed offer`, false},
		{"the console's ETag is not its body's hash", nil, func(w *orderPriceWorld) { w.offerETag = other }, "answers ETag " + other + " and its body hashes to", false},
		{"the console names another version", nil, func(w *orderPriceWorld) { w.offerVer = "3" }, `X-Offer-Version "3" for an offer of version 0`, false},
		{"the offer has no version", func(m offerMap) { delete(m, "version") }, func(*orderPriceWorld) {}, "names no version", false},
		{"the offer states no decimals", func(m offerMap) { delete(m, "currency_decimals") }, func(*orderPriceWorld) {}, "states no currency_decimals", false},
		{"the offer sells no package", func(m offerMap) { m["packages"] = []any{} }, func(*orderPriceWorld) {}, "sells no package", false},
		{"a price with more decimals than the currency", func(m offerMap) { pkgs(m)[1].(offerMap)["price_month"] = "4.4901" },
			func(*orderPriceWorld) {}, `package "plan.m" of the offer: price "4.4901" is not an amount with at most 3 decimals`, false},
		{"billing cannot read the offer", nil, func(w *orderPriceWorld) {
			w.billingCode, w.billingBody = http.StatusServiceUnavailable, []byte(`{"error":"offer-unavailable"}`)
		}, `answers HTTP 503 "{\"error\":\"offer-unavailable\"}"; want 200 and the offer billing prices from`, false},
		{"billing holds another offer", nil, func(w *orderPriceWorld) { w.billingETag = other }, "billing serves the offer with ETag " + other, false},
		{"billing names another version", nil, func(w *orderPriceWorld) { w.billingVer = "7" }, `billing serves offer version "7" and the console the committed offer of version 0`, false},
		{"billing's body is not the committed offer", nil, func(w *orderPriceWorld) {
			w.billingBody = bytes.Replace(w.billingBody, []byte(`"2.490"`), []byte(`"2.491"`), 1)
		}, "the body billing serves hashes to", false},
		{"the quote is refused", nil, func(w *orderPriceWorld) {
			w.quoteCode, w.quote = http.StatusUnprocessableEntity, map[string]any{"error": "the offer does not sell it"}
		}, `for package plan.s answers HTTP 422 "the offer does not sell it"`, true},
		{"the quote is priced from a catalog", nil, func(w *orderPriceWorld) { w.quote["price_source"] = "catalog" }, `names the price source "catalog"; want offer:0`, true},
		{"the quote names no price source", nil, func(w *orderPriceWorld) { delete(w.quote, "price_source") }, `names the price source ""; want offer:0`, true},
		{"the quote names no offer version", nil, func(w *orderPriceWorld) { delete(w.quote, "offer_version") }, "names offer version none; want 0", true},
		{"the quote names an older offer", nil, func(w *orderPriceWorld) { w.quote["offer_version"] = 1 }, "names offer version 1; want 0", true},
		{"the quote is for another package", nil, func(w *orderPriceWorld) { w.quote["package_sku"] = "plan.m" }, `the quote is for package "plan.m"; the order was for plan.s`, true},
		{"the quote prices the package from an old list", nil, func(w *orderPriceWorld) { w.quote["plan_amount_baisa"] = 2000 },
			"prices package plan.s at 2000 and the committed offer at 2.490 (2490)", true},
		{"the quote states no package price", nil, func(w *orderPriceWorld) { delete(w.quote, "plan_amount_baisa") },
			"prices package plan.s at none and the committed offer at 2.490 (2490)", true},
		{"the quote's total adds something", nil, func(w *orderPriceWorld) { w.quote["amount_baisa"] = 7490 },
			"the quote totals 7490 for package plan.s alone and the committed offer prices it at 2.490 (2490)", true},
		{"the quote states no total", nil, func(w *orderPriceWorld) { delete(w.quote, "amount_baisa") }, "the quote totals none for package plan.s", true},
		{"the offer's cheapest package changed and the quote did not follow", func(m offerMap) { pkgs(m)[1].(offerMap)["price_month"] = "1.990" },
			func(*orderPriceWorld) {}, `the quote is for package "plan.s"; the order was for plan.m`, true},
	} {
		w := orderPriceNewWorld(t, c.tamper)
		c.fault(w)
		got, steps := w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if quoted := w.order != nil; quoted != c.quoted {
			t.Errorf("%s: the check sent the quote: %v; want %v", c.name, quoted, c.quoted)
		}
		if c.want == "" {
			orderPriceAssertPass(t, c.name, w, steps)
		}
	}
}

// orderPriceAssertPass holds what a passing run asked and recorded.
func orderPriceAssertPass(t *testing.T, name string, w *orderPriceWorld, steps []*Step) {
	t.Helper()
	wantReq := []string{
		"GET console.sov.test /api/v1/commerce/offer",
		"GET marketplace.sov.test /api/billing/offer",
		"POST marketplace.sov.test /api/billing/quote",
	}
	if strings.Join(w.requests, "|") != strings.Join(wantReq, "|") {
		t.Errorf("%s: requests %q; want %q", name, w.requests, wantReq)
	}
	for i, s := range w.sessions {
		if s != "" {
			t.Errorf("%s: request %d carried a session %q; the storefront path is anonymous", name, i+1, s)
		}
	}
	for k, want := range map[string]any{"package_sku": "plan.s", "topology": "single-region", "overage_mode": "capped"} {
		if w.order[k] != want {
			t.Errorf("%s: the quote request has %s = %v; want %v", name, k, w.order[k], want)
		}
	}
	if a, ok := w.order["addons"].([]any); !ok || len(a) != 0 {
		t.Errorf("%s: the quote request has addons %v; want none", name, w.order["addons"])
	}
	var ev Evidence
	for _, s := range steps {
		if s.ID == orderPriceID+".1" {
			ev = s.Evidence
		}
	}
	if ev["package_sku"] != "plan.s" || ev["package_price_minor"] != int64(2490) || ev["offer_version"] != w.offerVer {
		t.Errorf("%s: step 1 recorded %v; want package plan.s at 2490 from offer version %s", name, ev, w.offerVer)
	}
}

// In the first minute after a commit billing still holds the older copy:
// step 2 reads again until billing holds the committed offer, and fails only
// when it never does within the wait; a refusal is never read again.
func TestOrderPriceCheck_BillingCatchesUp(t *testing.T) {
	w := orderPriceNewWorld(t, nil)
	w.billingStale = 2
	got, _ := w.run(t)
	if got.Status != Pass {
		t.Errorf("billing serves the older copy twice, then the commit: %s %q; want PASS", got.Status, got.Reason)
	}
	want := "GET console.sov.test /api/v1/commerce/offer|GET marketplace.sov.test /api/billing/offer|GET marketplace.sov.test /api/billing/offer|GET marketplace.sov.test /api/billing/offer|POST marketplace.sov.test /api/billing/quote"
	if strings.Join(w.requests, "|") != want {
		t.Errorf("requests %q; want billing's offer read three times, then the quote", w.requests)
	}

	w = orderPriceNewWorld(t, nil)
	w.billingStale = 1 << 30
	got, _ = w.run(t)
	if got.Status == Pass || !strings.Contains(got.Reason, "billing serves the offer with ETag") || !strings.Contains(got.Reason, "still after 30ms and") {
		t.Errorf("billing never holds the commit: %s %q; want a failure after the wait", got.Status, got.Reason)
	}
	if w.billingReads < 2 || w.order != nil {
		t.Errorf("billing never holds the commit: %d reads, quote sent %v; want reads until the wait ends and no quote", w.billingReads, w.order != nil)
	}

	w = orderPriceNewWorld(t, nil)
	w.billingCode, w.billingBody = http.StatusServiceUnavailable, []byte(`{"error":"offer-unavailable"}`)
	if got, _ = w.run(t); got.Status == Pass || w.billingReads != 1 {
		t.Errorf("billing answers 503: %s after %d reads; want a failure at the first read", got.Status, w.billingReads)
	}
}

func TestOrderPriceMinor(t *testing.T) {
	for _, c := range []struct {
		in       string
		decimals int
		want     int64
		ok       bool
	}{
		{"2.490", 3, 2490, true},
		{"13.990", 3, 13990, true},
		{"5", 3, 5000, true},
		{"0.5", 3, 500, true},
		// Thousandths whatever the currency's decimals: billing answers
		// plan_amount_baisa and amount_baisa at that scale.
		{"7", 0, 7000, true},
		{"1.25", 2, 1250, true},
		{"2.49", 2, 2490, true},
		{"1.234", 4, 1234, true},
		{"1.2345", 4, 0, false},
		{"1.255", 2, 0, false},
		{"2.4901", 3, 0, false},
		{"1.5", 0, 0, false},
		{"2.", 3, 0, false},
		{".5", 3, 0, false},
		{"", 3, 0, false},
		{"-1.000", 3, 0, false},
		{"1,000", 3, 0, false},
		{" 2.490", 3, 0, false},
	} {
		got, err := orderPriceMinor(c.in, c.decimals)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("orderPriceMinor(%q, %d) = %d, %v; want %d (ok %v)", c.in, c.decimals, got, err, c.want, c.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "is not an amount with at most") {
			t.Errorf("orderPriceMinor(%q, %d): the refusal %q is not a sentence about the amount", c.in, c.decimals, err)
		}
	}
}
