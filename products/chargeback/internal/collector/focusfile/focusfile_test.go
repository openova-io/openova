package focusfile

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// testdata is the directory of the bill file fixtures; a fixture is read by
// its name inside it.
var testdata = os.DirFS("testdata")

// fakeWriter records every call to ImportUsage. It answers the number of
// records it got, or written when that is set, or err.
type fakeWriter struct {
	mu      sync.Mutex
	calls   [][]store.UsageRecord
	sources []string
	err     error
	written *int
}

func (w *fakeWriter) ImportUsage(_ context.Context, sourceID string, recs []store.UsageRecord) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, append([]store.UsageRecord(nil), recs...))
	w.sources = append(w.sources, sourceID)
	if w.err != nil {
		return 0, w.err
	}
	if w.written != nil {
		return *w.written, nil
	}
	return len(recs), nil
}

func (w *fakeWriter) last(t *testing.T) []store.UsageRecord {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.calls) == 0 {
		t.Fatal("the importer never wrote to the store")
	}
	return w.calls[len(w.calls)-1]
}

func (w *fakeWriter) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

var testSource = collector.Source{ID: "src-1", CustomerID: "cus-1", Kind: store.SourceKindFile}

var (
	day0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day1 = day0.AddDate(0, 0, 1)
)

// wantRow is one ledger row a fixture must give, with the class its SKU maps to.
type wantRow struct {
	row                                          int
	resource, kind, skuID, unit, qty, region, cl string
}

func (w wantRow) record(file string) store.UsageRecord {
	return store.UsageRecord{
		CustomerID:   testSource.CustomerID,
		SourceID:     testSource.ID,
		ResourceID:   w.resource,
		ResourceKind: w.kind,
		SKU:          SkuPrefix + w.skuID,
		Quantity:     store.Decimal(w.qty),
		Unit:         w.unit,
		WindowStart:  day0,
		WindowEnd:    day1,
		Region:       w.region,
		RawRef:       file + ":" + strconv.Itoa(w.row),
		ChargeClass:  store.ChargeClassCharge,
		MeterClass:   w.cl,
	}
}

func importString(t *testing.T, p *Plugin, name, body string) (collector.ImportResult, error) {
	t.Helper()
	return p.ImportFile(context.Background(), testSource, name, strings.NewReader(body))
}

// TestImportFixtures imports the hand-written FOCUS 1.0 and 1.2 bill files:
// each has ten usage rows, one row of another charge category and one usage
// row with no quantity.
func TestImportFixtures(t *testing.T) {
	cases := []struct {
		file string
		rows []wantRow
	}{
		{"focus-1.0.csv", []wantRow{
			{2, "vm-web-01", "Virtual Machine", "vm.s6.large", "Hours", "24", "me-east-1", ClassComputeInstance},
			{3, "vm-web-02", "Virtual Machine", "vm.s6.xlarge", "Hours", "24", "me-east-1", ClassComputeInstance},
			{4, "disk-data-01", "Disk", "evs.ssd", "GB-Hours", "2400", "me-east-1", ClassStorageBlock},
			{5, "bucket-logs", "Bucket", "obs.standard", "GB-Hours", "1234.5", "me-east-1", ClassStorageBlock},
			{6, "db-orders", "Database Instance", "rds.pg.2c8g", "Hours", "24", "me-east-1", ClassDatabaseInstance},
			{8, "eip-01", "Elastic IP", "eip.traffic", "GB", "12.75", "me-east-1", ClassNetworkBandwidth},
			{9, "lb-front", "Networking", "elb.lcu", "LCU-Hours", "48", "me-east-1", ClassNetworkBandwidth},
			{10, "sku:dns.queries", "Networking", "dns.queries", "Requests", "1000000", "me-east-1", ClassNetworkBandwidth},
			{11, "kms-key-01", "Key", "kms.requests", "Requests", "5320", "", ClassOther},
			{12, "ai-endpoint-01", "Model Endpoint", "ai.tokens.input", "Tokens", "1250000.125", "me-east-1", ClassOther},
		}},
		{"focus-1.2.csv", []wantRow{
			{2, "vm-api-01", "Virtual Machine", "vm.c7.large", "Hours", "24", "me-east-1", ClassComputeInstance},
			{3, "cce-node-01", "Cluster Node", "cce.node.hours", "Hours", "72", "me-east-1", ClassComputeInstance},
			{4, "disk-api-01", "Disk", "evs.essd", "GB-Hours", "4800", "me-east-1", ClassStorageBlock},
			{5, "bucket-archive", "Bucket", "obs.archive", "GB-Hours", "98765.4321", "me-east-1", ClassStorageObject},
			{7, "db-billing", "Database Instance", "rds.mysql.4c16g", "Hours", "24", "me-east-1", ClassDatabaseInstance},
			{8, "cdn-site", "Distribution", "cdn.traffic", "GB", "310.5", "me-east-1", ClassNetworkBandwidth},
			{9, "sku:vpn.connection", "Networking", "vpn.connection", "Hours", "24", "me-east-1", ClassNetworkBandwidth},
			{11, "waf-site", "Firewall", "waf.requests", "Requests", "2500000", "", ClassOther},
			{12, "ai-endpoint-02", "Model Endpoint", "ai.gen.tokens", "1K Tokens", "42", "me-east-1", ClassOther},
			{13, "log-group-app", "Log Group", "lts.ingest", "GB", "12.5", "me-east-1", ClassOther},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			body, err := fs.ReadFile(testdata, tc.file)
			if err != nil {
				t.Fatalf("the fixture %s cannot be read: %v", tc.file, err)
			}
			w := &fakeWriter{}
			p := &Plugin{Store: w}
			for _, sku := range tc.rows {
				if got := p.ClassOf(SkuPrefix + sku.skuID); got != ClassOther {
					t.Fatalf("before any import ClassOf(%s) = %q, want %q", sku.skuID, got, ClassOther)
				}
			}
			want := make([]store.UsageRecord, 0, len(tc.rows))
			for _, r := range tc.rows {
				want = append(want, r.record(tc.file))
			}
			wantRes := collector.ImportResult{Rows: 11, Written: 10, Skipped: 1, SkippedReasons: map[string]int{ReasonNoQuantity: 1}}

			for pass := 1; pass <= 2; pass++ {
				res, err := importString(t, p, tc.file, string(body))
				if err != nil {
					t.Fatalf("import %d of %s failed: %v", pass, tc.file, err)
				}
				if !reflect.DeepEqual(res, wantRes) {
					t.Errorf("import %d of %s gave %+v, want %+v", pass, tc.file, res, wantRes)
				}
				got := w.last(t)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("import %d of %s wrote\n%+v\nwant\n%+v", pass, tc.file, got, want)
				}
			}
			if n := w.callCount(); n != 2 {
				t.Errorf("two imports called the store %d times, want once each", n)
			}
			for _, r := range tc.rows {
				if got := p.ClassOf(SkuPrefix + r.skuID); got != r.cl {
					t.Errorf("ClassOf(%s) = %q, want %q", SkuPrefix+r.skuID, got, r.cl)
				}
			}
		})
	}
}

