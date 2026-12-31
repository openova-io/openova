// sweeper.go — the capabilities of this adapter that the janitor and the
// wipe reach through providers.As: OrphanSweeper (the five project-wide
// orphan sweeps) and LivenessProber (the name-prefix server probe), and the
// post-destroy volume step of Wipe (#5028). They replace the janitor's type
// assertion on *Provider and its five sweep calls (CLD-111).

package huawei

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var (
	_ providers.OrphanSweeper  = (*Provider)(nil)
	_ providers.LivenessProber = (*Provider)(nil)
)

// sweepFunc is the shape of the five SweepOrphan* methods.
type sweepFunc func(p *Provider, ctx context.Context, hw hwCreds, region string, sel reclaim, destructive bool, progress func(msg string)) (int, error)

// sweepKind is one kind of SweepOrphans: its stable name (the janitor logs
// orphan<name>Deleted or orphan<name>WouldReap), the time it may take, and
// the sweep it runs.
type sweepKind struct {
	name   string
	budget time.Duration
	sweep  sweepFunc
}

// sweepKinds run in this order. The budgets are those the janitor gave each
// sweep: the VPC cascade and the bucket emptying are slower than a single
// delete, and the throttled EVS reap (#5028, about 0.9 s per delete) needs ten
// minutes to drain a full backlog. A package variable only so a test can stand
// in for the cloud API; production never reassigns it.
var sweepKinds = []sweepKind{
	{"EIPs", 2 * time.Minute, (*Provider).SweepOrphanEIPs},
	{"Keypairs", 2 * time.Minute, (*Provider).SweepOrphanKeypairs},
	{"VPCs", 5 * time.Minute, (*Provider).sweepOrphanVPCs},
	{"EVS", 10 * time.Minute, (*Provider).SweepOrphanEVS},
	{"OBSBuckets", 5 * time.Minute, (*Provider).SweepOrphanOBSBuckets},
}

// rest is what the project still holds after the sweeps.
type rest struct {
	remaining map[string][]string // id of an ended installation to "kind item"
	// purge names the ended installations with something left that is not a
	// disk: the wipe's own calls, which select by name, remove it.
	purge map[string]bool
	lines []string // what is not touched, for progress
}

// readRest lists every kind of leftoverListings, the scaling groups with their
// configurations and the buckets once and says
// whose each item is. A list that cannot be read is an error: nobody may then
// say that nothing is left. A package variable for the same reason as
// sweepKinds.
var readRest = func(ctx context.Context, hw hwCreds, sel reclaim) (rest, error) {
	client := httpClientFor(hw)
	out := rest{remaining: map[string][]string{}, purge: map[string]bool{}}
	var errs []error
	sortOut := func(kind string, items []map[string]any, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("the %s are not known: %w", kind, err))
			return
		}
		var others, unmarked []string
		for _, it := range items {
			label, marks := itemMarks(it)
			e, ended := sel.owner(marks...)
			switch {
			case ended:
				out.remaining[e.id] = append(out.remaining[e.id], kind+" "+label)
				out.purge[e.id] = out.purge[e.id] || kind != "volumes"
			case slices.ContainsFunc(marks, func(m string) bool { return strings.HasPrefix(m, "catalyst-") }):
				others = append(others, label)
			default:
				unmarked = append(unmarked, label)
			}
		}
		if len(others) > 0 {
			out.lines = append(out.lines, providers.NotTouched(kind, providers.OfAnother, others))
		}
		if len(unmarked) > 0 {
			out.lines = append(out.lines, providers.NotTouched(kind, providers.WithoutMark, unmarked))
		}
	}
	for _, l := range leftoverListings {
		items, _, err := listItems(ctx, client, hw, l)
		sortOut(l.kind, items, err)
	}
	// A scaling group that stands starts servers by itself, also with none now.
	for _, kind := range []scalingKind{scalingGroups, scalingConfigurations} {
		all, _, err := allScalingObjects(client, hw, hw.Region, kind)
		items := make([]map[string]any, 0, len(all))
		for _, o := range all {
			items = append(items, map[string]any{"name": o.Name})
		}
		sortOut(kind.list, items, err)
	}
	items, err := listBuckets(ctx, client.Transport, hw, hw.Region)
	sortOut("buckets", items, err)
	return out, errors.Join(errs...)
}

