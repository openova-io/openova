package huawei

import (
	"context"
	"errors"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// The table of the variables of this cloud (CLD-162): each installation
// value comes from one field of the effective profile, and a field that is
// absent or empty is used as the table says or refused on "installation" with
// a sentence; no value is defaulted. The credential variables come from the
// credentials map, huawei_region from the call's region.
func TestTfVars_TheTableOfTheInstallationVariables(t *testing.T) {
	want := map[string]any{
		"huawei_access_key": "ak", "huawei_secret_key": "sk", "huawei_project_id": "pid",
		"huawei_region": testRegion, "obs_bucket_name": "the-bucket",
		"cloud_api_domain": testDomain, "cloud_auth_url": "https://iam.region-1.example-cloud.test/v3",
		"cloud_api_insecure_tls": "true", "cloud_installation": "test-installation",
		"image_id": "00000000-0000-4000-8000-000000000001", "default_control_plane_flavor": "m7n.xlarge.8",
		"default_worker_flavor": "m7n.2xlarge.8", "registry_mirror_endpoint": "http://192.0.2.10:5000",
	}
	replace := func(old, new string) func(string) string {
		return func(doc string) string {
			if !strings.Contains(doc, old) {
				t.Fatalf("the test installation has no %q", old)
			}
			return strings.Replace(doc, old, new, 1)
		}
	}
	cases := []struct {
		name    string
		profile func() *cloudprofile.Profile
		changed map[string]any // the cells of want that differ; "" means refused
		refusal string
	}{
		{"every field present: used", func() *cloudprofile.Profile { return installationProfile(t) }, nil, ""},
		{"no installation, the pack alone: refused", func() *cloudprofile.Profile { return packProfile(t) }, nil, "needs an installation document"},
		{"api.domain empty: refused", func() *cloudprofile.Profile {
			return installationProfile(t, replace("domain: example-cloud.test", `domain: ""`))
		}, nil, "gives no cloud API domain"},
		{"api absent: refused", func() *cloudprofile.Profile {
			return installationProfile(t, replace(`  api: {domain: example-cloud.test, authURL: "https://iam.region-1.example-cloud.test/v3", insecureTLS: true}`+"\n", ""))
		}, nil, "gives no cloud API domain"},
		{"api.authURL empty: used, the module derives it", func() *cloudprofile.Profile {
			return installationProfile(t, replace(`authURL: "https://iam.region-1.example-cloud.test/v3"`, `authURL: ""`))
		}, map[string]any{"cloud_auth_url": ""}, ""},
		{"api.insecureTLS false: used", func() *cloudprofile.Profile {
			return installationProfile(t, replace("insecureTLS: true", "insecureTLS: false"))
		}, map[string]any{"cloud_api_insecure_tls": "false"}, ""},
		{"api.insecureTLS absent: used as false, the schema's", func() *cloudprofile.Profile {
			return installationProfile(t, replace(", insecureTLS: true", ""))
		}, map[string]any{"cloud_api_insecure_tls": "false"}, ""},
		{"compute.defaults absent: refused", func() *cloudprofile.Profile {
			return installationProfile(t, replace("    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}\n", ""))
		}, nil, "gives no default flavors"},
		{"registry absent: used, no mirror", func() *cloudprofile.Profile {
			return installationProfile(t, replace("  registry:\n    mirrorEndpoint: \"http://192.0.2.10:5000\"\n", ""))
		}, map[string]any{"registry_mirror_endpoint": ""}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := providers.ProvisionSpec{Creds: creds(), ObjectStorage: providers.ObjectStorageSpec{Bucket: "the-bucket"},
				Regions: []providers.RegionSpec{{CloudRegion: testRegion}}}
			got, err := (&Provider{}).TfVars(spec, tc.profile())
			if tc.refusal != "" {
				var fe *providers.FieldError
				if !errors.As(err, &fe) || fe.Field != "installation" || !strings.Contains(fe.Message, tc.refusal) {
					t.Fatalf("TfVars = %v, %v; want a refusal on installation that says %q", got, err, tc.refusal)
				}
				return
			}
			if err != nil {
				t.Fatalf("TfVars: %v", err)
			}
			w := map[string]any{}
			for k, v := range want {
				w[k] = v
			}
			for k, v := range tc.changed {
				w[k] = v
			}
			if !reflect.DeepEqual(got, w) {
				t.Errorf("TfVars = %v\nwant %v", got, w)
			}
		})
	}
	// An empty image and an empty default flavor are refused by the schema of
	// an installation of this pack: such a document never becomes an
	// effective profile, so TfVars never sees it.
	for old, empty := range map[string]string{"image: 00000000-0000-4000-8000-000000000001": `image: ""`, "workerFlavor: m7n.2xlarge.8": `workerFlavor: ""`} {
		if _, err := cloudprofile.Merge(packProfile(t), mustParse(t, strings.Replace(testInstallationDoc, old, empty, 1))); err == nil {
			t.Errorf("an installation with %s became an effective profile", empty)
		}
	}
	// A nil profile gives the credential variables only: the wipe's probe of
	// which variable carries each credential.
	got, err := (&Provider{}).TfVars(providers.ProvisionSpec{Creds: creds()}, nil)
	if err != nil || len(got) != 5 || got["huawei_access_key"] != "ak" {
		t.Errorf("TfVars(nil profile) = %v, %v; want the five credential variables", got, err)
	}
}

