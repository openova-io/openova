package federation_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/api"
	"github.com/openova-io/openova/products/chargeback/internal/collections"
	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/focusfile"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/secretfile"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The standalone installation option: the engine installed by itself,
// billing from one central place, with no Catalyst platform next to it.
// TestStandalone reads the engine's settings from its environment through
// config.FromEnv, as the main program does, with the values
// chart/values-standalone.yaml renders: PROFILE=operator-central, no event
// bus (NATS_URL empty), no default offer (DEFAULT_OFFER false),
// ENFORCEMENT_TRANSPORT none and the engine owning the wallet
// (WALLET_PROVIDER internal). It then bills one customer from end to end:
// one usage statement pushed by a child installation (a bss-instance
// source) and one imported bill file (a file source), rated into one
// statement that is issued, and a top-up the customer pays by transfer.
//
// The wiring after the settings is a COPY of the parts of
// cmd/chargeback/main.go this option uses, not a call into it: main's
// wiring lives in package main, which no other package can import, and
// this test belongs to package federation. The copy is openova.Decide, the
// choice of platform.Choose, the registration of the bill-file plugin and
// api.New; it leaves out what the option turns off (the bus, the committed
// offer, the billing service's wallet gateway). A change to main is
// therefore not seen here. Main's own wiring is covered by the tests of
// cmd/chargeback: TestStartBus_OnlyWithTheAdapterAndAURL (bus_test.go),
// TestEnforcementWiring (enforcement_test.go), TestWalletGatewayWiring and
// TestSettlementRegistryWiring (wallet_test.go), TestAdoptCommittedOffer
// and TestStartWithTheAdapterOff (committedoffer_test.go), and
// TestStartOffer_PublishesAtStartOnlyWithTheBus (offer_test.go).

// standaloneNow is the handler's clock: the November period is closed.
var standaloneNow = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

const (
	standaloneOperator = "ops@standalone.example"
	standaloneChild    = "6b0f3c1e-9a52-4d8e-b7c4-2f1a0e9d5c31"
	standaloneDay      = "2026-11-14"
	standalonePeriod   = "2026-11"
)

// The handler reaches the file kind only through the collector registry,
// which is process-wide; the main program registers the bill-file plugin at
// start. This test registers it once, writing to the store of the test that
// runs, and fails at once if anything else registered the kind first: the
// import would then write through a plugin this test does not know.
type standaloneUsage struct {
	mu sync.Mutex
	st *store.Store
}

func (u *standaloneUsage) use(st *store.Store) {
	u.mu.Lock()
	u.st = st
	u.mu.Unlock()
}

func (u *standaloneUsage) ImportUsage(ctx context.Context, sourceID string, recs []store.UsageRecord) (int, error) {
	u.mu.Lock()
	st := u.st
	u.mu.Unlock()
	if st == nil {
		return 0, errors.New("no test store is wired for the file kind")
	}
	return st.ImportUsage(ctx, sourceID, recs)
}

var (
	standaloneWriter   = &standaloneUsage{}
	standaloneRegister sync.Once
)

// standaloneMail records the messages the engine sends (the sign-in PIN).
type standaloneMail struct {
	mu   sync.Mutex
	msgs []string
}

func (m *standaloneMail) Send(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.msgs = append(m.msgs, to+"|"+subject+"|"+body)
	return nil
}

func (m *standaloneMail) last() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.msgs) == 0 {
		return ""
	}
	return m.msgs[len(m.msgs)-1]
}

// standaloneClient drives the handler and keeps the session cookies.
type standaloneClient struct {
	t       *testing.T
	h       http.Handler
	cookies []*http.Cookie
}

func (c *standaloneClient) send(req *http.Request) *httptest.ResponseRecorder {
	for _, k := range c.cookies {
		req.AddCookie(k)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	if set := rec.Result().Cookies(); len(set) > 0 {
		c.cookies = set
	}
	return rec
}

// call sends a JSON body (nil = none), requires the status and decodes the
// answer into out (nil = not read).
func (c *standaloneClient) call(method, path string, body any, want int, out any) {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := c.send(req)
	if rec.Code != want {
		c.t.Fatalf("%s %s = %d %s; want %d", method, path, rec.Code, rec.Body.String(), want)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			c.t.Fatalf("%s %s: decoding %s: %v", method, path, rec.Body.String(), err)
		}
	}
}

