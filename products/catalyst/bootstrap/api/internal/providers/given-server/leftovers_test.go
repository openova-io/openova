package givenserver

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// TestListLeftovers: the cluster of the wiped deployment is a leftover, the
// one of somebody else is only counted, kept data is the owner's, and whatever
// could not be read is an error and no report.
func TestListLeftovers(t *testing.T) {
	const fqdn = "sov.example.test"
	m := newStandIn(t)
	for _, c := range []struct {
		name, record string
		used, left   int
		note         bool
	}{
		{"an empty server", "", 0, 0, false},
		{"the cluster is still there", recordOf(testID, false), 1, 1, false},
		{"the data is kept", recordOf(testID, true), 0, 0, true},
		{"the cluster of another installation", recordOf("fedcba9876543210", false), 1, 0, false},
		{"the kept data of another installation", recordOf("fedcba9876543210", true), 0, 0, false},
	} {
		m.record = c.record
		rep, err := New().ListLeftovers(context.Background(), providers.LeftoverSpec{DeploymentID: testID, SovereignFQDN: fqdn, Creds: m.creds()})
		if err != nil || len(rep.Kinds) != 1 || rep.NamePrefix != fqdn {
			t.Fatalf("%s: %+v, %v", c.name, rep, err)
		}
		k := rep.Kinds[0]
		if k.Used != c.used || k.Leftovers == nil || rep.LeftoverCount() != c.left || (k.Note != "") != c.note {
			t.Errorf("%s: %+v", c.name, k)
		}
	}

	noKey, silent := m.creds(), m.creds()
	delete(noKey.Raw, fieldKey)
	silent.Raw[fieldAddress] = "127.0.0.1:1"
	for _, c := range []struct {
		name, record, id string
		creds            providers.ProviderCreds
	}{
		{"no deployment id", "", " ", m.creds()},
		{"no key", "", testID, noKey},
		{"a server that does not answer", "", testID, silent},
		{"a record that cannot be read", "{", testID, m.creds()},
		{"a record without an installation", recordOf("", false), testID, m.creds()},
		{"kept data without an installation", recordOf("", true), testID, m.creds()},
	} {
		m.record = c.record
		if rep, err := New().ListLeftovers(context.Background(), providers.LeftoverSpec{DeploymentID: c.id, SovereignFQDN: fqdn, Creds: c.creds}); err == nil || rep != nil {
			t.Errorf("%s: %+v, %v", c.name, rep, err)
		}
	}
}
