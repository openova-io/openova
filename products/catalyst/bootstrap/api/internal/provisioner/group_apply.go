package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// groupPlace is where the regions of one provider group sit in their
// deployment: the global position of each of the group's regions (the
// variable `index` of each region entry), the number of regions of the
// deployment (`region_count_total`) and the region entries of the other
// groups' network registries (`peer_registry_json`, peerRegistry). A nil
// place is a deployment of one provider: its variables document is the one it
// always was.
type groupPlace struct {
	positions []int
	total     int
	peers     string
}

// position is the global position of the group's region i.
func (g *groupPlace) position(i int) int {
	if g != nil && i >= 0 && i < len(g.positions) {
		return g.positions[i]
	}
	return i
}

// GroupStatus is one provider group of a deployment of more than one
// provider, as the last provisioning left it: its provider, the codes of its
// regions, the name of its working directory, whether its module was applied,
// whether the rules towards the other groups' regions were applied in it, and
// the error that stopped it.
type GroupStatus struct {
	Provider         string   `json:"provider"`
	Regions          []string `json:"regions"`
	WorkdirKey       string   `json:"workdirKey"`
	Applied          bool     `json:"applied"`
	PeerRulesApplied bool     `json:"peerRulesApplied"`
	Error            string   `json:"error,omitempty"`
}

// cloneGroups copies groups with their own region lists; nil stays nil.
func cloneGroups(groups []GroupStatus) []GroupStatus {
	if groups == nil {
		return nil
	}
	c := make([]GroupStatus, len(groups))
	for i, g := range groups {
		c[i] = g
		c[i].Regions = slices.Clone(g.Regions)
	}
	return c
}

// groupMarkerFile is written into a group's working directory once the
// group's module was applied: a retry reads the group's outputs from its
// state instead of applying it again. It names the provider and the regions
// it was applied for; a marker that names others is not this group's.
const groupMarkerFile = "provider-group.json"

type groupMarker struct {
	Provider string   `json:"provider"`
	Regions  []string `json:"regions"`
}

func writeGroupMarker(dir string, sub Request) error {
	raw, err := json.Marshal(groupMarker{Provider: sub.Provider, Regions: regionCodes(sub.Regions)})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, groupMarkerFile), raw, 0o600)
}

// groupApplied reports whether the module of sub's group was applied in dir
// by an earlier run (writeGroupMarker).
func groupApplied(dir string, sub Request) bool {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, groupMarkerFile)))
	if err != nil {
		return false
	}
	var m groupMarker
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	return m.Provider == sub.Provider && slices.Equal(m.Regions, regionCodes(sub.Regions))
}

// groupRequests returns the request of every group of req (groupRequest),
// each with the credentials its provider was loaded with at New() on every
// key it leaves empty, and the singular fields mirroring its first region as
// Validate mirrors them for a request of one provider.
func (p *Provisioner) groupRequests(req Request, groups []ProviderGroup) ([]Request, error) {
	subs := make([]Request, len(groups))
	for i, g := range groups {
		sub, err := req.groupRequest(g, len(groups))
		if err != nil {
			return nil, fmt.Errorf("provider group %d (%s): %w", i, g.Provider, err)
		}
		for key, value := range p.OperatorCredentials[providerName(g.Provider)] {
			if strings.TrimSpace(sub.Credential(key)) == "" {
				sub.SetCredential(key, value)
			}
		}
		if len(sub.Regions) > 0 {
			first := sub.Regions[0]
			sub.Region = first.CloudRegion
			sub.ControlPlaneSize = first.ControlPlaneSize
			sub.WorkerSize = first.WorkerSize
			sub.WorkerCount = first.WorkerCount
		}
		subs[i] = sub
	}
	return subs, nil
}

// peerEntries returns the region entries of the network registries of every
// group but skip, from registries (one per group, "" for a group not yet
// applied).
func peerEntries(subs []Request, registries []string, skip int) ([]any, error) {
	var entries []any
	for j, registry := range registries {
		if j == skip || registry == "" {
			continue
		}
		rs, err := regionsOf(registry)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", groupName(j, subs[j]), err)
		}
		entries = append(entries, rs...)
	}
	return entries, nil
}

