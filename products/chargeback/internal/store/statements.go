package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

const statementColumns = `st.id, st.customer_id, to_char(st.period_start, 'YYYY-MM-DD'), to_char(st.period_end, 'YYYY-MM-DD'), st.currency,
	st.subtotal::text, st.tax_rate::text, st.tax::text, st.total::text, st.status, st.issued_at, st.created_at, c.name,
	COALESCE(st.discount_total, 0)::text, st.discount_detail, st.discount_rule,
	st.invoice_number, st.external_invoice_ref, st.po_reference, st.payment_terms_days, st.due_at, st.sent_at, st.paid_at, st.cancelled_at, st.cancel_reason,
	COALESCE((SELECT sum(a.amount) FROM invoice_allocations a JOIN payments p ON p.id = a.payment_id WHERE a.statement_id = st.id AND p.status = 'received'), 0)::numeric(20,6)::text,
	COALESCE((SELECT sum(a.amount) FROM invoice_allocations a WHERE a.statement_id = st.id AND a.credit_note_id IS NOT NULL), 0)::numeric(20,6)::text,
	st.tax_snapshot, st.tax_lines, st.tax_audit,
	st.partner_id, COALESCE(p.name, ''), c.party_kind, st.statement_kind, st.buy_total::text, st.margin_total::text,
	st.disputed_at, st.dispute_reason,
	st.contract_id, COALESCE(ct.name, ''), st.cost_centre_lines`

// statementFrom is the FROM every statement query shares: the customer (or
// the partner's party) the statement bills and, when there is one, the
// partner it belongs to (DESIGN.md §13).
const statementFrom = ` FROM statements st JOIN customers c ON c.id = st.customer_id LEFT JOIN partners p ON p.id = st.partner_id LEFT JOIN contracts ct ON ct.id = st.contract_id`

func scanStatement(row interface{ Scan(...any) error }) (Statement, error) {
	var st Statement
	var sub, rate, tax, total, disc string
	var issued sql.NullTime
	var detail, snapshot, taxLines, taxAudit, costCentreLines []byte
	var rule, invoiceNo, externalRef sql.NullString
	var terms sql.NullInt64
	var due, sent, paidAt, cancelled sql.NullTime
	var paid, credited string
	var partner, buy, margin, contract sql.NullString
	var disputed sql.NullTime
	if err := row.Scan(&st.ID, &st.CustomerID, &st.PeriodStart, &st.PeriodEnd, &st.Currency, &sub, &rate, &tax, &total, &st.Status, &issued, &st.CreatedAt, &st.CustomerName, &disc, &detail, &rule,
		&invoiceNo, &externalRef, &st.PORef, &terms, &due, &sent, &paidAt, &cancelled, &st.CancelReason, &paid, &credited, &snapshot, &taxLines, &taxAudit,
		&partner, &st.PartnerName, &st.PartyKind, &st.Kind, &buy, &margin, &disputed, &st.DisputeReason, &contract, &st.ContractName, &costCentreLines); err != nil {
		return st, mapErr(err)
	}
	st.DisputedAt = timePtr(disputed)
	st.ContractID = strPtr(contract)
	st.PartnerID = strPtr(partner)
	st.BuyTotal, st.MarginTotal = decPtr(buy), decPtr(margin)
	if st.PartnerID == nil {
		// A direct customer's statement carries no partner keys at all.
		st.PartyKind, st.Kind = "", ""
	}
	if len(snapshot) > 0 && string(snapshot) != "null" {
		var ts TaxSnapshot
		if json.Unmarshal(snapshot, &ts) == nil {
			st.TaxSnapshot = &ts
		}
	}
	// The per-rule tax summary and the determination audit (DESIGN.md §17),
	// both frozen by the rating run.
	st.TaxLines, _ = decodeTaxLines(taxLines)
	st.TaxAudit = decodeTaxAudit(taxAudit)
	// The cost-centre breakdown (DESIGN.md §19), frozen by the same run. It
	// is a showback dimension: nothing below is derived from it.
	st.CostCentreLines = decodeCostCentreLines(costCentreLines)
	st.Subtotal, st.TaxRate, st.Tax, st.Total = Decimal(sub), Decimal(rate), Decimal(tax), Decimal(total)
	st.DiscountTotal = Decimal(disc)
	if len(detail) > 0 && string(detail) != "null" {
		st.DiscountDetail = detail
	}
	st.DiscountRule = rule.String
	st.IssuedAt = timePtr(issued)
	// Post-paid invoicing (DESIGN.md §8): the invoice fields, the payments
	// total, and the two values derived from them — balance and the
	// overdue-aware status, both computed here so they can never drift from
	// the ledger they are read out of.
	st.InvoiceNumber = invoiceNo.String
	st.ExternalInvoiceRef = externalRef.String
	if terms.Valid {
		v := int(terms.Int64)
		st.PaymentTermsDays = &v
	}
	st.DueAt, st.SentAt, st.PaidAt, st.CancelledAt = timePtr(due), timePtr(sent), timePtr(paidAt), timePtr(cancelled)
	st.Paid = Decimal(paid)
	st.Credited = Decimal(credited)
	st.Balance = st.OutstandingAt()
	st.EffectiveStatus = st.EffectiveStatusAt(time.Now().UTC())
	return st, nil
}

