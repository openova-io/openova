package commerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// offerTestFile is the embedded default offer, read from the file itself so
// that no expected value comes from the code under test.
const offerTestFile = "../../../../../../core/controllers/pkg/offer/default-offer.json"

type offerStub struct {
	cm     *corev1.ConfigMap
	synced bool
}

func (s *offerStub) CommerceOffer(context.Context) (*corev1.ConfigMap, bool) {
	return s.cm, s.synced
}

func offerTestDefault(t *testing.T) ([]byte, string) {
	t.Helper()
	b, err := os.ReadFile(offerTestFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc.ContentHash == "" {
		t.Fatalf("no content_hash in %s: %v", offerTestFile, err)
	}
	return b, doc.ContentHash
}

// offerTestPublished is the default offer as version n with the list price
// of plan.s set to price, and its recomputed content hash.
func offerTestPublished(t *testing.T, n int64, price string) ([]byte, string) {
	t.Helper()
	raw, _ := offerTestDefault(t)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["version"], m["seller"], m["published_at"] = n, "t01.omani.works", "2026-12-01T08:00:00Z"
	m["packages"].([]any)[0].(map[string]any)["price_month"] = price
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offer.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	m["content_hash"] = h
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	return b, h
}

func offerTestCM(rv, body string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "commerce-offer", Namespace: "catalyst-system", UID: "u1", ResourceVersion: rv},
		Data:       map[string]string{"offer.json": body},
	}
}

func offerGet(t *testing.T, c *OfferRoute, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/commerce/offer", nil)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	return rec
}

func offerWant(t *testing.T, rec *httptest.ResponseRecorder, status int, body []byte, hash, version string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d; want %d (body %s)", rec.Code, status, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"`+hash+`"` {
		t.Fatalf("ETag %s; want %q", got, `"`+hash+`"`)
	}
	if got := rec.Header().Get("X-Offer-Version"); got != version {
		t.Fatalf("X-Offer-Version %q; want %q", got, version)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control %q; want no-cache", got)
	}
	if rec.Body.String() != string(body) {
		t.Fatalf("body is not the offer byte for byte:\n%.300s", rec.Body.String())
	}
}

func TestCommerceOfferNotSynced(t *testing.T) {
	for name, c := range map[string]*OfferRoute{
		"no source":  {},
		"not synced": {Source: &offerStub{cm: offerTestCM("1", "{}"), synced: false}},
	} {
		rec := offerGet(t, c, "")
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"error":"cache-not-synced"}` {
			t.Fatalf("%s: %d %s; want 503 {\"error\":\"cache-not-synced\"}", name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("ETag") != "" {
			t.Fatalf("%s: an ETag on a 503", name)
		}
	}
}

func TestCommerceOfferServesTheDefaultWithoutTheConfigMap(t *testing.T) {
	body, hash := offerTestDefault(t)
	c := &OfferRoute{Source: &offerStub{synced: true}}
	offerWant(t, offerGet(t, c, ""), http.StatusOK, body, hash, "0")
	offerWant(t, offerGet(t, c, `"`+hash+`"`), http.StatusNotModified, nil, hash, "0")
}

func TestCommerceOfferServesTheCommittedOffer(t *testing.T) {
	v7, h7 := offerTestPublished(t, 7, "2.590")
	src := &offerStub{cm: offerTestCM("10", string(v7)), synced: true}
	c := &OfferRoute{Source: src}
	offerWant(t, offerGet(t, c, ""), http.StatusOK, v7, h7, "7")
	if got := offerGet(t, c, "").Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type %q", got)
	}
	for _, inm := range []string{`"` + h7 + `"`, `W/"` + h7 + `"`, `"sha256:other", "` + h7 + `"`, "*"} {
		offerWant(t, offerGet(t, c, inm), http.StatusNotModified, nil, h7, "7")
	}
	_, h0 := offerTestDefault(t)
	offerWant(t, offerGet(t, c, `"`+h0+`"`), http.StatusOK, v7, h7, "7")

	// A new version of the ConfigMap is served at once, with its own tag.
	v8, h8 := offerTestPublished(t, 8, "2.690")
	src.cm = offerTestCM("11", string(v8))
	offerWant(t, offerGet(t, c, `"`+h7+`"`), http.StatusOK, v8, h8, "8")
}

func TestCommerceOfferRefusesAnInvalidOffer(t *testing.T) {
	v7, _ := offerTestPublished(t, 7, "2.590")
	tampered := strings.Replace(string(v7), `"2.590"`, `"1.000"`, 1)
	for name, cm := range map[string]*corev1.ConfigMap{
		"a content_hash that is not the document's": offerTestCM("1", tampered),
		"no key offer.json":                         {ObjectMeta: metav1.ObjectMeta{Name: "commerce-offer", Namespace: "catalyst-system", ResourceVersion: "2"}},
		"not JSON":                                  offerTestCM("3", "{"),
	} {
		rec := offerGet(t, &OfferRoute{Source: &offerStub{cm: cm, synced: true}}, "")
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"error":"offer-invalid"}` {
			t.Fatalf("%s: %d %s; want 503 {\"error\":\"offer-invalid\"}", name, rec.Code, rec.Body.String())
		}
	}
}
