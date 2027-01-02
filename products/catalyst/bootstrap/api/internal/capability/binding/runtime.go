package binding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The agent runtime of an Organization brings a database, and no Application orders it: the Organization controller
// installs its release (core/controllers/organization/internal/gitops/org_agent_runtime.go). Its backup is the
// platform's own binding (docs/adr/0083): one Context more in the Organization's section of the cluster's bucket
// implementation, whose path both sides compute from the Organization's identity (package orgruntime). It goes
// through the same protocol as every other Context, so a write for an Application never drops it, and a removal of
// the Organization takes the bucket with the others.

// objectStorage is the capability of the backup's bucket.
const objectStorage = "object-storage"

// RuntimeBacked reports whether the Organizations of this Sovereign have an agent runtime whose database can be
// backed up: both of the installation's releases stand in the cache.
func RuntimeBacked(d intent.Deps) bool {
	return d.Cache != nil &&
		d.Cache.Get(d.ClusterID, "helmrelease", orgruntime.KitNamespace, orgruntime.Release) != nil &&
		d.Cache.Get(d.ClusterID, "helmrelease", orgruntime.KitNamespace, orgruntime.ObjectStore) != nil
}

// runtimePlacement is the placement of the bucket implementation and its contract.
func runtimePlacement() (capability.Placement, capability.Contract, error) {
	idx, err := embeddedIndex()
	if err != nil {
		return capability.Placement{}, capability.Contract{}, err
	}
	p, ok := idx.Placement(objectStorage, orgruntime.ObjectStore)
	c, known := idx.Contract(objectStorage, "v1")
	if !ok || !known || !p.Shared() {
		return p, c, fmt.Errorf("%s provides no shared %s v1 in the capability index", orgruntime.ObjectStore, objectStorage)
	}
	return p, c, nil
}

// runtimeBackup is the binding of the backup of the agent runtime's database of Organization org, whose identity
// is id.
func runtimeBackup(org, id string) (SharedBinding, error) {
	p, contract, err := runtimePlacement()
	if err != nil {
		return SharedBinding{}, err
	}
	values, err := contract.ContextValues(nil)
	if err != nil {
		return SharedBinding{}, err
	}
	r := &Resolved{Requirement: capability.Requirement{Capability: objectStorage, Contract: "v1", Alias: orgruntime.BackupAlias, BackupOf: orgruntime.Database},
		Context: values, Placement: p}
	ns := OrganizationNamespace(org)
	path := orgruntime.BackupPath(ns, id)
	entry := ContextEntry(r, orgruntime.Release, orgruntime.Release, ns, "")
	entry["binding"] = map[string]interface{}{"path": path}
	if id != "" {
		entry["consumer"].(map[string]interface{})["organizationId"] = id
	}
	return platformBinding(ns, path, entry), nil
}

// OrderRuntimeBackup places the backup of the agent runtime's database of Organization org in every region's
// document. done reports whether nothing is left to do for it: false where the Sovereign has no agent runtime or no
// buckets yet, and where the Organization has no record yet or is being deleted. wrote reports whether this call
// committed: a section that holds it already commits nothing. An instance without room for it is logged and left: no
// repeat makes room.
func OrderRuntimeBackup(ctx context.Context, deps intent.DepsFunc, org string) (done, wrote bool, err error) {
	d, err := intent.Ready(ctx, deps, org)
	if err != nil || !RuntimeBacked(d) {
		return false, false, err
	}
	read := OrgReader(d, org, nil)
	if st, err := read(ctx); err != nil || !st.Alive {
		return false, false, err
	}
	p, _, err := runtimePlacement()
	if err != nil {
		return false, false, err
	}
	res, err := Project(ctx, d.Git, d.FQDN, org, []capability.Placement{p}, nil, read, gitwrite.Identity{})
	var full *FullError
	switch {
	case errors.Is(err, ErrOrganizationGone):
		return false, res.Committed, nil
	case errors.As(err, &full):
		slog.Error("a Context of an Organization has no room in the cluster's object store", "organization", org, "err", err)
		return true, res.Committed, nil
	}
	return err == nil, res.Committed, err
}

func platformBinding(ns, path string, entry map[string]interface{}) SharedBinding {
	return SharedBinding{Application: orgruntime.Release, Alias: orgruntime.BackupAlias, Capability: objectStorage,
		Implementation: orgruntime.ObjectStore, Path: path, Namespace: ns, Context: entry, platform: true}
}

// bindings is every shared binding of an alive Organization: its Applications' and the platform's own.
func (s OrgState) bindings() []SharedBinding {
	return append(SharedBindings(s.Apps), s.Platform...)
}

// standing adds to bs, the bindings org's section of p's document is built from, the platform's Context that
// section holds, when bs has none: a cache that does not show the agent runtime, and a dry run that does not look,
// never take a backup away. One of an earlier Organization of the name goes: its path is not the one of id. any: the
// caller does not know the identity.
func standing(p capability.Placement, org string, section map[string]interface{}, id string, any bool, bs []SharedBinding) []SharedBinding {
	if p.Blueprint != orgruntime.ObjectStore {
		return bs
	}
	for _, b := range bs {
		if b.platform {
			return bs
		}
	}
	ns := OrganizationNamespace(org)
	list, _ := section[ns].([]interface{})
	for _, e := range list {
		m, _ := e.(map[string]interface{})
		bind, _ := m["binding"].(map[string]interface{})
		path := text(bind["path"])
		if text(m["alias"]) != orgruntime.BackupAlias || !any && path != orgruntime.BackupPath(ns, id) {
			continue
		}
		if CheckContext(p.Blueprint, m) != nil {
			continue
		}
		return append(append([]SharedBinding(nil), bs...), platformBinding(ns, path, runtime.DeepCopyJSON(m)))
	}
	return bs
}

// reserved reports whether b, a binding of an Application, takes the alias of the platform's own binding.
func reserved(b SharedBinding) bool {
	return !b.platform && b.Implementation == orgruntime.ObjectStore && b.Alias == orgruntime.BackupAlias
}
