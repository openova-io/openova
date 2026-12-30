package registrar

import (
	"context"
	"testing"
)

// TestTableActive holds validity to the table: a certificate is honoured only while the row of its
// client is active and ready and holds its thumbprint; a certificate in no row, a row set to
// suspended and a row the controller has not made ready are all refused, at the next read.
func TestTableActive(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	tb, err := OpenTable(ctx, f.url)
	if err != nil {
		t.Fatal(err)
	}
	defer tb.Close()
	put := func(desired, state string) {
		t.Helper()
		if err := f.s.Client(ctx, "acme.pay.bank", func(r ClientRow) ClientRow {
			r.PartnerID, r.ApplicationID, r.Thumbprint, r.Desired, r.State = "acme", "pay", "pin-1", desired, state
			return r
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, clientID, thumbprint string, want bool) {
		t.Helper()
		got, err := tb.Active(ctx, clientID, thumbprint)
		if err != nil || got != want {
			t.Fatalf("%s: active %v, %v; want %v", what, got, err, want)
		}
	}
	check("no row", "acme.pay.bank", "pin-1", false)
	put(StateActive, "requested")
	check("not made yet", "acme.pay.bank", "pin-1", false)
	put(StateActive, "ready")
	check("active and ready", "acme.pay.bank", "pin-1", true)
	check("a certificate in no row", "acme.pay.bank", "pin-2", false)
	check("another Organization's client", "acme.pay.other", "pin-1", false)
	put(StateSuspended, "ready")
	check("taken back", "acme.pay.bank", "pin-1", false)
	put(StateActive, "refused")
	check("refused by the controller", "acme.pay.bank", "pin-1", false)
	tb.Close()
	if _, err := tb.Active(ctx, "acme.pay.bank", "pin-1"); err == nil {
		t.Fatal("a closed table answered")
	}
}
