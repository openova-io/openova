package orgmembers

import (
	"strings"
	"testing"
)

func TestAddressesFollowThePatterns(t *testing.T) {
	if got, want := RecordSet("acme"), strings.ReplaceAll(RecordSetPattern, "{id}", "acme"); got != want {
		t.Errorf("RecordSet = %q, the pattern gives %q", got, want)
	}
	if got, want := RecordRemove("acme"), strings.ReplaceAll(RecordRemovePattern, "{id}", "acme"); got != want {
		t.Errorf("RecordRemove = %q, the pattern gives %q", got, want)
	}
	if got := RecordSet("a/../b"); strings.Contains(got, "a/..") {
		t.Errorf("a slug left its segment: %q", got)
	}
}

func TestTheTeamPageGivesNoOwner(t *testing.T) {
	for _, role := range []string{RoleAdmin, RoleMember, RoleViewer} {
		if !ValidRole(role) {
			t.Errorf("role %q is refused", role)
		}
	}
	for _, role := range []string{"owner", "", "Admin", "developer"} {
		if ValidRole(role) {
			t.Errorf("role %q is accepted", role)
		}
	}
}
