// Tests for the pinned node content (node_content.go): New() reads the two
// settings of the API, Provision() stamps them onto a request that carries
// none, and writeTfvars writes them as the module inputs node_content_digest
// and node_content_version, neither written when unset.

package provisioner

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const (
	ncDigest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ncVersion = "v9.99.0-k3s1-1"
)

// ncTfvars returns the two module inputs that writeTfvars writes for req.
func ncTfvars(t *testing.T, req Request) (digest, version any) {
	t.Helper()
	dir := t.TempDir()
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	vars := readTfvars(t, dir)
	return vars["node_content_digest"], vars["node_content_version"]
}

// TestNodeContent_NewReadsTheTwoSettings: New() reads both settings, trimmed.
func TestNodeContent_NewReadsTheTwoSettings(t *testing.T) {
	t.Setenv(EnvNodeContentDigest, " "+ncDigest+" ")
	t.Setenv(EnvNodeContentVersion, ncVersion)
	got := New().NodeContent
	if got != (NodeContent{Digest: ncDigest, Version: ncVersion}) {
		t.Fatalf("New().NodeContent = %+v, want the digest and the version of the two settings", got)
	}
}

// TestNodeContent_UnsetLeavesBothInputsEmpty: without the two settings the
// variables carry neither input, so each module takes its default, the empty
// string: the behaviour of every module before the pin, and the variables
// document of main byte for byte.
func TestNodeContent_UnsetLeavesBothInputsEmpty(t *testing.T) {
	t.Setenv(EnvNodeContentDigest, "")
	t.Setenv(EnvNodeContentVersion, "")
	req := validBase()
	stampNodeContent(&req, New().NodeContent)
	digest, version := ncTfvars(t, req)
	if digest != nil || version != nil {
		t.Fatalf("node_content_digest = %#v, node_content_version = %#v, want neither written", digest, version)
	}
}

// TestNodeContent_SetReachesTheVariables: the parent's pin reaches the
// variables of the deployment as the two inputs.
func TestNodeContent_SetReachesTheVariables(t *testing.T) {
	req := validBase()
	stampNodeContent(&req, NodeContent{Digest: ncDigest, Version: ncVersion})
	digest, version := ncTfvars(t, req)
	if digest != ncDigest || version != ncVersion {
		t.Fatalf("node_content_digest = %#v, node_content_version = %#v, want %q and %q", digest, version, ncDigest, ncVersion)
	}
}

// TestNodeContent_ProvisionStampsTheParentsPin: Provision() itself gives a
// request that carries no pin the parent's pinned node content (read once at
// New()), so the variables it writes for the deployment carry the two inputs.
func TestNodeContent_ProvisionStampsTheParentsPin(t *testing.T) {
	fakeTofuEnv(t)
	req := mintedRequest()
	req.CloudCredentialMode = CredentialModeSupplied
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := &Provisioner{WorkDir: t.TempDir(), ModulePath: filepath.Join(ProvidersDir, "hetzner"), IdentityRun: (&fakeIdentity{}).run,
		NodeContent: NodeContent{Digest: ncDigest, Version: ncVersion}}
	if _, err := p.Provision(ctx, req, make(chan Event, 4096)); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	vars := readTfvars(t, filepath.Join(p.WorkDir, req.workdirKey()))
	if vars["node_content_digest"] != ncDigest || vars["node_content_version"] != ncVersion {
		t.Fatalf("node_content_digest = %#v, node_content_version = %#v, want the parent's %q and %q",
			vars["node_content_digest"], vars["node_content_version"], ncDigest, ncVersion)
	}
}

// TestNodeContent_RequestKeepsItsOwnPin: a request that already carries a pin
// keeps it whole; the parent's settings never mix into it.
func TestNodeContent_RequestKeepsItsOwnPin(t *testing.T) {
	req := validBase()
	req.NodeContentDigest = ncDigest
	stampNodeContent(&req, NodeContent{Digest: "sha256:other", Version: ncVersion})
	if req.NodeContentDigest != ncDigest || req.NodeContentVersion != "" {
		t.Fatalf("request pin = %q / %q, want its own %q / \"\"", req.NodeContentDigest, req.NodeContentVersion, ncDigest)
	}
}
