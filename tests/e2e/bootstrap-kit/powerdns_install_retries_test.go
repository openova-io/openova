package bootstrapkit

import "testing"

// TestPowerDNSInstallIsNeverGivenUp holds the way out of a failed first
// install of the DNS chart (NET-614). With a counted install retry Flux marks
// the release Stalled after the last try and stops: when the reason of the
// failure has gone, only a hand on the cluster starts the install again. The
// upgrade keeps a counted retry: its failure rolls back to a release that runs.
func TestPowerDNSInstallIsNeverGivenUp(t *testing.T) {
	root := repoRoot(t)
	slot := pgwSubstitute(string(adeRead(t, root, adeSlot)), nil)
	found := false
	for _, d := range adeDocs(t, adeSlot, []byte(slot)) {
		if d["kind"] != "HelmRelease" || ppGet(d, "metadata", "name") != "bp-powerdns" {
			continue
		}
		found = true
		if got := ppGet(d, "spec", "install", "remediation", "retries"); got != -1 {
			t.Errorf("%s: install.remediation.retries is %v, want -1 (without an end): after a counted number of failed tries the release is Stalled and only a hand starts it again", adeSlot, got)
		}
		if got, ok := ppGet(d, "spec", "upgrade", "remediation", "retries").(int); !ok || got < 1 {
			t.Errorf("%s: upgrade.remediation.retries is %v, want a counted number of at least 1", adeSlot, got)
		}
	}
	if !found {
		t.Fatalf("%s: no HelmRelease bp-powerdns", adeSlot)
	}
}
