package tfvarsgolden

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The parent's full admission of a control plane on a pack whose profile
// declares spec.bootstrap.controlPlaneNeedsNodeContent. The test lives here,
// beside golden_test.go, for the same reason as the golden files: this
// package's test binary registers the real adapters through golden_test.go's
// import of providers/all, which the provisioner package cannot import
// without a cycle.

const (
	admitPinDigest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	admitPinVersion = "v9.99.0-k3s1-1"
)

// imageFormRequest — one region with a control plane on the pack that boots
// its control plane only from the pinned node content.
func imageFormRequest() *provisioner.Request {
	return &provisioner.Request{
		BcpTopology:   provisioner.BcpTopologySingleRegion,
		OrgName:       "ACME",
		OrgEmail:      "ops@example.com",
		SovereignFQDN: "acme.example.com",
		Provider:      "aws",
		Credentials: map[string]string{
			"aws_access_key": "ABCDEFGHIJKLMNOP0123",
			"aws_secret_key": strings.Repeat("s", 40),
		},
		Region:                 "eu-central-1",
		ControlPlaneSize:       "m6i.xlarge",
		SSHPublicKey:           "ssh-ed25519 AAAA test-not-a-real-key",
		HarborRobotToken:       "test-harbor-robot-token-not-real",
		ObjectStorageRegion:    "eu-central-1",
		ObjectStorageAccessKey: "TESTACCESSKEY1234567",
		ObjectStorageSecretKey: "TESTSECRETKEY1234567890123456789012345678",
		ObjectStorageBucket:    "catalyst-acme-example-com",
	}
}

// countingReleases stands for everything past admission: reading the release
// is the step after the node content check, so a refused request never calls
// it, and the handler creates or spends nothing before admission answers 200.
func countingReleases(calls *int) *provisioner.ReleaseSource {
	return &provisioner.ReleaseSource{Running: func(context.Context) (string, error) {
		*calls++
		return "", errors.New("reached past admission")
	}}
}

func TestAdmissionRefusesAControlPlaneThatNeedsUnpinnedNodeContent(t *testing.T) {
	t.Setenv(provisioner.EnvEgressCIDRs, "192.0.2.10/32")
	t.Setenv(provisioner.EnvDefaultAdminCIDRs, "198.51.100.0/28")
	prev := provisioner.Releases
	t.Cleanup(func() { provisioner.Releases = prev })
	// refused is the refusal: a pin that is neither empty nor complete is
	// refused for every request before this pack's own rule (an empty pin
	// refused, naming the provider) is read.
	cases := []struct {
		name            string
		digest, version string
		refused         error
	}{
		{"both set", admitPinDigest, admitPinVersion, nil},
		{"digest only", admitPinDigest, "", provisioner.ErrNodeContentPinMalformed},
		{"version only", "", admitPinVersion, provisioner.ErrNodeContentPinMalformed},
		{"digest not hexadecimal", "sha256:not-a-digest", admitPinVersion, provisioner.ErrNodeContentPinMalformed},
		{"digest without algorithm", "0123", admitPinVersion, provisioner.ErrNodeContentPinMalformed},
		{"digest upper-case", "sha256:0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF", admitPinVersion, provisioner.ErrNodeContentPinMalformed},
		{"both empty", "", "", provisioner.ErrNodeContentUnpinned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provisioner.EnvNodeContentDigest, tc.digest)
			t.Setenv(provisioner.EnvNodeContentVersion, tc.version)
			past := 0
			provisioner.Releases = countingReleases(&past)
			status, err := provisioner.AdmitRequest(imageFormRequest())
			if tc.refused == nil {
				if past != 1 {
					t.Fatalf("pinned parent: admission stopped before the release step: %d %v", status, err)
				}
				provisioner.Releases = nil
				if status, err := provisioner.AdmitRequest(imageFormRequest()); err != nil || status != http.StatusOK {
					t.Fatalf("pinned parent: want 200, got %d %v", status, err)
				}
				return
			}
			if status != http.StatusUnprocessableEntity || !errors.Is(err, tc.refused) {
				t.Fatalf("want 422 %q, got %d %v", tc.refused, status, err)
			}
			if tc.refused == provisioner.ErrNodeContentUnpinned && !strings.Contains(err.Error(), `"aws"`) {
				t.Fatalf("the refusal must name the request's provider: %v", err)
			}
			if past != 0 {
				t.Fatalf("a refused request ran %d step(s) past admission", past)
			}
		})
	}
}