// TestFixturesAreWellFormed keeps the hand-written fixtures honest: every row
// has as many fields as the header, which the importer itself does not demand.
func TestFixturesAreWellFormed(t *testing.T) {
	for _, file := range []string{"focus-1.0.csv", "focus-1.2.csv"} {
		body, err := fs.ReadFile(testdata, file)
		if err != nil {
			t.Fatalf("the fixture %s cannot be read: %v", file, err)
		}
		recs, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
		if err != nil {
			t.Errorf("the fixture %s is not a regular CSV file: %v", file, err)
			continue
		}
		if len(recs) != 13 {
			t.Errorf("the fixture %s has %d lines, want a header and 12 rows", file, len(recs))
		}
	}
}

const requiredHeader = "ChargePeriodStart,ChargePeriodEnd,SkuId,ConsumedQuantity,ConsumedUnit,ServiceCategory"

// TestImportRefusesAWholeFile covers the files refused as a whole: the error
// wraps store.ErrInvalid and nothing is written.
func TestImportRefusesAWholeFile(t *testing.T) {
	type tc struct {
		name, body, inErr string
	}
	cases := []tc{
		{"empty file", "", "is empty"},
		{"header not CSV", "\"ChargePeriodStart,ChargePeriodEnd\n", "header of the bill file"},
		{"row not CSV", requiredHeader + "\n2026-11-01,2026-11-02,vm.a,1,Hours,Comp\"ute\n", "row 2 of the bill file"},
		{"third row not CSV", requiredHeader + "\n2026-11-01,2026-11-02,vm.a,1,Hours,Compute\n2026-11-01,\"x\"y,vm.a,1,Hours,Compute\n", "row 3 of the bill file"},
		// Only a correction may be negative: a negative charge refuses the
		// whole file, the good row before it included.
		{"negative charge, no ChargeClass column", requiredHeader + "\n2026-11-01,2026-11-02,vm.a,1,Hours,Compute\n2026-11-01,2026-11-02,vm.b,-1.5,Hours,Compute\n",
			"row 3 of the bill file bill.csv has the negative ConsumedQuantity -1.5"},
		{"negative charge, empty ChargeClass", requiredHeader + ",ChargeClass\n2026-11-01,2026-11-02,vm.a,1,Hours,Compute,\n2026-11-01,2026-11-02,vm.b,-0.25,Hours,Compute,\n",
			"row 3 of the bill file bill.csv has the negative ConsumedQuantity -0.25"},
		{"negative charge, another ChargeClass", requiredHeader + ",ChargeClass\n2026-11-01,2026-11-02,vm.a,-2,Hours,Compute,Regular\n",
			"row 2 of the bill file bill.csv has the negative ConsumedQuantity -2"},
		// A correction is booked under the billing period of its bill: one
		// that does not name a billing period start refuses the whole file,
		// before any rule that would skip the row.
		{"correction, no BillingPeriodStart column", requiredHeader + ",ChargeClass\n2026-11-01,2026-11-02,vm.a,1,Hours,Compute,\n2026-11-01,2026-11-02,vm.a,-1,Hours,Compute,Correction\n",
			`row 3 of the bill file bill.csv is a Correction without a BillingPeriodStart date ("")`},
		{"correction, empty BillingPeriodStart", requiredHeader + ",ChargeClass,BillingPeriodStart\n2026-11-01,2026-11-02,vm.a,-1,Hours,Compute,correction, \n",
			`row 2 of the bill file bill.csv is a Correction without a BillingPeriodStart date ("")`},
		{"correction, BillingPeriodStart not a date", requiredHeader + ",ChargeClass,BillingPeriodStart\n2026-11-01,2026-11-02,vm.a,-1,Hours,Compute,Correction,December\n",
			`row 2 of the bill file bill.csv is a Correction without a BillingPeriodStart date ("December")`},
		{"correction without a bill and without a quantity", requiredHeader + ",ChargeClass\n2026-11-01,2026-11-02,vm.a,,Hours,Compute,Correction\n",
			`row 2 of the bill file bill.csv is a Correction without a BillingPeriodStart date ("")`},
	}
	for _, col := range strings.Split(requiredHeader, ",") {
		var header, row []string
		for _, c := range strings.Split(requiredHeader, ",") {
			if c != col {
				header = append(header, c)
				row = append(row, "1")
			}
		}
		cases = append(cases, tc{"no column " + col, strings.Join(header, ",") + "\n" + strings.Join(row, ",") + "\n", "has no column " + col})
	}
	cases = append(cases, tc{"no column at all", "BilledCost\n1\n", "has no column " + strings.ReplaceAll(requiredHeader, ",", ", ")})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWriter{}
			res, err := importString(t, &Plugin{Store: w}, "bill.csv", c.body)
			if !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("import gave error %v, want one wrapping store.ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), c.inErr) || !strings.Contains(err.Error(), "bill.csv") {
				t.Errorf("error %q does not name the file and say %q", err, c.inErr)
			}
			if w.callCount() != 0 {
				t.Errorf("a refused file reached the store")
			}
			if res.Rows != 0 || res.Written != 0 || res.Skipped != 0 || res.SkippedReasons == nil || len(res.SkippedReasons) != 0 {
				t.Errorf("a refused file gave the result %+v, want an empty one", res)
			}
		})
	}
}

