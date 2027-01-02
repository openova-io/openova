// installation_quota.go: the check of the cloud project's quota against the
// whole installation, before anything of it is ordered (INF-631).
//
// What the installation asks for is added up over all its regions in six
// numbers: machines, processors, memory, disks, public addresses and load
// balancers. Each is compared with what the project still has free, and a
// project that is short of one is refused with every number that is short, the
// needed one beside the free one. A quota that the cloud does not tell is named
// as not read and is never taken for enough; for the two kinds whose quota not
// every installation of this cloud publishes, the installation document can
// state the limit (spec.quota).

package huawei

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The six numbers, in the order of the refusal.
const (
	quotaMachines   = "machines"
	quotaProcessors = "processors"
	quotaMemory     = "GiB of memory"
	quotaDisks      = "disks"
	quotaAddresses  = "public addresses"
	quotaBalancers  = "load balancers"
)

var quotaKinds = []string{quotaMachines, quotaProcessors, quotaMemory, quotaDisks, quotaAddresses, quotaBalancers}

// What the module builds in a region beside the control plane and the workers
// (infra/providers/huawei/main.tf; TestNeedsMatchTheModule holds them equal).
const (
	// edgeMachines is the default of edge_pool.count; an edge machine has the
	// region's worker flavor.
	edgeMachines = 2
	// A machine has one system disk, a control plane one more for its seal key.
	disksPerMachine = 1
	sealDisks       = 1
	// storageDriverDisks are the volumes that the platform's own databases and
	// stores claim from the storage driver in a new region. They are no object
	// of the module: scripts/prov-preflight.sh asks for 120 free ones for an
	// installation of two regions.
	storageDriverDisks = 60
)

// tenantNeeds is what an installation still has to order, by kind, and the
// flavors whose size is not known, whose processors and memory are not in it.
type tenantNeeds struct {
	count   map[string]int
	unsized []string
}

// installationNeeds adds up what spec asks for in all its regions, apart from
// what stands already: the machines, addresses and balancers that the state
// holds (inState), and the egress addresses an earlier attempt left with the
// installation (kept, by resource address). flavors gives a flavor's size.
func installationNeeds(spec providers.ProvisionSpec, compute cloudprofile.Compute, inState, kept map[string]bool, flavors []cloudprofile.Flavor) tenantNeeds {
	needs := tenantNeeds{count: map[string]int{}}
	var memory float64
	var defaults cloudprofile.FlavorDefaults
	if compute.Defaults != nil {
		defaults = *compute.Defaults
	}
	machine := func(address, flavor string, disks int) {
		if inState["huaweicloud_compute_instance."+address] {
			return
		}
		needs.count[quotaMachines]++
		needs.count[quotaDisks] += disks
		size, ok := flavorNamed(flavor, flavors)
		if !ok {
			if !slices.Contains(needs.unsized, flavor) {
				needs.unsized = append(needs.unsized, flavor)
			}
			return
		}
		needs.count[quotaProcessors] += size.VCPU
		memory += size.MemoryGiB
	}
	other := func(kind, address string) {
		if !inState[address] && !kept[address] {
			needs.count[kind]++
		}
	}
	for i, r := range spec.Regions {
		code := cmp.Or(strings.TrimSpace(r.Code), strings.TrimSpace(r.CloudRegion))
		control, worker := cmp.Or(r.ControlPlaneSize, defaults.ControlPlaneFlavor), cmp.Or(r.WorkerSize, defaults.WorkerFlavor)
		for n := range controlPlaneMachines {
			address := fmt.Sprintf("control_plane[%d]", i*controlPlaneMachines+n)
			machine(address, control, disksPerMachine+sealDisks)
			if n == 0 && !inState["huaweicloud_compute_instance."+address] {
				needs.count[quotaDisks] += storageDriverDisks
			}
		}
		workers := r.WorkerCount
		if workers <= 0 {
			workers = workersWhenNone
		}
		for n := range workers {
			machine(fmt.Sprintf("worker[%q]", fmt.Sprintf("%s-%d", code, n)), worker, disksPerMachine)
		}
		for n := range edgeMachines {
			machine(fmt.Sprintf("edge[%q]", fmt.Sprintf("%s-%d", code, n)), worker, disksPerMachine)
		}
		for _, k := range egressEIPs {
			other(quotaAddresses, eipTarget{code: code, kind: k.kind}.resource())
		}
		other(quotaAddresses, fmt.Sprintf("huaweicloud_vpc_eip.elb_primary[%d]", i))
		other(quotaBalancers, fmt.Sprintf("huaweicloud_elb_loadbalancer.primary[%d]", i))
		if !spec.SharedConsole {
			other(quotaAddresses, fmt.Sprintf("huaweicloud_vpc_eip.elb_console[%d]", i))
			other(quotaBalancers, fmt.Sprintf("huaweicloud_elb_loadbalancer.console[%d]", i))
		}
	}
	needs.count[quotaMemory] = int(math.Ceil(memory))
	return needs
}

