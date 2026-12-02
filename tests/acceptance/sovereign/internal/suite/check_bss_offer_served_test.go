package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// offerServedDefault is the embedded default offer of the platform, read
// from its file, and the content_hash it declares (checked against the
// schema by the guard check-commerce-offer, not by this suite).
func offerServedDefault(t *testing.T) ([]byte, string) {
	t.Helper()
	b, err := os.ReadFile("../../../../../core/controllers/pkg/offer/default-offer.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc.ContentHash == "" {
		t.Fatalf("no content_hash in the default offer: %v", err)
	}
	return b, doc.ContentHash
}

const offerServedOther = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func TestOfferServedHash(t *testing.T) {
	body, want := offerServedDefault(t)
	if got, err := offerServedHash(body); err != nil || got != want {
		t.Fatalf("hash of the default offer %s, %v; it declares %s", got, err, want)
	}
	// Key order, white space, version, content_hash and published_at do not
	// change it; a price does.
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	m["version"], m["content_hash"], m["published_at"] = 9, offerServedOther, "2030-01-01T00:00:00Z"
	b, _ := json.MarshalIndent(m, "", "    ")
	if got, err := offerServedHash(b); err != nil || got != want {
		t.Fatalf("hash after reordering and the three excluded fields %s, %v; want %s", got, err, want)
	}
	m["packages"].([]any)[0].(map[string]any)["price_month"] = "2.491"
	b, _ = json.Marshal(m)
	if got, err := offerServedHash(b); err != nil || got == want {
		t.Fatalf("a changed price kept the hash %s (%v)", got, err)
	}
	if _, err := offerServedHash([]byte(`{"a":1} {}`)); err == nil {
		t.Fatal("data after the document was hashed")
	}
}

// offerServedWorld is the Sovereign the check reads: the carrier file in the
// fleet repository, the ConfigMap in the writer region, and the route.
type offerServedWorld struct {
	fileStatus string
	file       string
	cm         map[string]any // nil: kubectl answers NotFound
	routeCode  int
	routeETag  string
	routeVer   string
	routeBody  []byte
	no304      bool
	calls      [][]string
	headers    []http.Header
}

func offerServedNewWorld(t *testing.T) *offerServedWorld {
	body, hash := offerServedDefault(t)
	return &offerServedWorld{
		fileStatus: "200",
		file: "apiVersion: v1\ndata:\n  offer.json: |\n    {}\nkind: ConfigMap\nmetadata:\n  annotations:\n    catalyst.openova.io/change-id: \"01JCDZ7K9M3Q4T5V6W7X8Y9Z0A\"\n" +
			"    commerce.openova.io/offer-hash: \"" + hash + "\"\n    commerce.openova.io/offer-version: \"0\"\n  labels:\n    app.kubernetes.io/managed-by: flux\n  name: commerce-offer\n  namespace: catalyst-system\n",
		cm: map[string]any{
			"metadata": map[string]any{
				"labels":      map[string]any{"app.kubernetes.io/managed-by": "flux", "kustomize.toolkit.fluxcd.io/name": "sovereign-intent", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
				"annotations": map[string]any{"commerce.openova.io/offer-hash": hash, "commerce.openova.io/offer-version": "0"},
			},
			"data": map[string]any{"offer.json": string(body)},
		},
		routeCode: http.StatusOK, routeETag: `"` + hash + `"`, routeVer: "0", routeBody: body,
	}
}

func (w *offerServedWorld) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.calls = append(w.calls, args)
	switch {
	case len(args) > 2 && args[2] == "exec":
		return []byte(w.file + "\n" + w.fileStatus), nil
	case len(args) > 2 && args[2] == "get" && w.cm != nil:
		return json.Marshal(w.cm)
	case len(args) > 2 && args[2] == "get":
		return nil, errors.New(`Error from server (NotFound): configmaps "commerce-offer" not found`)
	}
	return nil, errors.New("unexpected kubectl call")
}

func (w *offerServedWorld) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.headers = append(w.headers, r.Header.Clone())
	if r.URL.Path != "/api/v1/commerce/offer" {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	rw.Header().Set("ETag", w.routeETag)
	rw.Header().Set("X-Offer-Version", w.routeVer)
	if !w.no304 && r.Header.Get("If-None-Match") == w.routeETag {
		rw.WriteHeader(http.StatusNotModified)
		return
	}
	rw.WriteHeader(w.routeCode)
	_, _ = rw.Write(w.routeBody)
}

