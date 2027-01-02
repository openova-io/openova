package provisioner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// ErrDestroyRefused is the error of a destroy that ran no tofu command,
// because its variables would not reach the objects of the deployment.
var ErrDestroyRefused = errors.New("tofu destroy refused, no tofu command was run")

// recordedDir returns the working directory's name and the group place of a
// destroy of one provider group: the group's own directory (Recorded.Workdir)
// when the caller names it, otherwise the deployment's.
func (r Request) recordedDir() (string, *groupPlace) {
	if r.Recorded == nil {
		return r.workdirKey(), nil
	}
	dir := r.workdirKey()
	if r.Recorded.Workdir != "" {
		dir = r.Recorded.Workdir
	}
	if r.Recorded.Total == 0 {
		return dir, nil
	}
	return dir, &groupPlace{positions: r.Recorded.Positions, total: r.Recorded.Total}
}

// recordedRegions returns the regions the deployment's record names for what
// r destroys; nil when it names none.
func (r Request) recordedRegions() []RegionSpec {
	if r.Recorded != nil {
		out := make([]RegionSpec, 0, len(r.Recorded.Regions))
		for _, rs := range r.Recorded.Regions {
			out = append(out, RegionSpec{
				Provider:         r.Provider,
				Code:             rs.Code,
				CloudRegion:      rs.CloudRegion,
				Zone:             rs.Zone,
				Role:             rs.Role,
				ControlPlaneSize: rs.ControlPlaneSize,
				WorkerSize:       rs.WorkerSize,
				WorkerCount:      rs.WorkerCount,
			})
		}
		return out
	}
	if len(r.Regions) > 0 {
		return r.Regions
	}
	// The bare Region of an adapter that keeps its variables is the operator's
	// setting, not the record's: it must not be compared with the kept file.
	if _, operatorSet := keptVariables(r.Provider); operatorSet && r.Recorded == nil {
		return nil
	}
	if strings.TrimSpace(r.Region) != "" {
		return []RegionSpec{{
			CloudRegion:      r.Region,
			ControlPlaneSize: r.ControlPlaneSize,
			WorkerSize:       r.WorkerSize,
			WorkerCount:      r.WorkerCount,
		}}
	}
	return nil
}

// settleDestroyVariables leaves in deployDir the variables file a destroy
// runs with: the create's file is the source of truth, because tofu finds the
// objects of the state only in the cloud regions it names. It refuses the
// destroy (ErrDestroyRefused) when that file names other cloud regions than
// the deployment's record. The file of the create is kept for every adapter;
// only the credentials of the request replace the ones in it. No key of the
// cloud is written: the run gets those by its environment. A directory
// without the file gets one written from the record's regions. No region ever
// comes from the cloud profile's defaults: a file and a record that both name
// none are a refusal.
func settleDestroyVariables(deployDir string, req Request, place *groupPlace, emit func(phase, level, msg string)) error {
	path := filepath.Join(deployDir, tfvarsFile)
	recorded := req.recordedRegions()
	kept, keepsVariables := keptVariables(req.Provider)

	_, err := os.Stat(path)
	switch {
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("stat tfvars: %w", err)
	case err != nil:
		if !keepsVariables && !namesEveryRegion(recorded) {
			return fmt.Errorf("%w: %s has no variables file and the deployment's record names no cloud region", ErrDestroyRefused, filepath.Base(deployDir))
		}
		if len(recorded) > 0 {
			req.Regions = recorded
		}
		if err := writeVariables(deployDir, req, place); err != nil {
			return fmt.Errorf("write tfvars: %w", err)
		}
		return nil
	}

	emit("tofu-destroy", "info", "#3140: preserving complete provision-time "+tfvarsFile)
	// SOV-131, SOV-338: a kept file may lack the module input `variables` or
	// hold a document of an older contract, and `tofu destroy` needs that
	// input with exactly the contract keys.
	if err := addVariablesIfMissing(path, req); err != nil {
		return fmt.Errorf("add variables to tfvars: %w", err)
	}
	if keepsVariables {
		// CLD-090: a kept file written before module contract version 1 has
		// `regions` entries without cloud_region, and the module no longer
		// accepts them.
		if err := addCloudRegionIfMissing(path, req, kept.RegionVariable()); err != nil {
			return fmt.Errorf("add cloud_region to tfvars: %w", err)
		}
		// CLD-162: a kept file written before the installation values became
		// inputs lacks them; they are regenerated from the record and the
		// effective profile before any tofu command, never defaulted.
		if err := RegenerateInstallationVariables(path, req); err != nil {
			return fmt.Errorf("add installation values to tfvars: %w", err)
		}
	}

	vars, err := readVariables(path)
	if err != nil {
		return err
	}
	before, err := readVariables(path)
	if err != nil {
		return err
	}
	if !keepsVariables {
		if err := completeVariables(vars, req, recorded, place); err != nil {
			return err
		}
		if err := refreshCredentials(vars, req); err != nil {
			return err
		}
	}
	if err := checkRegions(vars, req, recorded, keepsVariables, filepath.Base(deployDir)); err != nil {
		return err
	}
	if len(recorded) == 0 {
		emit("tofu-destroy", "info", "the deployment's record names no region; the destroy runs in the regions of the create's variables file")
	}
	if keepsVariables || reflect.DeepEqual(before, vars) {
		return nil
	}
	return replaceVariables(path, vars)
}

