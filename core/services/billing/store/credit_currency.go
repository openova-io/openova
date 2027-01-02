package store

import (
	"context"
	"database/sql"
	"fmt"
)

// CreditCurrency is the currency of credit that names no other one: a voucher
// issued without a currency, every row from before the column, and the wallet
// the engine settles invoices from (DebitWallet).
const CreditCurrency = "OMR"

// creditCurrencyMigrations: credit, a voucher and an order state the currency
// of their amounts. Every row there is was counted in CreditCurrency.
//
// The trigger sets the currency of two kinds of entry in the database, so no
// writer can change it on the way: the credit of a voucher is in the voucher's,
// an entry that reverses another is in that one's.
var creditCurrencyMigrations = []string{
	`ALTER TABLE promo_codes ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT '` + CreditCurrency + `'`,
	`ALTER TABLE credit_ledger ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT '` + CreditCurrency + `'`,
	`ALTER TABLE orders ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT '` + CreditCurrency + `'`,
	`CREATE OR REPLACE FUNCTION billing_credit_currency() RETURNS trigger AS $$
BEGIN
	IF NEW.metadata ? 'reverses' THEN
		NEW.currency := COALESCE((SELECT l.currency FROM credit_ledger l WHERE l.customer_id = NEW.customer_id AND l.id::text = NEW.metadata->'reverses'->>0), NEW.currency);
	ELSE
		NEW.currency := COALESCE((SELECT v.currency FROM promo_codes v WHERE 'promo:' || v.code = NEW.reason), NEW.currency);
	END IF;
	RETURN NEW;
END
$$ LANGUAGE plpgsql`,
	`CREATE OR REPLACE TRIGGER credit_ledger_currency BEFORE INSERT ON credit_ledger
		FOR EACH ROW WHEN (NEW.metadata ? 'reverses' OR NEW.reason LIKE 'promo:%') EXECUTE FUNCTION billing_credit_currency()`,
}

// CreditCurrencyError: the customer holds credit, or sent a voucher, in
// Currency, and the order is in another one. There is no exchange rate. The
// transaction rolled back: no order, no debit, and the voucher is not redeemed.
type CreditCurrencyError struct {
	Currency string
	// Voucher: it is the voucher sent with the order that is in Currency.
	Voucher bool
}

func (e *CreditCurrencyError) Error() string {
	return "store: the credit is in " + e.Currency + ", not in the currency of the order"
}

// CreditBalance is what a customer holds in one currency, in millionths of it.
type CreditBalance struct {
	Currency string
	Micro    int64
}

// CreditBalances returns the customer's balance in each currency he has an
// entry in. Amounts of two currencies are never added.
func (s *Store) CreditBalances(ctx context.Context, customerID string) ([]CreditBalance, error) {
	return creditBalances(ctx, s.db, customerID)
}

func creditBalances(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, customerID string) (balances []CreditBalance, err error) {
	rows, err := q.QueryContext(ctx,
		`SELECT currency, CAST(SUM(amount_omr) AS BIGINT) * 1000000 + CAST(SUM(amount_micro_omr) AS BIGINT)
		   FROM credit_ledger WHERE customer_id = $1 GROUP BY currency ORDER BY currency`, customerID)
	if err != nil {
		return nil, fmt.Errorf("store: credit balances: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var b CreditBalance
		if err := rows.Scan(&b.Currency, &b.Micro); err != nil {
			return nil, fmt.Errorf("store: credit balances: %w", err)
		}
		balances = append(balances, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: credit balances: %w", err)
	}
	return balances, nil
}

// shortOfCredit is the refusal of an order whose currency the balance does not
// cover. A customer who holds nothing in that currency, but credit in another
// one, is told that, not an amount that his credit seems to cover.
func shortOfCredit(ctx context.Context, tx *sql.Tx, customerID string, balance, missing int64) error {
	if balance <= 0 {
		held, err := creditBalances(ctx, tx, customerID)
		if err != nil {
			return err
		}
		for _, b := range held {
			if b.Micro > 0 {
				return &CreditCurrencyError{Currency: b.Currency}
			}
		}
	}
	return &InsufficientCreditError{MissingMicro: missing}
}
