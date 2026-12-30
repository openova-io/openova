package cloudprofile

import (
	"strings"
	"testing"
)

const capabilitiesLine = "  capabilities: {multiRegion: true, multiCloudRegion: false}\n"

// serviceWant is what Spec.Service returns for one composite kind.
type serviceWant struct {
	present, ok bool
	reason      string
}

// TestServices covers spec.services: the reader Spec.Service by composite kind, the closed schema, the
// installation that overrides a pack's service, and the repository packs. Every row reads both kinds,
// so an entry read under the other kind's key fails the row.
func TestServices(t *testing.T) {
	withServices := func(services string) string {
		return strings.Replace(demoProfile, capabilitiesLine, capabilitiesLine+"  services: "+services+"\n", 1)
	}
	for _, tc := range []struct {
		name, services   string
		bucket, postgres serviceWant
	}{
		{name: "absent services", services: ""},
		{name: "services without an entry", services: "{}"},
		{name: "object buckets available", services: "{objectbuckets: {available: true}}", bucket: serviceWant{present: true, ok: true}},
		{name: "object buckets not available with a reason", services: "{objectbuckets: {available: false, reason: no object storage here}}", bucket: serviceWant{present: true, reason: "no object storage here"}},
		{name: "PostgreSQL available", services: "{postgresinstances: {available: true}}", postgres: serviceWant{present: true, ok: true}},
		{name: "PostgreSQL not available with a reason", services: "{postgresinstances: {available: false, reason: no managed PostgreSQL here}}", postgres: serviceWant{present: true, reason: "no managed PostgreSQL here"}},
		{
			name:     "both, each with its own value",
			services: "{objectbuckets: {available: false, reason: no object storage here}, postgresinstances: {available: true}}",
			bucket:   serviceWant{present: true, reason: "no object storage here"},
			postgres: serviceWant{present: true, ok: true},
		},
		{
			name:     "both, the other way round",
			services: "{objectbuckets: {available: true}, postgresinstances: {available: false, reason: no managed PostgreSQL here}}",
			bucket:   serviceWant{present: true, ok: true},
			postgres: serviceWant{present: true, reason: "no managed PostgreSQL here"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := demoProfile
			if tc.services != "" {
				doc = withServices(tc.services)
			}
			p := loadDemo(t, doc)
			for _, k := range []struct {
				kind string
				want serviceWant
			}{{"ObjectBucket", tc.bucket}, {"PostgresInstance", tc.postgres}} {
				s, present := p.Spec.Service(k.kind)
				if present != k.want.present || s.Available != k.want.ok || s.Reason != k.want.reason {
					t.Errorf("Service(%s) = %+v, %v; want available %v reason %q present %v", k.kind, s, present, k.want.ok, k.want.reason, k.want.present)
				}
			}
			if _, present := p.Spec.Service("Cache"); present {
				t.Error("Service(Cache) is present: no profile names it")
			}
		})
	}

	for _, tc := range []struct {
		services string
		err      error
		path     string
	}{
		{"{objectbuckets: {available: true, region: r1}}", ErrUnknownField, "spec.services.objectbuckets.region"},
		{"{postgresinstances: {available: true, region: r1}}", ErrUnknownField, "spec.services.postgresinstances.region"},
		{"{caches: {available: true}}", ErrUnknownField, "spec.services.caches"},
		{"{objectbuckets: {reason: none}}", ErrMissingField, "spec.services.objectbuckets.available"},
		{"{postgresinstances: {reason: none}}", ErrMissingField, "spec.services.postgresinstances.available"},
	} {
		_, err := Load(fixtureDir(t, withServices(tc.services)))
		wantField(t, err, tc.err, tc.path)
	}

	// An installation of a cloud without the service says so over the pack, and keeps the pack's
	// other entries.
	pack := loadDemo(t, strings.Replace(demoPackProfile, capabilitiesLine, capabilitiesLine+"  services: {objectbuckets: {available: true}, postgresinstances: {available: true}}\n", 1))
	for _, tc := range []struct {
		name, override   string
		bucket, postgres serviceWant
	}{
		{
			name:     "no object storage",
			override: "{objectbuckets: {available: false, reason: this site has no object storage}}",
			bucket:   serviceWant{present: true, reason: "this site has no object storage"},
			postgres: serviceWant{present: true, ok: true},
		},
		{
			name:     "no managed PostgreSQL",
			override: "{postgresinstances: {available: false, reason: this site has no managed PostgreSQL}}",
			bucket:   serviceWant{present: true, ok: true},
			postgres: serviceWant{present: true, reason: "this site has no managed PostgreSQL"},
		},
	} {
		eff, err := Merge(pack, parse(t, installation+"  services: "+tc.override+"\n"))
		if err != nil {
			t.Fatalf("%s: Merge: %v", tc.name, err)
		}
		for _, k := range []struct {
			kind string
			want serviceWant
		}{{"ObjectBucket", tc.bucket}, {"PostgresInstance", tc.postgres}} {
			s, present := eff.Spec.Service(k.kind)
			if present != k.want.present || s.Available != k.want.ok || s.Reason != k.want.reason {
				t.Errorf("%s: effective Service(%s) = %+v, %v; want available %v reason %q present %v", tc.name, k.kind, s, present, k.want.ok, k.want.reason, k.want.present)
			}
		}
	}

	profiles, err := Load(providersDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, kind := range []string{"ObjectBucket", "PostgresInstance"} {
		if s, ok := profiles["huawei"].Spec.Service(kind); !ok || !s.Available {
			t.Errorf("huawei Service(%s) = %+v, %v; want available", kind, s, ok)
		}
	}
}