// tenantVerdict compares needs with the project's readings. short names every
// number that is too small, unread every number that the project needs and the
// cloud did not tell, fits every number that is enough; each in the order of
// quotaKinds.
func tenantVerdict(needs tenantNeeds, readings map[string]quotaReading) (short, unread, fits []string) {
	for _, kind := range quotaKinds {
		n := needs.count[kind]
		if n == 0 {
			continue
		}
		q, asked := readings[kind]
		switch {
		case !asked:
			unread = append(unread, fmt.Sprintf("%s (%d needed): the quota was not asked for", kind, n))
		case !q.known():
			unread = append(unread, fmt.Sprintf("%s (%d needed): %v", kind, n, q.err))
		case !q.fits(n):
			short = append(short, fmt.Sprintf("%s: %d needed, %d free", kind, n, max(0, q.limit-q.used)))
		case q.limit == noLimit:
			fits = append(fits, fmt.Sprintf("%s: %d needed, no limit", kind, n))
		default:
			fits = append(fits, fmt.Sprintf("%s: %d needed, %d free", kind, n, q.limit-q.used))
		}
	}
	for _, flavor := range needs.unsized {
		unread = append(unread, fmt.Sprintf("the processors and the memory of the machine type %q: neither the installation document nor the cloud's list names it", flavor))
	}
	return short, unread, fits
}

// quotaRefusal is the answer to an administrator whose project is not shown to
// be large enough, nil when it is.
func quotaRefusal(regions int, short, unread []string) error {
	if len(short)+len(unread) == 0 {
		return nil
	}
	text := fmt.Sprintf("the cloud project is not shown to have room for this installation (%d region(s)); nothing more was ordered.", regions)
	if len(short) > 0 {
		text += " Short: " + strings.Join(short, "; ") + "."
	}
	if len(unread) > 0 {
		text += " Not read, and not taken for enough: " + strings.Join(unread, "; ") + "."
	}
	return errors.New(text + " Raise the project's quota or free what it no longer needs, then start the creation again; docs/RUNBOOKS.md 2.48 says where a limit is stated that this cloud does not tell.")
}

// checkInstallationQuota refuses an installation that the project has no room
// for, before the first address is asked for. An installation whose state holds
// everything asks for nothing and reads nothing.
func (p *Provider) checkInstallationQuota(ctx context.Context, in providers.PreflightInput, progress func(string)) error {
	hw, err := credsFromProviderCreds(in.Spec.Creds)
	if err != nil {
		return err
	}
	profile, err := provisioner.EffectiveProfile(Name, in.Spec.Installation)
	if err != nil {
		return err
	}
	compute, client := profile.Spec.Compute, httpClientFor(hw)
	flavors := compute.Flavors
	if len(flavors) == 0 {
		flavors = installationFlavors
	}
	needs := installationNeeds(in.Spec, compute, in.InState, nil, flavors)
	if needs.count[quotaMachines]+needs.count[quotaAddresses]+needs.count[quotaBalancers] == 0 {
		return nil
	}
	if len(needs.unsized) > 0 {
		// A failed listing leaves the flavors without a size, and they are named.
		if listed, err := listFlavors(ctx, client, hw); err != nil {
			progress(fmt.Sprintf("the cloud's list of machine types was not read: %v", err))
		} else {
			flavors = append(slices.Clone(flavors), sizesOf(listed)...)
		}
	}
	kept := map[string]bool{}
	if needs.count[quotaAddresses] > 0 {
		// The choice of the egress addresses takes these up again. A failed
		// listing counts none, so the need is never told too small.
		if existing, err := listPublicIPs(client, hw, hw.Region); err == nil {
			kept = keptEgress(in.Spec, existing)
		}
	}
	needs = installationNeeds(in.Spec, compute, in.InState, kept, flavors)
	readings := readTenantQuota(ctx, client, hw, profile.Spec.Quota)
	if err := ctx.Err(); err != nil {
		return err
	}
	short, unread, fits := tenantVerdict(needs, readings)
	if err := quotaRefusal(len(in.Spec.Regions), short, unread); err != nil {
		return err
	}
	progress("the cloud project has room for the installation: " + strings.Join(fits, "; "))
	return nil
}