// TestImportReadErrors: a CSV syntax error makes the file invalid, while a
// failure of the reader itself (an upload cut short or over its size cap) is
// passed on as it is and is not store.ErrInvalid. Either way nothing is
// written.
func TestImportReadErrors(t *testing.T) {
	cut := errors.New("the upload was cut")
	cases := []struct {
		name    string
		r       io.Reader
		inErr   string
		invalid bool
	}{
		{"header cut", io.MultiReader(strings.NewReader("ChargePeriodSt"), iotest.ErrReader(cut)), "the header of the bill file r.csv cannot be read", false},
		{"row cut", io.MultiReader(strings.NewReader(requiredHeader+"\n2026-11-01,2026-11-02,vm.a,1,Hours,Compute\n2026-11"), iotest.ErrReader(cut)), "row 3 of the bill file r.csv cannot be read", false},
		{"header syntax", strings.NewReader("\"ChargePeriodStart\n"), "the header of the bill file r.csv cannot be read as CSV", true},
		{"row syntax", strings.NewReader(requiredHeader + "\n2026-11-01,\"2026\"-11-02,vm.a,1,Hours,Compute\n"), "row 2 of the bill file r.csv cannot be read as CSV", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWriter{}
			res, err := (&Plugin{Store: w}).ImportFile(context.Background(), collector.Source{ID: "src-1", CustomerID: "cust-1", Kind: store.SourceKindFile}, "r.csv", c.r)
			if err == nil || !strings.Contains(err.Error(), c.inErr) {
				t.Fatalf("import gave error %v, want one saying %q", err, c.inErr)
			}
			if got := errors.Is(err, store.ErrInvalid); got != c.invalid {
				t.Errorf("errors.Is(%v, store.ErrInvalid) = %v, want %v", err, got, c.invalid)
			}
			var syntax *csv.ParseError
			if c.invalid && !errors.As(err, &syntax) {
				t.Errorf("error %v does not wrap the CSV syntax error", err)
			}
			if !c.invalid && !errors.Is(err, cut) {
				t.Errorf("error %v does not wrap the reader's own error", err)
			}
			if w.callCount() != 0 || res.Rows != 0 || res.Written != 0 || res.Skipped != 0 {
				t.Errorf("a failed read wrote %d times and gave %+v, want nothing", w.callCount(), res)
			}
		})
	}
}

// TestImportWithOnlyRequiredColumns: the optional columns may all be absent;
// the resource, kind, region and class then come from what the row has.
func TestImportWithOnlyRequiredColumns(t *testing.T) {
	body := requiredHeader + "\n" +
		"2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a,3,Hours,Compute\n" +
		"2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,disk.b,10,GB-Hours,Storage\n" +
		"2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,support.c,1,Plan,Support\n"
	w := &fakeWriter{}
	p := &Plugin{Store: w}
	res, err := importString(t, p, "plain.csv", body)
	if err != nil {
		t.Fatalf("a file with only the required columns was refused: %v", err)
	}
	if res.Rows != 3 || res.Written != 3 || res.Skipped != 0 {
		t.Errorf("result %+v, want three rows read and written", res)
	}
	want := []store.UsageRecord{
		wantRow{2, "sku:vm.a", "Compute", "vm.a", "Hours", "3", "", ClassComputeInstance}.record("plain.csv"),
		wantRow{3, "sku:disk.b", "Storage", "disk.b", "GB-Hours", "10", "", ClassStorageBlock}.record("plain.csv"),
		wantRow{4, "sku:support.c", "Support", "support.c", "Plan", "1", "", ClassOther}.record("plain.csv"),
	}
	if got := w.last(t); !reflect.DeepEqual(got, want) {
		t.Errorf("wrote\n%+v\nwant\n%+v", got, want)
	}
	for sku, cl := range map[string]string{"focus.vm.a": ClassComputeInstance, "focus.disk.b": ClassStorageBlock, "focus.support.c": ClassOther} {
		if got := p.ClassOf(sku); got != cl {
			t.Errorf("ClassOf(%s) = %q, want %q", sku, got, cl)
		}
	}
}

// TestImportShortRow: a row with fewer cells than the header reads the
// missing trailing cells as empty, so absent optional values take their
// fallbacks and a missing unit skips the row.
func TestImportShortRow(t *testing.T) {
	body := requiredHeader + ",ResourceId,ResourceType,RegionId\n" +
		"2026-11-01,2026-11-02,vm.a,3,Hours,Compute,vm-1,VM,me-east-1\n" +
		"2026-11-01,2026-11-02,vm.b,4,Hours,Compute\n" +
		"2026-11-01,2026-11-02,vm.c,5,Hours\n" +
		"2026-11-01,2026-11-02,vm.d,6\n"
	w := &fakeWriter{}
	res, err := importString(t, &Plugin{Store: w}, "short.csv", body)
	if err != nil {
		t.Fatalf("a file with short rows was refused: %v", err)
	}
	wantRes := collector.ImportResult{Rows: 4, Written: 3, Skipped: 1, SkippedReasons: map[string]int{ReasonNoUnit: 1}}
	if !reflect.DeepEqual(res, wantRes) {
		t.Errorf("result %+v, want %+v", res, wantRes)
	}
	want := []store.UsageRecord{
		wantRow{2, "vm-1", "VM", "vm.a", "Hours", "3", "me-east-1", ClassComputeInstance}.record("short.csv"),
		wantRow{3, "sku:vm.b", "Compute", "vm.b", "Hours", "4", "", ClassComputeInstance}.record("short.csv"),
		wantRow{4, "sku:vm.c", "", "vm.c", "Hours", "5", "", ClassOther}.record("short.csv"),
	}
	if got := w.last(t); !reflect.DeepEqual(got, want) {
		t.Errorf("wrote\n%+v\nwant\n%+v", got, want)
	}
}

