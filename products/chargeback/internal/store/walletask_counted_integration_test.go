package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestIntegrationWalletAskIsCountedBeforeBillingIsCalled: the count of asks is
// committed before billing is called, so a reader on another connection sees
// it while the call runs, and a call that ends without an answer leaves the
// ask counted. Without the commit, a lost answer would leave a later NOT-LOOKED
// judged as the only ask there was, and the attempt declined although an
// earlier call may have taken the amount.
func TestIntegrationWalletAskIsCountedBeforeBillingIsCalled(t *testing.T) {
	st, _, d := walletStatement(t, "4.000000")
	ctx := context.Background()
	a := attemptIn(t, st, d.ID, store.AttemptRequested)
	for want := 1; want <= 2; want++ {
		seen := -1
		got, err := st.AskWallet(ctx, a.ID, "gateway:wallet", func(asked store.WalletAttempt) (store.WalletAnswer, error) {
			if err := st.DB().QueryRow(`SELECT wallet_asks FROM payment_intents WHERE id = $1`, a.ID).Scan(&seen); err != nil {
				t.Errorf("reading the count during the call: %v", err)
			}
			if asked.Asks != want {
				t.Errorf("billing is asked with the count %d; want %d", asked.Asks, want)
			}
			return store.WalletAnswer{}, errors.New("billing did not answer")
		})
		if err != nil {
			t.Fatalf("ask %d: %v", want, err)
		}
		if seen != want {
			t.Fatalf("ask %d: another connection read the count %d during billing's call; want %d committed before the call", want, seen, want)
		}
		if got.State != store.AttemptRequested || got.Asks != want {
			t.Fatalf("ask %d without an answer: the attempt is %s after %d asks; want requested after %d", want, got.State, got.Asks, want)
		}
	}
}