// keptEgress are the resource addresses of the egress EIPs of spec for which
// an earlier attempt of this deployment left an address that is used again
// (reusableNATEIP).
func keptEgress(spec providers.ProvisionSpec, existing []rawPublicIP) map[string]bool {
	kept := map[string]bool{}
	if len(spec.DeploymentID) < 8 {
		return kept
	}
	prefix := egressPrefix(spec)
	refused := blocklist()
	for _, r := range spec.Regions {
		for _, k := range egressEIPs {
			t := eipTarget{code: cmp.Or(strings.TrimSpace(r.Code), strings.TrimSpace(r.CloudRegion)), kind: k.kind, bw: k.bw}
			if _, ok := reusableNATEIP(existing, prefix, t, refused); ok {
				kept[t.resource()] = true
			}
		}
	}
	return kept
}

// noLimit is the limit of a reading for a quota the cloud does not bound; it
// tells it as a negative number.
const noLimit = math.MaxInt32

// readingOf is the reading of a used number and a limit as the cloud told them.
// One that is absent from the answer is not read: absent is not zero.
func readingOf(used, limit *int) quotaReading {
	switch {
	case limit == nil:
		return quotaReading{err: errors.New("the cloud's answer names no limit")}
	case *limit < 0:
		return quotaReading{limit: noLimit}
	case used == nil:
		return quotaReading{err: errors.New("the cloud's answer does not say how much is used")}
	}
	return quotaReading{used: *used, limit: *limit}
}