// StatementDraft is the computed statement a rating run writes.
type StatementDraft struct {
	CustomerID  string
	PeriodStart time.Time
	PeriodEnd   time.Time
	Currency    string
	Subtotal    Decimal
	TaxRate     Decimal
	Tax         Decimal
	Total       Decimal
	Lines       []RatedLine
	// #6862 — what the discounts took off, and their breakdown. Frozen with
	// the statement so a campaign that later ends cannot change an issued bill.
	Discount         Decimal
	AppliedDiscounts any
	// DiscountRule names the combination rule the run applied (DESIGN.md
	// §2.11); recorded on the statement so an issued bill states it.
	DiscountRule string
	// The partner keys (DESIGN.md §13). PartnerID is the customer's
	// partner (a customer statement) or the partner billed (a wholesale or
	// commission statement, whose CustomerID is the partner's party); Kind
	// defaults to customer; BuyTotal / MarginTotal are the derived figures.
	PartnerID   *string
	Kind        string
	BuyTotal    *Decimal
	MarginTotal *Decimal
	// ContractID is the agreement the period was rated under (DESIGN.md
	// §15.3) — the allowances, tiers, commitments and minimum that shaped
	// these lines. nil when the customer has no active contract.
	ContractID *string
	// TaxLines is the per-rule tax summary (DESIGN.md §17): one row per tax
	// rule that applied, whose Tax figures sum to Tax exactly. Empty on a
	// run that resolved a single rate for the whole statement, which is
	// every run made before §17 and every customer with no tax profile.
	TaxLines []TaxLine
	// TaxAudit is every determination that was not the plain reading of the
	// rule table — an expired exemption certificate above all.
	TaxAudit []string
	// CostCentreLines is the per-cost-centre breakdown (DESIGN.md §19): the
	// statement's OWN net, discount and tax apportioned across the customer's
	// cost centres by the largest-remainder method, so each column sums back
	// to the statement's figure exactly. Nothing here changes what is
	// charged — it is a showback dimension over an amount already computed.
	CostCentreLines []CostCentreLine
}

