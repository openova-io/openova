package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const usageImportPath = "/api/v1/sources/%s/usage/import"

// billHeader is the header of a short FOCUS file: the required columns and
// the two that name a row's resource and its charge class.
const billHeader = "ResourceId,ChargeClass,ChargePeriodStart,ChargePeriodEnd,SkuId,ConsumedQuantity,ConsumedUnit,ServiceCategory\n"

// postUsage sends one import to the route as c and answers the recorder; it
// calls no t method, so a goroutine may run it.
func postUsage(h http.Handler, c *client, sourceID, ct string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", fmt.Sprintf(usageImportPath, sourceID), body)
	req.Header.Set("Content-Type", ct)
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ledgerSum is the number of usage rows of a source and their total quantity.
func ledgerSum(t *testing.T, st *store.Store, sourceID string) (int, string) {
	t.Helper()
	var n int
	var sum string
	if err := st.DB().QueryRowContext(context.Background(), `SELECT count(*), coalesce(sum(quantity), 0)::numeric(20,6)::text
		FROM usage_records WHERE source_id = $1`, sourceID).Scan(&n, &sum); err != nil {
		t.Fatalf("summing the ledger of source %s: %v", sourceID, err)
	}
	return n, sum
}

// readBillFixture reads one of the file kind's FOCUS fixtures.
func readBillFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS("../collector/focusfile/testdata"), name)
	if err != nil {
		t.Fatalf("reading the bill file fixture %s: %v", name, err)
	}
	return string(b)
}

// ledgerOf is every usage row of a source as one comparable line each,
// sorted in Go so the order does not depend on the database's collation.
// collected_at is left out: a re-import refreshes it by design.
func ledgerOf(t *testing.T, st *store.Store, sourceID string) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(context.Background(), `SELECT coalesce(customer_id::text, ''), resource_id,
		coalesce(resource_kind, ''), sku, coalesce(unit, ''), quantity::text, window_start, window_end,
		coalesce(region, ''), coalesce(raw_ref, ''), coalesce(labels::text, ''), charge_class, billing_period
		FROM usage_records WHERE source_id = $1`, sourceID)
	if err != nil {
		t.Fatalf("reading the ledger of source %s: %v", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var cust, res, kind, sku, unit, qty, region, ref, labels, class, period string
		var start, end time.Time
		if err := rows.Scan(&cust, &res, &kind, &sku, &unit, &qty, &start, &end, &region, &ref, &labels, &class, &period); err != nil {
			t.Fatalf("reading a ledger row of source %s: %v", sourceID, err)
		}
		out = append(out, strings.Join([]string{cust, res, kind, sku, unit, qty,
			start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), region, ref, labels, class, period}, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the ledger of source %s: %v", sourceID, err)
	}
	sort.Strings(out)
	return out
}

// importAudits is the actor and the details of every source.usage_import
// entry of a customer's audit.
func importAudits(t *testing.T, st *store.Store, customerID string) []map[string]any {
	t.Helper()
	entries, err := st.ListAudit(context.Background(), store.OperatorScope, customerID, 200)
	if err != nil {
		t.Fatalf("reading the audit of customer %s: %v", customerID, err)
	}
	out := []map[string]any{}
	for _, e := range entries {
		if e.Action != "source.usage_import" {
			continue
		}
		d := map[string]any{}
		if err := json.Unmarshal(e.Details, &d); err != nil {
			t.Fatalf("reading the details of audit entry %d: %v", e.ID, err)
		}
		d["actor"] = e.Actor
		out = append(out, d)
	}
	return out
}

// multipartParts builds a multipart body of (field, file name, content)
// parts; an empty file name makes a plain field. closed=false leaves the
// closing boundary off, as an upload cut short does.
func multipartParts(closed bool, parts ...[3]string) (string, io.Reader) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		var w io.Writer
		if p[1] == "" {
			w, _ = mw.CreateFormField(p[0])
		} else {
			w, _ = mw.CreateFormFile(p[0], p[1])
		}
		_, _ = io.WriteString(w, p[2])
	}
	if closed {
		_ = mw.Close()
	}
	return mw.FormDataContentType(), &buf
}