// readTenantQuota reads the quota of the project for each of quotaKinds. A
// reading that failed carries its error; for the disks and the load balancers
// the limit that the installation document states stands in, with the number the
// project's own list holds.
func readTenantQuota(ctx context.Context, client *http.Client, hw hwCreds, stated *cloudprofile.Quota) map[string]quotaReading {
	out := map[string]quotaReading{}
	var compute struct {
		Absolute struct {
			Machines       *int `json:"maxTotalInstances"`
			MachinesUsed   *int `json:"totalInstancesUsed"`
			Processors     *int `json:"maxTotalCores"`
			ProcessorsUsed *int `json:"totalCoresUsed"`
			MemoryMiB      *int `json:"maxTotalRAMSize"`
			MemoryUsedMiB  *int `json:"totalRAMUsed"`
		} `json:"absolute"`
	}
	a := &compute.Absolute
	if err := askCloud(ctx, client, hw, "ecs", "/v1/{p}/cloudservers/limits", &compute); err != nil {
		failed := quotaReading{err: err}
		out[quotaMachines], out[quotaProcessors], out[quotaMemory] = failed, failed, failed
	} else {
		out[quotaMachines] = readingOf(a.MachinesUsed, a.Machines)
		out[quotaProcessors] = readingOf(a.ProcessorsUsed, a.Processors)
		memory := readingOf(a.MemoryUsedMiB, a.MemoryMiB)
		if memory.known() && memory.limit != noLimit {
			// Whole GiB that are free: a part of one is none.
			memory = quotaReading{limit: max(0, memory.limit-memory.used) / 1024}
		}
		out[quotaMemory] = memory
	}

	var disks struct {
		Set struct {
			Volumes *struct {
				Limit    *int `json:"limit"`
				InUse    *int `json:"in_use"`
				Reserved int  `json:"reserved"`
			} `json:"volumes"`
		} `json:"quota_set"`
	}
	if err := askCloud(ctx, client, hw, "evs", "/v2/{p}/os-quota-sets/{p}?usage=True", &disks); err != nil {
		out[quotaDisks] = quotaReading{err: err}
	} else if v := disks.Set.Volumes; v == nil {
		out[quotaDisks] = readingOf(nil, nil)
	} else {
		out[quotaDisks] = readingOf(v.InUse, v.Limit)
		if q := out[quotaDisks]; q.known() {
			q.used += v.Reserved
			out[quotaDisks] = q
		}
	}

	var addresses struct {
		Quotas struct {
			Resources []struct {
				Type  string `json:"type"`
				Used  *int   `json:"used"`
				Quota *int   `json:"quota"`
			} `json:"resources"`
		} `json:"quotas"`
	}
	out[quotaAddresses] = readingOf(nil, nil)
	if err := askCloud(ctx, client, hw, "vpc", "/v1/{p}/quotas?type=publicIp", &addresses); err != nil {
		out[quotaAddresses] = quotaReading{err: err}
	}
	for _, r := range addresses.Quotas.Resources {
		if r.Type == "publicIp" {
			out[quotaAddresses] = readingOf(r.Used, r.Quota)
		}
	}

	// The balancers' quota comes without the number in use: the list tells it.
	var balancers struct {
		Quota struct {
			LoadBalancer *int `json:"loadbalancer"`
		} `json:"quota"`
	}
	err := askCloud(ctx, client, hw, "elb", "/v3/{p}/elb/quotas", &balancers)
	out[quotaBalancers] = counted(ctx, client, hw, "load_balancers", balancers.Quota.LoadBalancer, err)

	if stated != nil {
		if !out[quotaDisks].known() && stated.Disks != nil {
			out[quotaDisks] = counted(ctx, client, hw, "volumes", stated.Disks, nil)
		}
		if !out[quotaBalancers].known() && stated.LoadBalancers != nil {
			out[quotaBalancers] = counted(ctx, client, hw, "load_balancers", stated.LoadBalancers, nil)
		}
	}
	return out
}

// counted is the reading of limit against the number of objects that the
// project's whole list of kind holds (leftoverListings).
func counted(ctx context.Context, client *http.Client, hw hwCreds, kind string, limit *int, err error) quotaReading {
	if err != nil {
		return quotaReading{err: err}
	}
	if limit == nil || *limit < 0 {
		return readingOf(nil, limit)
	}
	items, err := wholeList[struct{}](ctx, client, hw, hw.Region, kind)
	if err != nil {
		return quotaReading{err: err}
	}
	used := len(items)
	return readingOf(&used, limit)
}

// A call that failed in transit, or that the cloud answered with a failure of
// its own, is asked quotaTries times, quotaPause apart.
const (
	quotaTries = 3
	quotaPause = 5 * time.Second
)

// askCloud reads path of service into answer; {p} is the project.
func askCloud(ctx context.Context, client *http.Client, hw hwCreds, service, path string, answer any) error {
	url := endpointFor(service, hw.Region, hw.Domain) + strings.ReplaceAll(path, "{p}", hw.ProjectID)
	for tried := 1; ; tried++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		body, status, err := doSignedRequest(client, hw, http.MethodGet, url, nil)
		if err == nil && status == http.StatusOK {
			if err := json.Unmarshal(body, answer); err != nil {
				return fmt.Errorf("the cloud's answer cannot be read: %w", err)
			}
			return nil
		}
		passing := err != nil || status >= 500 || status == http.StatusTooManyRequests
		if err == nil {
			err = fmt.Errorf("the cloud answered %d: %s", status, snippet(body, 240))
		}
		if !passing || tried == quotaTries {
			return err
		}
		if werr := pauseFor(ctx, quotaPause); werr != nil {
			return werr
		}
	}
}
