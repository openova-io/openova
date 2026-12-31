package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/storefront"
)

// BSS-G14: a credited wallet settles an open invoice at once. An invoice of
// the previous month, larger than what the wallet of the onboarded
// Organization's customer holds, is issued and stays open. A sovereign-admin
// then issues a voucher worth the next order and that invoice, and the
// customer redeems it on a new order paid from credit. Billing announces the
// credit, the engine asks for a collection of the open invoice, and within a
// short wait the invoice is paid by one wallet payment whose reference is
// billing's debit; the wallet holds what it held plus the voucher, less the
// order and the invoice. Nobody issues the invoice again or waits for the
// daily evaluation.
const walletCreditID = "BSS-G14"

// walletCreditSlugPrefix starts the slug of the Organization of the check's
// second order.
const walletCreditSlugPrefix = "g14-"

type walletCreditCheck struct {
	kubectl    kubectlFunc
	forward    forwardFunc
	http       *http.Client // the engine, through the port forward
	store      *http.Client // the storefront
	org        func(ctx context.Context, cc *CheckContext, rec StepRecorder) (OnboardResult, error)
	storefront func(cc *CheckContext) string // the storefront's address; "" when the run knows no Sovereign
	now        func() time.Time
	o          onboarding    // the tag of the new Organization and the wait for it to be gone
	wait       time.Duration // how long the credited wallet may take to settle the invoice
	every      time.Duration // how often the invoice is read meanwhile
}

func init() {
	RegisterCheck(walletCreditCheck{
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
		now:   time.Now,
		o:     defaultOnboarding(),
		wait:  2 * time.Minute,
		every: 5 * time.Second,
	})
}

func (walletCreditCheck) ID() string { return walletCreditID }

// walletCreditState is what the clean-up at the end of the run removes: the
// Organization of the second order and the voucher.
type walletCreditState struct {
	sf                   *storefront.Client
	admin                *api.Client
	orgID, slug, voucher string
}

// engineStatement is one statement of the customer as the engine lists it.
type engineStatement struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	PeriodStart string `json:"period_start"`
}

// openStatement is a statement the engine still collects: issued, sent or
// overdue.
func openStatement(status string) bool {
	return status == "issued" || status == "sent" || status == "overdue"
}