// WriteDraftStatement upserts a draft for (customer, period) and replaces its
// lines. An issued statement for the period is left untouched (ErrConflict).
func (s *Store) WriteDraftStatement(ctx context.Context, d StatementDraft) (Statement, error) {
	if err := s.RefuseWhileWaiting(ctx); err != nil {
		return Statement{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Statement{}, err
	}
	defer tx.Rollback()
	if d.Kind == "" {
		d.Kind = StatementKindCustomer
	}
	var existingID, status string
	err = tx.QueryRowContext(ctx, `SELECT id, status FROM statements WHERE customer_id = $1 AND period_start = $2 FOR UPDATE`, d.CustomerID, d.PeriodStart).Scan(&existingID, &status)
	switch {
	case err == sql.ErrNoRows:
		if err := tx.QueryRowContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, currency, subtotal, tax_rate, tax, total, status, discount_total, discount_detail, discount_rule, partner_id, statement_kind, buy_total, margin_total, contract_id, tax_lines, tax_audit, cost_centre_lines)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'draft', $9::numeric, $10, $11, $12, $13, $14::numeric, $15::numeric, $16, $17, $18, $19) RETURNING id`,
			d.CustomerID, d.PeriodStart, d.PeriodEnd, d.Currency, string(d.Subtotal), string(d.TaxRate), string(d.Tax), string(d.Total), discountOrZero(d.Discount), discountDetailJSON(d.AppliedDiscounts), nullStr(&d.DiscountRule),
			nullStr(d.PartnerID), d.Kind, nullDec(d.BuyTotal), nullDec(d.MarginTotal), nullStr(d.ContractID), taxLinesJSON(d.TaxLines), taxAuditJSON(d.TaxAudit), costCentreLinesJSON(d.CostCentreLines)).Scan(&existingID); err != nil {
			return Statement{}, mapErr(err)
		}
	case err != nil:
		return Statement{}, mapErr(err)
	case status != StatusDraft:
		// Anything past draft is a document the customer has: an issued
		// invoice, one that was sent, paid or voided. Re-rating the period
		// must never rewrite it.
		// the hold (BSS-122): ReRate
		if err := walletHoldTx(ctx, tx, existingID); err != nil {
			return Statement{}, err
		}
		return Statement{}, fmt.Errorf("%w: statement for this period is already %s", ErrConflict, status)
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE statements SET period_end = $2, currency = $3, subtotal = $4, tax_rate = $5, tax = $6, total = $7, discount_total = $8::numeric, discount_detail = $9, discount_rule = $10,
			partner_id = $11, statement_kind = $12, buy_total = $13::numeric, margin_total = $14::numeric, contract_id = $15, tax_lines = $16, tax_audit = $17, cost_centre_lines = $18, created_at = now() WHERE id = $1`,
			existingID, d.PeriodEnd, d.Currency, string(d.Subtotal), string(d.TaxRate), string(d.Tax), string(d.Total), discountOrZero(d.Discount), discountDetailJSON(d.AppliedDiscounts), nullStr(&d.DiscountRule),
			nullStr(d.PartnerID), d.Kind, nullDec(d.BuyTotal), nullDec(d.MarginTotal), nullStr(d.ContractID), taxLinesJSON(d.TaxLines), taxAuditJSON(d.TaxAudit), costCentreLinesJSON(d.CostCentreLines)); err != nil {
			return Statement{}, mapErr(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rated_lines WHERE statement_id = $1`, existingID); err != nil {
			return Statement{}, mapErr(err)
		}
	}
	for _, l := range d.Lines {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rated_lines (statement_id, customer_id, source_id, sku, quantity, unit, unit_price, amount, resource_count, end_customer_id, list_unit_price, list_amount, buy_amount, net_amount, tax_category, tax_rule_id, description, service_period_start, service_period_end)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::numeric, $12::numeric, $13::numeric, $14::numeric, $15, $16, $17, $18::date, $19::date)`,
			existingID, d.CustomerID, nullStr(l.SourceID), l.SKU, string(l.Quantity), l.Unit, string(l.UnitPrice), string(l.Amount), l.ResourceCount,
			nullStr(l.EndCustomerID), nullDec(l.ListUnitPrice), nullDec(l.ListAmount), nullDec(l.BuyAmount), nullDec(l.NetAmount), l.TaxCategory, l.TaxRuleID, l.Description,
			nullDay(l.ServiceFrom), nullDay(l.ServiceTo)); err != nil {
			return Statement{}, mapErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Statement{}, err
	}
	return s.GetStatement(ctx, OperatorScope, existingID)
}

