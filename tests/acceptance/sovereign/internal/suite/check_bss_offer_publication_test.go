package suite

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// pubWorld is an engine whose price of plan.s is price, a fleet repository
// that commits the engine's offer when follow is set, and a console that
// serves what is committed.
type pubWorld struct {
	mu                    sync.Mutex
	price, served, scopes string
	version               int
	follow, noTrailer     bool
	fail                  int    // PATCHes that apply and answer 502
	interrupt             bool   // the run is interrupted when it reads the raised price
	stop                  func() // cancels the run
}

// pubHash stands for the content hash of the offer at a price.
func pubHash(price string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(price))) }

func (w *pubWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if w.interrupt && w.price != "2.490" && r.URL.Path == "/api/v1/public/packages" {
		w.stop()
	}
	body := map[string]string{
		"/api/v1/me":              `{"email":"owner@sov.test","scopes":[` + w.scopes + `]}`,
		"/api/v1/public/packages": fmt.Sprintf(`{"content_hash":"%s","price_book":"OpenOva plans","currency_decimals":3,"packages":[{"sku":"plan.s","price_month":"%s"}]}`, pubHash(w.price), w.price),
		"/api/v1/pricebooks":      `{"pricebooks":[{"id":"b1","name":"OpenOva plans"}]}`,
		"/api/v1/pricebooks/b1":   `{"id":"b1","name":"OpenOva plans","annual_divisor":8760,"items":[{"sku":"plan.s","unit_price":"0.00341096","annual_price":"29.880"}]}`,
	}[r.URL.Path]
	if r.Method == http.MethodPatch && r.URL.Path == "/api/v1/pricebooks/b1/items/plan.s" {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		annual, _ := new(big.Rat).SetString(in["annual_price"])
		w.price, body = new(big.Rat).Quo(annual, big.NewRat(12, 1)).FloatString(3), "{}"
		if w.follow {
			w.served, w.version = w.price, w.version+1
		}
		if w.fail--; w.fail >= 0 {
			rw.WriteHeader(http.StatusBadGateway)
		}
	}
	_, _ = io.WriteString(rw, body)
}

func (w *pubWorld) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	line := strings.Join(args, " ")
	switch {
	case strings.Contains(line, "get deploy chargeback"):
		return []byte("owner@sov.test,other@sov.test"), nil
	case strings.Contains(line, "/raw/"):
		return []byte("kind: ConfigMap\nmetadata:\n  annotations:\n    commerce.openova.io/offer-hash: " + pubHash(w.served) + "\n  name: commerce-offer\n\n200"), nil
	case strings.Contains(line, "/commits?") && w.noTrailer:
		return []byte(`[{"sha":"c0","commit":{"message":"Another writer"}}]`), nil
	case strings.Contains(line, "/commits?"):
		return fmt.Appendf(nil, `[{"sha":"c%d","commit":{"message":"Publish offer version %d\n\nOffer-Version: %d\n"}}]`, w.version, w.version, w.version), nil
	}
	return nil, fmt.Errorf("unexpected kubectl %s", line)
}

func (w *pubWorld) run(t *testing.T) CheckResult {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	w.stop = stop
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	console := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		_, _ = fmt.Fprintf(rw, `{"packages":[{"sku":"plan.s","price_month":"%s"}]}`, w.served)
	}))
	t.Cleanup(console.Close)
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() {}, nil
	}
	c := offerPublicationCheck{kubectl: w.kubectl, forward: forward, http: http.DefaultClient, wait: 100 * time.Millisecond, every: 5 * time.Millisecond}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{priceListD01()}}}
	cc := &CheckContext{API: api.New(console.URL, "session"), Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(offerPublicationID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0]
}

func TestOfferPublicationCheck(t *testing.T) {
	for _, c := range []struct {
		name, scopes      string
		follow, noTrailer bool
		want              string // "" is PASS
	}{
		{"published, committed and served", `"sovereign"`, true, false, ""},
		{"the newest commit carries no Offer-Version", `"sovereign"`, true, true, "carries Offer-Version 0, want above 0"},
		{"Git does not follow", `"sovereign"`, false, false, "the fleet repository holds the offer " + pubHash("2.490") + ", the engine " + pubHash("2.491")},
		{"the address is no sovereign-admin", `"customer:c1"`, true, false, "scopes [customer:c1]"},
	} {
		w := &pubWorld{price: "2.490", served: "2.490", scopes: c.scopes, follow: c.follow, noTrailer: c.noTrailer}
		got := w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if w.price != "2.490" || (c.want == "" && w.version != 2) {
			t.Errorf("%s: the engine ends at %s with %d versions; want the price put back, 2 versions when Git follows", c.name, w.price, w.version)
		}
	}
	// The price is put back when the PATCH applies and answers an error, and when the run is interrupted while it waits.
	for _, w := range []*pubWorld{{fail: 1}, {interrupt: true}} {
		w.price, w.served, w.scopes, w.follow = "2.490", "2.490", `"sovereign"`, true
		want := map[bool]string{false: "answered 502", true: "context canceled"}[w.interrupt]
		if got := w.run(t); got.Status != Fail || !strings.Contains(got.Reason, want) || w.price != "2.490" {
			t.Errorf("the case of %q: %s %q, the engine ends at %s; want FAIL with that reason and the price put back", want, got.Status, got.Reason, w.price)
		}
	}
}