func (c walletCreditCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var (
		res                      OnboardResult
		eng                      *engine.Client
		cust, book, source, stmt string
		credit, open             int64               // the wallet before the check and the invoice's open balance
		credited, cost           int64               // the voucher and the second order
		seen                     = map[string]bool{} // the wallet's entries before the voucher
	)
	now := c.now().UTC()
	// The previous month: the onboarding journey and BSS-G07 bill the current
	// month of the same customer, and the engine writes one statement per
	// customer and month.
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	period := month.Format("2006-01")
	base := c.storefront(cc)
	stop := func() {}
	defer func() { stop() }()
	defer func() {
		if book == "" {
			return
		}
		checkStep(rec, walletCreditID, 6, "an invoice a failed step left open and unpaid is cancelled, and the check's source and price book are deleted (POST /api/v1/statements/{id}/cancel, DELETE /api/v1/sources/{id}, DELETE /api/v1/pricebooks/{id})", func(ev Evidence) error {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			ev["source"], ev["price_book"] = source, book
			var errs []error
			if stmt != "" {
				status, err := c.withdraw(end, eng, stmt)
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
	if !checkStep(rec, walletCreditID, 1, "the Organization's engine customer is billed and pays by the wallet (GET /api/v1/customers)", func(ev Evidence) error {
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
	if !checkStep(rec, walletCreditID, 2, "the wallet of the Organization's customer is read (GET /api/billing/balance of the storefront)", func(ev Evidence) error {
		if base == "" {
			return errors.New("the run knows no Sovereign FQDN, so no storefront to read the wallet from")
		}
		w, err := c.walletOf(ctx, base, res.Token)
		if err != nil {
			return err
		}
		credit = *w.CreditMicro
		ev["credit_omr"] = omr(credit)
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, walletCreditID, 3, "an invoice of the previous month larger than the wallet is issued and stays open, the customer's only open invoice (POST /api/v1/statements/run, POST /api/v1/statements/{id}/issue, GET /api/v1/customers/{id}/statements)", func(ev Evidence) error {
		price := max(credit, 0)/24_000_000 + 1 // whole OMR an hour: the file's 24 hours cost more than the wallet holds
		var created struct {
			ID string `json:"id"`
		}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/pricebooks", map[string]any{"name": "bss-g14-" + strings.ToLower(NewRunID(now)), "scope": "cloud", "currency": "OMR", "annual_divisor": 12}, &created); err != nil {
			return err
		}
		if book = created.ID; book == "" {
			return errors.New("POST /api/v1/pricebooks answered no id")
		}
		item := map[string]any{"sku": "focus.vm.s6.large", "unit": "Hours", "unit_price": strconv.FormatInt(price, 10), "description": "BSS-G14 hour"}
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
		if _, err := (paidStatementCheck{http: c.http}).uploadBill(ctx, eng, source, thisMonthsBill(month)); err != nil {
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
		ev["statement"], ev["period"], ev["price_omr_an_hour"] = stmt, period, price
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
		// Another open invoice would be collected from the same credit, oldest
		// first, and the wallet's balance afterwards could not be told.
		var list struct {
			Statements []engineStatement `json:"statements"`
		}
		if err := eng.Do(ctx, http.MethodGet, "/api/v1/customers/"+url.PathEscape(cust)+"/statements", nil, &list); err != nil {
			return err
		}
		var others []string
		for _, s := range list.Statements {
			if s.ID != stmt && openStatement(s.Status) {
				others = append(others, s.ID+" ("+s.Status+", "+s.PeriodStart+")")
			}
		}
		if len(others) != 0 {
			return fmt.Errorf("customer %s has other open invoices %s; want statement %s the only one, so that the credit settles only it", cust, strings.Join(others, ", "), stmt)
		}
		w, err := c.walletOf(ctx, base, res.Token)
		if err != nil {
			return err
		}
		if *w.CreditMicro != credit {
			return fmt.Errorf("the wallet holds %s OMR after the invoice was issued; want the %s OMR it held, since it covers less than the invoice", omr(*w.CreditMicro), omr(credit))
		}
		for _, e := range w.Entries {
			seen[e.ID] = true
		}
		return nil
	}) {
		return nil
	}
	st := &walletCreditState{}
	if !checkStep(rec, walletCreditID, 4, "a sovereign-admin issues a voucher worth the next order and the open invoice, and the customer redeems it on a new order paid from credit (POST /api/v1/org/billing/vouchers/issue, POST /api/tenant/orgs, POST /api/billing/checkout)", func(ev Evidence) error {
		if cc.API == nil {
			return errors.New("the run has no console session to issue the voucher with")
		}
		if res.AmountBaisa <= 0 {
			return fmt.Errorf("the onboarding order %s cost %d baisa; want its price, which sizes the voucher", res.OrderID, res.AmountBaisa)
		}
		admin := *cc.API
		st.admin = &admin
		omrs := (res.AmountBaisa*1_000 + open + 999_999) / 1_000_000 // whole OMR: the order again and the invoice
		ev["credit_omr"] = omrs
		body := map[string]any{"credit_omr": omrs, "description": "acceptance check " + walletCreditID + " " + period,
			"active": true, "max_redemptions": 1, "plan_tier": res.PlanID}
		r, err := admin.Do(ctx, http.MethodPost, "/api/v1/org/billing/vouchers/issue", body)
		if err != nil {
			return err
		}
		ev["http"] = r.Status
		if r.Status != http.StatusOK && r.Status != http.StatusCreated {
			return fmt.Errorf("POST /api/v1/org/billing/vouchers/issue: HTTP %d: %s", r.Status, api.Snippet(r.Body))
		}
		var v struct {
			Code string `json:"code"`
		}
		if err := r.JSON(&v); err != nil {
			return err
		}
		if v.Code == "" {
			return errors.New("the answer names no voucher code")
		}
		st.voucher = v.Code
		AtEnd(walletCreditID, func(ctx context.Context, rec StepRecorder) { c.cleanUp(ctx, cc, rec, st) })
		ev["voucher_last4"] = v.Code[max(0, len(v.Code)-4):]
		credited = omrs * 1_000_000
		st.sf = &storefront.Client{Base: base + "/api", Token: res.Token, HTTP: c.store}
		slug := walletCreditSlugPrefix + strings.ToLower(c.o.tag())
		apps := []string{}
		if res.AppID != "" {
			apps = append(apps, res.AppID)
		}
		domains, err := st.sf.PoolDomains(ctx)
		if err != nil {
			return err
		}
		org, err := st.sf.CreateOrg(ctx, storefront.OrgRequest{Slug: slug, Name: "Acceptance " + walletCreditID + " " + slug, PlanID: res.PlanID,
			Apps: apps, Addons: []string{}, PackageSKU: res.PackageSKU, ParentDomain: domains[0],
			AppConfigs: map[string]map[string]any{}, DeferLaunch: true})
		if err != nil {
			return err
		}
		if org.ID == "" {
			return fmt.Errorf("POST /api/tenant/orgs of %s answered no id", slug)
		}
		st.orgID, st.slug = org.ID, slug
		if org.Slug != "" {
			st.slug = org.Slug
		}
		ev["new_organization"] = st.slug
		// The onboarding's customer buys the same content once more, on purpose.
		co, err := st.sf.Checkout(ctx, storefront.CheckoutRequest{PlanID: res.PlanID, Apps: apps, Addons: []string{}, PackageSKU: res.PackageSKU,
			Topology: "single-region", OverageMode: "capped", TenantID: org.ID, PromoCode: v.Code, BesidesOrder: res.OrderID})
		if err != nil {
			return err
		}
		ev["new_order"], ev["order_baisa"] = co.OrderID, co.AmountBaisa
		if co.OrderID == "" || !co.PaidByCredit || co.SessionURL != "" {
			return fmt.Errorf("the checkout answered order %q, paid from credit %t and a payment page %q; want an order paid from credit and no payment page", co.OrderID, co.PaidByCredit, co.SessionURL)
		}
		cost = co.AmountBaisa * 1_000
		if credit+credited-cost < open {
			return fmt.Errorf("the order cost %s OMR, so the wallet holds %s OMR after it, less than the invoice's %s OMR; the voucher was sized for an order of %s OMR", omr(cost), omr(credit+credited-cost), omr(open), omr(res.AmountBaisa*1_000))
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, walletCreditID, 5, "within "+c.wait.String()+" the credited wallet settles the open invoice by one wallet payment whose reference is billing's debit, and the wallet holds the voucher less the order and the invoice (GET /api/v1/statements/{id}, GET /api/billing/balance)", func(ev Evidence) error {
		if _, err := poll(ctx, c.wait, c.every, func() (bool, string, error) {
			var s paidStatement
			if err := eng.Do(ctx, http.MethodGet, "/api/v1/statements/"+url.PathEscape(stmt), nil, &s); err != nil {
				return false, "statement " + stmt + " not read: " + err.Error(), nil
			}
			left, err := micro(s.Balance)
			if err != nil {
				return false, "", err
			}
			return s.Status == "paid" && left == 0, fmt.Sprintf("statement %s is %s with an open balance of %s OMR", stmt, s.Status, omr(left)), nil
		}); err != nil {
			return fmt.Errorf("the invoice is not paid after the wallet was credited: %w", err)
		}
		w, err := c.walletOf(ctx, base, res.Token)
		if err != nil {
			return err
		}
		want := credit + credited - cost - open
		ev["credit_omr"] = omr(*w.CreditMicro)
		if *w.CreditMicro != want {
			return fmt.Errorf("the wallet holds %s OMR; want %s OMR: %s held, plus the voucher's %s, less the order's %s and the invoice's %s", omr(*w.CreditMicro), omr(want), omr(credit), omr(credited), omr(cost), omr(open))
		}
		reason := "usage:chargeback:" + period
		var debits []walletEntry
		for _, e := range w.Entries {
			if !seen[e.ID] && e.Reason == reason {
				debits = append(debits, e)
			}
		}
		if len(debits) != 1 {
			return fmt.Errorf("the wallet lists %d new entries with reason %q after the invoice was paid; want the one debit of %s OMR", len(debits), reason, omr(open))
		}
		debit := debits[0]
		ev["debit"] = debit.ID
		if debit.AmountBaisa != -open/1_000 {
			return fmt.Errorf("the wallet's debit %s is %d baisa; want %d", debit.ID, debit.AmountBaisa, -open/1_000)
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
		if amount != open {
			return fmt.Errorf("the wallet payment of statement %s is %s OMR; want %s OMR, the invoice's open balance", stmt, omr(amount), omr(open))
		}
		return nil
	})
	return nil
}

// walletOf reads the wallet of the customer from the storefront. The token is
// the customer's and never goes into evidence.
func (c walletCreditCheck) walletOf(ctx context.Context, base, token string) (walletBalance, error) {
	return paidStatementCheck{store: c.store}.wallet(ctx, base, token)
}

// withdraw cancels the check's invoice when a failed step left it open and
// nothing paid it, and answers the status the invoice is left in. A paid
// invoice is final, and one partly paid stays for a sovereign-admin.
func (c walletCreditCheck) withdraw(ctx context.Context, eng *engine.Client, stmt string) (string, error) {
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
	in := map[string]any{"reason": walletCreditID + ": the check's invoice is withdrawn after a failed step"}
	if err := eng.Do(ctx, http.MethodPost, "/api/v1/statements/"+url.PathEscape(stmt)+"/cancel", in, &st); err != nil {
		return "", err
	}
	return st.Status, nil
}

// cleanUp runs at the end of the run: the owner and the platform delete the
// Organization of the second order, the voucher is revoked, and no region
// holds that Organization or its namespace after the wait for it to be gone.
// A delete that answers 404 found nothing to delete.
func (c walletCreditCheck) cleanUp(ctx context.Context, cc *CheckContext, rec StepRecorder, st *walletCreditState) {
	checkStep(rec, walletCreditID, 7, "the Organization of the second order is deleted by its owner (DELETE /api/tenant/orgs/{id}) and the platform (DELETE /api/v1/organizations/{id}), the voucher is revoked, and no region holds the Organization or its namespace after "+c.o.waits.gone.String(), func(ev Evidence) error {
		var errs []string
		if st.orgID != "" {
			ev["org_id"], ev["org_slug"] = st.orgID, st.slug
			var nf *storefront.Error
			if err := st.sf.DeleteOrg(ctx, st.orgID); err != nil && (!errors.As(err, &nf) || nf.Status != http.StatusNotFound) {
				errs = append(errs, "the owner's delete: "+err.Error())
			}
			path := "/api/v1/organizations/" + url.PathEscape(st.orgID)
			switch r, err := st.admin.Do(ctx, http.MethodDelete, path, nil); {
			case err != nil:
				errs = append(errs, "the platform's delete: "+err.Error())
			case r.Status == http.StatusNotFound || (r.Status >= 200 && r.Status <= 299):
				ev["platform_delete_http"] = r.Status
			default:
				errs = append(errs, fmt.Sprintf("the platform's delete: DELETE %s: HTTP %d %s", path, r.Status, api.Snippet(r.Body)))
			}
		}
		r, err := st.admin.Do(ctx, http.MethodDelete, "/api/v1/org/billing/vouchers/revoke/"+url.PathEscape(st.voucher), nil)
		switch {
		case err != nil:
			errs = append(errs, "revoke the voucher: "+err.Error())
		case r.Status != http.StatusNotFound && (r.Status < 200 || r.Status > 299):
			errs = append(errs, fmt.Sprintf("revoke the voucher: HTTP %d %s", r.Status, api.Snippet(r.Body)))
		default:
			ev["revoke_http"] = r.Status
		}
		if st.orgID != "" {
			left, err := c.o.leftovers(ctx, cc, st.slug)
			ev["left"] = left
			if err != nil {
				errs = append(errs, fmt.Sprintf("the Organization %s is not gone after %s: left %s", st.slug, c.o.waits.gone, strings.Join(left, ", ")))
			}
		}
		if len(errs) > 0 {
			return errors.New(strings.Join(errs, "; "))
		}
		return nil
	})
}