func TestIntegrationUsageImportOfABillFile(t *testing.T) {
	h, st, mail, _, _ := setupAPI(t)
	useUsageStore(st)
	t.Cleanup(func() { useUsageStore(nil) })
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	cust := op.mustJSON("POST", "/api/v1/customers", map[string]any{"slug": "bills", "name": "Bills", "admin_email": "owner@bills.example"}, 201)["id"].(string)
	src := op.mustJSON("POST", "/api/v1/customers/"+cust+"/sources", map[string]any{"kind": store.SourceKindFile}, 201)["id"].(string)
	path := fmt.Sprintf(usageImportPath, src)

	importOnce := func() map[string]any {
		t.Helper()
		ct, body := multipartCSV(t, readBillFixture(t, "focus-1.0.csv"))
		rec, out := op.do("POST", path, ct, body)
		if rec.Code != 200 {
			t.Fatalf("importing the FOCUS 1.0 bill file = %d %s; want 200", rec.Code, rec.Body.String())
		}
		return out
	}

	first := importOnce()
	wantResult := map[string]any{
		"source_id": src, "file": "import.csv", "rows": 11.0, "written": 10.0, "skipped": 1.0,
		"skipped_reasons": map[string]any{"no-quantity": 1.0},
	}
	if !reflect.DeepEqual(first, wantResult) {
		t.Fatalf("the import answered %v; want %v", first, wantResult)
	}

	// The ten usage rows, each under focus.<SkuId>, with the period, the
	// region and the file row it came from; the Purchase row and the row
	// without a quantity are not in the ledger, and no label is written.
	day := "|2026-11-01T00:00:00Z|2026-11-02T00:00:00Z|"
	row := func(res, kind, sku, unit, qty, region string, line int) string {
		return cust + "|" + res + "|" + kind + "|focus." + sku + "|" + unit + "|" + qty + day + region + "|import.csv:" + fmt.Sprint(line) + "|{}|charge|"
	}
	want := []string{
		row("vm-web-01", "Virtual Machine", "vm.s6.large", "Hours", "24.000000", "me-east-1", 2),
		row("vm-web-02", "Virtual Machine", "vm.s6.xlarge", "Hours", "24.000000", "me-east-1", 3),
		row("disk-data-01", "Disk", "evs.ssd", "GB-Hours", "2400.000000", "me-east-1", 4),
		row("bucket-logs", "Bucket", "obs.standard", "GB-Hours", "1234.500000", "me-east-1", 5),
		row("db-orders", "Database Instance", "rds.pg.2c8g", "Hours", "24.000000", "me-east-1", 6),
		row("eip-01", "Elastic IP", "eip.traffic", "GB", "12.750000", "me-east-1", 8),
		row("lb-front", "Networking", "elb.lcu", "LCU-Hours", "48.000000", "me-east-1", 9),
		row("sku:dns.queries", "Networking", "dns.queries", "Requests", "1000000.000000", "me-east-1", 10),
		row("kms-key-01", "Key", "kms.requests", "Requests", "5320.000000", "", 11),
		row("ai-endpoint-01", "Model Endpoint", "ai.tokens.input", "Tokens", "1250000.125000", "me-east-1", 12),
	}
	sort.Strings(want)
	ledger := ledgerOf(t, st, src)
	if !reflect.DeepEqual(ledger, want) {
		t.Fatalf("the ledger after the import:\n%s\nwant:\n%s", strings.Join(ledger, "\n"), strings.Join(want, "\n"))
	}
	wantAudit := map[string]any{"actor": opEmail, "source_id": src, "file": "import.csv", "rows": 11.0, "written": 10.0, "skipped": 1.0}
	if got := importAudits(t, st, cust); !reflect.DeepEqual(got, []map[string]any{wantAudit}) {
		t.Fatalf("the customer's audit after one import holds %v; want one entry %v", got, wantAudit)
	}

	// The same file again writes the same keys with the same values.
	if again := importOnce(); !reflect.DeepEqual(again, wantResult) {
		t.Fatalf("the re-import answered %v; want %v", again, wantResult)
	}
	if again := ledgerOf(t, st, src); !reflect.DeepEqual(again, ledger) {
		t.Fatalf("the re-import changed the ledger:\n%s\nwas:\n%s", strings.Join(again, "\n"), strings.Join(ledger, "\n"))
	}
	if got := importAudits(t, st, cust); len(got) != 2 {
		t.Fatalf("the customer's audit after two imports holds %d source.usage_import entries; want 2", len(got))
	}

	// A FOCUS 1.2 file reads into a second file source of the customer. A
	// field before the file is passed over, and a blank file name is
	// recorded as the field's name.
	src12 := op.mustJSON("POST", "/api/v1/customers/"+cust+"/sources", map[string]any{"kind": store.SourceKindFile, "project_id": "bills-1-2"}, 201)["id"].(string)
	ct, body := multipartParts(true, [3]string{"note", "", "November"}, [3]string{"file", "  ", readBillFixture(t, "focus-1.2.csv")})
	rec, out := op.do("POST", fmt.Sprintf(usageImportPath, src12), ct, body)
	if rec.Code != 200 || out["file"] != "file" || out["rows"] != 11.0 || out["written"] != 10.0 || out["skipped"] != 1.0 {
		t.Fatalf("importing the FOCUS 1.2 bill file = %d %s; want 200 with file \"file\", 11 rows, 10 written, 1 skipped", rec.Code, rec.Body.String())
	}
	if n, err := st.UsageCount(context.Background(), src12); err != nil || n != 10 {
		t.Fatalf("the FOCUS 1.2 source holds %d usage rows (%v); want 10", n, err)
	}
	var ref string
	if err := st.DB().QueryRowContext(context.Background(), `SELECT raw_ref FROM usage_records WHERE source_id = $1 AND resource_id = 'vm-api-01'`, src12).Scan(&ref); err != nil || ref != "file:2" {
		t.Fatalf("the FOCUS 1.2 row of vm-api-01 refers to %q (%v); want file:2", ref, err)
	}
	if n, err := st.UsageCount(context.Background(), src); err != nil || n != 10 {
		t.Fatalf("the FOCUS 1.0 source holds %d usage rows after the 1.2 import (%v); want 10", n, err)
	}
}

