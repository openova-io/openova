package handlers

// offer_handler_test.go — GET /billing/offer serves the committed offer billing
// prices from, byte for byte, with its hash as ETag; and the Stripe line is
// the order's own total written inline at the offer currency's decimals.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/packages"
)

func getOffer(t *testing.T, h *Handler, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/billing/offer", nil)
	if ifNoneMatch != "" {
		r.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, r)
	return rec
}

// The committed file as catalyst-api serves it: pretty-printed, so a handler
// that re-encodes the parsed document answers different bytes.
func TestOffer_ServesTheCommittedOfferByteForByte(t *testing.T) {
	body, err := os.ReadFile(defaultOfferPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(body, sealOffer(t, readOfferTree(t))) {
		t.Fatal("the committed file equals Go's re-encoding: this test could not see a re-encoding handler")
	}
	h := &Handler{Packages: packages.NewClient(offerServer(t, body, http.StatusOK).URL, nil)}

	rec := getOffer(t, h, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(body) {
		t.Errorf("body is not the committed offer:\n got %s\nwant %s", rec.Body.String(), body)
	}
	for k, want := range map[string]string{
		"ETag":            `"` + defaultOfferHash + `"`,
		"X-Offer-Version": "0",
		"Cache-Control":   "no-cache",
		"Content-Type":    "application/json",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// A published offer (version 5, with a seller) carries its own version and
// hash: never the default's.
func TestOffer_PublishedVersion5WithSeller(t *testing.T) {
	m := readOfferTree(t)
	m["version"] = json.Number("5")
	m["seller"] = "Acme Cloud"
	body := sealOffer(t, m)
	h := &Handler{Packages: packages.NewClient(offerServer(t, body, http.StatusOK).URL, nil)}

	rec := getOffer(t, h, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("want 200 with the published offer, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var sealed struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(body, &sealed); err != nil || sealed.ContentHash == defaultOfferHash {
		t.Fatalf("the seller did not change the hash: %v", err)
	}
	if got := rec.Header().Get("X-Offer-Version"); got != "5" {
		t.Errorf("X-Offer-Version = %q, want 5", got)
	}
	if got := rec.Header().Get("ETag"); got != `"`+sealed.ContentHash+`"` {
		t.Errorf("ETag = %q, want %q", got, `"`+sealed.ContentHash+`"`)
	}
}

func TestOffer_IfNoneMatch(t *testing.T) {
	h := &Handler{Packages: offerClient(t, readOfferTree(t))}
	for _, tc := range []struct {
		header string
		status int
	}{
		{`"` + defaultOfferHash + `"`, http.StatusNotModified},
		{`W/"` + defaultOfferHash + `"`, http.StatusNotModified},
		{`*`, http.StatusNotModified},
		{`"sha256:other", "` + defaultOfferHash + `"`, http.StatusNotModified},
		{`"sha256:other"`, http.StatusOK},
		{defaultOfferHash, http.StatusOK}, // unquoted: not an entity tag
	} {
		rec := getOffer(t, h, tc.header)
		if rec.Code != tc.status {
			t.Errorf("If-None-Match %s: want %d, got %d", tc.header, tc.status, rec.Code)
		}
		if tc.status == http.StatusNotModified && rec.Body.Len() != 0 {
			t.Errorf("If-None-Match %s: a 304 carries a body: %s", tc.header, rec.Body.String())
		}
		if got := rec.Header().Get("ETag"); got != `"`+defaultOfferHash+`"` {
			t.Errorf("If-None-Match %s: ETag = %q", tc.header, got)
		}
	}
}

func TestOffer_Unreadable_503(t *testing.T) {
	for name, h := range map[string]*Handler{
		"not synced":     {Packages: packages.NewClient(offerServer(t, nil, http.StatusServiceUnavailable).URL, nil)},
		"unreachable":    {Packages: packages.NewClient(deadBSS(t), nil)},
		"no offer wired": {},
	} {
		rec := getOffer(t, h, "")
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"error":"offer-unavailable"}` {
			t.Errorf("%s: want 503 offer-unavailable, got %d %q", name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("ETag") != "" {
			t.Errorf("%s: an unavailable offer carries an ETag %q", name, rec.Header().Get("ETag"))
		}
	}
}

func TestStripeUnitAmount(t *testing.T) {
	for _, tc := range []struct {
		minor    int64
		decimals int
		want     int64
	}{
		{5990, 3, 5990},
		{5990, 2, 599},
		{4490, 0, 4},
		{5990, 4, 59900},
	} {
		if got := stripeUnitAmount(tc.minor, tc.decimals); got != tc.want {
			t.Errorf("stripeUnitAmount(%d, %d) = %d, want %d", tc.minor, tc.decimals, got, tc.want)
		}
	}
}

func TestStripeLineItem_IsTheOrderTotalInline(t *testing.T) {
	p := &pricedOrder{Currency: "OMR", Decimals: 3, PackageSKU: "plan.m", PackageName: "M", TotalBaisa: 5990}
	li := p.stripeLineItem()
	if li.Price != nil {
		t.Errorf("line carries a price id %q; the price must be inline", *li.Price)
	}
	if li.Quantity == nil || *li.Quantity != 1 || li.PriceData == nil {
		t.Fatalf("line = %+v", li)
	}
	pd := li.PriceData
	if *pd.Currency != "omr" || *pd.UnitAmount != 5990 || *pd.Recurring.Interval != "month" || *pd.ProductData.Name != "M" {
		t.Errorf("price data = %s %d %s %s", *pd.Currency, *pd.UnitAmount, *pd.Recurring.Interval, *pd.ProductData.Name)
	}

	p.PackageName = ""
	if got := *p.stripeLineItem().PriceData.ProductData.Name; got != "plan.m" {
		t.Errorf("unnamed package: product name = %q, want plan.m", got)
	}
}
