package controller

// Per-Application DNS that follows the Primary (ADR-0027 R9).
//
// For each name of an Application placed in more than one region there is
// one item of the shape of the bp-powerdns `geoFailover.records`: the
// hostname, the regions with the Primary first and then the Application's
// other regions in placement order, the door that serves the name in each
// region, ttl 60 and probePort 443. The items of
// every Application live in ONE file of the fleet repository,
// clusters/<fqdn>/continuum/dns-items/dns-items.yaml: a ConfigMap
// flux-system/powerdns-dns-items that the Kustomization
// sovereign-dns-items applies in every region, and that kit slot 11 reads
// through `valuesFrom` into bp-powerdns. The hook of the zone writer's
// bp-powerdns writes each item as a LUA record
//
//	<name> 60 IN LUA A "ifportup(443, {{'<door of the Primary>'}, {'<door of the next region>'}})"
//
// so a lost region drops out without a commit and a planned move, which
// changes the order, moves the name.
//
// The door of an Application is the console door: the routes of an
// Organization's names attach to the gateway of the Organizations, whose
// address each region publishes as `consoleAddress` in the network
// registry (the same address as the edge where the two gateways are one).
// That gateway serves the names below the Organization's own public domain
// (orgPublicDomain), so only those have an item; every other host of an
// endpoint keeps the writer it has.
// An item is written only when every region of the Application publishes
// that address. Otherwise the items that stand stay as they are, the
// Application's status names the regions without an address, and the
// Application is read again after a fixed interval until they publish one
// (nextPass).
//
// The file is the controller's own: one commit per change, a compare-and-
// swap on the blob the controller read (a concurrent reconcile that wrote
// first makes this one requeue and read again). A file that is not readable
// (parseDNSItems) is never written over, as it may hold the items of other
// Applications: the Application says so in its status and tries again, until
// the file is restored from its history.
//
// The file also names the hostnames whose item was taken out of it
// (geoFailover.released): the organization controller deletes the records of
// those names and of no others. So a file that was made anew, which holds only
// the items of the Applications that were reconciled since, deletes nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/dnsitems"
	"github.com/openova-io/openova/core/controllers/pkg/endpoints"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const (
	// dnsItemsConfigMap is the ConfigMap kit slot 11 reads (valuesFrom).
	dnsItemsConfigMap = "powerdns-dns-items"
	// dnsItemsValuesKey holds the bp-powerdns values: geoFailover.records and
	// their count (pkg/dnsitems).
	dnsItemsValuesKey = "values.yaml"
	// dnsItemsOwnersKey maps each hostname to the Application (ns/name)
	// whose item it is; bp-powerdns does not read it.
	dnsItemsOwnersKey = "applications.yaml"
	// dnsItemTTL and dnsItemProbePort are the ttl and probe port of every
	// item (ADR-0027 R9).
	dnsItemTTL       = 60
	dnsItemProbePort = 443
	// dnsItemDoor is the door the routes of an Application attach to.
	dnsItemDoor = "console"

	// networkRegistryConfigMap in flux-system holds the network registry:
	// the published addresses of every region, in provisioning order.
	networkRegistryConfigMap = "sovereign-network-registry"
	networkRegistryKey       = "NETWORK_REGISTRY_JSON"

	// dnsItemsNotWritten opens what the status of an Application says while
	// its items are not written; nextPass reads the Application again as long
	// as it stands.
	dnsItemsNotWritten = "the address of the Application is not written: "
)

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// dnsItemsHeader opens the file.
const dnsItemsHeader = `# Written by the Application controller (ADR-0027 R9). Do not edit: the
# controller keeps it. A file that was removed or changed by hand is restored
# from its history.
`

// dnsItemsPath is the file of the DNS items in the fleet repository.
func dnsItemsPath(fqdn string) string {
	return "clusters/" + fqdn + "/continuum/dns-items/dns-items.yaml"
}

// dnsItem is one item: the shape of bp-powerdns geoFailover.records.
type dnsItem = dnsitems.Item

