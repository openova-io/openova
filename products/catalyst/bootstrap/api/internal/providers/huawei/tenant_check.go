// tenant_check.go: what a cloud project still lacks before an installation is
// created in it (CLD-604). It reads the project against the installation
// document: the zone, the machine image, every machine type, the disk type of
// the machines, and the numbers a creation is checked against
// (installation_quota.go). It orders nothing and changes nothing.

package huawei

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.TenantChecker = (*Provider)(nil)

// The system disk the module gives every machine (main.tf; TestTenantDiskMatchesTheModule).
const (
	systemDiskType = "SSD"
	systemDiskGB   = 40
)

// tenantReader reads one cloud project into its report.
type tenantReader struct {
	client *http.Client
	hw     hwCreds
	report providers.TenantReport
}

func (t *tenantReader) found(format string, a ...any) {
	t.report.Found = append(t.report.Found, fmt.Sprintf(format, a...))
}

func (t *tenantReader) missing(format string, a ...any) {
	t.report.Missing = append(t.report.Missing, fmt.Sprintf(format, a...))
}

func (t *tenantReader) unread(format string, a ...any) {
	t.report.Unread = append(t.report.Unread, fmt.Sprintf(format, a...))
}

// CheckTenant implements providers.TenantChecker.
func (p *Provider) CheckTenant(ctx context.Context, profile *cloudprofile.Profile, creds providers.ProviderCreds) (providers.TenantReport, error) {
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return providers.TenantReport{}, err
	}
	at := slices.IndexFunc(profile.Spec.Regions, func(r cloudprofile.Region) bool { return r.Code == hw.Region })
	if at < 0 {
		return providers.TenantReport{}, fmt.Errorf("huawei: the installation document names no region %q", hw.Region)
	}
	// A key the cloud does not take leaves everything unread; it is said once.
	if err := p.ValidateCreds(ctx, creds); err != nil {
		return providers.TenantReport{}, err
	}
	t := &tenantReader{client: httpClientFor(hw), hw: hw}
	region, compute := profile.Spec.Regions[at], profile.Spec.Compute
	t.checkZones(ctx, region)
	t.checkImage(ctx, strings.TrimSpace(compute.Image))
	t.checkFlavors(ctx, compute, region.DefaultZone)
	t.checkDiskType(ctx)
	t.checkQuota(ctx, p, profile.Spec.Quota)
	if err := ctx.Err(); err != nil {
		return providers.TenantReport{}, err
	}
	return t.report, nil
}

// checkZones names each zone of the document that the cloud does not offer.
func (t *tenantReader) checkZones(ctx context.Context, region cloudprofile.Region) {
	zones := slices.Clone(region.Zones)
	if region.DefaultZone != "" && !slices.Contains(zones, region.DefaultZone) {
		zones = append(zones, region.DefaultZone)
	}
	var answer struct {
		Zones *[]struct {
			Name  string `json:"zoneName"`
			State struct {
				Available bool `json:"available"`
			} `json:"zoneState"`
		} `json:"availabilityZoneInfo"`
	}
	err := askCloud(ctx, t.client, t.hw, "ecs", "/v2.1/{p}/os-availability-zone", &answer)
	if err == nil && answer.Zones == nil {
		err = fmt.Errorf("the cloud's answer holds no list of zones")
	}
	if err != nil {
		t.unread("the zones of region %s: %v", region.Code, err)
		return
	}
	offered := map[string]bool{}
	var names []string
	for _, z := range *answer.Zones {
		offered[z.Name] = z.State.Available
		names = append(names, z.Name)
	}
	for _, z := range zones {
		switch open, listed := offered[z]; {
		case !listed:
			t.missing("zone %q (spec.regions): the cloud offers %s", z, cmp.Or(strings.Join(names, ", "), "none"))
		case !open:
			t.missing("zone %q (spec.regions): the cloud says that it is not available", z)
		default:
			t.found("zone %s", z)
		}
	}
}

// checkImage names the image of the document when the project cannot start a
// machine from it: it is not in the project, not ready, or larger than the
// system disk.
func (t *tenantReader) checkImage(ctx context.Context, id string) {
	var answer struct {
		Images *[]struct {
			ID      string `json:"id"`
			Status  string `json:"status"`
			MinDisk int    `json:"min_disk"`
		} `json:"images"`
	}
	err := askCloud(ctx, t.client, t.hw, "ims", "/v2/cloudimages?id="+url.QueryEscape(id), &answer)
	if err == nil && answer.Images == nil {
		err = fmt.Errorf("the cloud's answer holds no list of images")
	}
	if err != nil {
		t.unread("the machine image %q (spec.compute.image): %v", id, err)
		return
	}
	for _, image := range *answer.Images {
		if image.ID != id {
			continue
		}
		switch {
		case image.Status != "active":
			t.missing("the machine image %q (spec.compute.image) is there, but its state is %q, not active", id, image.Status)
		case image.MinDisk > systemDiskGB:
			t.missing("the machine image %q (spec.compute.image) needs a disk of %d GB; a machine of the platform has %d", id, image.MinDisk, systemDiskGB)
		default:
			t.found("machine image %s", id)
		}
		return
	}
	t.missing("the machine image %q (spec.compute.image): the project has no such image; make it there, or share it with this project and accept it", id)
}