// itemMarks returns the label of a listed item and the texts that can name an
// installation: its name, the bandwidth of an address, the metadata of a disk.
func itemMarks(it map[string]any) (string, []string) {
	if kp, ok := it["keypair"].(map[string]any); ok {
		it = kp
	}
	label, marks := itemString(it, "name"), []string{itemString(it, "name")}
	if address := itemString(it, "public_ip_address"); address != "" {
		label, marks = address, []string{itemString(it, "bandwidth_name")}
	}
	meta, _ := it["metadata"].(map[string]any)
	for key := range meta {
		marks = append(marks, itemString(meta, key))
	}
	return label, marks
}

// purgeEnded removes what the five sweeps do not know (scaling groups, servers,
// balancers, NAT gateways, security groups, peerings, IAM users) of one ended installation,
// with the calls of its wipe, which select by the same scope. A package
// variable for the same reason as sweepKinds.
var purgeEnded = func(ctx context.Context, hw hwCreds, e endedScope, progress func(msg string)) error {
	client := httpClientFor(hw)
	out := &providers.WipeResult{ProviderPurge: map[string][]string{}}
	if err := purgeHuaweiResources(ctx, client, hw, hw.Region, e.deploymentScope, e.id, progress, out); err != nil {
		out.Errors = append(out.Errors, err.Error())
	}
	purgeIAMUsers(client, hw, hw.Region, e.deploymentScope, progress, out)
	var errs []error
	for _, line := range out.Errors {
		errs = append(errs, errors.New(line))
	}
	return errors.Join(errs...)
}

// SweepKinds implements providers.OrphanSweeper.
func (p *Provider) SweepKinds() []string {
	out := make([]string, 0, len(sweepKinds))
	for _, k := range sweepKinds {
		out = append(out, k.name)
	}
	return out
}

// SweepOrphans implements providers.OrphanSweeper: every kind of sweepKinds in
// turn, each within its budget, then the read of everything the project still
// holds. Only an item whose name carries the identity of an installation of
// in.Ended is removed (reclaim.go). What another installation owns and what no
// installation marked, a free disk of a storage driver included, is reported
// and not touched. What the five sweeps do not know of an ended installation is
// removed with the calls of its wipe, and then everything is read again. A kind
// that fails does not stop the next; the errors are joined. The region is
// in.CloudRegion, else the credentials'. A nil in.ProtectedIDs is refused
// before any call.
func (p *Provider) SweepOrphans(ctx context.Context, in providers.SweepInput) (providers.SweepResult, error) {
	progress := in.Progress
	if progress == nil {
		progress = func(string) {}
	}
	if in.ProtectedIDs == nil {
		return providers.SweepResult{}, errors.New("huawei: orphan sweep refused: no protected deployment prefixes")
	}
	hw, err := credsFromProviderCreds(in.Creds)
	if err != nil {
		return providers.SweepResult{}, err
	}
	if region := strings.TrimSpace(in.CloudRegion); region != "" {
		hw.Region = region
	}
	sel, passed := newReclaim(in)
	res := providers.SweepResult{Deleted: map[string]int{}, NotSearched: passed}
	var errs []error
	for _, k := range sweepKinds {
		kctx, cancel := context.WithTimeout(ctx, k.budget)
		n, serr := k.sweep(p, kctx, hw, hw.Region, sel, in.Destructive, progress)
		cancel()
		res.Deleted[k.name] = n
		if serr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k.name, serr))
		}
	}
	read := func() (rest, error) {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return readRest(rctx, hw, sel)
	}
	left, rerr := read()
	if in.Destructive && len(left.purge) > 0 {
		pctx, cancel := context.WithTimeout(ctx, purgeEndedBudget)
		for _, e := range sel.ended {
			if !left.purge[e.id] {
				continue
			}
			if perr := purgeEnded(pctx, hw, e, progress); perr != nil {
				errs = append(errs, fmt.Errorf("the remains of %s: %w", e.id, perr))
			}
		}
		cancel()
		left, rerr = read()
	}
	if rerr != nil {
		errs = append(errs, rerr)
	}
	res.Remaining = left.remaining
	for _, line := range left.lines {
		progress("huawei " + hw.Region + ": " + line)
	}
	for _, e := range sel.ended {
		if items := left.remaining[e.id]; len(items) > 0 {
			progress(fmt.Sprintf("huawei %s: still there of the ended installation %s: %s", hw.Region, e.id, strings.Join(items, ", ")))
		}
	}
	return res, errors.Join(errs...)
}