// ownedItem is an item and the Application (ns/name) it belongs to.
type ownedItem struct {
	item  dnsItem
	owner string
}

type dnsItemsConfigMapDoc struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   dnsItemsMeta      `json:"metadata"`
	Data       map[string]string `json:"data"`
}

type dnsItemsMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// renderDNSItems renders the file of items, sorted by hostname, and of the
// released hostnames.
func renderDNSItems(items []ownedItem, released []string) ([]byte, error) {
	sorted := append([]ownedItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].item.Hostname < sorted[j].item.Hostname })
	records := make([]dnsItem, 0, len(sorted))
	owners := map[string]string{}
	for _, o := range sorted {
		records = append(records, o.item)
		owners[o.item.Hostname] = o.owner
	}
	values, err := dnsitems.Render(records, released)
	if err != nil {
		return nil, err
	}
	ownersYAML, err := yaml.Marshal(owners)
	if err != nil {
		return nil, err
	}
	doc, err := yaml.Marshal(dnsItemsConfigMapDoc{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Metadata: dnsItemsMeta{
			Name:      dnsItemsConfigMap,
			Namespace: "flux-system",
			// helm-controller upgrades bp-powerdns when the ConfigMap changes.
			Labels: map[string]string{"reconcile.fluxcd.io/watch": "Enabled"},
		},
		Data: map[string]string{dnsItemsValuesKey: string(values), dnsItemsOwnersKey: string(ownersYAML)},
	})
	if err != nil {
		return nil, err
	}
	return append([]byte(dnsItemsHeader), doc...), nil
}

// parseDNSItems reads a file renderDNSItems wrote: the items and the released
// hostnames. A file without the list of items, with another number of items than
// it says (dnsitems.Parse), with a hostname that is not a valid name or stands
// twice, or whose owners are not one for each item, is an error.
func parseDNSItems(data []byte) ([]ownedItem, []string, error) {
	var doc dnsItemsConfigMapDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	if doc.Kind != "ConfigMap" || doc.Metadata.Name != dnsItemsConfigMap {
		return nil, nil, fmt.Errorf("not the ConfigMap %s", dnsItemsConfigMap)
	}
	// A file written before the count existed is read, and gets it with the
	// next write.
	list, err := dnsitems.Parse(doc.Data[dnsItemsValuesKey])
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", dnsItemsValuesKey, err)
	}
	owners := map[string]string{}
	if err := yaml.Unmarshal([]byte(doc.Data[dnsItemsOwnersKey]), &owners); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", dnsItemsOwnersKey, err)
	}
	var out []ownedItem
	seen := map[string]bool{}
	for _, it := range list.Items {
		host := it.Hostname
		switch {
		case dnsItemHostname(host) != host:
			return nil, nil, fmt.Errorf("%s: %q is not a hostname", dnsItemsValuesKey, host)
		case seen[host]:
			return nil, nil, fmt.Errorf("%s: two items for %s", dnsItemsValuesKey, host)
		case owners[host] == "":
			return nil, nil, fmt.Errorf("%s names no owner of the item %s", dnsItemsOwnersKey, host)
		}
		seen[host] = true
		out = append(out, ownedItem{item: it, owner: owners[host]})
	}
	if len(owners) != len(out) {
		return nil, nil, fmt.Errorf("%s names %d owners, %s holds %d items", dnsItemsOwnersKey, len(owners), dnsItemsValuesKey, len(out))
	}
	return out, list.Released, nil
}

// dnsItemHostname normalises a hostname; "" when it is not a DNS name of
// at least two labels.
func dnsItemHostname(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	if !strings.Contains(h, ".") || len(validation.IsDNS1123Subdomain(h)) > 0 {
		return ""
	}
	return h
}