// NET-186: the switch that moves the public name servers to the edge nodes
// is written to the var-file only for a deployment created with it on; a
// spec without it leaves the variable absent, so the module's default
// (false) holds for an installed Sovereign whose var-file never had it.
func TestTfVars_DNSEdgeOnlyIsWrittenOnlyWhenTheSpecSetsIt(t *testing.T) {
	for _, on := range []bool{true, false} {
		spec := providers.ProvisionSpec{Creds: creds(), ObjectStorage: providers.ObjectStorageSpec{Bucket: "the-bucket"},
			Regions: []providers.RegionSpec{{CloudRegion: testRegion}}, DNSEdgeOnly: on}
		got, err := (&Provider{}).TfVars(spec, installationProfile(t))
		if err != nil {
			t.Fatalf("TfVars(DNSEdgeOnly=%t): %v", on, err)
		}
		v, present := got["dns_edge_only"]
		if on && v != true {
			t.Errorf("TfVars(DNSEdgeOnly=true)[dns_edge_only] = %v, %t; want true", v, present)
		}
		if !on && present {
			t.Errorf("TfVars(DNSEdgeOnly=false) wrote dns_edge_only = %v; want the variable absent", v)
		}
	}
}

func mustParse(t *testing.T, doc string) *cloudprofile.Profile {
	t.Helper()
	p, err := cloudprofile.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

// The place of a provision: the region the credentials name, else the one
// region of the profile; its zone is the region's defaultZone. A region the profile does not list, or no
// region when the profile names several, is refused on "region".
func TestNormalize_PlaceFromTheInstallation(t *testing.T) {
	two := func(doc string) string {
		return strings.Replace(doc, "    - {code: region-1, label: Region 1, location: Test, zones: [region-1a], defaultZone: region-1a}\n",
			"    - {code: region-1, label: Region 1, location: Test, zones: [region-1a], defaultZone: region-1a}\n"+
				"    - {code: region-2, label: Region 2, location: Test, zones: [region-2a], defaultZone: region-2a}\n"+
				"    - {code: region-3, label: Region 3, location: Test, zones: [region-3a, region-3b], defaultZone: region-3b}\n", 1)
	}
	for _, tc := range []struct {
		name, region string
		edit         []func(string) string
		wantRegion   string
		wantZone     string
		refused      bool
	}{
		{"one region, none named: used", "", nil, testRegion, testZone, false},
		{"the named region: used", testRegion, nil, testRegion, testZone, false},
		{"a region the installation does not list: refused", "region-9", nil, "region-9", "", true},
		{"three regions, none named: refused", "", []func(string) string{two}, "", "", true},
		{"defaultZone: used", "region-3", []func(string) string{two}, "region-3", "region-3b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := creds()
			if tc.region != "" {
				c.Raw["region"] = tc.region
			}
			spec := providers.ProvisionSpec{Creds: c, Regions: []providers.RegionSpec{{CloudRegion: "a", WorkerCount: 3}, {Code: "b", CloudRegion: "b", WorkerCount: 3}}}
			err := New().Normalize(&spec, installationProfile(t, tc.edit...))
			var fe *providers.FieldError
			if refused := errors.As(err, &fe) && fe.Field == "region"; refused != tc.refused {
				t.Fatalf("Normalize = %v; want refused on region: %v", err, tc.refused)
			}
			for i, r := range spec.Regions {
				if r.CloudRegion != tc.wantRegion || r.Zone != tc.wantZone {
					t.Errorf("regions[%d] = %+v; want cloud region %q, zone %q", i, r, tc.wantRegion, tc.wantZone)
				}
			}
		})
	}
}

