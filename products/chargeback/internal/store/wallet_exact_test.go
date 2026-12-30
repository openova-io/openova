package store

import (
	"errors"
	"math/big"
	"testing"
)

// For an Organization whose wallet is in billing (exact) an allocation is
// the amount itself or a refusal by any fraction over; every other customer
// keeps the tolerance: below half a minor unit over is clipped, half a unit
// or more is a conflict.
func TestAllocationIsExactForTheWallet(t *testing.T) {
	if _, err := allocationFor(rat("7.000"), rat("7.0004"), "OMR", true); !errors.Is(err, ErrWalletOwnedByCommerce) {
		t.Errorf("exact 7.0004 against 7.000 = %v, want refused for the wallet", err)
	}
	if got, err := allocationFor(rat("7.000"), rat("7.000"), "OMR", true); err != nil || got.Cmp(rat("7")) != 0 {
		t.Errorf("exact 7.000 against 7.000 = %v, %v, want 7", got, err)
	}
	if got, err := allocationFor(rat("7.000"), rat("3"), "OMR", true); err != nil || got.Cmp(rat("3")) != 0 {
		t.Errorf("exact 3 against 7.000 = %v, %v, want 3", got, err)
	}
	if got, err := allocationFor(rat("7.000"), rat("7.0004"), "OMR", false); err != nil || got.Cmp(rat("7")) != 0 {
		t.Errorf("external 7.0004 against 7.000 = %v, %v, want clipped to 7", got, err)
	}
	if _, err := allocationFor(rat("7.000"), rat("7.0005"), "OMR", false); !errors.Is(err, ErrConflict) {
		t.Errorf("external 7.0005 against 7.000 = %v, want a conflict", err)
	}
}

func TestCreditNoteIsNotClippedForTheWallet(t *testing.T) {
	if _, err := noteApplied(rat("7.0004"), rat("7.000"), true); !errors.Is(err, ErrWalletOwnedByCommerce) {
		t.Errorf("exact note 7.0004 against 7.000 = %v, want refused for the wallet", err)
	}
	if got, err := noteApplied(rat("7.000"), rat("7.000"), true); err != nil || got.Cmp(rat("7")) != 0 {
		t.Errorf("exact note 7.000 against 7.000 = %v, %v, want 7", got, err)
	}
	if got, err := noteApplied(rat("9"), rat("7.000"), false); err != nil || got.Cmp(rat("7")) != 0 {
		t.Errorf("external note 9 against 7.000 = %v, %v, want 7 applied, the rest as credit", got, err)
	}
}

// The wallet's minor unit is named beside its currency and agrees with the
// currency's digits.
func TestWalletMinorUnit(t *testing.T) {
	unit := new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(minorUnitDigits(WalletCurrency))), nil))
	if rat(WalletMinorUnit).Cmp(unit) != 0 {
		t.Errorf("WalletMinorUnit %s, want %s for %s", WalletMinorUnit, unit.FloatString(6), WalletCurrency)
	}
	for amount, whole := range map[Decimal]bool{"7.000": true, "7.0004": false, " 7 ": true, "7.000000": true, "0.001": true, "0.0015": false, "abc": false, "": false} {
		if got := WalletWholeMinorUnits(amount); got != whole {
			t.Errorf("WalletWholeMinorUnits(%q) = %v, want %v", amount, got, whole)
		}
	}
}

// The wallet's currency is matched case- and space-insensitively, and only
// as a whole code.
func TestWalletCurrencyMatches(t *testing.T) {
	for currency, match := range map[string]bool{"OMR": true, "omr": true, " Omr ": true, "OMR USD": false, " USD ": false, "OMRX": false, "": false} {
		if got := WalletCurrencyMatches(currency); got != match {
			t.Errorf("WalletCurrencyMatches(%q) = %v, want %v", currency, got, match)
		}
	}
}