func (w *offerServedWorld) run(t *testing.T, prior ...*Step) CheckResult {
	t.Helper()
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	cc := &CheckContext{API: api.New(srv.URL, "session"), Regions: []kube.Region{{ID: "region-a"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: prior}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(offerServedID, StateExpectedFail)}},
		[]Check{offerServedCheck{kubectl: w.kubectl}}, cc, true)
	return r.run.Checks[0]
}

func TestOfferServedCheck(t *testing.T) {
	body, hash := offerServedDefault(t)
	tampered := []byte(strings.Replace(string(body), `"2.490"`, `"2.491"`, 1))
	for _, c := range []struct {
		name  string
		fault func(w *offerServedWorld)
		want  string // "" is PASS
	}{
		{"committed, applied and served", func(*offerServedWorld) {}, ""},
		{"the file is not committed", func(w *offerServedWorld) { w.fileStatus, w.file = "404", `{"message":"not found"}` }, "answers HTTP 404"},
		{"the file is not the carrier", func(w *offerServedWorld) { w.file = strings.Replace(w.file, "commerce.openova.io/offer-hash", "x", 1) }, "is not the ConfigMap commerce-offer"},
		{"no ConfigMap", func(w *offerServedWorld) { w.cm = nil }, "NotFound"},
		{"applied by hand", func(w *offerServedWorld) {
			delete(w.cm["metadata"].(map[string]any)["labels"].(map[string]any), "kustomize.toolkit.fluxcd.io/name")
		}, "Flux did not apply it"},
		{"the annotation is not the body's hash", func(w *offerServedWorld) {
			w.cm["metadata"].(map[string]any)["annotations"].(map[string]any)["commerce.openova.io/offer-hash"] = offerServedOther
		}, "offer.json hashes to " + hash + " and the annotation says " + offerServedOther},
		{"the cluster holds an older offer than the repository", func(w *offerServedWorld) {
			w.file = strings.Replace(w.file, hash, offerServedOther, 1)
		}, "Flux has not applied the committed offer"},
		{"no offer.json", func(w *offerServedWorld) { w.cm["data"] = map[string]any{} }, "has no key offer.json"},
		{"the route is missing", func(w *offerServedWorld) { w.routeCode = http.StatusNotFound }, "12 HTTP 404"},
		{"the route serves another offer", func(w *offerServedWorld) { w.routeETag = `"` + offerServedOther + `"` }, "12 ETag \"" + offerServedOther + "\""},
		{"the route's body is not the committed offer", func(w *offerServedWorld) { w.routeBody = tampered }, "12 a body that does not hash to the ETag"},
		{"the route names another version", func(w *offerServedWorld) { w.routeVer = "3" }, `12 X-Offer-Version "3"`},
		{"the route ignores If-None-Match", func(w *offerServedWorld) { w.no304 = true }, "answers HTTP 200; want 304"},
	} {
		w := offerServedNewWorld(t)
		c.fault(w)
		got := w.run(t, priceListD01())
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
	}
}

func TestOfferServedRequests(t *testing.T) {
	w := offerServedNewWorld(t)
	if got := w.run(t, priceListD01()); got.Status != Pass {
		t.Fatalf("%s %q", got.Status, got.Reason)
	}
	if len(w.calls) != 2 {
		t.Fatalf("kubectl calls %v; want the read of the file and of the ConfigMap", w.calls)
	}
	read := strings.Join(w.calls[0], " ")
	if !strings.HasPrefix(read, "-n catalyst-system exec deploy/catalyst-api -- sh -c ") || !strings.HasSuffix(read, " sh clusters/sov.test/intent/commerce/commerce-offer.yaml") {
		t.Fatalf("the file is read with %q", read)
	}
	if got := strings.Join(w.calls[1], " "); got != "-n catalyst-system get configmap commerce-offer -o json" {
		t.Fatalf("the ConfigMap is read with %q", got)
	}
	if len(w.headers) != offerServedSamples+1 {
		t.Fatalf("%d requests to the route; want %d and one conditional", len(w.headers), offerServedSamples)
	}
	for i, h := range w.headers {
		if h.Get("Cookie") != "" || h.Get("Authorization") != "" {
			t.Fatalf("request %d carried a session; the route is public", i)
		}
	}
	if w.headers[offerServedSamples].Get("If-None-Match") == "" {
		t.Fatal("the last request carried no If-None-Match")
	}

	// Without the name of the Sovereign the check reads nothing and fails.
	w = offerServedNewWorld(t)
	if got := w.run(t); got.Status != Fail || !strings.Contains(got.Reason, "no sovereignFQDN") || len(w.calls)+len(w.headers) != 0 {
		t.Fatalf("without D0.1: %s %q after %d calls", got.Status, got.Reason, len(w.calls)+len(w.headers))
	}
}
