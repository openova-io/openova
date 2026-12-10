package token

import (
	"context"
	"errors"
	"testing"
)

// TestValidityIsTheRegistrarsTable holds rule T7's allow-list: a certificate of the partner
// authority is honoured only while an active and ready row of the Organization's registrar table
// holds its thumbprint, and only for a client of the Organization whose URI names it.
func TestValidityIsTheRegistrarsTable(t *testing.T) {
	w := newWorld(t)
	request := func(claims map[string]any, thumbprint string, names []string) error {
		_, err := w.checker.Check(context.Background(), Request{JWS: mint(realmKey, w.header(), claims),
			Thumbprint: thumbprint, URIs: names, Operation: customerOp()})
		return err
	}
	wantPass(t, request(w.claims(), pin, uris))

	// A certificate the authority signed but no row holds (never recorded) gets nothing, though the
	// definitions pin it and the token is bound to it.
	other := Thumbprint([]byte("a certificate signed and never recorded"))
	w.partners[client] = Application{PartnerState: "approved", Pins: []string{pin, other}, Products: []string{"accounts", "events"}}
	claims := edit(w.claims(), map[string]any{"cnf": map[string]any{"x5t#S256": other}})
	wantRule(t, request(claims, other, uris), "T7")

	// Taking a certificate back is its row's state: the next call is refused at once.
	w.table.rows[[2]string{client, pin}] = false
	wantRule(t, request(w.claims(), pin, uris), "T7")
	w.table.rows[[2]string{client, pin}] = true
	wantPass(t, request(w.claims(), pin, uris))

	// The certificate must carry exactly the URI of its client in this Organization.
	for name, names := range map[string][]string{
		"no URI":              nil,
		"another Org's URI":   {PartnerURI("other", "acme-pay", "wallet")},
		"another client's":    {PartnerURI("bank", "acme-pay", "view")},
		"a second URI":        {uris[0], PartnerURI("bank", "acme-pay", "view")},
		"the shared role URI": {"urn:openova:partner-client:bank:fingate-registrar"},
	} {
		if err := request(w.claims(), pin, names); err == nil {
			t.Fatalf("%s: the call was accepted", name)
		} else {
			wantRule(t, err, "T7")
		}
	}

	// A client of another Organization is refused here, even with a row, with its own URI and with
	// the URI of the same partner and application in this Organization (only the namespace of the
	// client identifier refuses that last one).
	foreign := "acme-pay.wallet.other"
	w.partners[foreign] = w.partners[client]
	w.table.rows[[2]string{foreign, pin}] = true
	for _, names := range [][]string{{PartnerURI("other", "acme-pay", "wallet")}, uris} {
		wantRule(t, request(edit(w.claims(), map[string]any{"client_id": foreign}), pin, names), "T7")
	}

	// A table that cannot be read refuses the call as an error, never as an answer.
	w.table.err = errors.New("the database is down")
	err := request(w.claims(), pin, uris)
	var e *Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("an unreadable table: %v", err)
	}
}

// TestCheckNeedsTheTable refuses a checker for Check without the table or the namespace.
func TestCheckNeedsTheTable(t *testing.T) {
	w := newWorld(t)
	cfg := w.checker.cfg
	for name, change := range map[string]func(*Config){
		"no table":     func(c *Config) { c.Table = nil },
		"no namespace": func(c *Config) { c.Namespace = "" },
	} {
		c := cfg
		change(&c)
		checker, err := New(c)
		if err != nil {
			continue
		}
		if _, err := checker.Check(context.Background(), Request{JWS: mint(realmKey, w.header(), w.claims()),
			Thumbprint: pin, URIs: uris, Operation: customerOp()}); err == nil {
			t.Fatalf("%s: the call was accepted", name)
		}
	}
}
