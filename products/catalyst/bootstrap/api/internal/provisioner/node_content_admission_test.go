package provisioner

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Admission against the pack fact spec.bootstrap.controlPlaneNeedsNodeContent:
// a control plane on a pack that boots only from the pinned node content is
// refused at admission while the parent holds no pin, and nothing past
// admission runs.

const (
	pinAdmitDigest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pinAdmitVersion = "v9.99.0-k3s1-1"
)

// The full admission of a control plane on the AWS pack (pinned admitted;
// either setting empty refused with nothing past admission) lives in
// tfvarsgolden/node_content_admission_test.go: this package's test binary does
// not register the AWS adapter, and importing providers/all here would be a
// cycle. A workers-only AWS region cannot reach the check through the full
// admission (the adapter's Normalize gives every region its default control
// plane size), so the workers-only cases are held below at the check itself.

func TestAdmissionOfAnotherPackIgnoresTheNodeContentPin(t *testing.T) {
	t.Setenv(EnvEgressCIDRs, cpsEgress)
	t.Setenv(EnvDefaultAdminCIDRs, cpsAdmin)
	prev := Releases
	t.Cleanup(func() { Releases = prev })
	Releases = nil
	for _, pin := range []NodeContent{{}, {Digest: pinAdmitDigest, Version: pinAdmitVersion}} {
		t.Setenv(EnvNodeContentDigest, pin.Digest)
		t.Setenv(EnvNodeContentVersion, pin.Version)
		// A control plane on that other pack: the rule is read from the
		// pack's profile, so setting the key there makes this request fail.
		r := validBase()
		r.Region = "fsn1"
		r.ControlPlaneSize = "cpx22"
		r.WorkerSize = "cpx32"
		if status, err := AdmitRequest(&r); err != nil || status != http.StatusOK {
			t.Fatalf("pin %+v: want 200, got %d %v", pin, status, err)
		}
	}
}

// malformedPins — parent pins that are neither empty nor complete, each with
// the text its refusal must carry: which setting is missing or malformed.
var malformedPins = []struct {
	name string
	pin  NodeContent
	says string
}{
	{"version only", NodeContent{Version: pinAdmitVersion}, EnvNodeContentDigest + " is missing"},
	{"digest only", NodeContent{Digest: pinAdmitDigest}, EnvNodeContentVersion + " is missing"},
	{"digest not hexadecimal", NodeContent{Digest: "sha256:not-a-digest", Version: pinAdmitVersion},
		EnvNodeContentDigest + ` "sha256:not-a-digest" is malformed`},
	{"digest without algorithm", NodeContent{Digest: "0123", Version: pinAdmitVersion},
		EnvNodeContentDigest + ` "0123" is malformed`},
	{"digest upper-case", NodeContent{Digest: "sha256:0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF", Version: pinAdmitVersion},
		EnvNodeContentDigest + ` "sha256:0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF" is malformed`},
}

// wantMalformedPinRefusal: the refusal of a pin that is neither empty nor
// complete names both settings and says which one is missing or malformed.
func wantMalformedPinRefusal(t *testing.T, says string, err error) {
	t.Helper()
	switch {
	case !errors.Is(err, ErrNodeContentPinMalformed):
		t.Fatalf("want the refusal %q, got %v", ErrNodeContentPinMalformed, err)
	case !strings.Contains(err.Error(), says):
		t.Fatalf("the refusal must say %q: %v", says, err)
	case !strings.Contains(err.Error(), EnvNodeContentDigest) || !strings.Contains(err.Error(), EnvNodeContentVersion):
		t.Fatalf("the refusal must name %s and %s: %v", EnvNodeContentDigest, EnvNodeContentVersion, err)
	}
}

// A parent pin that is neither empty nor complete is refused at admission for
// a control plane on a pack that does not declare the key, where the pack
// would otherwise take a half pin as the image form on its stock image.
func TestAdmissionOfAnotherPackRefusesAHalfOrMalformedPin(t *testing.T) {
	t.Setenv(EnvEgressCIDRs, cpsEgress)
	t.Setenv(EnvDefaultAdminCIDRs, cpsAdmin)
	prev := Releases
	t.Cleanup(func() { Releases = prev })
	Releases = nil
	for _, tc := range malformedPins {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNodeContentDigest, tc.pin.Digest)
			t.Setenv(EnvNodeContentVersion, tc.pin.Version)
			r := validBase()
			r.Region = "fsn1"
			r.ControlPlaneSize = "cpx22"
			r.WorkerSize = "cpx32"
			status, err := AdmitRequest(&r)
			if status != http.StatusUnprocessableEntity {
				t.Fatalf("want 422, got %d %v", status, err)
			}
			wantMalformedPinRefusal(t, tc.says, err)
		})
	}
}

