package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestReleaseSourceIsWired: the process starts with the release source of
// this parent, so a create is never admitted without the release check of
// SOV-510. It asserts the values, not their presence: the registry and the
// release repository the children read (ghcr.io, openova-io/release, over
// https), the committed release key byte for byte (keys/release-cosign.pub at
// the root of the repository), the candidates repository exactly as
// CATALYST_RELEASE_CANDIDATES sets it (set by this test to a value, and
// unset), and the reader of the release this parent runs from its own
// cluster (without one, as in this test, it answers that the ConfigMap
// flux-system/sovereign-release cannot be read). Wiring another host,
// repository, key, variable or reader fails it.
func TestReleaseSourceIsWired(t *testing.T) {
	_, setAtStart := os.LookupEnv("CATALYST_RELEASE_CANDIDATES")
	key, err := os.ReadFile("../../../../../../keys/release-cosign.pub")
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, s *provisioner.ReleaseSource, candidates string) {
		t.Helper()
		if s == nil {
			t.Fatalf("%s: no release source: a create would be admitted without the release check", name)
		}
		if s.Scheme != "https" || s.Host != "ghcr.io" || s.ReleasePath != "openova-io/release" {
			t.Errorf("%s: the release repository is %s://%s/%s, want https://ghcr.io/openova-io/release", name, s.Scheme, s.Host, s.ReleasePath)
		}
		if string(s.PublicKey) != string(key) {
			t.Errorf("%s: the release key wired is\n%s\nwant keys/release-cosign.pub\n%s", name, s.PublicKey, key)
		}
		if s.CandidatesPath != candidates {
			t.Errorf("%s: the candidates repository is %q, want %q", name, s.CandidatesPath, candidates)
		}
		if s.Client == nil || s.Client.Timeout != 30*time.Second {
			t.Errorf("%s: the registry client is %+v, want one with a timeout of 30s", name, s.Client)
		}
		if s.Running == nil {
			t.Fatalf("%s: no reader of the release this parent runs", name)
		}
		if v, err := s.Running(context.Background()); err == nil || v != "" || !strings.Contains(err.Error(), "flux-system/sovereign-release cannot be read") {
			t.Errorf("%s: the reader of the running release, out of a cluster: %q, %v; want the error of the in-cluster reader", name, v, err)
		}
	}
	// The source of the process, wired at start by init.
	if !setAtStart {
		check("at start, CATALYST_RELEASE_CANDIDATES unset", provisioner.Releases, "")
	}
	// The variable set: exactly its repository (blanks and slashes around it trimmed).
	t.Setenv("CATALYST_RELEASE_CANDIDATES", " openova-io/release-candidates/ ")
	check("CATALYST_RELEASE_CANDIDATES set", releaseSource(), "openova-io/release-candidates")
	// The variable unset: no candidates repository.
	if err := os.Unsetenv("CATALYST_RELEASE_CANDIDATES"); err != nil {
		t.Fatal(err)
	}
	check("CATALYST_RELEASE_CANDIDATES unset", releaseSource(), "")
}
