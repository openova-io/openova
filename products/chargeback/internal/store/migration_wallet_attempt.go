package store

// walletAttemptMigrationSQL turns a payment intent into the engine's durable
// record of a wallet debit it asks billing for (BSS-122): wallet_state is
// the attempt's state (empty on every other intent) and wallet_ledger_row
// the ledger row billing answered. The partial unique index is the one rule
// that allows at most ONE open attempt (requested, taken or mismatch) per
// statement: the database refuses the second, not a check in Go.
const walletAttemptMigrationSQL = `
ALTER TABLE payment_intents ADD COLUMN IF NOT EXISTS wallet_state TEXT
	CHECK (wallet_state IN ('requested','taken','booked','declined','mismatch'));
ALTER TABLE payment_intents ADD COLUMN IF NOT EXISTS wallet_ledger_row TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS payment_intents_one_open_wallet_attempt
	ON payment_intents (statement_id) WHERE wallet_state IN ('requested','taken','mismatch');
`

// walletAsksMigrationSQL adds what an attempt needs to END (BSS-122):
// wallet_asks counts the times billing was asked under the attempt's request
// id, incremented and COMMITTED before each ask, so a refusal that proves
// nothing on a retry (billing refused before it looked the request id up) is
// told from one on the first ask; released is the state a sovereign-admin
// closes a mismatch with when nothing is booked; wallet_order is the billing
// order looked up once before the attempt was written, sent on every ask. An
// attempt written before the count existed may have been asked: it counts as
// asked once; its blank order is looked up when it is asked again.
//
// A manual payment's reference is a person's free text and never a ledger
// row, so the two live in separate name spaces: payments_reference_idx keeps
// a reference unique per customer among the payments that are NOT wallet
// payments, and payments_wallet_row_idx keeps billing's ledger row unique
// per customer among the wallet payments. A manual payment whose reference
// is the text of billing's row no longer stops the debit's booking. Under
// the old index a manual and a wallet payment of one customer could never
// share a reference, so no data refuses the two new ones.
const walletAsksMigrationSQL = `
ALTER TABLE payment_intents ADD COLUMN IF NOT EXISTS wallet_asks INT NOT NULL DEFAULT 0;
ALTER TABLE payment_intents ADD COLUMN IF NOT EXISTS wallet_order TEXT NOT NULL DEFAULT '';
ALTER TABLE payment_intents DROP CONSTRAINT IF EXISTS payment_intents_wallet_state_check;
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_wallet_state_check
	CHECK (wallet_state IN ('requested','taken','booked','declined','mismatch','released'));
UPDATE payment_intents SET wallet_asks = 1 WHERE wallet_state IS NOT NULL AND wallet_asks = 0;
DROP INDEX IF EXISTS payments_reference_idx;
CREATE UNIQUE INDEX payments_reference_idx ON payments (customer_id, reference)
	WHERE reference <> '' AND gateway <> 'wallet';
CREATE UNIQUE INDEX IF NOT EXISTS payments_wallet_row_idx ON payments (customer_id, reference)
	WHERE gateway = 'wallet';
`

// MigrationWalletAsks is the schema_migrations version of walletAsksMigrationSQL,
// located by content so a migration appended after it cannot move it; its
// test stands a database holding attempts of the shape before it.
var MigrationWalletAsks = func() int {
	for i, m := range migrations {
		if m == walletAsksMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()
