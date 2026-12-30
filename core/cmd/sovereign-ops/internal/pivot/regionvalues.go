package pivot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// bucketObject is the Secret every region's first boot writes with that
// region's own bucket and its key pair (clusters/_template/bootstrap-secrets/
// object-storage.yaml).
const bucketObject = "flux-system/object-storage"

// objectStorageKeys are the keys of bucketObject, by the input of a
// pack's map of cloud values each one fills.
var objectStorageKeys = map[string]string{
	"object_storage_access_key": "s3-access-key",
	"object_storage_secret_key": "s3-secret-key",
	"object_storage_endpoint":   "s3-endpoint",
	"object_storage_region":     "s3-region",
	"object_storage_bucket":     "s3-bucket",
}

// valueGroup is a map of cloud values, the inputs that fill it and the stores
// of the regions it is written to: the regions of one provider read that
// provider's map, filled with that provider's values.
type valueGroup struct {
	provider string
	m        *cloudvalues.Map
	inputs   map[string]string
	regions  []cloudvalues.Region
}

// RegionProviders reads the provider of each region of SOVEREIGN_REGIONS_JSON,
// in the provisioning shape `[{"cloudRegion":"<id>","provider":"<pack>"}]`; a
// list of ids alone names no provider.
func RegionProviders(raw string) (map[string]string, error) {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, `"`) {
		var inner string
		if err := json.Unmarshal([]byte(raw), &inner); err != nil {
			return nil, err
		}
		raw = strings.TrimSpace(inner)
	}
	if !strings.HasPrefix(raw, "[") {
		return out, nil
	}
	var objs []struct {
		CloudRegion string `json:"cloudRegion"`
		Provider    string `json:"provider"`
	}
	if err := json.Unmarshal([]byte(raw), &objs); err != nil {
		// A list of ids alone, which regions.Parse has read.
		return out, nil
	}
	for _, o := range objs {
		id, prov := strings.TrimSpace(o.CloudRegion), strings.TrimSpace(o.Provider)
		if id == "" || prov == "" {
			continue
		}
		if !packName.MatchString(prov) {
			return nil, fmt.Errorf("the provider %q of region %s is not the name of a provider pack", prov, id)
		}
		if cur, ok := out[id]; ok && cur != prov {
			return nil, fmt.Errorf("the region %s is named with the providers %s and %s", id, cur, prov)
		}
		out[id] = prov
	}
	return out, nil
}

// regionProvider is the provider of the region id: PROVIDER for the own
// region, the provider SOVEREIGN_REGIONS_JSON names for a peer.
func (p *pivot) regionProvider(id string) (string, error) {
	if id == p.kit.self {
		return p.kit.provider, nil
	}
	if prov := p.kit.providers[id]; prov != "" {
		return prov, nil
	}
	return "", noProvider(id)
}

func noProvider(id string) error {
	return fmt.Errorf("SOVEREIGN_REGIONS_JSON names no provider of region %s; its state, its key and its cloud values come from its own provider's pack, never from the primary's", id)
}

// valueGroups are the groups of cloud values of the regions of the Sovereign:
// the own region and each peer of the own provider read m, the map of the own
// pack dir, filled with inputs; a region of another provider reads the map of
// its own provider's pack of the fetched tree, filled from its own Secrets.
// When foreign is false (a rotation of the own provider's key) the regions of
// another provider are left, and a note names each.
func (p *pivot) valueGroups(ctx context.Context, dir string, m *cloudvalues.Map, inputs map[string]string, foreign bool) ([]valueGroup, []string, error) {
	self, err := p.self()
	if err != nil {
		return nil, nil, err
	}
	var own, others []string
	for _, id := range regions.Peers(self, p.kit.regions) {
		prov, err := p.regionProvider(id)
		if err != nil {
			return nil, nil, err
		}
		if prov == p.kit.provider {
			own = append(own, id)
		} else {
			others = append(others, id)
		}
	}
	var groups []valueGroup
	var notes []string
	if m != nil {
		g := valueGroup{provider: p.kit.provider, m: m, inputs: inputs, regions: []cloudvalues.Region{{Name: self, Store: valueStore{p.kv}}}}
		for _, id := range own {
			s, err := p.peerStore(ctx, self, id)
			if err != nil {
				return nil, nil, err
			}
			g.regions = append(g.regions, cloudvalues.Region{Name: id, Store: valueStore{s}})
		}
		groups = append(groups, g)
	}
	var apis map[string]bringup.API
	for _, id := range others {
		prov := p.kit.providers[id]
		if !foreign {
			notes = append(notes, fmt.Sprintf("region %s runs %s; a rotation of the %s key writes none of its cloud values", id, prov, p.kit.provider))
			continue
		}
		pack := filepath.Join(filepath.Dir(dir), prov)
		fm, err := cloudvalues.Load(pack)
		if err != nil {
			return nil, nil, fmt.Errorf("the %s pack of region %s: %w", prov, id, err)
		}
		if fm == nil {
			notes = append(notes, fmt.Sprintf("region %s runs %s, whose pack has no map of cloud values", id, prov))
			continue
		}
		if apis == nil {
			if apis, err = p.regionAPIs(ctx); err != nil {
				return nil, nil, err
			}
		}
		api, ok := apis[id]
		if !ok {
			return nil, nil, fmt.Errorf("the run reaches no API of region %s, whose Secrets hold its %s values", id, prov)
		}
		in, err := p.regionInputs(ctx, id, prov, pack, fm, api)
		if err != nil {
			return nil, nil, err
		}
		s, err := p.peerStore(ctx, self, id)
		if err != nil {
			return nil, nil, err
		}
		groups = append(groups, valueGroup{provider: prov, m: fm, inputs: in, regions: []cloudvalues.Region{{Name: id, Store: valueStore{s}}}})
	}
	return groups, notes, nil
}