// TestImportHeaderForms: a byte-order mark and blanks around the names are
// not part of them, and the first of two equal names is the one read.
func TestImportHeaderForms(t *testing.T) {
	body := "\ufeff ChargePeriodStart ,ChargePeriodEnd, SkuId,ConsumedQuantity,ConsumedUnit,ServiceCategory,ConsumedQuantity\n" +
		"2026-11-01,2026-11-02,vm.a,3,Hours,Compute,99\n"
	w := &fakeWriter{}
	if _, err := importString(t, &Plugin{Store: w}, "bom.csv", body); err != nil {
		t.Fatalf("a header with a byte-order mark and blanks was refused: %v", err)
	}
	got := w.last(t)
	if len(got) != 1 || got[0].Quantity != "3" {
		t.Errorf("wrote %+v, want one row of quantity 3 from the first ConsumedQuantity column", got)
	}
}

// TestChargeCategoryFilter: with the column present only Usage rows are read.
func TestChargeCategoryFilter(t *testing.T) {
	cases := []struct {
		value string
		read  bool
	}{
		{"Usage", true},
		{"usage", true},
		{"USAGE", true},
		{" Usage ", true},
		{"Purchase", false},
		{"Tax", false},
		{"Credit", false},
		{"Adjustment", false},
		{"", false},
		{"Usages", false},
	}
	for _, c := range cases {
		t.Run("category "+c.value, func(t *testing.T) {
			body := "ChargeCategory," + requiredHeader + "\n" +
				c.value + ",2026-11-01,2026-11-02,vm.a,3,Hours,Compute\n"
			w := &fakeWriter{}
			res, err := importString(t, &Plugin{Store: w}, "cat.csv", body)
			if err != nil {
				t.Fatalf("import failed: %v", err)
			}
			want := collector.ImportResult{SkippedReasons: map[string]int{}}
			if c.read {
				want.Rows, want.Written = 1, 1
			}
			if !reflect.DeepEqual(res, want) {
				t.Errorf("result %+v, want %+v", res, want)
			}
			if got := len(w.last(t)); got != want.Written {
				t.Errorf("wrote %d records, want %d", got, want.Written)
			}
		})
	}
}

// TestRowRules covers each row rule alone and in the combinations whose
// order matters: a skipped row names its reason; an accepted row is written
// with the quantity the ledger holds.
func TestRowRules(t *testing.T) {
	base := map[string]string{
		colPeriodStart: "2026-11-01T00:00:00Z", colPeriodEnd: "2026-11-02T00:00:00Z",
		colSkuID: "vm.a", colQuantity: "3", colUnit: "Hours", colServiceCategory: "Compute",
	}
	header := requiredHeader + "," + colBillingPeriodStart + "," + colBillingPeriodEnd
	cols := strings.Split(header, ",")
	cases := []struct {
		name    string
		set     map[string]string
		reason  string // the skip reason, or "" for a written row
		wantQty string
	}{
		{"accepted", nil, "", "3"},
		{"zero quantity", map[string]string{colQuantity: "0"}, "", "0"},
		{"negative zero quantity", map[string]string{colQuantity: "-0"}, "", "0"},
		{"exponent quantity", map[string]string{colQuantity: "1.5E2"}, "", "150"},
		{"quantity with blanks", map[string]string{colQuantity: " 7 "}, "", "7"},
		{"largest quantity", map[string]string{colQuantity: "99999999999999.999999"}, "", "99999999999999.999999"},
		{"date-only period", map[string]string{colPeriodStart: "2026-11-01", colPeriodEnd: "2026-11-02"}, "", "3"},
		{"empty quantity", map[string]string{colQuantity: ""}, ReasonNoQuantity, ""},
		{"blank quantity", map[string]string{colQuantity: "  "}, ReasonNoQuantity, ""},
		{"word quantity", map[string]string{colQuantity: "three"}, ReasonBadQuantity, ""},
		{"hex quantity", map[string]string{colQuantity: "0x10"}, ReasonBadQuantity, ""},
		{"NaN quantity", map[string]string{colQuantity: "NaN"}, ReasonBadQuantity, ""},
		{"comma quantity", map[string]string{colQuantity: `"1,5"`}, ReasonBadQuantity, ""},
		{"huge exponent", map[string]string{colQuantity: "1e999"}, ReasonBadQuantity, ""},
		{"quantity past the ledger", map[string]string{colQuantity: "100000000000000"}, ReasonBadQuantity, ""},
		{"negative past the ledger", map[string]string{colQuantity: "-1e14"}, ReasonBadQuantity, ""},
		{"empty unit", map[string]string{colUnit: ""}, ReasonNoUnit, ""},
		{"empty sku", map[string]string{colSkuID: ""}, ReasonNoSKU, ""},
		{"empty start", map[string]string{colPeriodStart: ""}, ReasonBadPeriod, ""},
		{"start not a date", map[string]string{colPeriodStart: "yesterday"}, ReasonBadPeriod, ""},
		{"empty end", map[string]string{colPeriodEnd: ""}, ReasonBadPeriod, ""},
		{"end not a date", map[string]string{colPeriodEnd: "11/02/2026"}, ReasonBadPeriod, ""},
		{"end equals start", map[string]string{colPeriodEnd: "2026-11-01T00:00:00Z"}, ReasonBadPeriod, ""},
		{"end before start", map[string]string{colPeriodEnd: "2026-10-31T00:00:00Z"}, ReasonBadPeriod, ""},
		{"billing period", map[string]string{colBillingPeriodStart: "2026-11-01", colBillingPeriodEnd: "2026-12-01"}, "", "3"},
		{"billing period start not a date", map[string]string{colBillingPeriodStart: "November"}, ReasonBadPeriod, ""},
		{"billing period end not a date", map[string]string{colBillingPeriodStart: "2026-11-01", colBillingPeriodEnd: "soon"}, ReasonBadPeriod, ""},
		{"billing period end equals start", map[string]string{colBillingPeriodStart: "2026-11-01", colBillingPeriodEnd: "2026-11-01"}, ReasonBadPeriod, ""},
		{"billing period end before start", map[string]string{colBillingPeriodStart: "2026-11-01", colBillingPeriodEnd: "2026-10-01"}, ReasonBadPeriod, ""},
		{"billing period end without a start", map[string]string{colBillingPeriodEnd: "soon"}, "", "3"},
		{"no quantity before no unit", map[string]string{colQuantity: "", colUnit: ""}, ReasonNoQuantity, ""},
		{"bad quantity before no unit", map[string]string{colQuantity: "x", colUnit: ""}, ReasonBadQuantity, ""},
		{"no unit before no sku", map[string]string{colUnit: "", colSkuID: ""}, ReasonNoUnit, ""},
		{"no sku before bad period", map[string]string{colSkuID: "", colPeriodStart: ""}, ReasonNoSKU, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vals := make([]string, len(cols))
			for i, col := range cols {
				vals[i] = base[col]
				if v, ok := c.set[col]; ok {
					vals[i] = v
				}
			}
			w := &fakeWriter{}
			res, err := importString(t, &Plugin{Store: w}, "rule.csv", header+"\n"+strings.Join(vals, ",")+"\n")
			if err != nil {
				t.Fatalf("import failed: %v", err)
			}
			want := collector.ImportResult{Rows: 1, SkippedReasons: map[string]int{}}
			if c.reason != "" {
				want.Skipped = 1
				want.SkippedReasons[c.reason] = 1
			} else {
				want.Written = 1
			}
			if !reflect.DeepEqual(res, want) {
				t.Errorf("result %+v, want %+v", res, want)
			}
			got := w.last(t)
			if c.reason != "" {
				if len(got) != 0 {
					t.Errorf("a skipped row was written: %+v", got)
				}
				return
			}
			if len(got) != 1 || string(got[0].Quantity) != c.wantQty {
				t.Errorf("wrote %+v, want one row of quantity %s", got, c.wantQty)
			}
		})
	}
}

