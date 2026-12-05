package main

import (
	"os"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestReleaseSourceIsWired: the process starts with a release source, so a
// create is never admitted without the release check of SOV-510.
func TestReleaseSourceIsWired(t *testing.T) {
	s := provisioner.Releases
	if s == nil || s.Running == nil || s.Client == nil || s.Host == "" || len(s.PublicKey) == 0 || s.CandidatesPath != os.Getenv("CATALYST_RELEASE_CANDIDATES") {
		t.Fatalf("provisioner.Releases = %+v, want the source of this parent", s)
	}
}
