package huawei

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const tenantDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata: {name: site-a}
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: example-cloud.test, authURL: "", insecureTLS: false}
  network: {apiCIDRs: ["192.0.2.0/24"]}
  regions:
    - {code: region-1, label: Region 1, location: Example City, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: image-of-the-document
    flavors:
      - {name: small.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: large.8, vcpu: 8, memoryGiB: 64, roles: [worker]}
    defaults: {controlPlaneFlavor: small.8, workerFlavor: large.8}
  registry: {mirrorEndpoint: "https://registry-mirror.example-cloud.test"}
`

const (
	callNetworks = "GET /v1/P/vpcs"
	callZones    = "GET /v2.1/P/os-availability-zone"
	callImages   = "GET /v2/cloudimages"
	callTypes    = "GET /v2/P/types"
)

func machineType(name, vcpus string, gib int, specs object) object {
	return object{"name": name, "vcpus": vcpus, "ram": gib * 1024, "os_extra_specs": specs}
}

// completeTenant is a project with everything that tenantDoc names.
func completeTenant() *tenantCloud {
	c := freeTenant(twoRegions)
	c.answers[callNetworks] = object{"vpcs": []object{}}
	c.answers[callZones] = object{"availabilityZoneInfo": []object{{"zoneName": "region-1a", "zoneState": object{"available": true}}}}
	c.answers[callImages] = object{"images": []object{{"id": "image-of-the-document", "status": "active", "min_disk": 40}}}
	c.answers[callFlavors] = object{"flavors": []object{
		machineType("small.8", "4", 32, object{"cond:operation:status": "abandon", "cond:operation:az": "region-1b(sellout), region-1a(normal)"}),
		machineType("large.8", "8", 64, object{}),
	}}
	c.answers[callTypes] = object{"volume_types": []object{{"name": "SATA"}, {"name": "SSD"}}}
	return c
}

func checkTenantOn(t *testing.T, c *tenantCloud, doc string) (providers.TenantReport, error) {
	t.Helper()
	srv := httptest.NewTLSServer(c)
	origEP, origQuota := endpointFor, vpcQuota
	defer func() { endpointFor, vpcQuota = origEP, origQuota; srv.Close() }()
	endpointFor = func(string, string, string) string { return srv.URL }
	vpcQuota = func(*Provider, context.Context, hwCreds, string) (int, int, error) { return 0, 5, nil }
	dir := filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers")
	profile, err := cloudprofile.CheckInstallation(dir, []byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	creds := callCreds(map[string]string{"access_key": "AK", "secret_key": "SK", "project_id": "P", "region": "region-1"})
	return New().CheckTenant(context.Background(), profile, providers.ProviderCreds{Raw: creds})
}

// one fails the test unless lines is exactly one line that holds every part.
func one(t *testing.T, what string, lines []string, parts ...string) {
	t.Helper()
	if len(lines) != 1 {
		t.Fatalf("%s: %q; want one line with %q", what, lines, parts)
	}
	for _, p := range parts {
		if !strings.Contains(lines[0], p) {
			t.Errorf("%s: %q does not say %q", what, lines[0], p)
		}
	}
}

func TestTenantCheck_Complete(t *testing.T) {
	c := completeTenant()
	r, err := checkTenantOn(t, c, tenantDoc)
	if err != nil || !r.Complete() {
		t.Fatalf("%v: %+v; want a complete project", err, r)
	}
	if want := 1 + 1 + 2 + 1 + 7; len(r.Found) != want {
		t.Errorf("%d things found, want %d: %q", len(r.Found), want, r.Found)
	}
	for _, call := range c.asked {
		if !strings.HasPrefix(call, http.MethodGet+" ") {
			t.Errorf("the check sent %s: it reads only", call)
		}
	}
}

// CLD-604: each thing that the project lacks is named, and nothing else is.
func TestTenantCheck_NamesWhatIsMissing(t *testing.T) {
	image := func(status string, disk int) any {
		return object{"images": []object{{"id": "image-of-the-document", "status": status, "min_disk": disk}}}
	}
	small := machineType("small.8", "4", 32, object{})
	for name, tc := range map[string]struct {
		call   string
		answer any
		want   []string
	}{
		"no image":               {callImages, object{"images": []object{}}, []string{`"image-of-the-document"`, "spec.compute.image", "share it"}},
		"another image":          {callImages, object{"images": []object{{"id": "other", "status": "active"}}}, []string{`"image-of-the-document"`, "no such image"}},
		"an image not ready":     {callImages, image("saving", 40), []string{`"saving"`}},
		"an image too large":     {callImages, image("active", 41), []string{"41 GB"}},
		"no machine type":        {callFlavors, object{"flavors": []object{small}}, []string{`"large.8"`, "does not offer"}},
		"a type sold out":        {callFlavors, object{"flavors": []object{small, machineType("large.8", "8", 64, object{"cond:operation:az": "region-1a(sellout)"})}}, []string{`"large.8"`, "zone region-1a"}},
		"a type in another zone": {callFlavors, object{"flavors": []object{small, machineType("large.8", "8", 64, object{"cond:operation:az": "region-1b(normal)"})}}, []string{`"large.8"`, "zone region-1a"}},
		"a type withdrawn":       {callFlavors, object{"flavors": []object{small, machineType("large.8", "8", 64, object{"cond:operation:status": "abandon"})}}, []string{`"large.8"`, "zone region-1a"}},
		"a type of another size": {callFlavors, object{"flavors": []object{small, machineType("large.8", "8", 32, object{})}}, []string{`"large.8"`, "8 processors and 64 GiB", "the cloud 8 and 32"}},
		"no zone":                {callZones, object{"availabilityZoneInfo": []object{{"zoneName": "region-1b", "zoneState": object{"available": true}}}}, []string{`"region-1a"`, "region-1b"}},
		"a closed zone":          {callZones, object{"availabilityZoneInfo": []object{{"zoneName": "region-1a", "zoneState": object{"available": false}}}}, []string{`"region-1a"`, "not available"}},
		"no disk type":           {callTypes, object{"volume_types": []object{{"name": "SATA"}}}, []string{"SSD"}},
		"no address":             {callAddresses, object{"quotas": object{"resources": []object{{"type": "publicIp", "used": 3, "quota": 3}}}}, []string{"public addresses", "3 of 3 used"}},
		"a quota of zero":        {callBalancers, object{"quota": object{"loadbalancer": 0}}, []string{"load balancers", "0 of 0 used"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := completeTenant()
			c.answers[tc.call] = tc.answer
			r, err := checkTenantOn(t, c, tenantDoc)
			if err != nil || r.Complete() || len(r.Unread) != 0 {
				t.Fatalf("%v: %+v; want one thing missing", err, r)
			}
			one(t, "missing", r.Missing, tc.want...)
		})
	}
}

// A project in which nothing was made yet: everything is named in one run.
func TestTenantCheck_EmptyTenant(t *testing.T) {
	c := completeTenant()
	c.answers[callImages] = object{"images": []object{}}
	c.answers[callFlavors] = object{"flavors": []object{}}
	c.answers[callTypes] = object{"volume_types": []object{}}
	c.answers[callZones] = object{"availabilityZoneInfo": []object{}}
	r, err := checkTenantOn(t, c, tenantDoc)
	if err != nil || len(r.Missing) != 5 {
		t.Fatalf("%v: %q; want the zone, the image, two machine types and the disk type", err, r.Missing)
	}
}

// What the cloud does not tell, or tells without the list, is not read and the
// project is not complete.
func TestTenantCheck_Unread(t *testing.T) {
	for call, want := range map[string]string{
		callImages: "machine image", callFlavors: "machine types", callZones: "zones", callTypes: "disk types",
		callDisks: "spec.quota.disks", callBalancers: "spec.quota.loadBalancers", callAddresses: "public addresses",
	} {
		for _, published := range []bool{false, true} {
			c := completeTenant()
			delete(c.answers, call)
			if published {
				c.answers[call] = object{}
			}
			r, err := checkTenantOn(t, c, tenantDoc)
			if err != nil || r.Complete() || len(r.Missing) != 0 {
				t.Fatalf("%s: %v: %+v; want one thing not read", call, err, r)
			}
			one(t, call, r.Unread, want)
		}
	}
	// The stated limits stand in for the two that this cloud does not tell.
	c := completeTenant()
	delete(c.answers, callDisks)
	delete(c.answers, callBalancers)
	r, err := checkTenantOn(t, c, tenantDoc+"  quota: {disks: 200, loadBalancers: 10}\n")
	if err != nil || !r.Complete() {
		t.Errorf("%v: %+v; want a complete project", err, r)
	}
}

// A type that the document gives to other regions is not looked for here.
func TestTenantCheck_ATypeOfAnotherRegion(t *testing.T) {
	c := completeTenant()
	c.answers[callFlavors] = object{"flavors": []object{machineType("small.8", "4", 32, object{}), machineType("large.8", "8", 64, object{})}}
	doc := strings.Replace(tenantDoc, "    defaults:", "      - {name: far.8, vcpu: 8, memoryGiB: 64, roles: [worker], regions: [region-2]}\n    defaults:", 1)
	doc = strings.Replace(doc, "  compute:", "    - {code: region-2, label: Region 2, location: Example City, zones: [region-2a], defaultZone: region-2a}\n  compute:", 1)
	r, err := checkTenantOn(t, c, doc)
	if err != nil || !r.Complete() {
		t.Errorf("%v: %+v; want a complete project", err, r)
	}
}

// A key that the cloud refuses is one error, not a list of things not read.
func TestTenantCheck_RefusedKey(t *testing.T) {
	c := completeTenant()
	c.status[callNetworks] = []int{http.StatusUnauthorized}
	if _, err := checkTenantOn(t, c, tenantDoc); err == nil || len(c.asked) != 1 {
		t.Errorf("error %v after %q; want a refusal at the first call", err, c.asked)
	}
}

// The disk that the check compares with is the one that the module orders.
func TestTenantDiskMatchesTheModule(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers", "huawei", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{"system_disk_type": strconv.Quote(systemDiskType), "system_disk_size": strconv.Itoa(systemDiskGB)} {
		var got []string
		for _, m := range regexp.MustCompile(`(?m)^\s*`+field+`\s*=\s*(\S+)`).FindAllStringSubmatch(string(src), -1) {
			got = append(got, m[1])
		}
		if len(got) == 0 || slices.ContainsFunc(got, func(s string) bool { return s != want }) {
			t.Errorf("main.tf has %s %q, the check %s", field, got, want)
		}
	}
}