// checkFlavors names each machine type of the document that the cloud does not
// offer, does not start in zone, or sells in another size.
func (t *tenantReader) checkFlavors(ctx context.Context, compute cloudprofile.Compute, zone string) {
	listed, err := listFlavors(ctx, t.client, t.hw)
	if err != nil {
		t.unread("the machine types (spec.compute.flavors): %v", err)
		return
	}
	offered := map[string]cloudFlavor{}
	for _, f := range listed {
		offered[f.Name] = f
	}
	for _, want := range compute.Flavors {
		if len(want.Regions) > 0 && !slices.Contains(want.Regions, t.hw.Region) {
			continue
		}
		f, ok := offered[want.Name]
		switch {
		case !ok:
			t.missing("the machine type %q (spec.compute.flavors): the cloud does not offer it to this project", want.Name)
		case !f.startsIn(zone):
			t.missing("the machine type %q (spec.compute.flavors): the cloud starts none of it in zone %s", want.Name, zone)
		case !f.sameSize(want):
			t.missing("the machine type %q (spec.compute.flavors): the document says %d processors and %g GiB, the cloud %s and %g", want.Name, want.VCPU, want.MemoryGiB, f.VCPUs, float64(f.RAM)/1024)
		default:
			t.found("machine type %s", want.Name)
		}
	}
	if d := compute.Defaults; d != nil {
		for _, name := range []string{d.ControlPlaneFlavor, d.WorkerFlavor} {
			if _, listed := flavorNamed(name, compute.Flavors); !listed {
				t.missing("the machine type %q (spec.compute.defaults): spec.compute.flavors does not name it", name)
			}
		}
	}
}

// checkDiskType names the disk type of the platform's machines when the cloud
// does not sell it.
func (t *tenantReader) checkDiskType(ctx context.Context) {
	var answer struct {
		Types *[]struct {
			Name string `json:"name"`
		} `json:"volume_types"`
	}
	err := askCloud(ctx, t.client, t.hw, "evs", "/v2/{p}/types", &answer)
	if err == nil && answer.Types == nil {
		err = fmt.Errorf("the cloud's answer holds no list of disk types")
	}
	if err != nil {
		t.unread("the disk types: %v", err)
		return
	}
	for _, d := range *answer.Types {
		if d.Name == systemDiskType {
			t.found("disk type %s", systemDiskType)
			return
		}
	}
	t.missing("the disk type %s, which every machine of the platform has: the cloud does not offer it to this project", systemDiskType)
}

// checkQuota names each number of the project of which nothing is free, and
// each the cloud does not tell. Whether the free ones are enough depends on the
// installation: the check before its creation says that.
func (t *tenantReader) checkQuota(ctx context.Context, p *Provider, stated *cloudprofile.Quota) {
	readings := readTenantQuota(ctx, t.client, t.hw, stated)
	var networks quotaReading
	networks.used, networks.limit, networks.err = vpcQuota(p, ctx, t.hw, t.hw.Region)
	const quotaNetworks = "networks"
	readings[quotaNetworks] = networks
	fields := map[string]string{quotaDisks: "spec.quota.disks", quotaBalancers: "spec.quota.loadBalancers"}
	for _, kind := range append([]string{quotaNetworks}, quotaKinds...) {
		q := readings[kind]
		switch {
		case !q.known() && fields[kind] != "":
			t.unread("the limit of %s: %v; state the limit agreed with the cloud in %s of the installation document", kind, q.err, fields[kind])
		case !q.known():
			t.unread("the limit of %s: %v", kind, q.err)
		case q.limit == noLimit:
			t.found("%s: no limit", kind)
		case q.fits(1):
			t.found("%s: %d free", kind, q.limit-q.used)
		default:
			t.missing("%s: none is free (%d of %d used)", kind, q.used, q.limit)
		}
	}
}

// startsIn reports whether a machine of the type can be started in zone. The
// zone's own state wins over the state of the type; a type that names zones and
// not this one is not started there, and one without any state is offered.
func (f cloudFlavor) startsIn(zone string) bool {
	offered := []string{"", "normal", "promotion"}
	zones := 0
	for _, part := range strings.Split(f.Specs.Zones, ",") {
		name, state, ok := strings.Cut(strings.TrimSpace(part), "(")
		if !ok {
			continue
		}
		zones++
		if name == zone {
			return slices.Contains(offered, strings.TrimSuffix(state, ")"))
		}
	}
	return zones == 0 && slices.Contains(offered, f.Specs.Status)
}

// sameSize reports whether the type has the processors and the memory that the
// installation document gives it.
func (f cloudFlavor) sameSize(d cloudprofile.Flavor) bool {
	return strings.TrimSpace(f.VCPUs) == strconv.Itoa(d.VCPU) && math.Abs(float64(f.RAM)/1024-d.MemoryGiB) < 0.01
}