// Every refused import leaves the ledger and the audit as they were.
func TestIntegrationUsageImportRefusals(t *testing.T) {
	h, st, mail, _, _ := setupAPI(t)
	useUsageStore(st)
	t.Cleanup(func() { useUsageStore(nil) })
	ctx := context.Background()
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	cust := op.mustJSON("POST", "/api/v1/customers", map[string]any{"slug": "refused", "name": "Refused", "admin_email": "owner@refused.example"}, 201)["id"].(string)
	src := op.mustJSON("POST", "/api/v1/customers/"+cust+"/sources", map[string]any{"kind": store.SourceKindFile}, 201)["id"].(string)
	cloud, _, err := st.UpsertSource(ctx, cust, store.SourceKindHuaweiProject, "me-east-1", "ok-project")
	if err != nil {
		t.Fatalf("creating the huawei-project source: %v", err)
	}
	unserved, _, err := st.UpsertSource(ctx, cust, "acme-unserved", "", "")
	if err != nil {
		t.Fatalf("creating the source of a kind no collector serves: %v", err)
	}
	fixture := readBillFixture(t, "focus-1.0.csv")

	form := multipartParts
	// A file past the cap: one usage row repeated, so every row sums under
	// the same key and only the size can refuse it.
	lines := strings.SplitN(fixture, "\n", 3)
	var big strings.Builder
	big.WriteString(lines[0] + "\n")
	for big.Len() <= maxUsageFileBytes {
		big.WriteString(lines[1] + "\n")
	}
	noCategory := "ChargePeriodStart,ChargePeriodEnd,SkuId,ConsumedQuantity,ConsumedUnit\n2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.s6.large,24,Hours\n"
	// A good row, then a charge with a negative quantity: the whole file is
	// refused, the good row too.
	negative := billHeader + "vm-1,,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,4,Hours,Compute\n" +
		"vm-2,,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,-1,Hours,Compute\n"
	// A charge, then a correction that names no bill to book it under.
	unbilled := billHeader + "vm-1,,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,4,Hours,Compute\n" +
		"vm-1,Correction,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,-1,Hours,Compute\n"
	off, _, err := st.UpsertSource(ctx, cust, store.SourceKindFile, "", "off")
	if err != nil {
		t.Fatalf("creating the file source to disable: %v", err)
	}
	if _, err := st.SetSourceDisabled(ctx, off.ID, true); err != nil {
		t.Fatalf("disabling the file source: %v", err)
	}

	for _, tc := range []struct {
		name   string
		source string
		body   func() (string, io.Reader)
		anon   bool
		want   int
		text   string
	}{
		{"a huawei-project source", cloud.ID, func() (string, io.Reader) { return multipartCSV(t, fixture) }, false, 400, "a source of kind huawei-project takes no bill file"},
		{"a kind no collector serves", unserved.ID, func() (string, io.Reader) { return multipartCSV(t, fixture) }, false, 400, "a source of kind acme-unserved takes no bill file"},
		{"a JSON body", src, func() (string, io.Reader) { return "application/json", strings.NewReader(`{"file":"x"}`) }, false, 400, "send the bill file as the multipart field file"},
		{"no file field", src, func() (string, io.Reader) { return form(true, [3]string{"note", "", "hello"}) }, false, 400, `multipart field "file" is required`},
		{"an empty file", src, func() (string, io.Reader) { return form(true, [3]string{"file", "empty.csv", ""}) }, false, 400, "the bill file empty.csv is empty"},
		{"a file without ServiceCategory", src, func() (string, io.Reader) { return form(true, [3]string{"file", "cut.csv", noCategory}) }, false, 400, "has no column ServiceCategory"},
		{"a file that is not CSV", src, func() (string, io.Reader) {
			return form(true, [3]string{"file", "bad.csv", lines[0] + "\n\"unterminated"})
		}, false, 400, "cannot be read as CSV"},
		{"a file past the cap", src, func() (string, io.Reader) { return form(true, [3]string{"file", "big.csv", big.String()}) }, false, 413, "larger than the cap of 32 MiB"},
		{"a field past the cap before the file", src, func() (string, io.Reader) {
			return form(true, [3]string{"note", "", big.String()}, [3]string{"file", "import.csv", fixture})
		}, false, 413, "larger than the cap of 32 MiB"},
		{"a part header that is not a header", src, func() (string, io.Reader) {
			return "multipart/form-data; boundary=x", strings.NewReader("--x\r\nno colon here\r\n\r\nNovember\r\n--x--\r\n")
		}, false, 400, "the multipart upload cannot be read"},
		{"an upload cut before the file ends", src, func() (string, io.Reader) { return form(false, [3]string{"file", "import.csv", fixture}) }, false, 400, "the upload ended before the bill file did"},
		{"a negative quantity on a charge", src, func() (string, io.Reader) { return form(true, [3]string{"file", "neg.csv", negative}) }, false, 400, "row 3 of the bill file neg.csv has the negative ConsumedQuantity -1"},
		{"a correction without a billing period", src, func() (string, io.Reader) { return form(true, [3]string{"file", "corr.csv", unbilled}) }, false, 400, `row 3 of the bill file corr.csv is a Correction without a BillingPeriodStart date ("")`},
		{"a disabled source", off.ID, func() (string, io.Reader) { return multipartCSV(t, fixture) }, false, 409, "the source is disabled; enable it before importing a bill file into it"},
		{"a source that does not exist", "33333333-3333-3333-3333-333333333333", func() (string, io.Reader) { return multipartCSV(t, fixture) }, false, 404, "not found"},
		{"no session", src, func() (string, io.Reader) { return multipartCSV(t, fixture) }, true, 401, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := op
			if tc.anon {
				c = &client{t: t, h: h}
			}
			ct, body := tc.body()
			rec := postUsage(h, c, tc.source, ct, body)
			// Exactly one answer: a second write after the refusal would
			// append a second object and the body would not decode.
			var answer struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
				t.Fatalf("%s answered %d with a body that is not one JSON object (%v): %s", tc.name, rec.Code, err, rec.Body.String())
			}
			if rec.Code != tc.want || !strings.Contains(answer.Error, tc.text) {
				t.Fatalf("%s = %d %s; want %d naming %q", tc.name, rec.Code, rec.Body.String(), tc.want, tc.text)
			}
			for _, id := range []string{src, cloud.ID, unserved.ID, off.ID} {
				if n, err := st.UsageCount(ctx, id); err != nil || n != 0 {
					t.Fatalf("after %s source %s holds %d usage rows (%v); want 0", tc.name, id, n, err)
				}
			}
			if n := len(importAudits(t, st, cust)); n != 0 {
				t.Fatalf("after %s the audit holds %d source.usage_import entries; want 0", tc.name, n)
			}
		})
	}
}

