package registrar

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
)

// rw is the security of the shipped profile rw-4.0.0.
var rw = profile.Security{FAPI: "2.0", ClientAuth: []string{"tls_client_auth", "private_key_jwt"},
	SigningAlgorithms: []string{"PS256"}, AccessTokenSeconds: 300}

func app(id, auth, jwks string) definitions.Application {
	return definitions.Application{ID: id, ClientAuth: auth, JWKSURI: jwks,
		RedirectURIs: []string{"https://" + id + ".example/cb", "https://" + id + ".example/b"}, Products: []string{"accounts"}}
}

func defsOf(partners ...definitions.Partner) *definitions.Definitions {
	return &definitions.Definitions{Profile: "rw-4.0.0", Host: "api.bank.example", Partners: partners}
}

// TestDesiredCombinations walks every combination of the partner's state, the application's
// authentication, what the profile allows and the profile's algorithms: a client is asked for
// active only when every one of them allows it, and the reason names the first that does not.
func TestDesiredCombinations(t *testing.T) {
	auths := map[string][]string{"both": {"tls_client_auth", "private_key_jwt"}, "jwt": {"private_key_jwt"},
		"tls": {"tls_client_auth"}, "none": nil}
	algs := map[string][]string{"ps256": {"PS256"}, "none": nil}
	n := 0
	for _, state := range []string{"approved", "suspended", "revoked"} {
		for _, auth := range []string{"private_key_jwt", "tls_client_auth"} {
			for an, allowed := range auths {
				for gn, alg := range algs {
					n++
					name := fmt.Sprintf("%s/%s/%s/%s", state, auth, an, gn)
					sec := profile.Security{ClientAuth: allowed, SigningAlgorithms: alg, AccessTokenSeconds: 300}
					pinned := app("pay", auth, "")
					pinned.Certificates = []definitions.Certificate{{SHA256: "pin", NotAfter: "2028-01-01T00:00:00Z"}}
					p := definitions.Partner{ID: "acme", LegalName: "Acme", State: state, Applications: []definitions.Application{pinned}}
					got := Desired("bank", defsOf(p), sec)
					if len(got) != 1 {
						t.Fatalf("%s: %d clients", name, len(got))
					}
					c := got[0]
					permits := slices.Contains(allowed, auth)
					var want string
					switch {
					case state != "approved":
						want = "the partner is " + state
					case !permits:
						want = "the profile does not allow the client authentication " + auth
					case len(alg) == 0:
						want = "the profile names no signing algorithm"
					case auth != "tls_client_auth":
						want = "private_key_jwt is not offered: a partner client authenticates with its certificate (tls_client_auth)"
					}
					active := want == ""
					if c.Active != active || c.Wanted != active || c.Reason != want {
						t.Errorf("%s: active %t wanted %t reason %q, want %q", name, c.Active, c.Wanted, c.Reason, want)
					}
					// The same application pinning no certificate is wanted alike, never active.
					p.Applications = []definitions.Application{app("pay", auth, "")}
					bare, noPin := Desired("bank", defsOf(p), sec)[0], want
					if active {
						noPin = NoCertificate
					}
					if bare.Active || bare.Wanted != active || bare.Reason != noPin {
						t.Errorf("%s without a pin: active %t wanted %t reason %q, want %q", name, bare.Active, bare.Wanted, bare.Reason, noPin)
					}
					if c.ClientID != "acme.pay.bank" || c.PartnerID != "acme" || c.ApplicationID != "pay" {
						t.Errorf("%s: names %q %q %q", name, c.ClientID, c.PartnerID, c.ApplicationID)
					}
				}
			}
		}
	}
	if n != 48 {
		t.Fatalf("walked %d combinations, want 48", n)
	}
}

// TestDesiredEveryApplicationInOrder: every application of the definitions, in order, with its
// own copy of the redirect addresses and the pin of its newest certificate.
func TestDesiredEveryApplicationInOrder(t *testing.T) {
	pay := app("pay", "tls_client_auth", "")
	pay.Certificates = []definitions.Certificate{{SHA256: "old", NotAfter: "2027-01-01T00:00:00Z"},
		{SHA256: "new", NotAfter: "2028-01-01T00:00:00Z"}, {SHA256: "mid", NotAfter: "2027-06-01T00:00:00Z"}}
	defs := defsOf(
		definitions.Partner{ID: "acme", LegalName: "Acme", State: "approved", Applications: []definitions.Application{
			pay, app("view", "private_key_jwt", "https://k/1")}},
		definitions.Partner{ID: "bolt", LegalName: "Bolt", State: "suspended", Applications: []definitions.Application{
			app("pay", "tls_client_auth", "")}},
		definitions.Partner{ID: "cold", LegalName: "Cold", State: "approved", Applications: []definitions.Application{}},
	)
	var got []string
	for _, c := range Desired("bank", defs, rw) {
		got = append(got, fmt.Sprintf("%s=%t:%s", c.ClientID, c.Active, c.Thumbprint))
	}
	if strings.Join(got, " ") != "acme.pay.bank=true:new acme.view.bank=false: bolt.pay.bank=false:" {
		t.Fatalf("clients %v", got)
	}
	c := Desired("bank", defs, rw)[0]
	if !slices.Equal(c.RedirectURIs, pay.RedirectURIs) {
		t.Fatalf("redirect addresses %v", c.RedirectURIs)
	}
	c.RedirectURIs[0] = "https://changed.example/cb"
	if defs.Partners[0].Applications[0].RedirectURIs[0] == "https://changed.example/cb" {
		t.Fatal("the client shares the definitions' list")
	}
	if Desired("bank", defsOf(), rw) != nil || Desired("bank", nil, rw) != nil {
		t.Fatal("no partners must give no clients")
	}
	if got := Refusal(nil, rw, "acme", "pay"); got != "no definitions are loaded" {
		t.Fatalf("no definitions: %q", got)
	}
	bad := defsOf(definitions.Partner{ID: "Acme", State: "approved", Applications: []definitions.Application{pay}})
	if got := Refusal(bad, rw, "Acme", "pay"); !strings.HasPrefix(got, "the identifiers Acme and pay are not of the form") {
		t.Fatalf("bad identifier: %q", got)
	}
}

func TestOwned(t *testing.T) {
	for id, want := range map[string]bool{
		"acme.pay.bank": true, "a1.b2.c": true, "acme-pay.web-app.org-1": true,
		"account": false, "fingate-registrar": false, "realm-management": false, "admin-cli": false,
		"acme.pay": false, "a.pay.bank": false, "acme.p.bank": false, "Acme.pay.bank": false, "acme.pay.Bank": false,
		"acme..pay": false, ".pay.bank": false, "acme.pay.": false, "1acme.pay.bank": false, "acme.pay.bank ": false,
		"": false, "acme.pay.bank\n": false, "acme.pay.bank-": false,
		strings.Repeat("a", 42) + ".pay.bank": false, strings.Repeat("a", 41) + ".pay.bank": true,
	} {
		if Owned(id) != want {
			t.Errorf("Owned(%q) = %t, want %t", id, !want, want)
		}
	}
	if ClientID("bank", "acme", "pay") != "acme.pay.bank" {
		t.Fatal("the client identifier")
	}
}