var (
	standalonePIN           = regexp.MustCompile(`code is (\d{6})`)
	standaloneInvoiceNumber = regexp.MustCompile(`^` + store.DefaultInvoicePrefix + `-[0-9]{4}-[0-9]{5}$`)
)

// standaloneEngine reads the settings from the environment and wires the
// engine with the copy of main's wiring described at the top of this file,
// and returns the handler.
func standaloneEngine(t *testing.T, st *store.Store, mail *standaloneMail) http.Handler {
	t.Helper()
	// The master key is a mounted file, as the chart mounts it.
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.EncryptionKeyFile), []byte(base64.StdEncoding.EncodeToString(key)), 0o600); err != nil {
		t.Fatal(err)
	}
	was := secretfile.Dir
	secretfile.Dir = dir
	t.Cleanup(func() { secretfile.Dir = was })
	// The values chart/values-standalone.yaml renders into the engine's
	// environment (config.profile, adapter.enabled, config.defaultOffer,
	// enforcement.transport, adapter.billingHook); the addresses are the
	// test's own.
	for k, v := range map[string]string{
		"PROFILE":                     "operator-central",
		"NATS_URL":                    "",
		"WALLET_PROVIDER":             config.WalletInternal,
		"ADAPTER_ENABLED":             "",
		"DEFAULT_OFFER":               "false",
		"BILLING_HOOK_URL":            "",
		"APP_ENCRYPTION_KEY":          "",
		"ENFORCEMENT_TRANSPORT":       "none",
		"CLOUD_API_ENDPOINT_TEMPLATE": "https://%s.%s.cloud.example.test",
		"OPERATOR_EMAILS":             standaloneOperator,
		"PUBLIC_URL":                  "https://billing.standalone.example",
	} {
		t.Setenv(k, v)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("the standalone settings are refused: %v", err)
	}
	if cfg.Profile != "operator-central" || cfg.NATSURL != "" || cfg.WalletProvider != config.WalletInternal || cfg.DefaultOffer || cfg.AdapterEnabled != "" || cfg.EnforcementTransport != "none" {
		t.Fatalf("settings read = profile %q, NATS %q, wallet %q, default offer %v, adapter %q, enforcement %q; want operator-central, none, internal, false, unset, none",
			cfg.Profile, cfg.NATSURL, cfg.WalletProvider, cfg.DefaultOffer, cfg.AdapterEnabled, cfg.EnforcementTransport)
	}
	keys, err := crypto.NewKeyring(cfg.EncryptionKeyB64)
	if err != nil {
		t.Fatalf("the mounted master key: %v", err)
	}
	st.SetWalletOwnedByCommerce(cfg.WalletProvider == config.WalletCommerce)
	// The platform adapter stays off even inside a cluster: this option
	// talks to no Catalyst platform.
	adapterOn, why := openova.Decide(cfg.Profile, cfg.AdapterEnabled, true)
	if adapterOn {
		t.Fatalf("the Catalyst adapter runs in the standalone option (%s)", why)
	}
	plat, reason := platform.Choose(platform.Wiring{Transport: cfg.EnforcementTransport, BusOn: adapterOn && cfg.NATSURL != "", Decisions: st})
	if _, nop := plat.(platform.Nop); !nop {
		t.Fatalf("enforcement transport = %T (%s); want platform.Nop without an event bus", plat, reason)
	}
	standaloneRegister.Do(func() {
		if other, taken := collector.Get("file"); taken {
			t.Fatalf("the file collector kind is already registered by %T; this test registers it itself", other)
		}
		collector.Register(&focusfile.Plugin{Store: standaloneWriter})
	})
	got, ok := collector.Get("file")
	if p, isFile := got.(*focusfile.Plugin); !ok || !isFile || p.Store != standaloneWriter {
		t.Fatalf("the file collector kind is %T; want the bill-file plugin writing to this test's store", got)
	}
	standaloneWriter.use(st)
	t.Cleanup(func() { standaloneWriter.use(nil) })
	return api.New(api.Deps{
		Store:      st,
		Keys:       keys,
		Mail:       mail,
		Config:     cfg,
		Metrics:    metrics.New(),
		Now:        func() time.Time { return standaloneNow },
		Version:    "test",
		Settlement: settle.NewRegistry(),
		Uplink:     &federation.Uplink{Store: st, Keys: keys},
		Enforcer:   &collections.Enforcer{Store: st, Platform: plat},
	})
}

