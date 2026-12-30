package provisioner

import (
	"context"
	"fmt"
	"strings"
)

// WriteTfvars writes tofu.auto.tfvars.json into dir for req, with the code
// that Provision runs after Validate. The command tfvars-regenerate rebuilds a
// deployment's variables file with it from the deployment record, and gate
// check CLD-G12 plans that file against a copy of the deployment's working
// directory (work package CLD-094).
//
// The parent's own variables document is req.OwnDoc, the one read of the
// caller (SOV-810): cmd/tfvars-regenerate reads it once at start and sets it.
// A req without it is read here once, under ctx; a read that fails is the
// error, never no document.
func WriteTfvars(ctx context.Context, dir string, req Request) error {
	if err := readOwnDoc(ctx, &req); err != nil {
		return err
	}
	return writeTfvars(dir, req)
}

// GroupDirs are the working directories of a deployment of req, one per
// provider group in the order of ProviderGroups, when the directory of the
// first group is dir: the engine keeps every other group beside it, under the
// name of GroupWorkdirKey.
func GroupDirs(dir string, req Request) []string {
	groups := ProviderGroups(&req)
	out := make([]string, len(groups))
	for i, g := range groups {
		out[i] = dir + strings.TrimPrefix(req.GroupWorkdirKey(g), req.GroupWorkdirKey(groups[0]))
	}
	return out
}

// GroupRequests is the request of every provider group of req, as a run of the
// engine gives it to the module of the group.
func GroupRequests(req Request) ([]Request, error) {
	return (&Provisioner{}).groupRequests(req, ProviderGroups(&req))
}

// WriteGroupTfvars is WriteTfvars for a deployment of more than one provider:
// it writes the file of every provider group into its directory of dirs, with
// the place of the group in the deployment. peers holds, per group, the
// peer_registry_json the group was last applied with: that value is an output
// of the other groups' modules, so no request gives it.
func WriteGroupTfvars(ctx context.Context, dirs, peers []string, req Request) error {
	groups := ProviderGroups(&req)
	if len(dirs) != len(groups) || len(peers) != len(groups) {
		return fmt.Errorf("%d directories and %d peer registries for %d provider groups", len(dirs), len(peers), len(groups))
	}
	if err := readOwnDoc(ctx, &req); err != nil {
		return err
	}
	subs, err := GroupRequests(req)
	if err != nil {
		return err
	}
	whole, err := sovereignRegions(subs, groups, len(req.Regions))
	if err != nil {
		return err
	}
	for i, g := range groups {
		place := &groupPlace{positions: g.RegionIdx, total: len(req.Regions), peers: peers[i], regions: whole}
		if err := writeVariables(dirs[i], subs[i], place); err != nil {
			return fmt.Errorf("%s: %w", groupName(i, subs[i]), err)
		}
	}
	return nil
}

// readOwnDoc sets the parent's own variables document on a request that does
// not carry it.
func readOwnDoc(ctx context.Context, req *Request) error {
	if req.OwnDoc != nil {
		return nil
	}
	own, found, err := ReadParentDocument(ctx)
	if err != nil {
		return err
	}
	req.OwnDoc = &OwnDocResult{Own: own, Found: found}
	return nil
}