func namesEveryRegion(regions []RegionSpec) bool {
	for _, r := range regions {
		if strings.TrimSpace(r.CloudRegion) == "" {
			return false
		}
	}
	return len(regions) > 0
}

func readVariables(path string) (map[string]any, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read tfvars: %w", err)
	}
	return decodeVariables(raw)
}

func decodeVariables(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var vars map[string]any
	if err := dec.Decode(&vars); err != nil {
		return nil, fmt.Errorf("decode tfvars: %w", err)
	}
	if vars == nil {
		return nil, errors.New("decode tfvars: not a JSON object")
	}
	return vars, nil
}

// replaceVariables writes vars to path in one step, so an interrupted write
// never leaves half of the only record of the create's variables.
func replaceVariables(path string, vars map[string]any) error {
	raw, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tfvars: %w", err)
	}
	next := path + ".next"
	if err := os.WriteFile(next, raw, 0o600); err != nil {
		return fmt.Errorf("write tfvars: %w", err)
	}
	if err := os.Rename(next, path); err != nil {
		return fmt.Errorf("write tfvars: %w", err)
	}
	return nil
}

// completeVariables adds to vars, the create's variables, what an older engine
// did not write: the required variables of the module contract and the keys of
// a `regions` entry. What vars holds stays. The added values come from the
// record's regions.
func completeVariables(vars map[string]any, req Request, recorded []RegionSpec, place *groupPlace) error {
	required, err := requiredContractVariables()
	if err != nil {
		return err
	}
	keys, err := requestKeyVariables(req)
	if err != nil {
		return err
	}
	required = slices.DeleteFunc(slices.Clone(required), func(name string) bool { return keys[name] != "" })
	held, _ := vars["regions"].([]any)
	complete := len(held) > 0
	for _, name := range required {
		if vars[name] == nil {
			complete = false
		}
	}
	for _, entry := range held {
		region, _ := entry.(map[string]any)
		if text(region["cloud_region"]) == "" || text(region["code"]) == "" {
			complete = false
		}
	}
	if complete {
		return nil
	}

	req.Regions = recorded
	raw, err := variablesDocument(req, place)
	if err != nil {
		return fmt.Errorf("complete tfvars: %w", err)
	}
	fresh, err := decodeVariables(raw)
	if err != nil {
		return err
	}
	var freshRegions []any
	if namesEveryRegion(recorded) {
		freshRegions, _ = fresh["regions"].([]any)
	}
	delete(fresh, "regions")
	for _, name := range required {
		if vars[name] == nil && fresh[name] != nil {
			vars[name] = fresh[name]
		}
	}
	if len(held) == 0 {
		if len(freshRegions) > 0 {
			vars["regions"] = freshRegions
		}
		return nil
	}
	if len(held) != len(freshRegions) {
		return nil // checkRegions refuses what stays incomplete
	}
	for i, entry := range held {
		region, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		// The key of the entries before module contract version 1.
		if old := text(region["cloudRegion"]); old != "" && text(region["cloud_region"]) == "" {
			region["cloud_region"] = old
		}
		from, _ := freshRegions[i].(map[string]any)
		for key, value := range from {
			if region[key] == nil || region[key] == "" {
				region[key] = value
			}
		}
	}
	return nil
}