// TestRowsOfOneKey: rows of a file that share resource, SKU and period start
// are one ledger row holding their exact sum, with the first row's values.
func TestRowsOfOneKey(t *testing.T) {
	header := "ResourceId,RegionId,ResourceType," + requiredHeader + "\n"
	row := func(resource, region, start, sku, qty, unit string) string {
		return resource + "," + region + ",VM," + start + ",2026-11-02T00:00:00Z," + sku + "," + qty + "," + unit + ",Compute\n"
	}
	const s0, s1 = "2026-11-01T00:00:00Z", "2026-11-01T12:00:00Z"
	cases := []struct {
		name    string
		rows    string
		wantRes collector.ImportResult
		want    []string // resource:sku:quantity:region:raw_ref
	}{
		{"exact sum", row("r1", "a", s0, "vm.a", "0.1", "Hours") + row("r1", "b", s0, "vm.a", "0.2", "Hours"),
			collector.ImportResult{Rows: 2, Written: 1, SkippedReasons: map[string]int{}},
			[]string{"r1:focus.vm.a:0.3:a:k.csv:2"}},
		{"sum of three", row("r1", "a", s0, "vm.a", "1", "Hours") + row("r1", "a", s0, "vm.a", "2.5", "Hours") + row("r1", "a", s0, "vm.a", "0.5", "Hours"),
			collector.ImportResult{Rows: 3, Written: 1, SkippedReasons: map[string]int{}},
			[]string{"r1:focus.vm.a:4:a:k.csv:2"}},
		{"other unit", row("r1", "a", s0, "vm.a", "1", "Hours") + row("r1", "a", s0, "vm.a", "60", "Minutes"),
			collector.ImportResult{Rows: 2, Written: 1, Skipped: 1, SkippedReasons: map[string]int{ReasonUnitConflict: 1}},
			[]string{"r1:focus.vm.a:1:a:k.csv:2"}},
		{"sum past the ledger", row("r1", "a", s0, "vm.a", "99999999999999", "Hours") + row("r1", "a", s0, "vm.a", "1", "Hours"),
			collector.ImportResult{Rows: 2, Written: 1, Skipped: 1, SkippedReasons: map[string]int{ReasonBadQuantity: 1}},
			[]string{"r1:focus.vm.a:99999999999999:a:k.csv:2"}},
		{"other start", row("r1", "a", s0, "vm.a", "1", "Hours") + row("r1", "a", s1, "vm.a", "2", "Hours"),
			collector.ImportResult{Rows: 2, Written: 2, SkippedReasons: map[string]int{}},
			[]string{"r1:focus.vm.a:1:a:k.csv:2", "r1:focus.vm.a:2:a:k.csv:3"}},
		{"other resource", row("r1", "a", s0, "vm.a", "1", "Hours") + row("r2", "a", s0, "vm.a", "2", "Hours"),
			collector.ImportResult{Rows: 2, Written: 2, SkippedReasons: map[string]int{}},
			[]string{"r1:focus.vm.a:1:a:k.csv:2", "r2:focus.vm.a:2:a:k.csv:3"}},
		{"other sku", row("r1", "a", s0, "vm.a", "1", "Hours") + row("r1", "a", s0, "vm.b", "2", "Hours"),
			collector.ImportResult{Rows: 2, Written: 2, SkippedReasons: map[string]int{}},
			[]string{"r1:focus.vm.a:1:a:k.csv:2", "r1:focus.vm.b:2:a:k.csv:3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWriter{}
			res, err := importString(t, &Plugin{Store: w}, "k.csv", header+c.rows)
			if err != nil {
				t.Fatalf("import failed: %v", err)
			}
			if !reflect.DeepEqual(res, c.wantRes) {
				t.Errorf("result %+v, want %+v", res, c.wantRes)
			}
			var got []string
			for _, r := range w.last(t) {
				got = append(got, strings.Join([]string{r.ResourceID, r.SKU, string(r.Quantity), r.Region, r.RawRef}, ":"))
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("wrote %v, want %v", got, c.want)
			}
		})
	}
}

