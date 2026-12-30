package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// BSS-G07: on a Sovereign the engine settles an invoice from the wallet of
// the order that created the Organization. One invoice of the current month,
// on the Organization the onboarding journey created, is issued twice: while
// it is larger than the wallet it stays open with the engine's decline
// sentence and the wallet keeps its credit; credited down to what the wallet
// holds, it is paid by one wallet payment whose reference is the wallet's own
// debit entry, and the wallet holds exactly that much less.
const paidStatementID = "BSS-G07"

// declineSentence is the engine's sentence for a wallet that holds less than
// the open balance (products/chargeback/internal/adapter/openova/billinghook.go).
const declineSentence = "the wallet holds %s OMR, less than the open balance of %s OMR; nothing was debited and the invoice stays open"

type paidStatementCheck struct {
	kubectl    kubectlFunc
	forward    forwardFunc
	http       *http.Client // the engine, through the port forward
	store      *http.Client // the storefront
	org        func(ctx context.Context, cc *CheckContext, rec StepRecorder) (OnboardResult, error)
	storefront func(cc *CheckContext) string // the storefront's address; "" when the run knows no Sovereign
	now        func() time.Time
}

func init() {
	RegisterCheck(paidStatementCheck{
		kubectl: kube.Region.Run,
		forward: portForward,
		http:    &http.Client{Timeout: 30 * time.Second},
		store:   defaultOnboarding().httpClient(),
		org:     onboardedOrg,
		storefront: func(cc *CheckContext) string {
			if fqdn := sovereignFQDN(cc.Prior); fqdn != "" {
				return "https://marketplace." + fqdn
			}
			return ""
		},
		now: time.Now,
	})
}

func (paidStatementCheck) ID() string { return paidStatementID }

type engineCustomer struct {
	ID            string  `json:"id"`
	OrgSlug       *string `json:"org_slug"`
	Charging      string  `json:"charging"`
	PaymentMethod string  `json:"payment_method"`
	GatewayName   string  `json:"gateway_name"`
}

type paidStatement struct {
	ID      string      `json:"id"`
	Status  string      `json:"status"`
	Total   json.Number `json:"total"`
	Balance json.Number `json:"balance"`
}

// stmtPayment is one payment of a statement as the engine lists it.
type stmtPayment struct {
	Amount    json.Number `json:"amount"`
	Reference string      `json:"reference"`
	Gateway   string      `json:"gateway"`
	Method    string      `json:"method"`
}

// walletEntry is one row of the wallet as the storefront lists it; a debit
// is negative.
type walletEntry struct {
	ID          string `json:"id"`
	Reason      string `json:"reason"`
	AmountBaisa int64  `json:"amount_baisa"`
}

type walletBalance struct {
	CreditMicro *int64        `json:"credit_micro"`
	Entries     []walletEntry `json:"entries"`
}

// thisMonthsBill is the bill file moved into the month of now: its first
// day, its second day and the first day of the next month take the places of
// the file's 2026-11-01, 2026-11-02 and 2026-12-01.
func thisMonthsBill(now time.Time) []byte {
	first := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	day := func(t time.Time) string { return t.Format(time.DateOnly) }
	return []byte(strings.NewReplacer(
		day(billFileDay), day(first),
		day(billFileDay.AddDate(0, 0, 1)), day(first.AddDate(0, 0, 1)),
		day(billFileDay.AddDate(0, 1, 0)), day(first.AddDate(0, 1, 0)),
	).Replace(string(billFile)))
}

// omr writes micro-OMR as the engine writes them in its sentences.
func omr(v int64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Sprintf("%s%d.%06d", sign, v/1_000_000, v%1_000_000)
}

// micro reads a decimal of the engine as micro-OMR; an absent one is 0 (the
// engine omits a zero balance).
func micro(n json.Number) (int64, error) {
	if n == "" {
		return 0, nil
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return 0, fmt.Errorf("%q is no decimal", n)
	}
	m := r.Mul(r, big.NewRat(1_000_000, 1))
	if !m.IsInt() || !m.Num().IsInt64() {
		return 0, fmt.Errorf("%s is no whole number of micro-OMR", n)
	}
	return m.Num().Int64(), nil
}