// fileSource signs the operator in and makes one customer with one file
// source.
func fileSource(t *testing.T, slug string) (http.Handler, *store.Store, *client, string, string) {
	t.Helper()
	h, st, mail, _, _ := setupAPI(t)
	useUsageStore(st)
	t.Cleanup(func() { useUsageStore(nil) })
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	cust := op.mustJSON("POST", "/api/v1/customers", map[string]any{"slug": slug, "name": slug, "admin_email": "owner@" + slug + ".example"}, 201)["id"].(string)
	src := op.mustJSON("POST", "/api/v1/customers/"+cust+"/sources", map[string]any{"kind": store.SourceKindFile}, 201)["id"].(string)
	return h, st, op, cust, src
}

// billPeriodHeader is billHeader behind the two columns that name the bill a
// row arrives in.
const billPeriodHeader = "BillingPeriodStart,BillingPeriodEnd," + billHeader

// A correction never replaces the charge it corrects: it is a ledger row of
// its own and the two add up; the same file again books each once.
func TestIntegrationUsageImportOfACorrection(t *testing.T) {
	h, st, op, _, src := fileSource(t, "corrected")
	nov := "2026-11-01T00:00:00Z,2026-12-01T00:00:00Z,"
	day := ",2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,"
	file := billPeriodHeader + nov + "vm-1," + day + "10,Hours,Compute\n" + nov + "vm-1,Correction" + day + "-2,Hours,Compute\n"
	var first []string
	for i := range 2 {
		ct, body := multipartParts(true, [3]string{"file", "corrected.csv", file})
		if rec := postUsage(h, op, src, ct, body); rec.Code != 200 {
			t.Fatalf("import %d of a charge and its correction = %d %s; want 200", i+1, rec.Code, rec.Body.String())
		}
		ledger := ledgerOf(t, st, src)
		if n, sum := ledgerSum(t, st, src); n != 2 || sum != "8.000000" || len(ledger) != 2 ||
			!strings.Contains(ledger[0], "|vm-1|") || !strings.Contains(ledger[0], "|-2.000000|") || !strings.HasSuffix(ledger[0], "|correction|2026-11-01T00:00:00Z") ||
			!strings.Contains(ledger[1], "|vm-1|") || !strings.Contains(ledger[1], "|10.000000|") || !strings.HasSuffix(ledger[1], "|charge|") {
			t.Fatalf("after import %d the ledger holds %d rows summing to %s:\n%s\nwant vm-1 at 10 as a charge and vm-1 at -2 as a correction of the bill of 2026-11-01, summing to 8", i+1, n, sum, strings.Join(ledger, "\n"))
		}
		if i == 0 {
			first = ledger
		} else if !reflect.DeepEqual(ledger, first) {
			t.Fatalf("the re-import changed the ledger:\n%s\nwas:\n%s", strings.Join(ledger, "\n"), strings.Join(first, "\n"))
		}
	}
}

