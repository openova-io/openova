package store

import (
	"context"
	"database/sql"
)

// SetWalletLockHeld runs f while BookWalletAttempt holds the statement's row
// lock; the returned func removes it. Tests only.
func SetWalletLockHeld(f func(statementID string)) func() {
	walletLockHeld = f
	return func() { walletLockHeld = nil }
}

// SetWalletInvariantRead runs f in commitTx's transaction just before it
// reads an Organization's available credit; the returned func removes it.
// Tests only: f stands for a writer nobody thought of.
func SetWalletInvariantRead(f func(ctx context.Context, tx *sql.Tx, customerID string)) func() {
	walletInvariantRead = f
	return func() { walletInvariantRead = nil }
}
