package restore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// cloudGroup is the regions one provider holds in a Sovereign on more than
// one cloud. The parent ran each group in a work folder of its own: the first
// one in <deployment id>, a further one in <deployment id>~r<n>, where n is
// the position of the group's first region in the Sovereign.
type cloudGroup struct {
	provider string
	first    int
}

// name is the name of the group's base state: that of the Workspace for the
// first cloud, and sovereign-base-r<n> for a further one.
func (g cloudGroup) name() string {
	if g.first == 0 {
		return baseState
	}
	return fmt.Sprintf("%s-r%d", baseState, g.first)
}

func (g cloudGroup) String() string {
	return fmt.Sprintf("the cloud of provider %s (group ~r%d)", g.provider, g.first)
}

// cloudGroups reads the clouds of a Sovereign from its base inputs, in the
// order of their first region: regions_total_json names the provider of each
// region of a Sovereign on more than one, and is empty on one. Inputs that
// count more regions than they name a provider for are refused: a cloud nobody
// names would be left running and paid.
func cloudGroups(base map[string]json.RawMessage) ([]cloudGroup, error) {
	var list string
	if raw, ok := base["regions_total_json"]; ok {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, errors.New("the base inputs hold a regions_total_json that is not a string: the clouds of the Sovereign are not known; nothing is destroyed")
		}
	}
	var total int
	if raw, ok := base["region_count_total"]; ok {
		if err := json.Unmarshal(raw, &total); err != nil {
			return nil, errors.New("the base inputs hold a region_count_total that is not a number: the clouds of the Sovereign are not known; nothing is destroyed")
		}
	}
	if strings.TrimSpace(list) == "" {
		var own []json.RawMessage
		if raw, ok := base["regions"]; ok {
			if err := json.Unmarshal(raw, &own); err != nil {
				return nil, errors.New("the base inputs hold regions that are not a list: the clouds of the Sovereign are not known; nothing is destroyed")
			}
		}
		if total > len(own) {
			return nil, fmt.Errorf("the base inputs count %d regions of the Sovereign and describe %d, and regions_total_json names no provider of the others: a cloud is not known; nothing is destroyed", total, len(own))
		}
		return nil, nil
	}
	var regions []struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal([]byte(list), &regions); err != nil || len(regions) == 0 {
		return nil, errors.New("the base inputs hold a regions_total_json that is no list of regions: the clouds of the Sovereign are not known; nothing is destroyed")
	}
	if total != 0 && total != len(regions) {
		return nil, fmt.Errorf("the base inputs count %d regions of the Sovereign and regions_total_json names %d: a cloud is not known; nothing is destroyed", total, len(regions))
	}
	var groups []cloudGroup
	seen := map[string]bool{}
	for i, r := range regions {
		if !unitName.MatchString(r.Provider) {
			return nil, fmt.Errorf("the base inputs name no usable provider of the region at position %d: its cloud is not known; nothing is destroyed", i)
		}
		if !seen[r.Provider] {
			seen[r.Provider] = true
			groups = append(groups, cloudGroup{provider: r.Provider, first: i})
		}
	}
	return groups, nil
}

// farCloud is a further cloud of the Sovereign with the module folder of its
// provider and the bootstrap units of that provider's pack.
type farCloud struct {
	cloudGroup
	module string
	units  []string
}

// farClouds finds the module and the units of every further cloud in the
// providers folder that holds --module, the module of the first cloud.
func farClouds(c decom, base map[string]json.RawMessage) ([]farCloud, error) {
	groups, err := cloudGroups(base)
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	if own := filepath.Base(c.module); own != groups[0].provider {
		return nil, fmt.Errorf("--module is of provider %s and the first cloud of the Sovereign is of provider %s; nothing is destroyed", own, groups[0].provider)
	}
	var clouds []farCloud
	for _, g := range groups[1:] {
		module := filepath.Join(filepath.Dir(c.module), g.provider)
		if st, err := os.Lstat(module); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("%s: the providers folder of the release holds no provider of that name, so what it still holds is not known; nothing is destroyed", g)
		}
		units, err := packUnits(module)
		if err != nil {
			return nil, fmt.Errorf("%s: %w; nothing is destroyed", g, err)
		}
		clouds = append(clouds, farCloud{cloudGroup: g, module: module, units: units})
	}
	return clouds, nil
}