// Bills imported in turn, each a month's file of one source: a correction is
// a line of its own per bill, so corrections in two bills add; a charge in
// each of two billing periods is two lines; a charge billed in a later bill
// than its period is a line of its own; and importing any bill again changes
// nothing.
func TestIntegrationUsageImportOfBillsInTurn(t *testing.T) {
	h, st, op, cust, _ := fileSource(t, "in-turn")
	nov := "2026-11-01T00:00:00Z,2026-12-01T00:00:00Z,"
	dec := "2026-12-01T00:00:00Z,2027-01-01T00:00:00Z,"
	jan := "2027-01-01T00:00:00Z,2027-02-01T00:00:00Z,"
	nov1 := "2026-11-01T00:00:00Z,2026-11-02T00:00:00Z"
	dec1 := "2026-12-01T00:00:00Z,2026-12-02T00:00:00Z"
	// row is one day of vm-1 in the bill whose period is bill: a charge when
	// class is empty, else a correction.
	row := func(bill, class, day, qty string) string {
		return bill + "vm-1," + class + "," + day + ",vm.a," + qty + ",Hours,Compute\n"
	}
	type step struct {
		name, file string
		rows       int
		sum        string
	}
	for _, tc := range []struct {
		name  string
		steps []step
		lines []string // resource, quantity, charge day, class and billing period of each line
	}{
		{"corrections of one charge in two bills add", []step{
			{"nov.csv", row(nov, "", nov1, "10"), 1, "10.000000"},
			{"dec.csv", row(dec, "Correction", nov1, "-2"), 2, "8.000000"},
			{"dec.csv", row(dec, "Correction", nov1, "-2"), 2, "8.000000"},
			{"jan.csv", row(jan, "Correction", nov1, "-1"), 3, "7.000000"},
			{"nov.csv", row(nov, "", nov1, "10"), 3, "7.000000"},
			{"dec.csv", row(dec, "Correction", nov1, "-2"), 3, "7.000000"},
			{"jan.csv", row(jan, "Correction", nov1, "-1"), 3, "7.000000"},
		}, []string{"vm-1 -2.000000 2026-11-01 correction 2026-12-01T00:00:00Z", "vm-1 -1.000000 2026-11-01 correction 2027-01-01T00:00:00Z", "vm-1 10.000000 2026-11-01 charge "}},
		{"two corrections of one charge in one bill are one line of their sum", []step{
			{"nov.csv", row(nov, "", nov1, "10"), 1, "10.000000"},
			{"dec.csv", row(dec, "Correction", nov1, "-2") + row(dec, "Correction", nov1, "0.5"), 2, "8.500000"},
			{"dec.csv", row(dec, "Correction", nov1, "-2") + row(dec, "Correction", nov1, "0.5"), 2, "8.500000"},
		}, []string{"vm-1 -1.500000 2026-11-01 correction 2026-12-01T00:00:00Z", "vm-1 10.000000 2026-11-01 charge "}},
		{"a charge in each of two billing periods is two lines", []step{
			{"nov.csv", row(nov, "", nov1, "10"), 1, "10.000000"},
			{"dec.csv", row(dec, "", dec1, "10"), 2, "20.000000"},
			{"nov.csv", row(nov, "", nov1, "10"), 2, "20.000000"},
			{"dec.csv", row(dec, "", dec1, "10"), 2, "20.000000"},
		}, []string{"vm-1 10.000000 2026-11-01 charge ", "vm-1 10.000000 2026-12-01 charge "}},
		{"a charge billed after its period is a line of its own", []step{
			{"nov.csv", row(nov, "", nov1, "10"), 1, "10.000000"},
			{"dec.csv", row(dec, "", nov1, "4"), 2, "14.000000"},
			{"nov.csv", row(nov, "", nov1, "10"), 2, "14.000000"},
			{"dec.csv", row(dec, "", nov1, "4"), 2, "14.000000"},
		}, []string{"vm-1 4.000000 2026-11-01 charge 2026-12-01T00:00:00Z", "vm-1 10.000000 2026-11-01 charge "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := op.mustJSON("POST", "/api/v1/customers/"+cust+"/sources", map[string]any{"kind": store.SourceKindFile, "project_id": tc.name}, 201)["id"].(string)
			seen := map[string]bool{}
			var ledger []string
			for i, s := range tc.steps {
				ct, body := multipartParts(true, [3]string{"file", s.name, billPeriodHeader + s.file})
				if rec := postUsage(h, op, src, ct, body); rec.Code != 200 {
					t.Fatalf("import %d (%s) = %d %s; want 200", i+1, s.name, rec.Code, rec.Body.String())
				}
				before := ledger
				ledger = ledgerOf(t, st, src)
				if n, sum := ledgerSum(t, st, src); n != s.rows || sum != s.sum {
					t.Fatalf("after import %d (%s) the ledger holds %d rows summing to %s:\n%s\nwant %d rows summing to %s", i+1, s.name, n, sum, strings.Join(ledger, "\n"), s.rows, s.sum)
				}
				// A bill imported again changes nothing, whatever bills came
				// in between.
				if seen[s.name] && !reflect.DeepEqual(ledger, before) {
					t.Fatalf("importing %s again changed the ledger:\n%s\nwas:\n%s", s.name, strings.Join(ledger, "\n"), strings.Join(before, "\n"))
				}
				seen[s.name] = true
			}
			got := []string{}
			for _, l := range ledger {
				f := strings.Split(l, "|")
				got = append(got, f[1]+" "+f[5]+" "+f[6][:len("2006-01-02")]+" "+f[11]+" "+f[12])
			}
			sort.Strings(got)
			want := append([]string(nil), tc.lines...)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the ledger holds the lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.lines, "\n"))
			}
		})
	}
}