// ListStatements returns a customer's statements, newest period first.
func (s *Store) ListStatements(ctx context.Context, scope Scope, customerID string) ([]Statement, error) {
	if !scope.Allows(customerID) {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+statementColumns+statementFrom+` WHERE st.customer_id = $1 ORDER BY st.period_start DESC`, customerID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []Statement{}
	for rows.Next() {
		st, err := scanStatement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ListAllStatements returns statements across customers (operator), newest first.
func (s *Store) ListAllStatements(ctx context.Context, period string) ([]Statement, error) {
	q := `SELECT ` + statementColumns + statementFrom
	var args []any
	if period != "" {
		q += ` WHERE to_char(st.period_start, 'YYYY-MM') = $1`
		args = append(args, period)
	}
	q += ` ORDER BY st.period_start DESC, c.name`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []Statement{}
	for rows.Next() {
		st, err := scanStatement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ListStatementsInScope returns the statements of every customer a scope
// may read — a partner principal's customers and its own party (DESIGN.md
// §13) — newest period first. The operator scope reads them all.
func (s *Store) ListStatementsInScope(ctx context.Context, scope Scope, period string) ([]Statement, error) {
	if scope.Operator {
		return s.ListAllStatements(ctx, period)
	}
	q := `SELECT ` + statementColumns + statementFrom + ` WHERE st.customer_id::text = ANY($1)`
	args := []any{pq.Array(scope.Set())}
	if period != "" {
		q += ` AND to_char(st.period_start, 'YYYY-MM') = $2`
		args = append(args, period)
	}
	q += ` ORDER BY st.period_start DESC, c.name`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []Statement{}
	for rows.Next() {
		st, err := scanStatement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// GetStatement returns a statement with lines, inside the scope.
func (s *Store) GetStatement(ctx context.Context, scope Scope, id string) (Statement, error) {
	st, err := scanStatement(s.db.QueryRowContext(ctx, `SELECT `+statementColumns+statementFrom+` WHERE st.id = $1`, id))
	if err != nil {
		return st, err
	}
	if !scope.Allows(st.CustomerID) {
		return Statement{}, ErrNotFound
	}
	if st.Lines, err = s.statementLines(ctx, id); err != nil {
		return st, err
	}
	// The payment history behind Paid/Balance (DESIGN.md §8). Only the
	// single-statement document carries it; the list documents carry the
	// totals alone.
	pays, err := s.statementPayments(ctx, id)
	if err != nil {
		return st, err
	}
	st.Payments = pays
	// The e-invoicing state (DESIGN.md §17): built, signed, archived,
	// submitted or not submitted with the reason. Absent entirely on a
	// Sovereign that has configured no profile.
	if state, err := s.eInvoiceState(ctx, id); err != nil {
		return st, err
	} else if state != nil {
		st.EInvoice = state
	}
	// And the credit notes behind Credited (DESIGN.md §9.3).
	if ratOf(st.Credited).Sign() > 0 || st.Status == StatusCancelled {
		notes, err := s.listCreditNotes(ctx, `n.statement_id = $1`, id)
		if err != nil {
			return st, err
		}
		st.CreditNotes = notes
	}
	return st, nil
}

// statementLines reads a statement's rated lines, in the order the invoice
// prints them: the end customer (on a partner statement), then the SKU, then
// the source, then the period the line pays for, earliest first (a
// package's month above the next month billed in advance; a line that names
// no period pays for the statement's own and comes first), and last the
// order the rating run wrote the lines in. That is a total order: two lines
// of one package on one Source tie on everything before the period, and SQL
// returns tied rows in no fixed order.
func (s *Store) statementLines(ctx context.Context, id string) ([]RatedLine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.statement_id, l.customer_id, l.source_id, l.sku, l.quantity::text, l.unit, l.unit_price::text, l.amount::text, l.resource_count,
			l.end_customer_id, COALESCE(ec.name, ''), l.list_unit_price::text, l.list_amount::text, l.buy_amount::text, l.net_amount::text, l.tax_category, l.tax_rule_id, l.description, l.service_period_start, l.service_period_end
		FROM rated_lines l LEFT JOIN customers ec ON ec.id = l.end_customer_id WHERE l.statement_id = $1
		ORDER BY ec.name, l.sku, l.source_id, l.service_period_start NULLS FIRST, l.id`, id)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	lines := []RatedLine{}
	for rows.Next() {
		var l RatedLine
		var src, endCustomer, lup, lam, buy, net sql.NullString
		var q, up, amt string
		var svcFrom, svcTo sql.NullTime
		if err := rows.Scan(&l.ID, &l.StatementID, &l.CustomerID, &src, &l.SKU, &q, &l.Unit, &up, &amt, &l.ResourceCount, &endCustomer, &l.EndCustomerName, &lup, &lam, &buy, &net, &l.TaxCategory, &l.TaxRuleID, &l.Description, &svcFrom, &svcTo); err != nil {
			return nil, err
		}
		l.ServiceFrom, l.ServiceTo = timePtr(svcFrom), timePtr(svcTo)
		l.SourceID = strPtr(src)
		l.Quantity, l.UnitPrice, l.Amount = Decimal(q), Decimal(up), Decimal(amt)
		l.EndCustomerID = strPtr(endCustomer)
		l.ListUnitPrice, l.ListAmount, l.BuyAmount, l.NetAmount = decPtr(lup), decPtr(lam), decPtr(buy), decPtr(net)
		lines = append(lines, l)
	}
	return lines, rows.Err()
}

// StatementsUnderContract returns every statement rated under the contract
// (DESIGN.md §15.10), newest period first, each with its rated lines — what
// the contract page derives the period's consumption and true-up from. The
// payments, credit notes and e-invoice state of each statement are left to
// GetStatement: the contract page reads what the agreement did to the
// numbers, not how the invoice was settled.
func (s *Store) StatementsUnderContract(ctx context.Context, scope Scope, contractID string) ([]Statement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+statementColumns+statementFrom+` WHERE st.contract_id = $1 ORDER BY st.period_start DESC`, contractID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []Statement{}
	for rows.Next() {
		st, err := scanStatement(rows)
		if err != nil {
			return nil, err
		}
		if !scope.Allows(st.CustomerID) {
			return nil, ErrNotFound
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Lines, err = s.statementLines(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// IssueStatement flips a draft to issued (idempotent on already-issued).
func (s *Store) IssueStatement(ctx context.Context, id string) (Statement, error) {
	st, _, err := s.IssueStatementOnce(ctx, id)
	return st, err
}

// IssueStatementOnce flips a draft to issued and reports whether THIS call
// made the transition. A second call on an issued statement returns it
// unchanged with transitioned = false, which is what lets the API mail the
// customer exactly once: the notification rides on the draft → issued edge,
// not on the request.
//
// Issuing is where a statement becomes an INVOICE (DESIGN.md §8). In the
// SAME transaction that flips the status it takes the next invoice number of
// the calendar year, copies the purchase-order reference and payment terms
// the invoice must quote, and computes the due date from them. Number and
// status therefore commit together: a concurrent issue cannot duplicate a
// number, and a transaction that rolls back leaves no hole in the sequence.
//
// Since DESIGN.md §9 the same transaction also freezes the TAX SNAPSHOT,
// posts the invoice DEBIT on the customer's ledger, and — for a prepaid
// customer, or one with auto_apply_credit — settles the invoice from the
// account's available credit, oldest credit first.
func (s *Store) IssueStatementOnce(ctx context.Context, id string) (st Statement, transitioned bool, err error) {
	return s.issueStatementOnce(ctx, id, "")
}

// IssueStatementOnceBy is IssueStatementOnce with the actor the ledger names.
func (s *Store) IssueStatementOnceBy(ctx context.Context, id, actor string) (st Statement, transitioned bool, err error) {
	return s.issueStatementOnce(ctx, id, actor)
}

func (s *Store) issueStatementOnce(ctx context.Context, id, actor string) (st Statement, transitioned bool, err error) {
	if err := s.RefuseWhileWaiting(ctx); err != nil {
		return Statement{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Statement{}, false, err
	}
	defer tx.Rollback()
	var status, poRef, customerID, currency, rate, total, paymentModel, kind, custKind string
	var terms sql.NullInt64
	var custPO string
	var custTerms int
	var autoApply bool
	err = tx.QueryRowContext(ctx, `SELECT st.status, st.po_reference, st.payment_terms_days, c.po_reference, c.payment_terms_days,
		st.customer_id, st.currency, st.tax_rate::text, st.total::text, COALESCE(c.payment_model, ''), c.auto_apply_credit, st.statement_kind, c.kind
		FROM statements st JOIN customers c ON c.id = st.customer_id WHERE st.id = $1 FOR UPDATE OF st`, id).
		Scan(&status, &poRef, &terms, &custPO, &custTerms, &customerID, &currency, &rate, &total, &paymentModel, &autoApply, &kind, &custKind)
	if err != nil {
		return Statement{}, false, mapErr(err)
	}
	switch {
	case status == StatusIssued:
		// Already issued: idempotent, and the number it was given stands.
	case status != StatusDraft:
		return Statement{}, false, refuseTransition(status, StatusIssued)
	default:
		// The statement's own override wins; otherwise the customer's
		// standing purchase order and terms are copied onto the invoice, so
		// what the customer receives is fixed at issue and cannot change
		// later when the customer record does.
		if poRef == "" {
			poRef = custPO
		}
		// The customer's column is NOT NULL and defaults to net-30, so it is
		// authoritative as it stands: a stored 0 means due on receipt, not
		// "unset". A per-statement override, when the operator set one,
		// wins over it.
		days := custTerms
		if days < 0 {
			days = DefaultPaymentTermsDays
		}
		if terms.Valid {
			days = int(terms.Int64)
		}
		settings, err := billingSettingsTx(ctx, tx)
		if err != nil {
			return Statement{}, false, err
		}
		number, err := nextInvoiceNumber(ctx, tx, settings.InvoicePrefix)
		if err != nil {
			return Statement{}, false, err
		}
		// The tax snapshot (DESIGN.md §9.4): what the invoice says about
		// tax is fixed now and never recomputed.
		snap, err := taxSnapshotWithRulesTx(ctx, tx, id, customerID, Decimal(rate), settings)
		if err != nil {
			return Statement{}, false, err
		}
		snapJSON, _ := json.Marshal(snap)
		now := s.now().UTC()
		if _, err := tx.ExecContext(ctx, `UPDATE statements SET status = 'issued', issued_at = COALESCE(issued_at, $5),
			invoice_number = $2, po_reference = $3, payment_terms_days = $4,
			due_at = COALESCE(issued_at, $5) + make_interval(days => $4), tax_snapshot = $6
			WHERE id = $1 AND status = 'draft'`, id, number, poRef, days, now, snapJSON); err != nil {
			return Statement{}, false, mapErr(err)
		}
		switch {
		case kind == StatementKindCommission && ratOf(Decimal(total)).Sign() > 0:
			// A commission statement is money WE owe the partner (DESIGN.md
			// §13, agent model): a CREDIT on the party's ledger, with
			// the statement's number as its reference. Nothing is collected.
			if err := postEntry(ctx, tx, AccountEntry{CustomerID: customerID, Kind: EntryCommission, Amount: negate(Decimal(total)), Currency: currency, StatementID: id, Reference: number, EnteredAt: now, EnteredBy: actor}); err != nil {
				return Statement{}, false, err
			}
		case ratOf(Decimal(total)).Sign() > 0:
			// The receivable, on the ledger (DESIGN.md §9.1).
			if err := postEntry(ctx, tx, AccountEntry{CustomerID: customerID, Kind: EntryInvoice, Amount: Decimal(total), Currency: currency, StatementID: id, Reference: number, EnteredAt: now, EnteredBy: actor}); err != nil {
				return Statement{}, false, err
			}
			// Prepaid settles from the balance at issue; a postpaid customer
			// who asked for it gets the same (DESIGN.md §9.5). Otherwise the
			// invoice is left due on terms and credit is applied when the
			// customer chooses.
			// An Organization whose wallet commerce owns keeps no credit here
			// (postAccountCreditTx): its statement is settled from that wallet
			// by the settle path, never from engine credit, so earlier credit
			// is not consumed silently at issue.
			walletInBilling := s.walletInBilling(custKind)
			if (paymentModel == PaymentModelPrepaid || autoApply) && !walletInBilling {
				if _, err := s.applyCreditTx(ctx, tx, customerID, id, actor, now); err != nil {
					return Statement{}, false, err
				}
			}
		}
		transitioned = true
	}
	if err := tx.Commit(); err != nil {
		return Statement{}, false, err
	}
	st, err = s.GetStatement(ctx, OperatorScope, id)
	if err != nil {
		return Statement{}, false, err
	}
	return st, transitioned, nil
}

// LastPeriodTotal sums the totals of the most recent statement period.
func (s *Store) LastPeriodTotal(ctx context.Context) (period string, total Decimal, count int, err error) {
	var p sql.NullString
	var t sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT to_char(period_start, 'YYYY-MM'), sum(total)::text, count(*) FROM statements
		WHERE period_start = (SELECT max(period_start) FROM statements) GROUP BY period_start`).Scan(&p, &t, &count)
	if err == sql.ErrNoRows {
		return "", "0", 0, nil
	}
	if err != nil {
		return "", "", 0, mapErr(err)
	}
	return p.String, Decimal(t.String), count, nil
}

// discountOrZero renders a discount for SQL; an empty Decimal is 0, not NULL,
// so `subtotal + tax = total` arithmetic downstream never meets a NULL.
func discountOrZero(d Decimal) string {
	if strings.TrimSpace(string(d)) == "" {
		return "0"
	}
	return string(d)
}

// discountDetailJSON stores the per-discount breakdown, or SQL NULL when none
// applied — an empty array and "no discounts" should not read the same.
func discountDetailJSON(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	if string(b) == "null" || string(b) == "[]" {
		return nil
	}
	return b
}

// DeleteDraftStatement removes a draft and its rated lines (cascade). An
// issued statement is refused with ErrConflict: it is the bill the customer
// received, and the next run for the period must still see it as issued.
func (s *Store) DeleteDraftStatement(ctx context.Context, id string) error {
	if err := s.RefuseWhileWaiting(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM statements WHERE id = $1 FOR UPDATE`, id).Scan(&status); err != nil {
		return mapErr(err)
	}
	if status != StatusDraft {
		return fmt.Errorf("%w: statement is %s; only drafts can be deleted", ErrConflict, status)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM statements WHERE id = $1`, id); err != nil {
		return mapErr(err)
	}
	return tx.Commit()
}

// nullDay renders an optional day for a DATE column.
func nullDay(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format("2006-01-02")
}