// jobs are the runs of this cloud, its units in their order and then its base.
// Each has its own state in the bucket, and one var-file: the variables the
// ownership pivot keeps for it, which hold that cloud's key.
func (f farCloud) jobs() []job {
	provider := filepath.Base(f.module)
	var jobs []job
	for _, u := range f.units {
		n := f.name() + "-" + u
		jobs = append(jobs, job{name: n, dir: filepath.Join(provider, "day2", u), files: []string{n + "-inputs.json"}, further: true})
	}
	return append(jobs, job{name: f.name(), dir: provider, files: []string{f.name() + "-inputs.json"}, further: true})
}

// plan orders the destroy of this cloud, its units reversed and its base last,
// and tells which of its states hold nothing. A state the bucket does not hold
// is destroyed only when the inputs folder has the state its destroy left:
// whatever else refuses, because the steps after this command delete the store
// that holds the last copy of that state.
func (f farCloud) plan(c decom, states map[string]state) (order []job, proven []string, err error) {
	jobs := f.jobs()
	units := jobs[:len(jobs)-1]
	slices.Reverse(units)
	for _, j := range jobs {
		s := states[j.name]
		switch {
		case s.lineage == "" && len(s.instances) == 0:
			if err := emptyState(filepath.Join(c.inputs, j.name+".tfstate")); err != nil {
				return nil, nil, fmt.Errorf("%s is not proven destroyed: the bucket holds no state %s, and %w; its state and variables are the files <deployment id>~r%d/ of the custody bundle secret/%s in the Sovereign's OpenBao: destroy it with them and keep that store until then; nothing is destroyed",
					f, j.name, err, f.first, custodybundle.Path)
			}
			proven = append(proven, j.name)
		case len(s.instances) == 0:
			proven = append(proven, j.name)
		case s.fqdn != "" && s.fqdn != c.fqdn:
			return nil, nil, fmt.Errorf("the state %s names the Sovereign %s, not --confirm-fqdn %s; nothing is destroyed", j.name, s.fqdn, c.fqdn)
		default:
			vars, err := varFile(filepath.Join(c.inputs, j.files[0]), "the inputs of "+f.String())
			if err != nil {
				return nil, nil, fmt.Errorf("%w: they are the field variables of secret/%s in the Sovereign's OpenBao; nothing is destroyed", err, pivot.GroupInputsPath(j.name))
			}
			var fqdn string
			if raw, ok := vars["sovereign_fqdn"]; (ok || j.name == f.name()) && (json.Unmarshal(raw, &fqdn) != nil || fqdn != c.fqdn) {
				return nil, nil, fmt.Errorf("the inputs %s are not of the Sovereign %s; nothing is destroyed", filepath.Join(c.inputs, j.files[0]), c.fqdn)
			}
			order = append(order, j)
		}
	}
	if len(proven) > 0 {
		proven = []string{fmt.Sprintf("of %s nothing is left in %s", f, strings.Join(proven, ", "))}
	}
	return order, proven, nil
}

// emptyState refuses a file that is not the state a complete destroy leaves.
func emptyState(file string) error {
	raw, err := os.ReadFile(file) // #nosec G304 -- a file of the folder the owner names
	if err != nil {
		return fmt.Errorf("read the state its destroy left: %w", err)
	}
	s, err := parseState(raw)
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", file, err)
	case s.lineage == "":
		return fmt.Errorf("%s is no state: it has no lineage", file)
	case len(s.instances) > 0:
		return fmt.Errorf("%s still holds %d resources", file, len(s.instances))
	}
	return nil
}