// provisionGroups provisions a deployment of more than one provider: each
// provider group in its own working directory (Request.GroupWorkdirKey), with
// its own module, credentials and variables, in this order:
//
//  1. every group in turn, the first group first: its module applied with the
//     region entries of the groups before it as its peers;
//  2. the outputs of all groups merged into one (mergeGroupOutputs);
//  3. every group but the last again, for the rules towards the regions of the
//     groups after it only: the plan is refused before it is applied when it
//     deletes or replaces anything (applyPeerRules).
//
// It returns the merged outputs, what the groups imported (PreCreated) and the
// status of each group. A group that fails stops the run: what the groups
// before it created is kept (nothing is destroyed) and the error is a
// PartialRegionMaterialisationError naming the group, its Result holding the
// status of each group. A retry reads the outputs of a group already applied
// from its state (groupApplied) and continues with the group that did not
// finish.
func (p *Provisioner) provisionGroups(ctx context.Context, req Request, groups []ProviderGroup, emit func(phase, level, msg string)) (*tofuOutputs, []providers.StateImport, []GroupStatus, error) {
	dirs := make([]string, len(groups))
	for i, g := range groups {
		dirs[i] = filepath.Join(p.WorkDir, req.GroupWorkdirKey(g))
	}
	if err := os.MkdirAll(dirs[0], 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("create workdir: %w", err)
	}
	// AIP-321: one virtual key of the model gateway per Sovereign, kept with
	// the first group, which holds the control plane.
	var err error
	if req.ModelUpstreamKey, err = modelUpstreamKey(ctx, dirs[0], req); err != nil {
		return nil, nil, nil, err
	}
	subs, err := p.groupRequests(req, groups)
	if err != nil {
		return nil, nil, nil, err
	}

	statuses := make([]GroupStatus, len(groups))
	for i, g := range groups {
		statuses[i] = GroupStatus{Provider: g.Provider, Regions: regionCodes(subs[i].Regions), WorkdirKey: req.GroupWorkdirKey(g)}
	}
	declared := regionCodes(req.Regions)
	partial := func(upTo int, cause error) error {
		var materialised, missing []string
		for i := range groups {
			if i < upTo {
				materialised = append(materialised, statuses[i].Regions...)
			} else {
				missing = append(missing, statuses[i].Regions...)
			}
		}
		result := &Result{SovereignFQDN: req.SovereignFQDN, MaterializedRegions: materialised, Groups: cloneGroups(statuses)}
		emit("provider-group", "error", cause.Error()+" — nothing was destroyed")
		return &PartialRegionMaterialisationError{
			DeclaredRegions:     declared,
			MaterializedRegions: materialised,
			MissingRegions:      missing,
			Result:              result,
			Cause:               cause,
		}
	}

	outs := make([]*tofuOutputs, len(groups))
	registries := make([]string, len(groups))
	var preCreated []providers.StateImport
	for i, g := range groups {
		sub, dir := subs[i], dirs[i]
		name := groupName(i, sub)
		out, created, err := p.applyGroup(ctx, subs, registries, i, g, dir, len(req.Regions), emit)
		if err != nil {
			statuses[i].Error = err.Error()
			cause := fmt.Errorf("%s: %w", name, err)
			if i == 0 {
				return nil, nil, nil, cause
			}
			return nil, nil, nil, partial(i, cause)
		}
		statuses[i].Applied = true
		outs[i], registries[i] = out, out.NetworkRegistry
		preCreated = append(preCreated, created...)
	}
	statuses[len(groups)-1].PeerRulesApplied = true

	merged, err := mergeGroupOutputs(subs, outs)
	if err != nil {
		return nil, nil, nil, partial(len(groups), err)
	}
	for i := 0; i < len(groups)-1; i++ {
		if err := p.applyPeerRules(ctx, subs, registries, i, dirs[i], emit); err != nil {
			statuses[i].Error = err.Error()
			return nil, nil, nil, partial(len(groups), fmt.Errorf("peer rules not applied in %s: %w", groupName(i, subs[i]), err))
		}
		statuses[i].PeerRulesApplied = true
	}
	return merged, preCreated, statuses, nil
}

// applyGroup applies the module of group i (subs[i], g) in dir, with the
// region entries of the groups before it as its peers, and returns its
// outputs. A group an earlier run applied (groupApplied) is not applied
// again: its outputs are read from its state.
func (p *Provisioner) applyGroup(ctx context.Context, subs []Request, registries []string, i int, g ProviderGroup, dir string, total int, emit func(string, string, string)) (*tofuOutputs, []providers.StateImport, error) {
	sub := subs[i]
	if groupApplied(dir, sub) {
		emit("provider-group", "info", fmt.Sprintf("%s was applied by an earlier run: reading its outputs", groupName(i, sub)))
		out, err := p.readOutputs(ctx, dir)
		if err != nil {
			return nil, nil, fmt.Errorf("read tofu outputs: %w", err)
		}
		return out, nil, nil
	}
	emit("provider-group", "info", fmt.Sprintf("Provisioning %s, %d of %d", groupName(i, sub), i+1, len(subs)))
	entries, err := peerEntries(subs, registries[:i], -1)
	if err != nil {
		return nil, nil, err
	}
	peers, err := peerRegistry(entries)
	if err != nil {
		return nil, nil, err
	}
	modulePath, units, err := p.prepareDir(sub, dir)
	if err != nil {
		return nil, nil, err
	}
	if err := writeVariables(dir, sub, &groupPlace{positions: g.RegionIdx, total: total, peers: peers}); err != nil {
		return nil, nil, fmt.Errorf("write tfvars: %w", err)
	}
	inState, preCreated, err := p.preflightDir(ctx, sub, dir, emit)
	if err != nil {
		return nil, nil, err
	}
	out, preCreated, err := p.applyDir(ctx, sub, dir, modulePath, units, inState, preCreated, emit)
	if err != nil {
		return nil, nil, err
	}
	if err := writeGroupMarker(dir, sub); err != nil {
		return nil, nil, fmt.Errorf("record the applied group: %w", err)
	}
	return out, preCreated, nil
}