// TestCorrection: a row whose ChargeClass is Correction is a ledger row of
// its own beside the charge it corrects, under the same SKU and the billing
// period of its bill, so the two add and the correction never replaces the
// charge. Corrections of one key in one bill add to each other as one row of
// their sum; only a correction may be negative; a second import of the file
// writes the same rows. TestBillsInTurn covers bills imported one after the
// other.
func TestCorrection(t *testing.T) {
	header := "BillingPeriodStart,ResourceId,ChargeClass," + requiredHeader + "\n"
	row := func(resource, class, qty string) string {
		return "2026-11-01T00:00:00Z," + resource + "," + class + ",2026-11-01T00:00:00Z,2026-11-02T00:00:00Z,vm.a," + qty + ",Hours,Compute\n"
	}
	// The resource id is the resource's own on every line; the class and
	// the billing period of the bill are columns of the line.
	const (
		ch   = "|charge||"
		corr = "|correction|2026-11-01T00:00:00Z|"
	)
	cases := []struct {
		name string
		rows string
		want []string // resource|class|billing period|sku|quantity|raw_ref
		sum  string
	}{
		{"charge and its correction",
			row("r1", "", "10") + row("r1", "Correction", "-2"),
			[]string{"r1" + ch + "focus.vm.a|10|c.csv:2", "r1" + corr + "focus.vm.a|-2|c.csv:3"}, "8"},
		{"correction first",
			row("r1", "Correction", "-2") + row("r1", "", "10"),
			[]string{"r1" + corr + "focus.vm.a|-2|c.csv:2", "r1" + ch + "focus.vm.a|10|c.csv:3"}, "8"},
		{"two corrections of one charge",
			row("r1", "", "10") + row("r1", "Correction", "-2") + row("r1", "correction", "0.5"),
			[]string{"r1" + ch + "focus.vm.a|10|c.csv:2", "r1" + corr + "focus.vm.a|-1.5|c.csv:3"}, "8.5"},
		{"a correction that adds",
			row("r1", "", "10") + row("r1", "Correction", "3"),
			[]string{"r1" + ch + "focus.vm.a|10|c.csv:2", "r1" + corr + "focus.vm.a|3|c.csv:3"}, "13"},
		{"no resource id",
			row("", "", "4") + row("", "Correction", "-1"),
			[]string{"sku:vm.a" + ch + "focus.vm.a|4|c.csv:2", "sku:vm.a" + corr + "focus.vm.a|-1|c.csv:3"}, "3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWriter{}
			p := &Plugin{Store: w}
			var first []store.UsageRecord
			for pass := 1; pass <= 2; pass++ {
				res, err := importString(t, p, "c.csv", header+c.rows)
				if err != nil {
					t.Fatalf("import %d failed: %v", pass, err)
				}
				if res.Written != len(c.want) || res.Skipped != 0 {
					t.Errorf("import %d gave %+v, want %d rows written and none skipped", pass, res, len(c.want))
				}
				recs := w.last(t)
				var got []string
				sum := new(big.Rat)
				for _, r := range recs {
					got = append(got, strings.Join([]string{r.ResourceID, r.ChargeClass, r.BillingPeriod, r.SKU, string(r.Quantity), r.RawRef}, "|"))
					q, ok := new(big.Rat).SetString(string(r.Quantity))
					if !ok {
						t.Fatalf("the quantity %q is not a number", r.Quantity)
					}
					sum.Add(sum, q)
				}
				if !reflect.DeepEqual(got, c.want) {
					t.Errorf("import %d wrote %v, want %v", pass, got, c.want)
				}
				if want, _ := new(big.Rat).SetString(c.sum); sum.Cmp(want) != 0 {
					t.Errorf("import %d books the total %s, want %s", pass, sum.FloatString(6), c.sum)
				}
				if pass == 1 {
					first = recs
				} else if !reflect.DeepEqual(recs, first) {
					t.Errorf("the second import wrote\n%+v\nthe first\n%+v", recs, first)
				}
			}
			if got := w.sources; !reflect.DeepEqual(got, []string{testSource.ID, testSource.ID}) {
				t.Errorf("the imports went to the sources %v, want %s twice", got, testSource.ID)
			}
		})
	}
}

