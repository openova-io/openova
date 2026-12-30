package auth

import (
	"slices"
	"testing"
)

func TestConsoleClientAndRealmIssuers(t *testing.T) {
	for name, c := range map[string]struct {
		client, fqdn, addr, public string
		wantClient                 string
		wantIssuers                []string
	}{
		"parent": {addr: "http://keycloak.internal/", wantClient: "catalyst-zero-ui",
			wantIssuers: []string{"http://keycloak.internal/realms/r"}},
		"parent with a public address": {addr: "http://keycloak.internal", public: "https://id.example.com/", wantClient: "catalyst-zero-ui",
			wantIssuers: []string{"https://id.example.com/realms/r", "http://keycloak.internal/realms/r"}},
		"Sovereign": {fqdn: "sovereign.example", addr: "http://keycloak.internal", wantClient: "catalyst-ui",
			wantIssuers: []string{"https://auth.sovereign.example/realms/r", "http://keycloak.internal/realms/r"}},
		"named client": {client: "another-ui", fqdn: "sovereign.example", wantClient: "another-ui",
			wantIssuers: []string{"https://auth.sovereign.example/realms/r"}},
		"no Keycloak": {wantClient: "catalyst-zero-ui"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_KC_CLIENT_ID", c.client)
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			t.Setenv("CATALYST_KC_ADDR", c.addr)
			t.Setenv("CATALYST_KC_PUBLIC_ADDR", c.public)
			if got := ConsoleClientID(); got != c.wantClient {
				t.Errorf("client %q, want %q", got, c.wantClient)
			}
			if got := RealmIssuers("r"); !slices.Equal(got, c.wantIssuers) {
				t.Errorf("issuers %v, want %v", got, c.wantIssuers)
			}
			if got := RealmIssuers(""); len(got) != 0 {
				t.Errorf("issuers of no realm: %v", got)
			}
		})
	}
}

// The address is the one Keycloak itself derives: its public host, the realm
// and the alias of the identity provider in the realm import.
func TestBrokerRedirectURI(t *testing.T) {
	for name, c := range map[string]struct{ fqdn, addr, public, realm, alias, want string }{
		"Sovereign": {fqdn: "sovereign.example", addr: "http://keycloak.internal", alias: "catalyst-pin",
			want: "https://auth.sovereign.example/realms/sovereign/broker/catalyst-pin/endpoint"},
		"Sovereign with a named realm": {fqdn: "sovereign.example", realm: "r", alias: "catalyst-pin",
			want: "https://auth.sovereign.example/realms/r/broker/catalyst-pin/endpoint"},
		"a public address": {fqdn: "sovereign.example", public: "https://id.example.com/", alias: "a",
			want: "https://id.example.com/realms/sovereign/broker/a/endpoint"},
		"parent":      {addr: "http://keycloak.internal/", alias: "a", want: "http://keycloak.internal/realms/openova/broker/a/endpoint"},
		"no alias":    {fqdn: "sovereign.example"},
		"no Keycloak": {alias: "catalyst-pin"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			t.Setenv("CATALYST_KC_ADDR", c.addr)
			t.Setenv("CATALYST_KC_PUBLIC_ADDR", c.public)
			t.Setenv("CATALYST_KC_REALM", c.realm)
			if got := BrokerRedirectURI(c.alias); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