// Normalize places the regions before any check: a spec that fails the
// credential check still has the one cloud region and its zone in every
// entry, its cloudRegion as its code, because the engine writes the module's
// regions from the spec as Normalize leaves it.
func TestNormalize_PlacesRegionsBeforeTheChecks(t *testing.T) {
	spec := providers.ProvisionSpec{
		Creds: providers.ProviderCreds{Raw: map[string]string{"region": testRegion}},
		Regions: []providers.RegionSpec{
			{CloudRegion: "zone-tag-a", Zone: "not-written", WorkerCount: 3},
			{Code: "kept-code", CloudRegion: "zone-tag-b", WorkerCount: 3},
		},
	}
	if err := (&Provider{}).Normalize(&spec, installationProfile(t)); err == nil {
		t.Fatal("Normalize accepted a spec without the IAM credentials")
	}
	for i, want := range []providers.RegionSpec{
		{Code: "zone-tag-a", CloudRegion: testRegion, Zone: testZone, WorkerCount: 3},
		{Code: "kept-code", CloudRegion: testRegion, Zone: testZone, WorkerCount: 3},
	} {
		if spec.Regions[i] != want {
			t.Errorf("regions[%d] = %+v, want %+v", i, spec.Regions[i], want)
		}
	}
}

// The cloud of the adapter's tests: neutral names (RFC 2606, RFC 5737).
const (
	testDomain = "example-cloud.test"
	testRegion = "region-1"
	testZone   = "region-1a"
)

// testHW is the settings of a call in the adapter's tests.
var testHW = hwCreds{AccessKey: "ak", SecretKey: "sk", ProjectID: "proj", Region: testRegion, Domain: testDomain, InsecureTLS: true}

// callCreds returns m with the settings the engine stamps on every cloud call
// (provisioner.StampCloudCall) and the region; a key of m wins.
func callCreds(m map[string]string) map[string]string {
	out := map[string]string{"region": testRegion, provisioner.CloudAPIDomainKey: testDomain, provisioner.CloudAPIInsecureTLSKey: "true"}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// CLD-162: every cloud call of the adapter takes the cloud's API domain, its
// TLS posture and the region from the settings the engine stamps, and a call
// that lacks one is refused with a sentence before any request leaves: the
// fake cloud (the endpointFor override) receives nothing.
func TestCloudCall_RefusedBeforeAnyRequestWithoutItsSettings(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	origEP, origOBS := endpointFor, obsEndpointFor
	t.Cleanup(func() { endpointFor, obsEndpointFor = origEP, origOBS })
	endpointFor = func(string, string, string) string { return srv.URL }
	obsEndpointFor = func(string, string) string { return strings.TrimPrefix(srv.URL, "http://") }
	origDestroy := tofuDestroy
	t.Cleanup(func() { tofuDestroy = origDestroy })
	tofuDestroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { hits.Add(1); return nil }

	keys := map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "proj"}
	without := func(drop string, value ...string) providers.ProviderCreds {
		c := callCreds(keys)
		delete(c, drop)
		if len(value) == 1 {
			c[drop] = value[0]
		}
		return providers.ProviderCreds{Raw: c}
	}
	settings := []struct {
		name  string
		creds providers.ProviderCreds
		want  string
	}{
		{"no domain", without(provisioner.CloudAPIDomainKey), "no cloud API domain"},
		{"an empty domain", without(provisioner.CloudAPIDomainKey, " "), "no cloud API domain"},
		{"no TLS posture", without(provisioner.CloudAPIInsecureTLSKey), "cloud_api_insecure_tls is \"\""},
		{"a malformed TLS posture", without(provisioner.CloudAPIInsecureTLSKey, "yes"), "cloud_api_insecure_tls is \"yes\""},
		{"no region", without("region"), "no cloud region"},
	}
	p := New()
	ctx := context.Background()
	calls := map[string]func(providers.ProviderCreds) error{
		"check of credentials": func(c providers.ProviderCreds) error { return p.ValidateCreds(ctx, c) },
		"list of servers": func(c providers.ProviderCreds) error {
			_, err := p.ListServers(ctx, "0123456789abcdef", "sov.example.test", c)
			return err
		},
		"liveness probe": func(c providers.ProviderCreds) error {
			_, err := p.HasLiveInfrastructure(ctx, "0123456789abcdef", "sov.example.test", c)
			return err
		},
		"wipe": func(c providers.ProviderCreds) error {
			_, err := p.Wipe(ctx, providers.WipeSpec{DeploymentID: "0123456789abcdef", SovereignFQDN: "sov.example.test", Creds: c}, nil)
			return err
		},
		"orphan sweep": func(c providers.ProviderCreds) error {
			_, err := p.SweepOrphans(ctx, providers.SweepInput{Creds: c, ProtectedIDs: map[string]struct{}{}})
			return err
		},
		"leftovers": func(c providers.ProviderCreds) error {
			_, err := p.ListLeftovers(ctx, providers.LeftoverSpec{DeploymentID: "0123456789abcdef", SovereignFQDN: "sov.example.test", Creds: c})
			return err
		},
		"pre-flight": func(c providers.ProviderCreds) error {
			_, err := p.Preflight(ctx, providers.PreflightInput{Spec: providers.ProvisionSpec{DeploymentID: "0123456789abcdef", SovereignFQDN: "sov.example.test",
				Creds: c, Regions: []providers.RegionSpec{{Code: "a"}}}, ProtectedIDs: map[string]struct{}{}})
			return err
		},
		"gateway members": func(c providers.ProviderCreds) error {
			_, err := p.ReconcileGatewayELBMembers(ctx, c, "sov.example.test", []string{"10.0.0.1"}, nil, 443, 80, false, nil)
			return err
		},
		"console members": func(c providers.ProviderCreds) error {
			_, err := p.ReconcileConsoleELBMembers(ctx, c, "sov.example.test", []string{"10.0.0.1"}, nil, 8443, 8080, false, nil)
			return err
		},
	}
	for call, run := range calls {
		for _, s := range settings {
			hits.Store(0)
			err := run(s.creds)
			if err == nil || !strings.Contains(err.Error(), s.want) || !strings.Contains(err.Error(), "refused before any request") {
				t.Errorf("%s with %s: err = %v; want a refusal that says %q", call, s.name, err, s.want)
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("%s with %s: %d request(s) reached the cloud; want none", call, s.name, n)
			}
		}
	}
}