// ledgerAfter replays every import the writer got as the store keeps the
// ledger, where a row replaces the row of the same source, resource, SKU,
// period start, billing period and charge class. It gives the rows as
// "resource|class|billing period|charge day|quantity", sorted, and the sum
// of their quantities.
func ledgerAfter(t *testing.T, w *fakeWriter) ([]string, *big.Rat) {
	t.Helper()
	type key struct {
		source, resource, sku string
		start                 time.Time
		period, class         string
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rows := map[key]store.Decimal{}
	for i, recs := range w.calls {
		for _, r := range recs {
			rows[key{w.sources[i], r.ResourceID, r.SKU, r.WindowStart, r.BillingPeriod, r.ChargeClass}] = r.Quantity
		}
	}
	got := []string{}
	sum := new(big.Rat)
	for k, q := range rows {
		got = append(got, k.resource+"|"+k.class+"|"+k.period+"|"+k.start.Format(time.DateOnly)+"|"+string(q))
		n, ok := new(big.Rat).SetString(string(q))
		if !ok {
			t.Fatalf("the quantity %q is not a number", q)
		}
		sum.Add(sum, n)
	}
	slices.Sort(got)
	return got, sum
}

// TestBillsInTurn imports bills one after the other into one ledger. A
// correction is a line of its own per bill, so corrections of one charge in
// two bills add; two corrections of one charge in one bill are one line of
// their sum; a charge of each billing period is a plain line of each; a
// charge a later bill makes for a period an earlier bill charged (billed
// late) is a line of its own and adds; and importing any bill again, in
// either date form, changes nothing.
func TestBillsInTurn(t *testing.T) {
	const header = "BillingPeriodStart,BillingPeriodEnd,ResourceId,ChargeClass,ChargePeriodStart,ChargePeriodEnd,SkuId,ConsumedQuantity,ConsumedUnit,ServiceCategory\n"
	periods := map[string]string{
		"nov":      "2026-11-01T00:00:00Z,2026-12-01T00:00:00Z",
		"dec":      "2026-12-01T00:00:00Z,2027-01-01T00:00:00Z",
		"dec-days": "2026-12-01,2027-01-01",
		"dec-open": "2026-12-01T00:00:00Z,",
		"jan":      "2027-01-01T00:00:00Z,2027-02-01T00:00:00Z",
	}
	// row is a charge of r1 for one day, in the bill of the billing period named.
	row := func(bill, class, day, qty string) string {
		start, err := time.Parse(time.DateOnly, day)
		if err != nil {
			t.Fatal(err)
		}
		return periods[bill] + ",r1," + class + "," + day + "," + start.AddDate(0, 0, 1).Format(time.DateOnly) + ",vm.a," + qty + ",Hours,Compute\n"
	}
	const (
		plain         = "r1|charge|"
		decCorrection = "r1|correction|2026-12-01T00:00:00Z"
		janCorrection = "r1|correction|2027-01-01T00:00:00Z"
		decBilled     = "r1|charge|2026-12-01T00:00:00Z"
	)
	type step struct {
		file, rows string
		want       []string // the ledger after the import, as ledgerAfter gives it
		sum        string
	}
	nov := row("nov", "", "2026-11-01", "10")
	novLedger := []string{plain + "|2026-11-01|10"}

	decCorr := row("dec", "Correction", "2026-11-01", "-2")
	afterDec := []string{decCorrection + "|2026-11-01|-2", plain + "|2026-11-01|10"}
	janCorr := row("jan", "Correction", "2026-11-01", "-1")
	afterJan := []string{decCorrection + "|2026-11-01|-2", janCorrection + "|2026-11-01|-1", plain + "|2026-11-01|10"}

	twoCorr := decCorr + row("dec", "correction", "2026-11-01", "0.5")
	afterTwo := []string{decCorrection + "|2026-11-01|-1.5", plain + "|2026-11-01|10"}

	decCharge := row("dec", "", "2026-12-01", "10")
	twoPeriods := []string{plain + "|2026-11-01|10", plain + "|2026-12-01|10"}

	late := row("dec", "", "2026-11-01", "4")
	afterLate := []string{decBilled + "|2026-11-01|4", plain + "|2026-11-01|10"}

	cases := []struct {
		name  string
		steps []step
	}{
		{"corrections of one charge in two bills add", []step{
			{"nov.csv", nov, novLedger, "10"},
			{"dec.csv", decCorr, afterDec, "8"},
			{"dec.csv", decCorr, afterDec, "8"},
			{"dec-days.csv", row("dec-days", "Correction", "2026-11-01", "-2"), afterDec, "8"},
			{"jan.csv", janCorr, afterJan, "7"},
			{"nov.csv", nov, afterJan, "7"},
			{"dec.csv", decCorr, afterJan, "7"},
			{"jan.csv", janCorr, afterJan, "7"},
		}},
		{"two corrections of one charge in one bill are one line of their sum", []step{
			{"nov.csv", nov, novLedger, "10"},
			{"dec.csv", twoCorr, afterTwo, "8.5"},
			{"dec.csv", twoCorr, afterTwo, "8.5"},
		}},
		{"a charge in each of two billing periods is a line of each", []step{
			{"nov.csv", nov, novLedger, "10"},
			{"dec.csv", decCharge, twoPeriods, "20"},
			{"nov.csv", nov, twoPeriods, "20"},
			{"dec.csv", decCharge, twoPeriods, "20"},
		}},
		{"a charge billed late adds to the charge of its period", []step{
			{"nov.csv", nov, novLedger, "10"},
			{"dec.csv", late, afterLate, "14"},
			{"dec.csv", late, afterLate, "14"},
			{"nov.csv", nov, afterLate, "14"},
		}},
		{"the billing period holds its start and not its end", []step{
			{"dec.csv", row("dec", "", "2026-12-01", "1") + row("dec", "", "2026-12-31", "2") + row("dec", "", "2027-01-01", "4"),
				[]string{decBilled + "|2027-01-01|4", plain + "|2026-12-01|1", plain + "|2026-12-31|2"}, "7"},
		}},
		{"a billing period without an end is bounded by its start only", []step{
			{"dec-open.csv", row("dec-open", "", "2026-11-30", "1") + row("dec-open", "", "2027-03-01", "2"),
				[]string{decBilled + "|2026-11-30|1", plain + "|2027-03-01|2"}, "3"},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWriter{}
			p := &Plugin{Store: w}
			for i, s := range c.steps {
				res, err := importString(t, p, s.file, header+s.rows)
				if err != nil {
					t.Fatalf("import %d (%s) failed: %v", i+1, s.file, err)
				}
				if res.Skipped != 0 {
					t.Errorf("import %d (%s) skipped rows: %+v", i+1, s.file, res)
				}
				got, sum := ledgerAfter(t, w)
				want := slices.Sorted(slices.Values(s.want))
				if !reflect.DeepEqual(got, want) {
					t.Errorf("after import %d (%s) the ledger holds\n%v\nwant\n%v", i+1, s.file, got, want)
				}
				if wantSum, _ := new(big.Rat).SetString(s.sum); sum.Cmp(wantSum) != 0 {
					t.Errorf("after import %d (%s) the ledger books %s, want %s", i+1, s.file, sum.FloatString(6), s.sum)
				}
			}
		})
	}
}

// TestImportStoreAnswers: Written is what the store says it wrote; a store
// error fails the import and leaves no class recorded.
func TestImportStoreAnswers(t *testing.T) {
	body := requiredHeader + "\n2026-11-01,2026-11-02,vm.a,3,Hours,Storage\n"

	seven := 7
	res, err := importString(t, &Plugin{Store: &fakeWriter{written: &seven}}, "w.csv", body)
	if err != nil || res.Written != 7 {
		t.Errorf("import gave %+v, %v; want Written 7 as the store answered", res, err)
	}

	down := errors.New("the database is down")
	p := &Plugin{Store: &fakeWriter{err: down}}
	res, err = importString(t, p, "w.csv", body)
	if !errors.Is(err, down) || !strings.Contains(err.Error(), "w.csv") {
		t.Fatalf("import gave error %v, want one naming the file and wrapping the store's", err)
	}
	if !reflect.DeepEqual(res, collector.ImportResult{SkippedReasons: map[string]int{}}) {
		t.Errorf("a failed write gave the result %+v, want an empty one", res)
	}
	if got := p.ClassOf("focus.vm.a"); got != ClassOther {
		t.Errorf("a failed write recorded the class %q", got)
	}

	_, err = importString(t, &Plugin{}, "w.csv", body)
	if err == nil || errors.Is(err, store.ErrInvalid) {
		t.Errorf("an import with no store gave %v, want an engine error", err)
	}

	w := &fakeWriter{}
	res, err = importString(t, &Plugin{Store: w}, "w.csv", requiredHeader+"\n")
	if err != nil || !reflect.DeepEqual(res, collector.ImportResult{SkippedReasons: map[string]int{}}) {
		t.Errorf("a file with a header only gave %+v, %v; want an empty result", res, err)
	}
}

func TestClass(t *testing.T) {
	cases := []struct{ category, subcategory, want string }{
		{"Compute", "Virtual Machines", ClassComputeInstance},
		{"Storage", "Virtual Machines", ClassComputeInstance},
		{"Storage", "Block Storage", ClassStorageBlock},
		{"Compute", "Block Storage", ClassStorageBlock},
		{"Storage", "Object Storage", ClassStorageObject},
		{"Compute", "Object Storage", ClassStorageObject},
		{"Storage", "File Storage", ClassStorageBlock},
		{"Storage", "", ClassStorageBlock},
		{"Compute", "", ClassComputeInstance},
		{"Compute", "Containers", ClassComputeInstance},
		{"Databases", "Relational Databases", ClassDatabaseInstance},
		{"Databases", "", ClassDatabaseInstance},
		{"Networking", "Content Delivery", ClassNetworkBandwidth},
		{"Networking", "", ClassNetworkBandwidth},
		{"AI and Machine Learning", "Generative AI", ClassOther},
		{"Security", "", ClassOther},
		{"compute", "", ClassOther},
		{"", "virtual machines", ClassOther},
		{"", "", ClassOther},
	}
	for _, c := range cases {
		if got := Class(c.category, c.subcategory); got != c.want {
			t.Errorf("Class(%q, %q) = %q, want %q", c.category, c.subcategory, got, c.want)
		}
	}
}

func TestParseQuantity(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want string // millionths
	}{
		{"24", true, "24000000"},
		{"+2", true, "2000000"},
		{".5", true, "500000"},
		{"5.", true, "5000000"},
		{"0.000001", true, "1"},
		{"0.0000005", true, "1"},
		{"0.0000004", true, "0"},
		{"-0.0000005", true, "-1"},
		{"-0.0000004", true, "0"},
		{"0.1234565", true, "123457"},
		{"-0.1234565", true, "-123457"},
		{"1e3", true, "1000000000"},
		{"1E-6", true, "1"},
		{"99999999999999.999999", true, "99999999999999999999"},
		{"-99999999999999.999999", true, "-99999999999999999999"},
		{"99999999999999.9999994", true, "99999999999999999999"},
		{"99999999999999.9999995", false, ""},
		{"", false, ""},
		{"1,5", false, ""},
		{"1e100", false, ""},
		{"1e-99", true, "0"},
		{"1e-100", false, ""},
		{"0." + strings.Repeat("0", 61) + "1", true, "0"},
		{"0." + strings.Repeat("0", 62) + "1", false, ""},
		{"1e14", false, ""},
		{"-100000000000000", false, ""},
		{"Inf", false, ""},
		{"1/2", false, ""},
		{"1" + strings.Repeat("0", 64), false, ""},
	}
	for _, c := range cases {
		got, ok := parseQuantity(c.in)
		if ok != c.ok {
			t.Errorf("parseQuantity(%q) ok = %v, want %v", c.in, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		want, _ := new(big.Int).SetString(c.want, 10)
		if got.Cmp(want) != 0 {
			t.Errorf("parseQuantity(%q) = %s millionths, want %s", c.in, got, want)
		}
	}
}

func TestFormatMicros(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1, "0.000001"},
		{10, "0.00001"},
		{1_000_000, "1"},
		{1_500_000, "1.5"},
		{123_456_789, "123.456789"},
		{100_000_000, "100"},
		{-1, "-0.000001"},
		{-2_000_000, "-2"},
		{-2_250_000, "-2.25"},
	}
	for _, c := range cases {
		if got := formatMicros(big.NewInt(c.in)); got != c.want {
			t.Errorf("formatMicros(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseTime(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want time.Time
	}{
		{"2026-11-01T00:00:00Z", true, day0},
		{"2026-11-01T04:00:00+04:00", true, day0},
		{"2026-11-01T00:00:00", true, day0},
		{"2026-11-01 00:00:00", true, day0},
		{"2026-11-01", true, day0},
		{"", false, time.Time{}},
		{"11/01/2026", false, time.Time{}},
		{"2026-13-01", false, time.Time{}},
	}
	for _, c := range cases {
		got, ok := parseTime(c.in)
		if ok != c.ok || !got.Equal(c.want) {
			t.Errorf("parseTime(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
			continue
		}
		if ok && got.Location() != time.UTC {
			t.Errorf("parseTime(%q) is in %v, want UTC", c.in, got.Location())
		}
	}
}

func TestPluginContract(t *testing.T) {
	p := &Plugin{}
	if p.Kind() != store.SourceKindFile || p.Kind() != "file" {
		t.Errorf("Kind() = %q, want %q", p.Kind(), "file")
	}
	if p.Layer() != collector.LayerCloud {
		t.Errorf("Layer() = %q, want %q", p.Layer(), collector.LayerCloud)
	}
	if p.NeedsCredential() {
		t.Error("NeedsCredential() = true; a bill file is uploaded, not read with a credential")
	}
	if err := p.Verify(context.Background(), testSource, nil); err != nil {
		t.Errorf("Verify() = %v, want nil", err)
	}
	done := make(chan struct{})
	go func() {
		p.Run(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return: the kind has no scheduled work")
	}
	for _, sku := range []string{"", "focus.unknown", "ecs.m7n.xlarge.8"} {
		if got := p.ClassOf(sku); got != ClassOther {
			t.Errorf("ClassOf(%q) = %q before any import, want %q", sku, got, ClassOther)
		}
	}
}
