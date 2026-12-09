package suite

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G11, Bill file import (BSS-202), on the first region, behind the
// gate through a port forward to chargeback/chargeback with the first address
// of the engine's OPERATOR_EMAILS in X-Forwarded-Email:
//  1. A customer of the check's own (POST /api/v1/customers) gets a source of
//     kind file (POST /api/v1/customers/{id}/sources).
//  2. POST /api/v1/sources/{id}/usage/import with the FOCUS 1.0 bill file
//     answers 11 rows read, 10 written and 1 skipped for the reason
//     no-quantity.
//  3. The customer's usage of the bill's day holds exactly the 10 rows of the
//     file: resource, SKU focus.<SkuId>, unit and quantity.
//  4. Importing the same file again answers the same and changes no row.
//  5. The customer is deleted with its source and its usage, also after a
//     failed step: DELETE /api/v1/customers/{id}, after which the customer
//     reads 404.
const billFileID = "BSS-G11"

// billFileName is the name the bill file is uploaded under; the import
// answers it back.
const billFileName = "focus-1.0.csv"

// billFile is a byte copy of the FOCUS 1.0 bill file of the chargeback tests,
// products/chargeback/internal/collector/focusfile/testdata/focus-1.0.csv; a
// test holds the two equal.
//
//go:embed testdata/focus-1.0.csv
var billFile []byte

// billFileDay is the charge period start of every usage row of the bill file.
var billFileDay = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// billImport is the answer of an import.
type billImport struct {
	SourceID       string         `json:"source_id"`
	File           string         `json:"file"`
	Rows           int            `json:"rows"`
	Written        int            `json:"written"`
	Skipped        int            `json:"skipped"`
	SkippedReasons map[string]int `json:"skipped_reasons"`
}

func (a billImport) equal(b billImport) bool {
	return a.SourceID == b.SourceID && a.File == b.File && a.Rows == b.Rows && a.Written == b.Written &&
		a.Skipped == b.Skipped && maps.Equal(a.SkippedReasons, b.SkippedReasons)
}

// billFileAnswer is the answer the bill file must give for source src: the
// Purchase row is no usage and is not read, and vm-web-03 reports no
// quantity.
func billFileAnswer(src string) billImport {
	return billImport{SourceID: src, File: billFileName, Rows: 11, Written: 10, Skipped: 1, SkippedReasons: map[string]int{"no-quantity": 1}}
}

// billLine is one ledger row the bill file writes.
type billLine struct{ unit, quantity string }

// billFileLedger is the ledger of the bill file by resource and SKU. The DNS
// row names no resource, so its resource is its SKU.
var billFileLedger = map[string]billLine{
	"vm-web-01|focus.vm.s6.large":          {"Hours", "24"},
	"vm-web-02|focus.vm.s6.xlarge":         {"Hours", "24"},
	"disk-data-01|focus.evs.ssd":           {"GB-Hours", "2400"},
	"bucket-logs|focus.obs.standard":       {"GB-Hours", "1234.5"},
	"db-orders|focus.rds.pg.2c8g":          {"Hours", "24"},
	"eip-01|focus.eip.traffic":             {"GB", "12.75"},
	"lb-front|focus.elb.lcu":               {"LCU-Hours", "48"},
	"sku:dns.queries|focus.dns.queries":    {"Requests", "1000000"},
	"kms-key-01|focus.kms.requests":        {"Requests", "5320"},
	"ai-endpoint-01|focus.ai.tokens.input": {"Tokens", "1250000.125"},
}

type billFileCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	http    *http.Client
}

func init() {
	RegisterCheck(billFileCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second}})
}

func (billFileCheck) ID() string { return billFileID }

