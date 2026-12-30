package suite

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// billWorld is a chargeback engine with one file source: an import of the
// bill file writes the ledger of the file under the key of resource and SKU,
// so a second import changes nothing unless add is set.
type billWorld struct {
	mu      sync.Mutex
	scopes  string
	srcKind string // the kind the source is created with; "": file

	answer     func(n int) string // the import's answer for the n-th import (from 1); nil: the file's own
	importCode int                // the import route answers this status instead; 0: 200
	add        bool               // a second import adds to the quantities instead of writing the same keys
	extra      bool               // the import writes a row that is no row of the file
	drop       string             // the import does not write this key
	twice      string             // the usage read answers this key twice
	quantity   map[string]string  // the import writes these quantities instead
	unit       map[string]string  // the import writes these units instead
	deleteCode int                // DELETE answers this status; 0: 200
	deleteBody string             // DELETE answers this body; "": the customer deleted
	stays      bool               // the customer is still there after DELETE answered 200
	goneCode   int                // GET of the deleted customer answers this status; 0: 404
	admins     string             // OPERATOR_EMAILS of the engine; "": owner@sov.test,other@sov.test
	kubeErr    bool               // kubectl answers the addresses and an error
	forwardErr bool               // the port forward fails
	interrupt  bool               // the run is cancelled once the upload of the first import has begun
	begun      chan struct{}      // the first import closes it when its upload has begun; the run is cancelled then
	cancelled  <-chan struct{}    // closed when the run is cancelled
	customer   string             // the customer created; "" none
	deleted    int                // DELETE requests
	imports    int                // import requests
	reads      int                // usage reads
	ended      int                // port forwards ended
	ledger     map[string]*big.Rat
	units      map[string]string
	usageQuery string
	badUploads []string
}