// applyPeerRules applies, in group i's directory dir, its module once more
// with the region entries of every other group as its peers: the rules
// towards the regions of the groups provisioned after it. Only the peer
// registry of its variables changes, so the rest of the module is as applied;
// a plan that deletes or replaces any resource is refused before it is
// applied (refuseReplacingPlan).
func (p *Provisioner) applyPeerRules(ctx context.Context, subs []Request, registries []string, i int, dir string, emit func(string, string, string)) error {
	emit("provider-group", "info", fmt.Sprintf("Applying the rules towards the other provider groups' regions in %s", groupName(i, subs[i])))
	entries, err := peerEntries(subs, registries, i)
	if err != nil {
		return err
	}
	peers, err := peerRegistry(entries)
	if err != nil {
		return err
	}
	if err := setVariable(dir, "peer_registry_json", peers); err != nil {
		return fmt.Errorf("write tfvars: %w", err)
	}
	if err := p.runTofuInitWithRetry(ctx, dir, emit); err != nil {
		return fmt.Errorf("tofu init: %w", err)
	}
	if err := p.runTofu(ctx, dir, []string{"plan", "-input=false", "-no-color", "-out=tfplan"}, emit); err != nil {
		return fmt.Errorf("tofu plan: %w", err)
	}
	plan, err := p.tofuOutput(ctx, dir, "show", "-json", "-no-color", "tfplan")
	if err != nil {
		return fmt.Errorf("tofu show: %w", err)
	}
	if err := refuseReplacingPlan(plan); err != nil {
		return err
	}
	if err := p.runTofu(ctx, dir, []string{"apply", "-input=false", "-no-color", "-auto-approve", "-parallelism=2", "tfplan"}, emit); err != nil {
		return fmt.Errorf("tofu apply: %w", err)
	}
	return nil
}

// refuseReplacingPlan refuses a plan (the document of `tofu show -json`) that
// deletes a resource, alone or as part of a replace: applying the peer rules
// of a group must leave every resource the group's first apply created in
// place. A document that is not a plan is refused too.
func refuseReplacingPlan(plan []byte) error {
	var doc struct {
		FormatVersion   string `json:"format_version"`
		ResourceChanges []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(plan, &doc); err != nil || doc.FormatVersion == "" {
		return fmt.Errorf("the plan of the peer rules cannot be read, so it is not applied")
	}
	var replaced []string
	for _, rc := range doc.ResourceChanges {
		if slices.Contains(rc.Change.Actions, "delete") {
			replaced = append(replaced, rc.Address)
		}
	}
	if len(replaced) > 0 {
		return fmt.Errorf("the plan of the peer rules deletes or replaces %v; refused, nothing was applied", replaced)
	}
	return nil
}

// setVariable sets one variable in the variables document of dir and keeps
// every other value as written (a retry's name salt among them).
func setVariable(dir, key string, value any) error {
	path := filepath.Clean(filepath.Join(dir, tfvarsFile))
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	vars := map[string]any{}
	if err := dec.Decode(&vars); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	vars[key] = value
	out, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

// destroyGroups destroys a deployment of more than one provider, the last
// group first, each in its own working directory with its own credentials.
// It stops at the first group that fails: the groups before it are kept, and
// the run can be repeated.
func (p *Provisioner) destroyGroups(ctx context.Context, req Request, groups []ProviderGroup, emit func(phase, level, msg string)) error {
	subs, err := p.groupRequests(req, groups)
	if err != nil {
		return err
	}
	for i := len(groups) - 1; i >= 0; i-- {
		g := groups[i]
		dir := filepath.Join(p.WorkDir, req.GroupWorkdirKey(g))
		place := &groupPlace{positions: g.RegionIdx, total: len(req.Regions)}
		if err := p.destroyDir(ctx, subs[i], dir, place, emit); err != nil {
			return fmt.Errorf("%s: %w", groupName(i, subs[i]), err)
		}
	}
	return nil
}