// purgeEndedBudget is the time purgeEnded may take for all installations of one
// sweep. The next sweep goes on where it stopped.
const purgeEndedBudget = 10 * time.Minute

// HasLiveInfrastructure implements providers.LivenessProber: whether any ECS
// still bears the deployment's name prefix (HasServersByNamePrefix, #5327).
// Wave 5.4 disabled tags on HCS, so the tag-scoped ListServers can return zero
// for a live deployment; this probe does not read tags. Missing credentials
// are an error, never "gone".
func (p *Provider) HasLiveInfrastructure(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) (bool, error) {
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return true, err
	}
	alive, err := p.HasServersByNamePrefix(ctx, hw, hw.Region, sovereignFQDN, deploymentID)
	if err != nil {
		return true, fmt.Errorf("huawei name-prefix probe: %w", err)
	}
	return alive, nil
}

// reapDetachedVolumes is the last step of Wipe (#5028). `tofu destroy`
// removes what the module declared, not the `pvc-*` volumes the storage
// driver created at run time; once the nodes are gone nothing detaches and
// deletes them, and they fill the project's volume quota. This reaps the
// detached `pvc-*` volumes of the wiped deployment, destructively (the
// operator asked to wipe), while every prefix of spec.ProtectedIDs stays
// protected. The wiped deployment's own prefix is removed from that set. A
// volume that is attached, or not named `pvc-*`, is never deleted
// (isReclaimableOrphanEVS). A nil spec.ProtectedIDs reaps nothing. A volume it
// could not delete, one that still detaches and a list that failed set the
// DisksLeft of out, named in its Errors; nothing here clears it. It runs once in a wipe: our own driver
// writes no deployment id on a volume, so the protection by prefix does not see
// another installation's volume that is free while its Pod moves.
func (p *Provider) reapDetachedVolumes(ctx context.Context, spec providers.WipeSpec, hw hwCreds, region string, progress func(msg string), out *providers.WipeResult) int {
	if spec.ProtectedIDs == nil {
		out.KindsNotRead = append(out.KindsNotRead, sweptKind)
		return 0
	}
	protected := maps.Clone(spec.ProtectedIDs)
	if len(spec.DeploymentID) >= 8 {
		delete(protected, spec.DeploymentID[:8])
	}
	reaped, left, err := sweepEVS(ctx, hw, region, reclaim{protected: protected, anyEnded: true}, true, func(msg string) {
		progress("post-destroy EVS backstop: " + msg)
	})
	if err != nil {
		progress("post-destroy EVS backstop error (#5028): " + err.Error())
		out.Errors = append(out.Errors, "the disks of the storage driver could not be looked for and deleted: "+err.Error())
		out.KindsNotRead = append(out.KindsNotRead, sweptKind)
	} else {
		out.KindsRead = append(out.KindsRead, sweptKind)
	}
	for _, disk := range left {
		out.Errors = append(out.Errors, "a disk of the storage driver is left: "+disk)
	}
	if err != nil || len(left) > 0 {
		out.DisksLeft, out.VerifiedZeroOrphans = true, false
	}
	if reaped > 0 {
		progress(fmt.Sprintf("post-destroy EVS backstop reaped %d detached CSI volume(s) tofu destroy left orphaned (#5028)", reaped))
	}
	return reaped
}