// An import that finds its source held by another import for longer than
// store.ImportLockWait is refused with 409 and books nothing; once the other
// import ends, the same file goes through.
func TestIntegrationUsageImportWhileTheSourceIsHeld(t *testing.T) {
	h, st, op, cust, src := fileSource(t, "held")
	ctx := context.Background()
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// A running import into src, as the store takes it.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, store.UsageImportLockKey, src); err != nil {
		t.Fatal(err)
	}
	fixture := readBillFixture(t, "focus-1.0.csv")
	ct, body := multipartCSV(t, fixture)
	rec := postUsage(h, op, src, ct, body)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "another bill file is being imported into this source; send this file again when that import has ended") {
		t.Fatalf("an import into a held source = %d %s; want 409 naming the other import", rec.Code, rec.Body.String())
	}
	if n, _ := ledgerSum(t, st, src); n != 0 || len(importAudits(t, st, cust)) != 0 {
		t.Fatalf("the refused import left %d usage rows and %d audit entries; want none", n, len(importAudits(t, st, cust)))
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	ct, body = multipartCSV(t, fixture)
	if rec := postUsage(h, op, src, ct, body); rec.Code != 200 {
		t.Fatalf("the import after the other one ended = %d %s; want 200", rec.Code, rec.Body.String())
	}
}

