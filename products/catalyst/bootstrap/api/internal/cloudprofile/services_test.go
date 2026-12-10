package cloudprofile

import (
	"strings"
	"testing"
)

const capabilitiesLine = "  capabilities: {multiRegion: true, multiCloudRegion: false}\n"

// TestServices covers spec.services: the reader Spec.Service by composite kind, the closed schema, the
// installation that overrides a pack's service, and the repository packs.
func TestServices(t *testing.T) {
	withServices := func(services string) string {
		return strings.Replace(demoProfile, capabilitiesLine, capabilitiesLine+"  services: "+services+"\n", 1)
	}
	for _, tc := range []struct {
		name, services string
		present, ok    bool
		reason         string
	}{
		{name: "absent services", services: ""},
		{name: "available", services: "{objectbuckets: {available: true}}", present: true, ok: true},
		{name: "not available with a reason", services: "{objectbuckets: {available: false, reason: no object storage here}}", present: true, reason: "no object storage here"},
		{name: "services without object buckets", services: "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := demoProfile
			if tc.services != "" {
				doc = withServices(tc.services)
			}
			p := loadDemo(t, doc)
			s, present := p.Spec.Service("ObjectBucket")
			if present != tc.present || s.Available != tc.ok || s.Reason != tc.reason {
				t.Errorf("Service(ObjectBucket) = %+v, %v; want available %v reason %q present %v", s, present, tc.ok, tc.reason, tc.present)
			}
			if _, present := p.Spec.Service("Cache"); present {
				t.Error("Service(Cache) is present: no profile names it")
			}
		})
	}

	_, err := Load(fixtureDir(t, withServices("{objectbuckets: {available: true, region: r1}}")))
	wantField(t, err, ErrUnknownField, "spec.services.objectbuckets.region")
	_, err = Load(fixtureDir(t, withServices("{caches: {available: true}}")))
	wantField(t, err, ErrUnknownField, "spec.services.caches")
	_, err = Load(fixtureDir(t, withServices("{objectbuckets: {reason: none}}")))
	wantField(t, err, ErrMissingField, "spec.services.objectbuckets.available")

	// An installation of a cloud without the service says so over the pack.
	pack := loadDemo(t, strings.Replace(demoPackProfile, capabilitiesLine, capabilitiesLine+"  services: {objectbuckets: {available: true}}\n", 1))
	eff, err := Merge(pack, parse(t, installation+"  services: {objectbuckets: {available: false, reason: this site has no object storage}}\n"))
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if s, ok := eff.Spec.Service("ObjectBucket"); !ok || s.Available || s.Reason != "this site has no object storage" {
		t.Errorf("effective Service(ObjectBucket) = %+v, %v; want the installation's", s, ok)
	}

	profiles, err := Load(providersDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s, ok := profiles["huawei"].Spec.Service("ObjectBucket"); !ok || !s.Available {
		t.Errorf("huawei Service(ObjectBucket) = %+v, %v; want available", s, ok)
	}
}