// regionAPIs are the APIs of the regions, by name.
func (p *pivot) regionAPIs(ctx context.Context) (map[string]bringup.API, error) {
	if p.d.bringUp == nil {
		return nil, fmt.Errorf("the run has no access to the Secrets of the regions of another provider than %s", p.kit.provider)
	}
	regs, err := p.d.bringUp(ctx, p.kv, p.kit)
	if err != nil {
		return nil, err
	}
	out := map[string]bringup.API{}
	for _, g := range regs {
		out[g.Name] = g.API
	}
	return out, nil
}

// regionInputs are the inputs of the map fm of the pack of provider prov,
// read from the Secrets of region id: a bucket value from its Secret
// flux-system/object-storage, any other from the key of its Secret
// flux-system/cloud-credentials the pack's main.tf writes the input to.
func (p *pivot) regionInputs(ctx context.Context, id, prov, pack string, fm *cloudvalues.Map, api bringup.API) (map[string]string, error) {
	bucket, creds := map[string]string{}, map[string]string{}
	var vars map[string]string
	for _, v := range fm.Values {
		if key, ok := objectStorageKeys[v.Input]; ok {
			bucket[v.Input] = key
			continue
		}
		if vars == nil {
			var err error
			if vars, err = packSecretVars(pack); err != nil {
				return nil, fmt.Errorf("the %s pack of region %s: %w", prov, id, err)
			}
		}
		key, ok := vars[v.Input]
		if !ok {
			return nil, fmt.Errorf("region %s: the input %s of the %s map is neither a bucket value nor a key of the Secret %s", id, v.Input, prov, bringUpSecret)
		}
		creds[v.Input] = key
	}
	out := map[string]string{}
	for secret, keys := range map[string]map[string]string{bucketObject: bucket, bringUpSecret: creds} {
		if len(keys) == 0 {
			continue
		}
		ns, name, _ := strings.Cut(secret, "/")
		vals, err := bringup.Values(ctx, api, ns, name, keys)
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		inputs := make([]string, 0, len(keys))
		for in := range keys {
			inputs = append(inputs, in)
		}
		sort.Strings(inputs)
		for _, in := range inputs {
			v := strings.TrimSpace(vals[in])
			if v == "" {
				return nil, fmt.Errorf("region %s: the Secret %s holds no %s, the input %s of the %s map", id, secret, keys[in], in, prov)
			}
			p.red.add(v)
			out[in] = v
		}
	}
	return out, nil
}

// packSecretVars reads, from main.tf of the pack folder of the fetched tree,
// the key of the Secret cloud-credentials each variable is written to.
func packSecretVars(pack string) (map[string]string, error) {
	tf, err := os.ReadFile(filepath.Join(pack, "main.tf")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return nil, fmt.Errorf("read main.tf: %w", err)
	}
	out := map[string]string{}
	for _, doc := range secretDocs(string(tf)) {
		for _, l := range strings.Split(doc, "\n") {
			key, variable, ok := secretKey(l)
			if !ok {
				continue
			}
			if other, ok := out[variable]; ok && other != key {
				return nil, fmt.Errorf("main.tf writes the variable %s to the keys %s and %s of cloud-credentials", variable, other, key)
			}
			out[variable] = key
		}
	}
	return out, nil
}

// peerStore logs in to the OpenBao of the peer region id with the own one.
func (p *pivot) peerStore(ctx context.Context, self, id string) (store, error) {
	s, token, err := p.d.peer(ctx, p.kv, self, id)
	p.red.add(token)
	if err != nil {
		return nil, fmt.Errorf("log in to the OpenBao of region %s: %w", id, err)
	}
	return s, nil
}

// checkValues reads every reader path of every group in its regions: the
// number of regions and the first path that lacks its value ("" when none).
func checkValues(ctx context.Context, groups []valueGroup) (int, string, error) {
	n := 0
	for _, g := range groups {
		missing, err := cloudvalues.Check(ctx, g.m, g.inputs, g.regions)
		if err != nil || missing != "" {
			return 0, missing, err
		}
		n += len(g.regions)
	}
	return n, "", nil
}

// writeValues writes every group's values to its regions: the number of
// regions, the values written and the values in place.
func writeValues(ctx context.Context, groups []valueGroup) (n, written, kept int, err error) {
	for _, g := range groups {
		w, k, err := cloudvalues.Write(ctx, g.m, g.inputs, g.regions)
		if err != nil {
			return 0, 0, 0, err
		}
		n, written, kept = n+len(g.regions), written+w, kept+k
	}
	return n, written, kept, nil
}

// ownProviderRegions are the regions of all of the own provider, and a note
// for each region of another provider, which keeps its own provider's key.
func (p *pivot) ownProviderRegions(all []bringup.Region) ([]bringup.Region, []string, error) {
	var own []bringup.Region
	var notes []string
	for _, g := range all {
		prov, err := p.regionProvider(g.Name)
		if err != nil {
			return nil, nil, err
		}
		if prov == p.kit.provider {
			own = append(own, g)
			continue
		}
		notes = append(notes, fmt.Sprintf("region %s runs %s; its bootstrap Secret holds the %s key, which a rotation of the %s key leaves", g.Name, prov, prov, p.kit.provider))
	}
	return own, notes, nil
}

// withNotes is the evidence ev followed by each note.
func withNotes(ev string, notes []string) string {
	for _, n := range notes {
		ev += "; " + n
	}
	return ev
}