// The settings of a call reach the request: the endpoint is the service,
// the region and the stamped domain, and nothing else.
func TestEndpointFor_IsTheServiceTheRegionAndTheDomain(t *testing.T) {
	if got, want := endpointFor("vpc", "region-9", "cloud-b.example.test"), "https://vpc.region-9.cloud-b.example.test"; got != want {
		t.Errorf("endpointFor = %q; want %q", got, want)
	}
	if got, want := obsEndpointFor("region-9", "cloud-b.example.test"), "obs.region-9.cloud-b.example.test"; got != want {
		t.Errorf("obsEndpointFor = %q; want %q", got, want)
	}
	for insecure, want := range map[string]bool{"true": true, "false": false} {
		hw, err := credsFromProviderCreds(providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "a", "secret_key": "s", "project_id": "p", provisioner.CloudAPIInsecureTLSKey: insecure})})
		if err != nil {
			t.Fatalf("credsFromProviderCreds: %v", err)
		}
		tr := httpClientFor(hw).Transport.(*http.Transport)
		if got := tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify; got != want || hw.Domain != testDomain || hw.Region != testRegion {
			t.Errorf("insecure %s: skip verify %v, domain %q, region %q; want %v, %q, %q", insecure, got, hw.Domain, hw.Region, want, testDomain, testRegion)
		}
	}
}

// testInstallationDoc is a neutral installation document of the pack: every
// installation field the adapter reads, with values of no real installation.
const testInstallationDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: example-cloud.test, authURL: "https://iam.region-1.example-cloud.test/v3", insecureTLS: true}
  regions:
    - {code: region-1, label: Region 1, location: Test, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: s7n.large.4, vcpu: 2, memoryGiB: 8, roles: [control-plane, worker]}
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
  registry:
    mirrorEndpoint: "http://192.0.2.10:5000"
`

// installationProfile is the effective profile of the pack of this repository
// with testInstallationDoc, after edit changed the document's text.
func installationProfile(t *testing.T, edit ...func(string) string) *cloudprofile.Profile {
	t.Helper()
	doc := testInstallationDoc
	for _, e := range edit {
		doc = e(doc)
	}
	parsed, err := cloudprofile.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse the test installation: %v", err)
	}
	eff, err := cloudprofile.Merge(packProfile(t), parsed)
	if err != nil {
		t.Fatalf("merge the test installation: %v", err)
	}
	return eff
}

// The wipe hands the engine's destroy the installation the settings of its
// call were stamped from, so that an old workdir is regenerated from the same
// effective profile (CLD-162); the adapter reads no installation itself.
func TestWipe_PassesTheInstallationToTheDestroy(t *testing.T) {
	origDestroy, origEP, origOBS := tofuDestroy, endpointFor, obsEndpointFor
	t.Cleanup(func() { tofuDestroy, endpointFor, obsEndpointFor = origDestroy, origEP, origOBS })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"scaling_groups":[],"scaling_configurations":[]}`))
	}))
	t.Cleanup(srv.Close)
	endpointFor = func(string, string, string) string { return srv.URL }
	obsEndpointFor = func(string, string) string { return strings.TrimPrefix(srv.URL, "http://") }
	var got provisioner.Request
	tofuDestroy = func(_ context.Context, req provisioner.Request, _ chan<- provisioner.Event) error {
		got = req
		return errors.New("stop here")
	}
	creds := callCreds(map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "proj", provisioner.InstallationSetting: "test-installation"})
	_, _ = New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: "0123456789abcdef", SovereignFQDN: "sov.example.test", Creds: providers.ProviderCreds{Raw: creds}}, nil)
	if got.Installation != "test-installation" || got.Credential("region") != testRegion {
		t.Errorf("destroy request: installation %q, region %q; want test-installation and %s", got.Installation, got.Credential("region"), testRegion)
	}
}
