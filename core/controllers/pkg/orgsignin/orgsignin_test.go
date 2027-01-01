package orgsignin

import "testing"

// The rule reads the tenant id and nothing else: whoever made the Organization
// (label openova.io/source) changes nothing.
func TestOwnReadsTheTenantIDNeverTheSource(t *testing.T) {
	for _, source := range []string{"org-tenant-funnel", "tenant-created-event", "someone-else", ""} {
		labels := map[string]string{"openova.io/source": source, TenantIDLabel: " t-1 "}
		if id, ok := Own(labels); !ok || id != "t-1" {
			t.Errorf("source %q with a tenant id: %q %v, want t-1 true", source, id, ok)
		}
		delete(labels, TenantIDLabel)
		if id, ok := Own(labels); ok || id != "" {
			t.Errorf("source %q without a tenant id: %q %v, want none", source, id, ok)
		}
	}
	if _, ok := Own(nil); ok {
		t.Error("an Organization without labels has no sign-in of its own")
	}
}

func TestPoolAndIssuer(t *testing.T) {
	for _, c := range []struct{ parent, ref, fqdn, pool, issuer string }{
		{"pool.example", "one.example", "this.example", "pool.example", "https://keycloak.acme.pool.example/realms/org-acme"},
		{" ", "one.example", "this.example", "one.example", "https://keycloak.acme.one.example/realms/org-acme"},
		{"", "", "this.example", "this.example", "https://keycloak.acme.this.example/realms/org-acme"},
		{"", "", "", "", ""},
	} {
		pool := Pool(c.parent, c.ref, c.fqdn)
		if got := Issuer("acme", pool); pool != c.pool || got != c.issuer {
			t.Errorf("%+v: pool %q issuer %q", c, pool, got)
		}
	}
	if got := Issuer("", "pool.example"); got != "" {
		t.Errorf("no slug: %q", got)
	}
}