// wallet reads the wallet of the customer's order from the storefront. The
// token is the customer's and never goes into evidence.
func (c paidStatementCheck) wallet(ctx context.Context, base, token string) (walletBalance, error) {
	var w walletBalance
	path := base + "/api/billing/balance"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return w, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.store.Do(req)
	if err != nil {
		return w, fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode == http.StatusOK {
		err = json.Unmarshal(raw, &w)
	}
	if err == nil && resp.StatusCode == http.StatusOK && w.CreditMicro == nil {
		err = errors.New("no credit_micro")
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return w, fmt.Errorf("GET %s answered %d: %.300s (%v); want 200 with the wallet's credit", path, resp.StatusCode, raw, err)
	}
	return w, nil
}

// uploadBill imports file into the source as the multipart field file.
func (c paidStatementCheck) uploadBill(ctx context.Context, eng *engine.Client, src string, file []byte) (billImport, error) {
	var res billImport
	path := "/api/v1/sources/" + url.PathEscape(src) + "/usage/import"
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, err := w.CreateFormFile("file", billFileName)
	if err == nil {
		_, err = fw.Write(file)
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
	if err == nil && res.Written == 0 {
		err = errors.New("no row written")
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return res, fmt.Errorf("POST %s answered %d: %.300s (%v); want 200 with rows written", path, resp.StatusCode, raw, err)
	}
	return res, nil
}

// statementPayments reads every payment of the statement.
func statementPayments(ctx context.Context, eng *engine.Client, stmt string) ([]stmtPayment, error) {
	var list struct {
		Payments []stmtPayment `json:"payments"`
	}
	if err := eng.Do(ctx, http.MethodGet, "/api/v1/statements/"+url.PathEscape(stmt)+"/payments", nil, &list); err != nil {
		return nil, err
	}
	return list.Payments, nil
}

// walletPaid keeps the payments that are the wallet's: the label wallet AND
// the reference of billing's debit for the statement, whichever caller of the
// engine's one booking function booked it: the issue of the statement, or a
// collection intent after a decline. Who recorded it is not asked. A payment
// recorded by hand is not the wallet's whatever it is labelled, since billing
// took nothing for it.
func walletPaid(all []stmtPayment, debit string) []stmtPayment {
	var out []stmtPayment
	for _, p := range all {
		if p.Gateway == "wallet" && debit != "" && p.Reference == debit {
			out = append(out, p)
		}
	}
	return out
}

// withdraw cancels the check's invoice when a failed step left it open and
// nothing paid it; it answers the status the invoice is left in. A paid
// invoice is final, and one partly paid stays for a sovereign-admin:
// cancelling it would turn what was paid into credit of the engine.
func withdraw(ctx context.Context, eng *engine.Client, stmt string) (string, error) {
	var st paidStatement
	if err := eng.Do(ctx, http.MethodGet, "/api/v1/statements/"+url.PathEscape(stmt), nil, &st); err != nil {
		return "", err
	}
	if st.Status == "paid" || st.Status == "cancelled" {
		return st.Status, nil
	}
	paid, err := statementPayments(ctx, eng, stmt)
	if err != nil {
		return st.Status, err
	}
	if len(paid) != 0 {
		return st.Status, fmt.Errorf("statement %s is %s with %d payments; it is left for a sovereign-admin, since cancelling it would turn what was paid into credit of the engine", stmt, st.Status, len(paid))
	}
	in := map[string]any{"reason": "BSS-G07: the check's invoice is withdrawn after a failed step"}
	if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/"+url.PathEscape(stmt)+"/cancel", in, &st); err != nil {
		return "", err
	}
	return st.Status, nil
}

// declines reads the details of the customer's statement.settlement.declined
// audit entries of the statement.
func declines(ctx context.Context, eng *engine.Client, customer, stmt string) ([]string, error) {
	var audit struct {
		Entries []struct {
			Action  string          `json:"action"`
			Details json.RawMessage `json:"details"`
		} `json:"entries"`
	}
	if err := eng.Do(ctx, http.MethodGet, "/api/v1/customers/"+url.PathEscape(customer)+"/audit", nil, &audit); err != nil {
		return nil, err
	}
	var out []string
	for _, e := range audit.Entries {
		var d struct {
			StatementID string `json:"statement_id"`
			Detail      string `json:"detail"`
		}
		if e.Action == "statement.settlement.declined" && json.Unmarshal(e.Details, &d) == nil && d.StatementID == stmt {
			out = append(out, d.Detail)
		}
	}
	return out, nil
}

func (c paidStatementCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var (
		res                      OnboardResult
		eng                      *engine.Client
		cust, book, source, stmt string
		credit, settle, open     int64
		seen                     = map[string]bool{} // the wallet's entries after the declined issue
	)
	now := c.now().UTC()
	period := now.Format("2006-01")
	base := c.storefront(cc)
	stop := func() {}
	defer func() { stop() }()
	defer func() {
		if book == "" {
			return
		}
		checkStep(rec, paidStatementID, 5, "an invoice a failed step left open and unpaid is cancelled, and the check's source and price book are deleted (POST /api/v1/statements/{id}/cancel, DELETE /api/v1/sources/{id}, DELETE /api/v1/pricebooks/{id})", func(ev Evidence) error {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			ev["source"], ev["price_book"] = source, book
			var errs []error
			if stmt != "" {
				status, err := withdraw(end, eng, stmt)
				ev["statement"], ev["statement_status"] = stmt, status
				errs = append(errs, err)
			}
			if source != "" {
				errs = append(errs, eng.Do(end, http.MethodDelete, "/api/v1/sources/"+url.PathEscape(source), nil, nil))
			}
			errs = append(errs, eng.Do(end, http.MethodDelete, "/api/v1/pricebooks/"+url.PathEscape(book), nil, nil))
			return errors.Join(errs...)
		})
	}()
	if !checkStep(rec, paidStatementID, 1, "the Organization's engine customer is billed and pays by the wallet (GET /api/v1/customers)", func(ev Evidence) error {
		var err error
		if res, err = c.org(ctx, cc, rec); err != nil {
			return fmt.Errorf("the onboarding journey: %w", err)
		}
		ev["organization"], ev["order"] = res.OrgSlug, res.OrderID
		if res.OrgSlug == "" || res.OrderID == "" || res.Token == "" {
			return fmt.Errorf("the onboarding journey answered Organization %q, order %q and a token of %d characters; want all three", res.OrgSlug, res.OrderID, len(res.Token))
		}
		var end func()
		if eng, end, err = (billFileCheck{kubectl: c.kubectl, forward: c.forward, http: c.http}).connect(ctx, region); err != nil {
			return err
		}
		stop = end
		var list struct {
			Customers []engineCustomer `json:"customers"`
		}
		if err := eng.Do(ctx, http.MethodGet, "/api/v1/customers", nil, &list); err != nil {
			return err
		}
		for _, cu := range list.Customers {
			if cu.OrgSlug == nil || *cu.OrgSlug != res.OrgSlug {
				continue
			}
			ev["customer"] = cu.ID
			if cu.Charging != "billed" || cu.PaymentMethod != "gateway" || (cu.GatewayName != "wallet" && cu.GatewayName != "stripe") {
				return fmt.Errorf("customer %s of Organization %s is charging %q, payment method %q, gateway %q; want billed, gateway and wallet (or its alias stripe)", cu.ID, res.OrgSlug, cu.Charging, cu.PaymentMethod, cu.GatewayName)
			}
			cust = cu.ID
			return nil
		}
		return fmt.Errorf("GET /api/v1/customers lists %d customers and none of Organization %s", len(list.Customers), res.OrgSlug)
	}) {
		return nil
	}
	if !checkStep(rec, paidStatementID, 2, "the wallet of the Organization's order holds credit (GET /api/billing/balance of the storefront)", func(ev Evidence) error {
		if base == "" {
			return errors.New("the run knows no Sovereign FQDN, so no storefront to read the wallet from")
		}
		w, err := c.wallet(ctx, base, res.Token)
		if err != nil {
			return err
		}
		credit = *w.CreditMicro
		ev["credit_omr"] = omr(credit)
		if credit < 1_000 {
			return fmt.Errorf("the wallet holds %s OMR; want at least 0.001 OMR to settle an invoice from it", omr(credit))
		}
		settle = min(1_000_000, credit-credit%1_000) // what the paid invoice will cost: at most 1 OMR, whole baisa
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, paidStatementID, 3, "an invoice larger than the wallet stays open with the decline sentence and debits nothing (POST /api/v1/statements/{id}/issue)", func(ev Evidence) error {
		price := credit/24_000_000 + 1 // whole OMR an hour: the file's 24 hours cost more than the wallet holds
		var created struct {
			ID string `json:"id"`
		}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/pricebooks", map[string]any{"name": "bss-g07-" + strings.ToLower(NewRunID(now)), "scope": "cloud", "currency": "OMR", "annual_divisor": 12}, &created); err != nil {
			return err
		}
		if book = created.ID; book == "" {
			return errors.New("POST /api/v1/pricebooks answered no id")
		}
		item := map[string]any{"sku": "focus.vm.s6.large", "unit": "Hours", "unit_price": strconv.FormatInt(price, 10), "description": "BSS-G07 hour"}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/pricebooks/"+url.PathEscape(book)+"/items", item, nil); err != nil {
			return err
		}
		created.ID = ""
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/customers/"+url.PathEscape(cust)+"/sources", map[string]any{"kind": "file", "price_book_id": book}, &created); err != nil {
			return err
		}
		if source = created.ID; source == "" {
			return errors.New("POST /api/v1/customers/{id}/sources answered no id")
		}
		if _, err := c.uploadBill(ctx, eng, source, thisMonthsBill(now)); err != nil {
			return err
		}
		var run struct {
			Results []struct {
				StatementID string `json:"statement_id"`
			} `json:"results"`
		}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/run", map[string]any{"period": period, "customer_id": cust}, &run); err != nil {
			return err
		}
		if len(run.Results) != 1 || run.Results[0].StatementID == "" {
			return fmt.Errorf("POST /api/v1/statements/run of %s answered %d results; want the one statement of customer %s", period, len(run.Results), cust)
		}
		stmt = run.Results[0].StatementID
		ev["statement"], ev["price_omr_an_hour"] = stmt, price
		var st paidStatement
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/"+url.PathEscape(stmt)+"/issue", nil, &st); err != nil {
			return err
		}
		var err error
		if open, err = micro(st.Balance); err != nil {
			return err
		}
		ev["balance_omr"] = omr(open)
		if st.Status != "issued" || open <= credit {
			return fmt.Errorf("statement %s is %s with an open balance of %s OMR; want issued and more than the wallet's %s OMR", stmt, st.Status, omr(open), omr(credit))
		}
		all, err := statementPayments(ctx, eng, stmt)
		if err != nil {
			return err
		}
		if len(all) != 0 {
			return fmt.Errorf("statement %s larger than the wallet has %d payments; want none", stmt, len(all))
		}
		got, err := declines(ctx, eng, cust, stmt)
		if err != nil {
			return err
		}
		want := fmt.Sprintf(declineSentence, omr(credit), omr(open))
		if len(got) != 1 || got[0] != want {
			return fmt.Errorf("the audit of customer %s declines statement %s with %q; want once %q", cust, stmt, got, want)
		}
		w, err := c.wallet(ctx, base, res.Token)
		if err != nil {
			return err
		}
		if *w.CreditMicro != credit {
			return fmt.Errorf("the wallet holds %s OMR after the declined settlement; want the %s OMR it held", omr(*w.CreditMicro), omr(credit))
		}
		for _, e := range w.Entries {
			seen[e.ID] = true
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, paidStatementID, 4, "credited down to what the wallet holds, the invoice is paid by one wallet payment (POST /api/v1/statements/{id}/credit-notes, POST .../issue)", func(ev Evidence) error {
		note := open - settle
		ev["credit_note_omr"], ev["settled_omr"] = omr(note), omr(settle)
		in := map[string]any{"reason": "BSS-G07: the invoice credited down to what the wallet holds", "amount": json.Number(omr(note))}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/"+url.PathEscape(stmt)+"/credit-notes", in, nil); err != nil {
			return err
		}
		var st paidStatement
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/"+url.PathEscape(stmt)+"/issue", nil, &st); err != nil {
			return err
		}
		left, err := micro(st.Balance)
		if err != nil {
			return err
		}
		if st.Status != "paid" || left != 0 {
			return fmt.Errorf("statement %s is %s with an open balance of %s OMR after the wallet settled it; want paid and 0", stmt, st.Status, omr(left))
		}
		w, err := c.wallet(ctx, base, res.Token)
		if err != nil {
			return err
		}
		if *w.CreditMicro != credit-settle {
			return fmt.Errorf("the wallet holds %s OMR after paying %s OMR; want %s OMR", omr(*w.CreditMicro), omr(settle), omr(credit-settle))
		}
		// billing's debit for the statement: the one entry the wallet lists
		// since the declined issue, with the engine's reason for the period.
		reason := "usage:chargeback:" + period
		var debits []walletEntry
		for _, e := range w.Entries {
			if !seen[e.ID] && e.Reason == reason {
				debits = append(debits, e)
			}
		}
		if len(debits) != 1 {
			return fmt.Errorf("the wallet lists %d new entries with reason %q after the invoice was paid; want the one debit of %s OMR", len(debits), reason, omr(settle))
		}
		debit := debits[0]
		ev["debit"] = debit.ID
		if debit.AmountBaisa != -settle/1_000 {
			return fmt.Errorf("the wallet's debit %s is %d baisa; want %d", debit.ID, debit.AmountBaisa, -settle/1_000)
		}
		all, err := statementPayments(ctx, eng, stmt)
		if err != nil {
			return err
		}
		paid := walletPaid(all, debit.ID)
		if len(paid) != 1 {
			return fmt.Errorf("statement %s has %d wallet payments whose reference is billing's debit %s, among %d payments; want exactly one", stmt, len(paid), debit.ID, len(all))
		}
		amount, err := micro(paid[0].Amount)
		if err != nil {
			return err
		}
		if amount != settle {
			return fmt.Errorf("the wallet payment of statement %s is %s OMR; want %s OMR, billing's debit", stmt, omr(amount), omr(settle))
		}
		return nil
	}) {
		return nil
	}
	return nil
}
