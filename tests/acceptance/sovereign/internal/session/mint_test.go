package session

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

func TestMintVerifiesAndCarriesSessionClaims(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range [][]byte{
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}),
		func() []byte {
			b, _ := x509.MarshalPKCS8PrivateKey(k)
			return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
		}(),
	} {
		key, err := ParseKey(p)
		if err != nil {
			t.Fatalf("ParseKey: %v", err)
		}
		tok, err := Mint(key, Claims{Issuer: "https://console.x.example", Email: "o@example", TTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(tok, ".")
		if len(parts) != 3 {
			t.Fatalf("want 3 parts, got %d", len(parts))
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
			t.Fatalf("signature does not verify: %v", err)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var c map[string]any
		_ = json.Unmarshal(raw, &c)
		for _, f := range []string{"jti", "email_verified", "typ", "tier"} {
			if c[f] == nil || c[f] == "" {
				t.Fatalf("claim %s missing — the API 401s without it", f)
			}
		}
		if c["typ"] != "session" || c["iss"] != "https://console.x.example" {
			t.Fatalf("wrong claims: %v", c)
		}
	}
}

// claimsOf decodes the claims of a minted token.
func claimsOf(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// An Org mints the session the Organization sign-in issues: tier org-admin,
// the one realm role org-admin, and the Organization in org and org_id; no
// Org mints the owner's session, unchanged.
func TestMintOrganizationSession(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	roles := func(c map[string]any) any { return c["realm_access"].(map[string]any)["roles"] }
	cases := []struct {
		org            string
		tier, orgClaim any
		roles          []any
	}{
		{org: "acme", tier: "org-admin", orgClaim: "acme", roles: []any{"org-admin"}},
		{org: "", tier: "owner", orgClaim: nil, roles: []any{"catalyst-owner", "catalyst-admin", "sovereign-admins"}},
	}
	for _, tc := range cases {
		tok, err := Mint(k, Claims{Issuer: "https://console.x.example", Email: "u@example", TTL: time.Minute, Org: tc.org})
		if err != nil {
			t.Fatal(err)
		}
		c := claimsOf(t, tok)
		if c["tier"] != tc.tier || c["org"] != tc.orgClaim || c["org_id"] != tc.orgClaim || c["typ"] != "session" || c["role"] != "openova-user" {
			t.Fatalf("org %q: tier=%v org=%v org_id=%v typ=%v role=%v", tc.org, c["tier"], c["org"], c["org_id"], c["typ"], c["role"])
		}
		got, _ := json.Marshal(roles(c))
		want, _ := json.Marshal(tc.roles)
		if string(got) != string(want) {
			t.Fatalf("org %q: realm roles %s, want %s", tc.org, got, want)
		}
	}
}

// The viewer's session is a viewer's whichever claim a reader takes: tier
// viewer and no realm role. The tier owner is the default, unchanged, and a
// tier the minter does not know, or one beside an Organization, is refused.
func TestMintTier(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tier, org, want, roles string }{
		{"viewer", "", "viewer", `[]`},
		{"owner", "", "owner", `["catalyst-owner","catalyst-admin","sovereign-admins"]`},
		{"", "", "owner", `["catalyst-owner","catalyst-admin","sovereign-admins"]`},
		{"admin", "", "", ""},
		{"Viewer", "", "", ""},
		{"viewer", "acme", "", ""},
	} {
		tok, err := Mint(k, Claims{Issuer: "https://console.x.example", Email: "u@example", TTL: time.Minute, Tier: tc.tier, Org: tc.org})
		if tc.want == "" {
			if err == nil || tok != "" {
				t.Errorf("tier %q org %q: minted, want a refusal", tc.tier, tc.org)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		c := claimsOf(t, tok)
		roles, _ := json.Marshal(c["realm_access"].(map[string]any)["roles"])
		if c["tier"] != tc.want || string(roles) != tc.roles || c["org"] != nil {
			t.Errorf("tier %q: tier=%v roles=%s org=%v, want %s %s", tc.tier, c["tier"], roles, c["org"], tc.want, tc.roles)
		}
	}
}

func TestParseKeyRejectsGarbage(t *testing.T) {
	if _, err := ParseKey([]byte("not a pem")); err == nil {
		t.Fatal("garbage accepted")
	}
}
