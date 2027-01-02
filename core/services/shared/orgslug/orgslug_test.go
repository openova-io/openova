package orgslug

import "testing"

func TestRefusal(t *testing.T) {
	for _, c := range []struct {
		name, slug, parent, sovereign string
		refused                       bool
	}{
		{"an ordinary slug", "acme", "orgs.example", "cloud.example", false},
		{"a slug that begins with a reserved word", "mgmt-team", "orgs.example", "cloud.example", false},
		{"a namespace of the platform", "keycloak", "orgs.example", "cloud.example", true},
		{"a host label of the platform", "auth", "orgs.example", "cloud.example", true},
		{"a registry project of the platform", "openova-io", "orgs.example", "cloud.example", true},
		{"the registry project of the node packages", "node-artifacts", "orgs.example", "cloud.example", true},
		{"a registry project of a release's bare path", "nvidia", "orgs.example", "cloud.example", true},
		{"a registry project of another registry's images", "proxy-ghcr", "orgs.example", "cloud.example", true},
		{"a slug that only begins with proxy", "proxyfirm", "orgs.example", "cloud.example", false},
		{"the first label of the Sovereign, its zone elsewhere", "cloud", "orgs.example", "cloud.example", true},
		{"the first label of the Sovereign, its own parent domain", "north", "orgs.example", "north.orgs.example", true},
		{"the same, written otherwise", "north", ".Orgs.Example.", "North.orgs.example", true},
		{"a zone that holds the Sovereign", "east", "orgs.example", "north.east.orgs.example", true},
		{"a zone below the Sovereign", "acme", "north.orgs.example", "north.orgs.example", false},
		{"a slug the Sovereign's name only ends with", "orth", "orgs.example", "north.orgs.example", false},
		{"no Sovereign known", "north", "orgs.example", "", false},
		{"no Sovereign known, a reserved word", "registry", "orgs.example", "", true},
		{"an own domain", "acme", "", "north.orgs.example", false},
	} {
		if msg := Refusal(c.slug, c.parent, c.sovereign); (msg != "") != c.refused {
			t.Errorf("%s: Refusal(%q, %q, %q) = %q; refused should be %v", c.name, c.slug, c.parent, c.sovereign, msg, c.refused)
		}
	}
}

// TestRefusalOfAnotherParentDomain: no Organization takes a name whose zone is or
// holds another domain the Sovereign serves.
func TestRefusalOfAnotherParentDomain(t *testing.T) {
	for _, c := range []struct {
		slug, parent, sovereign string
		refused                 bool
	}{
		{"west", "orgs.example", "cloud.example", true},
		{"west", "orgs.example", "", true},
		{"east", "orgs.example", "cloud.example", true}, // north.east.orgs.example
		{"west", "west.orgs.example", "cloud.example", false},
		{"west", "", "cloud.example", false},
		{"est", "orgs.example", "cloud.example", false},
		{"acme", "orgs.example", "cloud.example", false},
	} {
		msg := Refusal(c.slug, c.parent, c.sovereign, "orgs.example", "", "West.orgs.example.", "north.east.orgs.example")
		if (msg != "") != c.refused {
			t.Errorf("Refusal(%q, %q, %q) = %q; refused should be %v", c.slug, c.parent, c.sovereign, msg, c.refused)
		}
	}
}

// TestWords: every host label the bootstrap kit serves under the Sovereign's
// name is a word of the platform.
func TestWords(t *testing.T) {
	for _, w := range []string{"console", "api", "marketplace", "mcp", "admin", "pdns-admin", "models", "grafana", "bao", "pdns", "sso-probe", "gitea", "auth", "registry"} {
		if !Reserved(w) {
			t.Errorf("Reserved(%q) = false", w)
		}
	}
	for _, w := range Words() {
		if !Reserved(w) || Refusal(w, "orgs.example", "") == "" {
			t.Errorf("the word %q is not refused", w)
		}
	}
}