// orgPublicDomain is the domain the public names of an Organization's
// Applications lie below, by the rule of orgdns that the Organization's own
// record sets and its console listener follow: `<label>.<parentDomain>`, or
// `<label>.<Sovereign>` of an internal Organization. "" when the Organization
// has none, when its label holds a dot (its names would lie below another
// Organization's), or when that domain would hold the names of the Sovereign
// itself.
func orgPublicDomain(org *unstructured.Unstructured, sovereignFQDN string) string {
	if org == nil {
		return ""
	}
	field := func(path ...string) string {
		v, _, _ := unstructured.NestedString(org.Object, path...)
		return v
	}
	o := orgdns.Org{
		Slug:         field("spec", "slug"),
		Kind:         field("spec", "kind"),
		SovereignRef: field("spec", "sovereignRef"),
		ParentDomain: field("spec", "tenantPublic", "parentDomain"),
		Subdomain:    field("spec", "tenantPublic", "subdomain"),
	}
	parent, _ := orgdns.Parent(o)
	label := orgdns.Label(o)
	if parent == "" || label == "" {
		return ""
	}
	domain := dnsItemHostname(label + "." + parent)
	if domain == "" || strings.Contains(label, ".") || strings.HasSuffix("."+strings.ToLower(sovereignFQDN), "."+domain) {
		return ""
	}
	return domain
}

// appDNSItems is the items of one Application: one per hostname of its
// endpoints that lies below domain, the public domain of its Organization,
// when it is placed in two or more regions, else none. The regions are the
// Primary first (when it is placed), then the placement's order.
func appDNSItems(eps []endpoints.Endpoint, domain, primary string, placed []string) []dnsItem {
	var order []string
	seen := map[string]bool{}
	add := func(r string) {
		if r != "" && !seen[r] {
			seen[r] = true
			order = append(order, r)
		}
	}
	for _, r := range placed {
		if r == primary {
			add(r)
		}
	}
	for _, r := range placed {
		add(r)
	}
	if len(order) < 2 || domain == "" {
		return nil
	}
	hosts := map[string]bool{}
	for _, e := range eps {
		if h := dnsItemHostname(e.Hostname); strings.HasSuffix(h, "."+domain) {
			hosts[h] = true
		}
	}
	out := make([]dnsItem, 0, len(hosts))
	for h := range hosts {
		out = append(out, dnsItem{Hostname: h, Door: dnsItemDoor, Regions: append([]string(nil), order...), TTL: dnsItemTTL, ProbePort: dnsItemProbePort})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out
}

// forOrganization names org in items as the Organization their records are
// written for, by its mark in the zone.
func forOrganization(org *unstructured.Unstructured, items []dnsItem) []dnsItem {
	for i := range items {
		items[i].Organization = dnsitems.Mark(org.GetName())
	}
	return items
}

// domainNotOwn says why the names below the public domain of org are not known
// to be its own, "" when they are: another Organization has the same domain, and
// the DNS step of org did not end with its own records at it (DNSReady of the
// present generation). Of two such Organizations only the one that holds the
// records gets items.
func (r *Reconciler) domainNotOwn(ctx context.Context, org *unstructured.Unstructured) (string, error) {
	domain := orgPublicDomain(org, r.Cfg.SovereignFQDN)
	if domain == "" {
		return "", nil
	}
	orgs, err := r.Dynamic.Resource(OrganizationGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list the Organizations that may have the domain %s too: %w", domain, err)
	}
	for i := range orgs.Items {
		other := &orgs.Items[i]
		if other.GetName() == org.GetName() || orgPublicDomain(other, r.Cfg.SovereignFQDN) != domain {
			continue
		}
		seen, _, _ := unstructured.NestedInt64(org.Object, "status", "observedGeneration")
		conditions, _, _ := unstructured.NestedSlice(org.Object, "status", "conditions")
		for _, c := range conditions {
			m, _ := c.(map[string]interface{})
			if m["type"] == "DNSReady" && m["status"] == "True" && seen == org.GetGeneration() {
				return "", nil
			}
		}
		return fmt.Sprintf("Organization %s has the domain %s too, and DNSReady of Organization %s does not say that the names are its own", other.GetName(), domain, org.GetName()), nil
	}
	return "", nil
}

// releasedNames are the hostnames whose records may go once the items cur of
// the file become next: the ones released before and those of the items that are
// taken out, without the names that have an item again.
func releasedNames(released []string, cur, next []ownedItem) []string {
	names := map[string]bool{}
	for _, host := range released {
		names[host] = true
	}
	for _, o := range cur {
		names[o.item.Hostname] = true
	}
	for _, o := range next {
		delete(names, o.item.Hostname)
	}
	out := make([]string, 0, len(names))
	for host := range names {
		out = append(out, host)
	}
	sort.Strings(out)
	return out
}

// mergeDNSItems replaces the items of owner with want. A hostname another
// Application already holds stays with it: the first claim keeps a name.
func mergeDNSItems(cur []ownedItem, owner string, want []dnsItem) []ownedItem {
	out := make([]ownedItem, 0, len(cur)+len(want))
	held := map[string]bool{}
	for _, o := range cur {
		if o.owner == owner {
			continue
		}
		out = append(out, o)
		held[o.item.Hostname] = true
	}
	for _, it := range want {
		if held[it.Hostname] {
			continue
		}
		held[it.Hostname] = true
		out = append(out, ownedItem{item: it, owner: owner})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].item.Hostname < out[j].item.Hostname })
	return out
}