// Two imports at once into one source, of the same 400 keys in opposite
// row orders, both go through in every round and book each key once.
func TestIntegrationUsageImportTwoImportsAtOnce(t *testing.T) {
	h, st, op, _, src := fileSource(t, "twice")
	const keys, rounds = 400, 20
	bill := func(qty int, backwards bool) string {
		var b strings.Builder
		b.WriteString(billHeader)
		for i := range keys {
			if backwards {
				i = keys - 1 - i
			}
			fmt.Fprintf(&b, "r-%03d,,2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,%d,Hours,Compute\n", i, qty)
		}
		return b.String()
	}
	for round := range rounds {
		qty := round + 1
		var recs [2]*httptest.ResponseRecorder
		var wg sync.WaitGroup
		start := make(chan struct{})
		for k, backwards := range []bool{false, true} {
			ct, body := multipartParts(true, [3]string{"file", "twice.csv", bill(qty, backwards)})
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				recs[k] = postUsage(h, op, src, ct, body)
			}()
		}
		close(start)
		wg.Wait()
		for k, rec := range recs {
			if rec.Code != 200 {
				t.Fatalf("round %d: import %d of two at once = %d %s; want 200", round+1, k+1, rec.Code, rec.Body.String())
			}
		}
		if n, sum := ledgerSum(t, st, src); n != keys || sum != fmt.Sprintf("%d.000000", keys*qty) {
			t.Fatalf("round %d: the ledger holds %d rows summing to %s; want %d rows of %d", round+1, n, sum, keys, qty)
		}
	}
}