// requiredContractVariables returns the common variables without a default of
// module contract version 1 (_contract/contract.json below ProvidersDir).
func requiredContractVariables() ([]string, error) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(ProvidersDir, "_contract", "contract.json")))
	if err != nil {
		return nil, fmt.Errorf("module contract: %w", err)
	}
	var contract struct {
		Variables []struct {
			Name     string `json:"name"`
			Required bool   `json:"required"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		return nil, fmt.Errorf("module contract: %w", err)
	}
	var names []string
	for _, v := range contract.Variables {
		if v.Required {
			names = append(names, v.Name)
		}
	}
	return names, nil
}

// refreshCredentials replaces the adapter's credential variables in vars with
// those of the request, which may have been renewed since the create. A
// variable of the adapter is a credential when its value is one of the
// request's credentials; no other variable of the create changes.
func refreshCredentials(vars map[string]any, req Request) error {
	adapter, profile, spec, err := moduleSpec(req)
	if err != nil {
		return err
	}
	own, err := adapter.TfVars(spec, profile)
	if err != nil {
		return fmt.Errorf("%s variables: %w", req.Provider, err)
	}
	keys, err := keyVariables(adapter, profile)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	for _, value := range spec.Creds.Raw {
		given[value] = true
	}
	for key, value := range own {
		if s := text(value); s != "" && given[s] && keys[key] == "" {
			vars[key] = value
		}
	}
	return nil
}

// checkRegions refuses the destroy when the regions vars names are not, one by
// one, those of the record. The order counts: a module's provider works in the
// region of the first entry. A region of the record matches by its own name or
// by the name the adapter gives it (a cloud that names its region once for the
// whole Sovereign), or, in a file the adapter keeps from the create, by the
// entry's own code: such a file holds the region name the operator had set at
// the create, which may be another one today. A record without regions leaves
// the create's file as the only truth, which must then name them itself.
func checkRegions(vars map[string]any, req Request, recorded []RegionSpec, keepsVariables bool, dir string) error {
	entries, _ := vars["regions"].([]any)
	if keepsVariables && len(entries) == 0 {
		// The region of such an adapter is the operator's setting, and a file
		// of before module contract version 1 may hold no list.
		return nil
	}
	have, codes := make([]string, len(entries)), make([]string, len(entries))
	for i, entry := range entries {
		region, _ := entry.(map[string]any)
		have[i], codes[i] = text(region["cloud_region"]), text(region["code"])
	}
	want := make([]string, len(recorded))
	for i, r := range recorded {
		want[i] = strings.TrimSpace(r.CloudRegion)
	}
	refuse := func(why string) error {
		return fmt.Errorf("%w: %s: the variables of %s name the cloud regions %s, the deployment's record names %s",
			ErrDestroyRefused, why, dir, nameRegions(have), nameRegions(want))
	}
	if len(have) == 0 {
		return refuse("no cloud region is known")
	}
	for _, region := range have {
		if region == "" {
			return refuse("a region has no cloud region")
		}
	}
	if len(want) == 0 {
		return nil
	}
	if len(want) != len(have) {
		return refuse("the regions differ")
	}

	var placed []providers.RegionSpec
	req.Regions = recorded
	if _, _, spec, err := moduleSpec(req); err == nil {
		placed = spec.Regions
	}
	for i := range have {
		if strings.EqualFold(have[i], want[i]) {
			continue
		}
		if want[i] == "" && !keepsVariables {
			continue // the record does not say; the file does
		}
		if keepsVariables && codes[i] != "" && (strings.EqualFold(codes[i], want[i]) || strings.EqualFold(codes[i], strings.TrimSpace(recorded[i].Code))) {
			continue // the same region; its cloud region is the create's own setting
		}
		if i < len(placed) && strings.EqualFold(have[i], strings.TrimSpace(placed[i].CloudRegion)) {
			continue
		}
		return refuse("the regions differ")
	}
	return nil
}

func nameRegions(regions []string) string {
	if len(regions) == 0 {
		return "(none)"
	}
	return "[" + strings.Join(regions, ", ") + "]"
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
