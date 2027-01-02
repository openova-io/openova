package wipereport

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
)

// A record closes only on a destroy that ended well in a known account of which
// something was read and found empty; the report says per cloud what was read.
func TestClose(t *testing.T) {
	read := func(g providergroup.Report) providergroup.Report {
		g.Provider, g.TofuDestroyed = "cloud-a", true
		g.KindsRead = []string{"servers", "networks"}
		return g
	}
	const again, byHand = "POST /api/v1/deployments/dep-1/wipe", "DELETE /api/v1/deployments/dep-1"
	for _, c := range []struct {
		name    string
		unknown bool
		groups  []providergroup.Report
		says    []string // empty: the record closes
	}{
		{"read and empty", false, []providergroup.Report{read(providergroup.Report{})}, nil},
		{"a leftover", false, []providergroup.Report{read(providergroup.Report{NotEmpty: true, ResidualOrphans: map[string][]string{"networks": {"n"}, "firewalls": {"a", "b"}}})},
			[]string{"is not empty", "firewalls: 2, networks: 1", again}},
		{"a list that failed", false, []providergroup.Report{read(providergroup.Report{NotEmpty: true, Errors: []string{"list networks: status 503"}})},
			[]string{"could not be read whole", again}},
		{"a kind not read", false, []providergroup.Report{read(providergroup.Report{NotEmpty: true, KindsNotRead: []string{"buckets"}})},
			[]string{"not read: cloud-a: buckets", again}},
		{"a disk left", false, []providergroup.Report{read(providergroup.Report{DisksLeft: true})}, []string{"a disk is left", again}},
		{"nothing read", false, []providergroup.Report{{Provider: "cloud-a", TofuDestroyed: true, NothingRead: true}},
			[]string{"nothing of the account was read", "cloud-a: read after the destroy: nothing", byHand}},
		{"one of two clouds read", false, []providergroup.Report{read(providergroup.Report{}), {Provider: "cloud-b", TofuDestroyed: true, NothingRead: true}},
			[]string{"nothing of the account was read", "cloud-b: read after the destroy: nothing", byHand}},
		{"an unknown account", true, []providergroup.Report{read(providergroup.Report{})}, []string{"cannot tell which account", byHand}},
		{"an unknown account, the destroy failed", true, []providergroup.Report{{Provider: "cloud-a"}}, []string{"cannot tell which account", byHand}},
		{"the destroy failed", false, []providergroup.Report{{Provider: "cloud-a"}}, []string{"did not complete", again}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := Report{AccountUnknown: c.unknown}
			r.AddGroups(c.groups)
			r.Close("dep-1")
			if r.RecordRetained != (len(c.says) > 0) || (r.NextStep != "") != r.RecordRetained {
				t.Fatalf("retained %v, next step %q; want the record kept: %v", r.RecordRetained, r.NextStep, len(c.says) > 0)
			}
			for _, want := range c.says {
				if !strings.Contains(r.NextStep, want) {
					t.Errorf("the next step does not say %q: %s", want, r.NextStep)
				}
			}
			unread := "; not read: none that the adapter knows of"
			if len(c.groups[0].KindsNotRead) > 0 {
				unread = "; not read: buckets"
			}
			if c.groups[0].TofuDestroyed && len(c.groups[0].KindsRead) > 0 &&
				(len(r.AccountRead) != len(c.groups) || r.AccountRead[0] != "cloud-a: read after the destroy: servers, networks"+unread) {
				t.Errorf("the report says of what was read: %q", r.AccountRead)
			}
		})
	}
}

// The report of a wipe and what the record keeps of it name the kinds that the
// cloud does not offer. They hold no record open.
func TestReading_NamesTheKindsNotOffered(t *testing.T) {
	var r Report
	r.AddGroups([]providergroup.Report{{Provider: "cloud-a", TofuDestroyed: true, KindsRead: []string{"servers"}, KindsNotOffered: []string{"images", "databases"}}})
	r.Close("dep-1")
	const want = "cloud-a: read after the destroy: servers; not read: none that the adapter knows of; taken as empty, the cloud says that it does not offer them: images, databases"
	if kept := r.Reading(nil).Clouds; r.RecordRetained || len(kept) != 1 || kept[0] != want {
		t.Errorf("retained %v, kept %q; want the record closed with %q", r.RecordRetained, kept, want)
	}
}