// uploadBody is a request body that keeps the error a read of it ended with,
// other than its end: a body its client cut ends with one, a whole body never,
// whatever it holds.
type uploadBody struct {
	io.ReadCloser
	err error
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

func (w *billWorld) write() {
	for k, line := range billFileLedger {
		if k == w.drop {
			continue
		}
		q, _ := new(big.Rat).SetString(line.quantity)
		if s, ok := w.quantity[k]; ok {
			q, _ = new(big.Rat).SetString(s)
		}
		unit := line.unit
		if u, ok := w.unit[k]; ok {
			unit = u
		}
		if old, ok := w.ledger[k]; ok && w.add {
			q = new(big.Rat).Add(old, q)
		}
		w.ledger[k], w.units[k] = q, unit
	}
	if w.extra {
		w.ledger["vm-web-03|focus.vm.s6.large"], w.units["vm-web-03|focus.vm.s6.large"] = big.NewRat(0, 1), "Hours"
	}
}

func (w *billWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/me":
		_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s]}`, w.scopes)
	case "POST /api/v1/customers":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !strings.HasPrefix(in["slug"], "bss-g11-") || in["name"] == "" || in["admin_email"] != in["slug"]+"@acceptance.invalid" {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.customer, w.ledger, w.units = "c1", map[string]*big.Rat{}, map[string]string{}
		rw.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(rw, `{"id":"c1","slug":%q}`, in["slug"])
	case "POST /api/v1/customers/c1/sources":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["kind"] != "file" {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		kind := w.srcKind
		if kind == "" {
			kind = in["kind"]
		}
		rw.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(rw, `{"id":"s1","customer_id":"c1","kind":%q}`, kind)
	case "POST /api/v1/sources/s1/usage/import":
		w.imports++
		if w.interrupt && w.imports == 1 {
			close(w.begun) // the upload has begun: the run is cancelled now,
			<-w.cancelled  // and the body is read after that, whole or cut as the cancelled client left it
		}
		if w.importCode != 0 {
			rw.WriteHeader(w.importCode)
			_, _ = io.WriteString(rw, `{"error":"no such route"}`)
			return
		}
		body := &uploadBody{ReadCloser: r.Body}
		r.Body = body
		f, h, err := r.FormFile("file")
		var got []byte
		if err == nil {
			got, err = io.ReadAll(f)
		}
		if body.err != nil && w.interrupt {
			// The client the interruption cancelled cut the upload: that is
			// what an interruption does, and a cut body is no upload to judge.
			// A whole body is judged below, in this case too.
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		if err != nil || h.Filename != billFileName || !bytes.Equal(got, billFile) {
			w.badUploads = append(w.badUploads, fmt.Sprintf("%v", err))
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.write()
		if w.answer != nil {
			_, _ = io.WriteString(rw, w.answer(w.imports))
			return
		}
		_, _ = io.WriteString(rw, `{"source_id":"s1","file":"focus-1.0.csv","rows":11,"written":10,"skipped":1,"skipped_reasons":{"no-quantity":1}}`)
	case "GET /api/v1/customers/c1/usage":
		w.usageQuery = r.URL.RawQuery
		var rows []string
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range w.ledger {
				if !yield(k) {
					return
				}
			}
		}) {
			key, sku, _ := strings.Cut(k, "|")
			row := fmt.Sprintf(`{"key":%q,"sku":%q,"unit":%q,"quantity":%q,"resource_count":1}`, key, sku, w.units[k], w.ledger[k].FloatString(6))
			rows = append(rows, row)
			if k == w.twice {
				rows = append(rows, row)
			}
		}
		w.reads++
		if w.reads%2 == 1 {
			slices.Reverse(rows) // the engine's order is its own and may change between reads; the check sorts
		}
		_, _ = fmt.Fprintf(rw, `{"group_by":"resource","rows":[%s]}`, strings.Join(rows, ","))
	case "DELETE /api/v1/customers/c1":
		w.deleted++
		if w.deleteCode != 0 {
			rw.WriteHeader(w.deleteCode)
			_, _ = io.WriteString(rw, `{"error":"boom"}`)
			return
		}
		if w.deleteBody != "" {
			_, _ = io.WriteString(rw, w.deleteBody)
			return
		}
		if !w.stays {
			w.customer = ""
		}
		_, _ = io.WriteString(rw, `{"deleted":true,"id":"c1","slug":"x"}`)
	case "GET /api/v1/customers/c1":
		if w.customer == "" {
			code := http.StatusNotFound
			if w.goneCode != 0 {
				code = w.goneCode
			}
			rw.WriteHeader(code)
			_, _ = io.WriteString(rw, `{"error":"not found"}`)
			return
		}
		_, _ = io.WriteString(rw, `{"id":"c1"}`)
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

func (w *billWorld) run(t *testing.T) (CheckResult, []*Step) {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if line := strings.Join(args, " "); strings.Contains(line, "get deploy chargeback") {
			if w.kubeErr {
				return []byte("owner@sov.test"), errors.New("kubectl: forbidden")
			}
			if w.admins != "" {
				return []byte(w.admins), nil
			}
			return []byte("owner@sov.test,other@sov.test"), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		if w.forwardErr {
			return "", nil, errors.New("no running pod")
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() { w.ended++ }, nil
	}
	c := billFileCheck{kubectl: kubectl, forward: forward, http: http.DefaultClient}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	begun := make(chan struct{})
	w.mu.Lock()
	w.begun, w.cancelled = begun, ctx.Done()
	w.mu.Unlock()
	go func() {
		select {
		case <-begun: // the run is interrupted while the upload is under way
			cancel()
		case <-ctx.Done():
		}
	}()
	r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(billFileID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestBillFileCheck(t *testing.T) {
	const fileAnswer = `{"source_id":"s1","file":"focus-1.0.csv","rows":11,"written":10,"skipped":1,"skipped_reasons":{"no-quantity":1}}`
	for _, c := range []struct {
		name    string
		w       *billWorld
		want    string // "" is PASS
		deletes int    // the DELETE requests the check must send
		imports int
	}{
		{"the bill file imports once and again without change", &billWorld{}, "", 1, 2},
		{"the address is no sovereign-admin", &billWorld{scopes: `"customer:c1"`}, "scopes [customer:c1]; want sovereign", 0, 0},
		{"the source is not of kind file", &billWorld{srcKind: "huawei-project"}, `of kind "huawei-project"; want a source of kind file`, 1, 0},
		{"the import route is missing", &billWorld{importCode: http.StatusNotFound}, "/usage/import answered 404", 1, 1},
		{"the import is refused", &billWorld{importCode: http.StatusBadRequest}, "/usage/import answered 400", 1, 1},
		{"the import writes one row too few", &billWorld{answer: func(int) string {
			return strings.Replace(fileAnswer, `"written":10`, `"written":9`, 1)
		}}, "the import answered", 1, 1},
		{"the import reads one row too many", &billWorld{answer: func(int) string {
			return strings.Replace(fileAnswer, `"rows":11`, `"rows":12`, 1)
		}}, "the import answered", 1, 1},
		{"the import skips nothing", &billWorld{answer: func(int) string {
			return strings.Replace(strings.Replace(fileAnswer, `"skipped":1`, `"skipped":0`, 1), `{"no-quantity":1}`, `{}`, 1)
		}}, "the import answered", 1, 1},
		{"the skip has another reason", &billWorld{answer: func(int) string {
			return strings.Replace(fileAnswer, `no-quantity`, `bad-row`, 1)
		}}, "the import answered", 1, 1},
		{"the import answers another source", &billWorld{answer: func(int) string {
			return strings.Replace(fileAnswer, `"source_id":"s1"`, `"source_id":"s2"`, 1)
		}}, "the import answered", 1, 1},
		{"the import answers another file", &billWorld{answer: func(int) string {
			return strings.Replace(fileAnswer, `focus-1.0.csv`, `file`, 1)
		}}, "the import answered", 1, 1},
		{"a row that is no row of the file", &billWorld{extra: true}, "vm-web-03|focus.vm.s6.large 0.000000 Hours is no row of the file", 1, 1},
		{"a row of the file is missing", &billWorld{drop: "eip-01|focus.eip.traffic"}, "eip-01|focus.eip.traffic is missing", 1, 1},
		{"a row is there twice", &billWorld{twice: "lb-front|focus.elb.lcu"}, "lb-front|focus.elb.lcu is there twice", 1, 1},
		{"a quantity is another", &billWorld{quantity: map[string]string{"ai-endpoint-01|focus.ai.tokens.input": "1250000.12"}}, "ai-endpoint-01|focus.ai.tokens.input is 1250000.120000 Tokens; want 1250000.125 Tokens", 1, 1},
		{"a unit is another", &billWorld{unit: map[string]string{"vm-web-01|focus.vm.s6.large": "h"}}, "vm-web-01|focus.vm.s6.large is 24.000000 h; want 24 Hours", 1, 1},
		{"the second import adds to the ledger", &billWorld{add: true}, "the second import changed the ledger", 1, 2},
		{"the second import answers otherwise", &billWorld{answer: func(n int) string {
			if n == 2 {
				return strings.Replace(fileAnswer, `"written":10`, `"written":0`, 1)
			}
			return fileAnswer
		}}, "the second import answered", 1, 2},
		{"the delete fails", &billWorld{deleteCode: http.StatusConflict}, "DELETE /api/v1/customers/c1 answered 409", 1, 2},
		{"the customer stays after the delete", &billWorld{stays: true}, "after the delete: <nil>; want 404", 1, 2},
		{"the delete answers not deleted", &billWorld{deleteBody: `{"deleted":false,"id":"c1"}`}, `answered deleted false for "c1"`, 1, 2},
		{"the delete answers another customer", &billWorld{deleteBody: `{"deleted":true,"id":"c2"}`}, `answered deleted true for "c2"`, 1, 2},
		{"the deleted customer reads another error", &billWorld{goneCode: http.StatusInternalServerError}, "/api/v1/customers/c1 answered 500", 1, 2},
		{"the engine names no sovereign-admin", &billWorld{admins: " "}, "OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin", 0, 0},
		{"the import answers no JSON", &billWorld{answer: func(int) string { return "imported" }}, "/usage/import answered 200: imported", 1, 1},
		{"kubectl fails", &billWorld{kubeErr: true}, "names no sovereign-admin (kubectl: forbidden)", 0, 0},
		{"the port forward fails", &billWorld{forwardErr: true}, "no running pod", 0, 0},
		// The customer is deleted also when the run is cancelled while the
		// upload is under way.
		{"the run is interrupted during the import", &billWorld{interrupt: true}, "context canceled", 1, 1},
	} {
		if c.w.scopes == "" {
			c.w.scopes = `"sovereign"`
		}
		got, steps := c.w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if c.w.deleted != c.deletes || c.w.imports != c.imports {
			t.Errorf("%s: %d deletes and %d imports; want %d and %d", c.name, c.w.deleted, c.w.imports, c.deletes, c.imports)
		}
		if len(c.w.badUploads) > 0 {
			t.Errorf("%s: the uploads were not the bill file as the field file: %v", c.name, c.w.badUploads)
		}
		if c.w.interrupt && c.w.customer != "" {
			t.Errorf("%s: the customer %s is still there after the interrupted run", c.name, c.w.customer)
		}
		if c.deletes > 0 && !slices.ContainsFunc(steps, func(s *Step) bool { return s.ID == billFileID+".5" }) {
			t.Errorf("%s: no step %s.5 records the delete", c.name, billFileID)
		}
		if forwarded := c.w.admins == "" && !c.w.kubeErr && !c.w.forwardErr; forwarded && c.w.ended != 1 {
			t.Errorf("%s: the port forward was ended %d times; want once", c.name, c.w.ended)
		}
		if c.imports > 0 && c.want == "" && c.w.usageQuery != "from=2026-11-01T00%3A00%3A00Z&group_by=resource&to=2026-11-02T00%3A00%3A00Z" {
			t.Errorf("%s: the usage was read with %q; want the bill's day by resource", c.name, c.w.usageQuery)
		}
	}
}

// TestBillFileSameQuantity holds the comparison of quantities to their value:
// the engine answers 24.000000 for the 24 of the file, and a quantity that is
// no number is never equal.
func TestBillFileSameQuantity(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"24.000000", "24", true},
		{"1250000.125000", "1250000.125", true},
		{"24", "24.5", false},
		{"x", "x", false},
		{"", "24", false},
		{"24", "", false},
	} {
		if got := sameQuantity(c.a, c.b); got != c.want {
			t.Errorf("sameQuantity(%q, %q) = %t; want %t", c.a, c.b, got, c.want)
		}
	}
}

// TestBillFileCheckNeedsARegion holds that a run without a region is an error,
// never a pass.
func TestBillFileCheckNeedsARegion(t *testing.T) {
	err := billFileCheck{}.Run(context.Background(), &CheckContext{}, nil)
	if err == nil || err.Error() != "the run has no region" {
		t.Fatalf("Run without a region answered %v; want the error the run has no region", err)
	}
}

// TestBillFileIsTheChargebackFixture holds the embedded bill file equal to the
// FOCUS 1.0 bill file the chargeback importer is tested with, so the check
// asserts what the importer's tests prove.
func TestBillFileIsTheChargebackFixture(t *testing.T) {
	want, err := os.ReadFile("../../../../../products/chargeback/internal/collector/focusfile/testdata/focus-1.0.csv")
	if err != nil {
		t.Fatalf("the chargeback FOCUS 1.0 bill file cannot be read: %v", err)
	}
	if !bytes.Equal(billFile, want) {
		t.Fatalf("testdata/focus-1.0.csv (%d bytes) is not a copy of the chargeback FOCUS 1.0 bill file (%d bytes)", len(billFile), len(want))
	}
}

// TestBillFileLedgerIsTheFile holds the expected answer and ledger to the bill
// file read by the FOCUS rules: only Usage rows are read, a row without a
// consumed quantity is skipped, the SKU is focus.<SkuId> and a row without a
// resource is the resource sku:<SkuId>.
func TestBillFileLedgerIsTheFile(t *testing.T) {
	recs, err := csv.NewReader(bytes.NewReader(billFile)).ReadAll()
	if err != nil || len(recs) < 2 {
		t.Fatalf("the bill file cannot be read as CSV: %v", err)
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	got := map[string]billLine{}
	read, skipped := 0, 0
	for _, r := range recs[1:] {
		if r[col["ChargeCategory"]] != "Usage" {
			continue
		}
		read++
		if r[col["ConsumedQuantity"]] == "" {
			skipped++
			continue
		}
		res := r[col["ResourceId"]]
		if res == "" {
			res = "sku:" + r[col["SkuId"]]
		}
		got[res+"|focus."+r[col["SkuId"]]] = billLine{r[col["ConsumedUnit"]], r[col["ConsumedQuantity"]]}
	}
	if !maps.Equal(got, billFileLedger) {
		t.Errorf("the bill file holds the ledger %v; the check expects %v", got, billFileLedger)
	}
	want := billFileAnswer("s1")
	if read != want.Rows || len(got) != want.Written || skipped != want.Skipped || want.SkippedReasons["no-quantity"] != skipped {
		t.Errorf("the bill file has %d usage rows, %d written and %d without a quantity; the check expects %+v", read, len(got), skipped, want)
	}
}