// connect finds the sovereign-admin of the engine, forwards to it and checks
// that the engine takes the address for one.
func (c billFileCheck) connect(ctx context.Context, region kube.Region) (*engine.Client, func(), error) {
	out, err := c.kubectl(region, ctx, nil, "-n", "chargeback", "get", "deploy", "chargeback", "-o", `jsonpath={.spec.template.spec.containers[0].env[?(@.name=="OPERATOR_EMAILS")].value}`)
	email := strings.TrimSpace(strings.Split(string(out), ",")[0])
	if err != nil || email == "" {
		return nil, nil, fmt.Errorf("OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin (%v)", err)
	}
	addr, end, err := c.forward(ctx, region, "chargeback", "chargeback", 8080)
	if err != nil {
		return nil, nil, err
	}
	eng := &engine.Client{Base: "http://" + addr, Email: email, HTTP: c.http}
	me, err := eng.Me(ctx)
	if err == nil && !slices.Contains(me.Scopes, "sovereign") {
		err = fmt.Errorf("GET /api/v1/me as %s: scopes %v; want sovereign", email, me.Scopes)
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	return eng, end, nil
}

// importFile uploads the bill file to the source as the multipart field file
// and reads the answer; an answer that is not 200 is an error.
func (c billFileCheck) importFile(ctx context.Context, eng *engine.Client, src string) (billImport, error) {
	var res billImport
	path := "/api/v1/sources/" + url.PathEscape(src) + "/usage/import"
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, err := w.CreateFormFile("file", billFileName)
	if err == nil {
		_, err = fw.Write(billFile)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return res, fmt.Errorf("the upload of the bill file cannot be built: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, eng.Base+path, &b)
	if err != nil {
		return res, err
	}
	req.Header.Set("X-Forwarded-Email", eng.Email)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return res, fmt.Errorf("POST %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode == http.StatusOK {
		err = json.Unmarshal(raw, &res)
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return res, fmt.Errorf("POST %s answered %d: %.300s (%v); want 200 with what the import did", path, resp.StatusCode, raw, err)
	}
	return res, nil
}

// ledger reads the customer's usage of the bill's day by resource and SKU.
func ledger(ctx context.Context, eng *engine.Client, customer string) ([]engine.UsageRow, error) {
	rows, err := eng.CustomerUsage(ctx, customer, billFileDay, billFileDay.AddDate(0, 0, 1))
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b engine.UsageRow) int {
		return strings.Compare(a.Key+"|"+a.SKU+"|"+a.Unit, b.Key+"|"+b.SKU+"|"+b.Unit)
	})
	return rows, nil
}

// sameQuantity compares two decimal quantities by value: the engine answers
// 24.000000 for 24.
func sameQuantity(a, b string) bool {
	x, okX := new(big.Rat).SetString(a)
	y, okY := new(big.Rat).SetString(b)
	return okX && okY && x.Cmp(y) == 0
}

// ledgerOfTheFile reports how rows differ from the ledger of the bill file.
func ledgerOfTheFile(rows []engine.UsageRow) error {
	var wrong []string
	seen := map[string]bool{}
	for _, r := range rows {
		k := r.Key + "|" + r.SKU
		want, ok := billFileLedger[k]
		switch {
		case !ok:
			wrong = append(wrong, fmt.Sprintf("%s %s %s is no row of the file", k, r.Quantity, r.Unit))
		case seen[k]:
			wrong = append(wrong, k+" is there twice")
		case r.Unit != want.unit || !sameQuantity(r.Quantity.String(), want.quantity):
			wrong = append(wrong, fmt.Sprintf("%s is %s %s; want %s %s", k, r.Quantity, r.Unit, want.quantity, want.unit))
		}
		seen[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(billFileLedger)) {
		if !seen[k] {
			wrong = append(wrong, k+" is missing")
		}
	}
	if len(wrong) > 0 {
		return fmt.Errorf("the ledger of the bill's day has %d rows, not the %d of the file: %s", len(rows), len(billFileLedger), strings.Join(wrong, "; "))
	}
	return nil
}

func (c billFileCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var eng *engine.Client
	var customer, source string
	var first []engine.UsageRow
	stop := func() {}
	defer func() { stop() }()
	defer func() {
		if customer == "" {
			return
		}
		checkStep(rec, billFileID, 5, "the customer is deleted with its source and its usage (DELETE /api/v1/customers/{id})", func(ev Evidence) error {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			path := "/api/v1/customers/" + url.PathEscape(customer)
			ev["customer"] = customer
			var del struct {
				Deleted bool   `json:"deleted"`
				ID      string `json:"id"`
			}
			if err := eng.Do(end, http.MethodDelete, path, nil, &del); err != nil {
				return err
			}
			if !del.Deleted || del.ID != customer {
				return fmt.Errorf("DELETE %s answered deleted %t for %q; want the customer deleted", path, del.Deleted, del.ID)
			}
			var se *engine.StatusError
			err := eng.Do(end, http.MethodGet, path, nil, nil)
			if !errors.As(err, &se) || se.Status != http.StatusNotFound {
				return fmt.Errorf("GET %s after the delete: %v; want 404", path, err)
			}
			return nil
		})
	}()
	if !checkStep(rec, billFileID, 1, "a customer of the check's own gets a source of kind file (POST /api/v1/customers, POST /api/v1/customers/{id}/sources)", func(ev Evidence) error {
		var err error
		var end func()
		if eng, end, err = c.connect(ctx, region); err != nil {
			return err
		}
		stop = end
		slug := "bss-g11-" + strings.ToLower(NewRunID(time.Now()))
		var cust struct {
			ID string `json:"id"`
		}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/customers", map[string]string{"slug": slug, "name": "BSS-G11 bill file", "admin_email": slug + "@acceptance.invalid"}, &cust); err != nil {
			return err
		}
		if cust.ID == "" {
			return fmt.Errorf("POST /api/v1/customers %s answered no id", slug)
		}
		customer = cust.ID
		ev["customer"], ev["slug"] = customer, slug
		path := "/api/v1/customers/" + url.PathEscape(customer) + "/sources"
		var src struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		}
		if err := eng.Do(ctx, http.MethodPost, path, map[string]string{"kind": "file"}, &src); err != nil {
			return err
		}
		if src.ID == "" || src.Kind != "file" {
			return fmt.Errorf("POST %s answered the source %q of kind %q; want a source of kind file", path, src.ID, src.Kind)
		}
		source = src.ID
		ev["source"] = source
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, billFileID, 2, "the FOCUS 1.0 bill file imports: 11 rows read, 10 written, 1 skipped for no-quantity (POST /api/v1/sources/{id}/usage/import)", func(ev Evidence) error {
		got, err := c.importFile(ctx, eng, source)
		if err != nil {
			return err
		}
		ev["rows"], ev["written"], ev["skipped"], ev["skipped_reasons"] = got.Rows, got.Written, got.Skipped, got.SkippedReasons
		if want := billFileAnswer(source); !got.equal(want) {
			return fmt.Errorf("the import answered %+v; want %+v", got, want)
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, billFileID, 3, "the customer's usage of the bill's day holds exactly the 10 rows of the file (GET /api/v1/customers/{id}/usage)", func(ev Evidence) error {
		rows, err := ledger(ctx, eng, customer)
		ev["rows"] = len(rows)
		if err != nil {
			return err
		}
		first = rows
		return ledgerOfTheFile(rows)
	}) {
		return nil
	}
	checkStep(rec, billFileID, 4, "importing the same file again answers the same and changes no row", func(ev Evidence) error {
		got, err := c.importFile(ctx, eng, source)
		if err != nil {
			return err
		}
		if want := billFileAnswer(source); !got.equal(want) {
			return fmt.Errorf("the second import answered %+v; want %+v, the answer of the first", got, want)
		}
		rows, err := ledger(ctx, eng, customer)
		ev["rows"] = len(rows)
		if err != nil {
			return err
		}
		if !slices.Equal(rows, first) {
			return fmt.Errorf("the second import changed the ledger from %v to %v", first, rows)
		}
		return nil
	})
	return nil
}