// The pin's form is judged for every request, whatever its cloud and its
// roles: on a pack that does not declare the key and on the one that does,
// with a control plane and with workers only.
func TestCheckNodeContentPinRefusesAHalfOrMalformedPinOnEveryPack(t *testing.T) {
	for _, provider := range []string{"hetzner", "aws"} {
		requests := map[string]Request{
			"control plane": {Provider: provider, Region: "r1", ControlPlaneSize: "cp"},
			"workers only":  {Provider: provider, Regions: []RegionSpec{{Provider: provider, CloudRegion: "r1", WorkerSize: "w"}}},
		}
		for role, req := range requests {
			for _, tc := range malformedPins {
				t.Run(provider+"/"+role+"/"+tc.name, func(t *testing.T) {
					wantMalformedPinRefusal(t, tc.says, CheckNodeContentPin(req, tc.pin))
				})
			}
		}
	}
}

func TestCheckNodeContentPinByPackAndRole(t *testing.T) {
	entries, err := os.ReadDir(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	unpinned := NodeContent{}
	pinned := NodeContent{Digest: pinAdmitDigest, Version: pinAdmitVersion}
	var declared []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, "_") {
			continue
		}
		if _, err := os.Stat(filepath.Join(ProvidersDir, name, "profile.yaml")); err != nil {
			continue
		}
		profile, err := EffectiveProfile(name, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		needs := profile.Spec.Bootstrap.ControlPlaneNeedsNodeContent
		if needs {
			declared = append(declared, name)
		}
		controlPlane := Request{Provider: name, Region: "r1", ControlPlaneSize: "cp"}
		workersOnly := Request{Provider: name, Regions: []RegionSpec{{Provider: name, CloudRegion: "r1", WorkerSize: "w"}}}
		for _, pin := range []NodeContent{unpinned, pinned} {
			if err := CheckNodeContentPin(workersOnly, pin); err != nil {
				t.Errorf("%s workers only, pin %+v: %v", name, pin, err)
			}
		}
		if err := CheckNodeContentPin(controlPlane, pinned); err != nil {
			t.Errorf("%s control plane, pinned: %v", name, err)
		}
		err = CheckNodeContentPin(controlPlane, unpinned)
		switch {
		case needs && (!errors.Is(err, ErrNodeContentUnpinned) || !strings.Contains(err.Error(), `"`+name+`"`)):
			t.Errorf("%s control plane, unpinned: want the refusal naming %q, got %v", name, name, err)
		case !needs && err != nil:
			t.Errorf("%s control plane, unpinned: the pack does not need the pin, got %v", name, err)
		}
	}
	// aws boots its control plane from the machine image of the node content;
	// given-server lays the node content onto a machine that is there already.
	if strings.Join(declared, ",") != "aws,given-server" {
		t.Fatalf("packs declaring controlPlaneNeedsNodeContent: %v, want [aws given-server]", declared)
	}
	mixed := Request{Regions: []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32"},
		{Provider: "aws", CloudRegion: "eu-central-1", WorkerSize: "m6i.xlarge"},
	}}
	if err := CheckNodeContentPin(mixed, unpinned); err != nil {
		t.Fatalf("workers only on the image-form pack, unpinned: %v", err)
	}
	mixed.Regions[1].ControlPlaneSize = "m6i.xlarge"
	if err := CheckNodeContentPin(mixed, unpinned); !errors.Is(err, ErrNodeContentUnpinned) {
		t.Fatalf("a control plane on the image-form pack, unpinned: want the refusal, got %v", err)
	}
	if err := CheckNodeContentPin(mixed, pinned); err != nil {
		t.Fatalf("a control plane on the image-form pack, pinned: %v", err)
	}
}