// syncDNSItems sets the items of the Application owner (ns/name) to want
// in the file of DNS items, in one commit when the file changes. ensure
// writes the file, empty, when it is missing, so the Kustomization of
// every region finds its path. Nothing is written on a Sovereign of one
// region. A commit that lost the compare-and-swap returns
// errRegionFileMoved: the reconcile requeues and reads again.
func (r *Reconciler) syncDNSItems(ctx context.Context, owner string, want []dnsItem, ensure bool) error {
	fqdn := r.Cfg.SovereignFQDN
	if !r.writesDNSItems() {
		return nil
	}
	scope := gitwrite.FleetRendered(fqdn)
	repo := r.dnsItemsRepo()
	path := dnsItemsPath(fqdn)

	data, sha, err := r.Git.Read(ctx, scope, repo, path)
	absent := errors.Is(err, gitwrite.ErrNotFound)
	if err != nil && !absent {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var cur []ownedItem
	var released []string
	if !absent {
		if cur, released, err = parseDNSItems(data); err != nil {
			return dnsItemsUnreadable(path, err)
		}
	}
	if absent {
		if len(want) == 0 && !ensure {
			return nil
		}
		// The repository is made by the platform Applications' region files
		// (reconcilePlatformRegionFiles), which also ensure this file.
		sha = gitwrite.AbsentSHA
	}
	items := mergeDNSItems(cur, owner, want)
	next, err := renderDNSItems(items, releasedNames(released, cur, items))
	if err != nil {
		return err
	}
	if !absent && string(next) == string(data) {
		return nil
	}
	msg := "application-controller: DNS items"
	if owner != "" {
		msg += " of " + owner
	}
	err = r.commitFiles(ctx, scope, repo.Owner, repo.Name, platformBranch, msg, []gitwrite.FileChange{
		{Path: path, Op: gitwrite.OpUpsert, Content: next, IfMatch: sha},
	})
	if gitwrite.IsConflict(err) {
		return errRegionFileMoved
	}
	return err
}

// dnsItemsUnreadable is the error of a file that stands and is not readable.
func dnsItemsUnreadable(path string, err error) error {
	return fmt.Errorf("the file %s is not readable, so it is not written over: %w; restore it from its history", path, err)
}

// writesDNSItems: a Sovereign of one region has no items.
func (r *Reconciler) writesDNSItems() bool {
	return r.Cfg.SovereignFQDN != "" && r.Cfg.Regions.Len() >= 2 && r.Git != nil
}

// fanoutRegionIDs are the canonical regions the region-by-region install
// delivers to: the one region whose legs are the active ones (the target
// with the role Primary) first, then the order of the placement (placed,
// canonical ids); a region the placement does not name follows in the order
// of the legs. Where every region is active the placement's order decides.
func fanoutRegionIDs(reg regions.Registry, legs []*unstructured.Unstructured, placed []string) ([]string, error) {
	delivered, active := map[string]bool{}, map[string]bool{}
	order := append([]string(nil), placed...)
	for _, hr := range legs {
		id, err := reg.Canonical(hr.GetLabels()[topo.LabelRegion])
		if err != nil {
			return nil, fmt.Errorf("HelmRelease %s: %w", hr.GetName(), err)
		}
		delivered[id] = true
		order = append(order, id)
		if hr.GetLabels()[topo.LabelRole] == string(topo.RoleActive) {
			active[id] = true
		}
	}
	if len(active) == 1 {
		for id := range active {
			order = append([]string{id}, order...)
		}
	}
	out := make([]string, 0, len(delivered))
	for _, id := range order {
		if delivered[id] {
			out = append(out, id)
			delete(delivered, id)
		}
	}
	return out, nil
}

// regionsWithoutDoor are the regions of placed whose console address the
// network registry does not publish. Entry i of the registry is region i of
// the Sovereign. A registry that does not exist publishes no address.
func (r *Reconciler) regionsWithoutDoor(ctx context.Context, placed []string) ([]string, error) {
	published := map[string]bool{}
	cm, err := r.Dynamic.Resource(configMapGVR).Namespace("flux-system").Get(ctx, networkRegistryConfigMap, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read ConfigMap flux-system/%s: %w", networkRegistryConfigMap, err)
	}
	if err == nil {
		raw, _, _ := unstructured.NestedString(cm.Object, "data", networkRegistryKey)
		var doc struct {
			Regions []struct {
				ConsoleAddress string `json:"consoleAddress"`
			} `json:"regions"`
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return nil, fmt.Errorf("ConfigMap flux-system/%s, key %s: %w", networkRegistryConfigMap, networkRegistryKey, err)
		}
		for i, e := range doc.Regions {
			if id, ok := r.Cfg.Regions.At(i); ok && e.ConsoleAddress != "" {
				published[id] = true
			}
		}
	}
	var missing []string
	for _, id := range placed {
		if !published[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// dnsItemsHoldNames says whether DNS items answer for the names of want: they
// will be written (every region of placed has its address), or one stands
// already, of this Application or of another. Otherwise no item answers, and
// the names keep the writer they have.
func (r *Reconciler) dnsItemsHoldNames(ctx context.Context, want []dnsItem, placed []string) (bool, error) {
	if len(want) == 0 || !r.writesDNSItems() {
		return false, nil
	}
	if missing, err := r.regionsWithoutDoor(ctx, placed); err == nil && len(missing) == 0 {
		return true, nil
	}
	cur, err := r.standingDNSItems(ctx)
	if err != nil {
		return false, err
	}
	names := map[string]bool{}
	for _, it := range want {
		names[it.Hostname] = true
	}
	for _, o := range cur {
		if names[o.item.Hostname] {
			return true, nil
		}
	}
	return false, nil
}

// standingDNSItems reads the items of the file; none when it does not exist.
func (r *Reconciler) standingDNSItems(ctx context.Context) ([]ownedItem, error) {
	path := dnsItemsPath(r.Cfg.SovereignFQDN)
	data, _, err := r.Git.Read(ctx, gitwrite.FleetRendered(r.Cfg.SovereignFQDN), r.dnsItemsRepo(), path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	items, _, err := parseDNSItems(data)
	if err != nil {
		return nil, dnsItemsUnreadable(path, err)
	}
	return items, nil
}

// dnsItemsRepo is the fleet repository that holds the file of DNS items.
func (r *Reconciler) dnsItemsRepo() gitwrite.Repo {
	repo := gitwrite.Repo{Owner: r.Cfg.SovereignRegionRepoOwner, Name: r.Cfg.SovereignRegionRepo, Branch: platformBranch}
	if repo.Owner == "" {
		repo.Owner = "openova"
	}
	if repo.Name == "" {
		repo.Name = "sovereign-regions"
	}
	return repo
}

// syncAppDNSItems writes the items of the Application owner, or takes them
// away when it has none (one region, or no name). With an address missing, or
// with names that are not known to be those of its Organization org
// (domainNotOwn), it writes no item and changes no standing one, and returns what the status of
// the Application says about it: also that an item of it still stands, whose
// regions are the ones of the placement it was written for.
func (r *Reconciler) syncAppDNSItems(ctx context.Context, org *unstructured.Unstructured, owner string, want []dnsItem, placed []string) (note string, err error) {
	if len(want) == 0 || !r.writesDNSItems() {
		return "", r.syncDNSItems(ctx, owner, want, true)
	}
	missing, err := r.regionsWithoutDoor(ctx, placed)
	notOwn := ""
	if err == nil {
		notOwn, err = r.domainNotOwn(ctx, org)
	}
	switch {
	case err != nil:
		note = dnsItemsNotWritten + err.Error()
	case notOwn != "":
		note = dnsItemsNotWritten + notOwn
	case len(missing) > 0:
		note = dnsItemsNotWritten + "the network registry publishes no console address for " + strings.Join(missing, ", ")
	default:
		return "", r.syncDNSItems(ctx, owner, want, true)
	}
	standing, err := r.standingDNSItems(ctx)
	if err != nil {
		return note, err
	}
	for _, o := range standing {
		if o.owner == owner {
			note += fmt.Sprintf("; the address %s written earlier stands and answers in the order %s", o.item.Hostname, strings.Join(o.item.Regions, ", "))
		}
	}
	if r.Log != nil {
		r.Log.Warn("DNS items not written", "app", owner, "reason", note)
	}
	return note, r.syncDNSItems(ctx, "", nil, true)
}

// filesPrimary is the Primary the region files of a governed Application
// name. A region whose own file names it is the Primary. While a
// transition demotes the old Primary, whose file moves first and names the
// new one, the files of the other regions still name the old Primary: the
// region that file names is the Primary the transition is moving to. With
// no file naming a placed region, the placement's first region. A file
// that cannot be read only orders DNS, so it is skipped.
func (r *Reconciler) filesPrimary(ctx context.Context, org, repo, branch string, layout regionfile.Layout, appName string, placed []string) string {
	if len(placed) == 0 {
		return ""
	}
	isPlaced := map[string]bool{}
	for _, p := range placed {
		isPlaced[p] = true
	}
	named := map[string]string{}
	for _, region := range placed {
		f, err := r.Gitea.GetFile(ctx, org, repo, branch, layout.AppPath(region, appName))
		if err != nil {
			if !errors.Is(err, gitea.ErrFileNotFound) {
				r.logDNSItemsRead(region, appName, err)
			}
			continue
		}
		data, err := f.Decoded()
		if err != nil {
			continue
		}
		objs, err := regionfile.Parse(data)
		if err != nil {
			continue
		}
		if fields, has, _ := regionfile.ReadTransitionFields(objs); has && fields.Primary != "" {
			named[region] = fields.Primary
		}
	}
	for _, region := range placed {
		if named[region] == region {
			return region
		}
	}
	// A demoted region: other files still name it, its own names the region
	// the transition moves to. The region the most other files name is the
	// old Primary; with two regions both files name the other, and the
	// first in placement order is taken as the demoted one.
	demotedTo, votes := "", 0
	for _, x := range placed {
		to := named[x]
		if to == "" || to == x || !isPlaced[to] {
			continue
		}
		n := 0
		for _, y := range placed {
			if y != x && named[y] == x {
				n++
			}
		}
		if n > votes {
			demotedTo, votes = to, n
		}
	}
	if demotedTo != "" {
		return demotedTo
	}
	for _, region := range placed {
		if p := named[region]; isPlaced[p] {
			return p
		}
	}
	return placed[0]
}

func (r *Reconciler) logDNSItemsRead(region, appName string, err error) {
	if r.Log != nil {
		r.Log.Warn("region file unreadable; DNS order falls back", "app", appName, "region", region, "error", err.Error())
	}
}