// standaloneAmount is quantity times unit price, computed here and not read
// from the engine.
func standaloneAmount(t *testing.T, qty, price string) *big.Rat {
	t.Helper()
	q, ok1 := new(big.Rat).SetString(qty)
	p, ok2 := new(big.Rat).SetString(price)
	if !ok1 || !ok2 {
		t.Fatalf("not decimals: %q, %q", qty, price)
	}
	return new(big.Rat).Mul(q, p)
}

func TestStandalone(t *testing.T) {
	// The option is proven against a real database: like every database test
	// of the module it fails in CI without one and is skipped only off CI, so
	// a plain `go test ./...` never needs a database. The workflow step that
	// names this test also refuses a skip.
	st := testdb.Open(t)
	// The store stamps the issue with its own clock: the same fixed clock as
	// the handler's.
	st.SetClock(func() time.Time { return standaloneNow })
	mail := &standaloneMail{}
	op := &standaloneClient{t: t, h: standaloneEngine(t, st, mail)}

	// Sign-in by one-time PIN: no identity provider is needed.
	op.call("POST", "/api/v1/auth/pin/request", map[string]string{"email": standaloneOperator}, http.StatusAccepted, nil)
	m := standalonePIN.FindStringSubmatch(mail.last())
	if m == nil || !strings.HasPrefix(mail.last(), standaloneOperator+"|") {
		t.Fatalf("no sign-in PIN mailed to the sovereign-admin; last message %q", mail.last())
	}
	op.call("POST", "/api/v1/auth/pin/verify", map[string]string{"email": standaloneOperator, "code": m[1]}, http.StatusOK, nil)

	var customer struct {
		ID string `json:"id"`
	}
	op.call("POST", "/api/v1/customers", map[string]string{
		"slug": "harbour", "name": "Harbour Logistics", "admin_email": "ap@harbour.example", "start_date": "2026-10-01",
		"charging": "billed", "payment_model": "postpaid", "payment_method": "transfer",
	}, http.StatusCreated, &customer)

	// Two price books: one for the child installation's platform usage, one
	// for the cloud bill.
	const vcpuPrice, vmPrice = "0.1", "0.05"
	var platformBook, cloudBook struct {
		ID string `json:"id"`
	}
	op.call("POST", "/api/v1/pricebooks", map[string]string{"name": "Platform", "scope": "platform"}, http.StatusCreated, &platformBook)
	op.call("PUT", "/api/v1/pricebooks/"+platformBook.ID+"/items", map[string]any{
		"items": []map[string]string{{"sku": "vcpu-hours", "unit": "hour", "unit_price": vcpuPrice}},
	}, http.StatusOK, nil)
	op.call("POST", "/api/v1/pricebooks", map[string]string{"name": "Cloud", "scope": "cloud"}, http.StatusCreated, &cloudBook)
	op.call("PUT", "/api/v1/pricebooks/"+cloudBook.ID+"/items", map[string]any{
		"items": []map[string]string{{"sku": "focus.vm.s6.large", "unit": "Hours", "unit_price": vmPrice}},
	}, http.StatusOK, nil)

	var instance struct {
		ID     string `json:"id"`
		Secret string `json:"link_secret"`
	}
	op.call("POST", "/api/v1/customers/"+customer.ID+"/sources", map[string]string{
		"kind": "bss-instance", "project_id": standaloneChild, "price_book_id": platformBook.ID,
	}, http.StatusCreated, &instance)
	if instance.Secret == "" {
		t.Fatal("the bss-instance source was created without a link secret")
	}
	var file struct {
		ID string `json:"id"`
	}
	op.call("POST", "/api/v1/customers/"+customer.ID+"/sources", map[string]string{"kind": "file", "price_book_id": cloudBook.ID}, http.StatusCreated, &file)

	// One usage statement from the child installation, signed with the
	// link secret; the push carries no session.
	const vcpuQty = "12.5"
	body, err := json.Marshal(federation.Statement{Schema: federation.Schema, InstanceID: standaloneChild, Day: standaloneDay, Revision: 1,
		Lines: []federation.Line{{SKU: "vcpu-hours", Unit: "hour", Quantity: vcpuQty}}})
	if err != nil {
		t.Fatal(err)
	}
	push := httptest.NewRequest("POST", "/api/v1/instances/"+standaloneChild+"/usage-statements", bytes.NewReader(body))
	push.Header.Set("Content-Type", "application/json")
	push.Header.Set(federation.SignatureHeader, federation.Sign([]byte(instance.Secret), body))
	pushed := httptest.NewRecorder()
	op.h.ServeHTTP(pushed, push)
	var intake struct {
		Accepted bool `json:"accepted"`
		Lines    int  `json:"lines"`
	}
	if pushed.Code != http.StatusOK || json.Unmarshal(pushed.Body.Bytes(), &intake) != nil || !intake.Accepted || intake.Lines != 1 {
		t.Fatalf("the usage statement = %d %s; want 200, accepted, 1 line", pushed.Code, pushed.Body.String())
	}

	// One imported bill file in the FOCUS format.
	const vmQty = "24"
	csv := "ResourceId,ChargeClass,ChargePeriodStart,ChargePeriodEnd,SkuId,ConsumedQuantity,ConsumedUnit,ServiceCategory\n" +
		"vm-web-01,,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.s6.large," + vmQty + ",Hours,Compute\n"
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("file", "import.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, csv); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	upload := httptest.NewRequest("POST", "/api/v1/sources/"+file.ID+"/usage/import", &form)
	upload.Header.Set("Content-Type", mw.FormDataContentType())
	imported := op.send(upload)
	var imp struct {
		Rows    int `json:"rows"`
		Written int `json:"written"`
	}
	if imported.Code != http.StatusOK || json.Unmarshal(imported.Body.Bytes(), &imp) != nil || imp.Rows != 1 || imp.Written != 1 {
		t.Fatalf("the bill file import = %d %s; want 200, 1 row written", imported.Code, imported.Body.String())
	}

	// Run the period, then read and issue the statement.
	var run struct {
		Results []struct {
			StatementID string `json:"statement_id"`
			Lines       int    `json:"lines"`
			Error       string `json:"error"`
		} `json:"results"`
	}
	op.call("POST", "/api/v1/statements/run", map[string]string{"period": standalonePeriod, "customer_id": customer.ID}, http.StatusOK, &run)
	if len(run.Results) != 1 || run.Results[0].Error != "" || run.Results[0].StatementID == "" || run.Results[0].Lines != 2 {
		t.Fatalf("the run = %+v; want one statement of 2 lines and no error", run.Results)
	}
	stmtID := run.Results[0].StatementID
	var stmt store.Statement
	op.call("GET", "/api/v1/statements/"+stmtID, nil, http.StatusOK, &stmt)
	want := map[string]struct {
		source, unit, qty string
		amount            *big.Rat
	}{
		"vcpu-hours":        {instance.ID, "hour", vcpuQty, standaloneAmount(t, vcpuQty, vcpuPrice)},
		"focus.vm.s6.large": {file.ID, "Hours", vmQty, standaloneAmount(t, vmQty, vmPrice)},
	}
	// The totals, computed here: the subtotal is the sum of the two amounts
	// (12.5 x 0.1 + 24 x 0.05 = 2.45), the tax is the default rate of a fresh
	// install, 5 % (0.1225), and the total their sum (2.5725). The engine
	// rounds at 6 decimals, so these are exact.
	wantRate := standaloneAmount(t, "1", "0.05")
	wantSubtotal := new(big.Rat)
	for _, w := range want {
		wantSubtotal.Add(wantSubtotal, w.amount)
	}
	wantTax := new(big.Rat).Mul(wantSubtotal, wantRate)
	wantTotal := new(big.Rat).Add(wantSubtotal, wantTax)
	if wantSubtotal.Cmp(standaloneAmount(t, "1", "2.45")) != 0 || wantTax.Cmp(standaloneAmount(t, "1", "0.1225")) != 0 || wantTotal.Cmp(standaloneAmount(t, "1", "2.5725")) != 0 {
		t.Fatalf("the test's own sums = %s, %s, %s; want 2.45, 0.1225, 2.5725",
			wantSubtotal.FloatString(6), wantTax.FloatString(6), wantTotal.FloatString(6))
	}
	if len(stmt.Lines) != len(want) {
		t.Fatalf("the statement has %d lines %+v; want the 2 rated lines", len(stmt.Lines), stmt.Lines)
	}
	for _, l := range stmt.Lines {
		w, ok := want[l.SKU]
		if !ok {
			t.Fatalf("unexpected line %+v", l)
		}
		delete(want, l.SKU)
		amount, ok1 := new(big.Rat).SetString(string(l.Amount))
		qty, ok2 := new(big.Rat).SetString(string(l.Quantity))
		wantQty, _ := new(big.Rat).SetString(w.qty)
		source := "none"
		if l.SourceID != nil {
			source = *l.SourceID
		}
		if !ok1 || !ok2 || amount.Cmp(w.amount) != 0 || qty.Cmp(wantQty) != 0 || l.Unit != w.unit || source != w.source {
			t.Fatalf("line %s = quantity %s %s, amount %s, source %s; want %s %s, amount %s, source %s",
				l.SKU, l.Quantity, l.Unit, l.Amount, source, w.qty, w.unit, w.amount.FloatString(6), w.source)
		}
	}
	var issued store.Statement
	op.call("POST", "/api/v1/statements/"+stmtID+"/issue", map[string]bool{"notify": false}, http.StatusOK, &issued)
	if issued.Status != store.StatusIssued {
		t.Fatalf("the statement after issue is %q; want %q", issued.Status, store.StatusIssued)
	}
	for _, sum := range []struct {
		name string
		got  store.Decimal
		want *big.Rat
	}{
		{"subtotal", issued.Subtotal, wantSubtotal},
		{"tax rate", issued.TaxRate, wantRate},
		{"tax", issued.Tax, wantTax},
		{"total", issued.Total, wantTotal},
	} {
		v, ok := new(big.Rat).SetString(string(sum.got))
		if !ok || v.Cmp(sum.want) != 0 {
			t.Fatalf("the issued statement's %s = %q; want %s", sum.name, sum.got, sum.want.FloatString(6))
		}
	}
	// The number's year is the database's clock, not the store's: the test
	// asserts the form <prefix>-<year>-<five-digit sequence> with the prefix
	// of a fresh install.
	if !standaloneInvoiceNumber.MatchString(issued.InvoiceNumber) {
		t.Fatalf("the issued statement's invoice number = %q; want %s-<year>-<5 digits>", issued.InvoiceNumber, store.DefaultInvoicePrefix)
	}
	if issued.IssuedAt == nil || !issued.IssuedAt.Equal(standaloneNow) {
		t.Fatalf("the statement was issued at %v; want the fixed clock %v", issued.IssuedAt, standaloneNow)
	}

	// A top-up of the account: the customer pays by transfer, so the intent
	// is accepted and awaits the transfer.
	var intent store.PaymentIntent
	op.call("POST", "/api/v1/customers/"+customer.ID+"/payment-intents", map[string]string{"purpose": store.PurposeCheckout, "amount": "10"}, http.StatusCreated, &intent)
	ten, _ := new(big.Rat).SetString("10")
	got, ok := new(big.Rat).SetString(string(intent.Amount))
	if !ok || got.Cmp(ten) != 0 || intent.Purpose != store.PurposeCheckout || intent.Status != store.IntentAwaitingTransfer || intent.Gateway != "manual" {
		t.Fatalf("the top-up intent = %+v; want 10, checkout, %s through the manual gateway", intent, store.IntentAwaitingTransfer)
	}
	var listed struct {
		Intents []store.PaymentIntent `json:"intents"`
	}
	op.call("GET", "/api/v1/customers/"+customer.ID+"/payment-intents", nil, http.StatusOK, &listed)
	if len(listed.Intents) != 1 || listed.Intents[0].ID != intent.ID || listed.Intents[0].Status != store.IntentAwaitingTransfer {
		t.Fatalf("the customer's intents = %+v; want the one top-up awaiting the transfer", listed.Intents)
	}
}
