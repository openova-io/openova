package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G16, a region added by Git commit (SOV-970; contract C4,
// docs/contracts/C4-git-layout-and-commit-library.md; the route of
// docs/contracts/C9-mutating-routes.yaml; ADR-0017).
//
// A sovereign-admin adds a region through the console route POST
// /api/v1/sovereign/infrastructure/regions of catalyst-api. The route makes
// one commit: the base window lists the new region, the unit Workspaces and
// the sovereign-variables of every region name it, and the new region gets
// its folder, copied from a secondary region. Flux applies the commit: the
// base Workspace takes the new region, and the writer of the Sovereign
// object refreshes sovereign-self from the primary region's variables. The
// walk runs in the first region of the run, the primary. Step 5 runs
// whenever step 2 passed. The check leaves the region in place: the console
// has no route that removes a region.
const regionAddID = "SOV-G16"

const (
	regionAddRoute   = "/api/v1/sovereign/infrastructure/regions"
	regionAddProfile = "/api/v1/sovereign/cloud-profile"
	regionAddMost    = 6 // the most regions the route takes
	regionAddKind    = "sovereigns.catalyst.openova.io"
	regionAddObject  = "sovereign-self"
	regionAddList    = "SOVEREIGN_REGIONS_JSON"
	regionAddNames   = "SOVEREIGN_CONFIGURED_REGIONS_YAML"
)

// regionAddSteps are the names of the steps, by number.
var regionAddSteps = [...]string{
	1: "the inputs of a region added through the console route: a cloud profile that takes more than one region, two to five regions in the base inputs, the primary region's folder holding the first region's code once, and a free code",
	2: "the route adds a secondary region of one worker with one commit: 202, the commit, the new region's folder name, the files of the commit in the Sovereign's folder with the new folder's sovereign-variables among them",
	3: "the base Workspace takes the new region: ConfigMap catalyst-infra/sovereign-base-inputs lists its code and the Workspace sovereign-base is Synced and Ready",
	4: "the primary region's flux-system/sovereign-variables lists the new region in SOVEREIGN_REGIONS_JSON and SOVEREIGN_CONFIGURED_REGIONS_YAML, and the Sovereign object sovereign-self lists it in spec.regions",
	5: "the route refuses the same region a second time: 409 region-exists and no commit",
}

type regionAddCheck struct {
	kubectl  kubectlFunc
	wait     time.Duration // the longest wait for the region to show
	interval time.Duration // between two reads
	now      func() time.Time
}

func init() {
	RegisterCheck(regionAddCheck{kubectl: kube.Region.Run, wait: cldG04Wait, interval: cldG04Interval, now: time.Now})
}

func (regionAddCheck) ID() string { return regionAddID }

// regionAddPlace is a region of the cloud profile.
type regionAddPlace struct {
	Code string `json:"code"`
}

// regionAddEntry is an entry of SOVEREIGN_REGIONS_JSON.
type regionAddEntry struct {
	CloudRegion string `json:"cloudRegion"`
}

// regionAddCloud is the answer of GET /api/v1/sovereign/cloud-profile.
type regionAddCloud struct {
	Regions      []regionAddPlace `json:"regions"`
	Capabilities struct {
		MultiRegion      bool `json:"multiRegion"`
		MultiCloudRegion bool `json:"multiCloudRegion"`
	} `json:"capabilities"`
}

// regionAddWalk is one walk: the console client, the primary region, the
// Sovereign's domain, the code of the new region and its folder name.
type regionAddWalk struct {
	g      cldG04Check
	api    *api.Client
	region kube.Region
	fqdn   string
	code   string
	newID  string
}

func (c regionAddCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case len(cc.Regions) == 0:
		return errors.New("the run has no region")
	case cc.API == nil || cc.API.Base == "":
		return errors.New("the run has no console session to call the region route of catalyst-api with")
	}
	w := &regionAddWalk{g: cldG04Check{kubectl: c.kubectl, wait: c.wait, interval: c.interval}, api: cc.API, region: cc.Regions[0]}
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", regionAddID, n), regionAddSteps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	if !checkStep(rec, regionAddID, 1, regionAddSteps[1], func(ev Evidence) error { return w.inputs(ctx, c.now(), ev) }) {
		skip(2, 5, 1)
		return nil
	}
	if !checkStep(rec, regionAddID, 2, regionAddSteps[2], func(ev Evidence) error { return w.add(ctx, ev) }) {
		skip(3, 5, 2)
		return nil
	}
	if checkStep(rec, regionAddID, 3, regionAddSteps[3], func(ev Evidence) error { return w.based(ctx, ev) }) {
		checkStep(rec, regionAddID, 4, regionAddSteps[4], func(ev Evidence) error { return w.listed(ctx, ev) })
	} else {
		skip(4, 4, 3)
	}
	// Step 5 runs whatever steps 3 and 4 found: the commit of step 2 is made.
	checkStep(rec, regionAddID, 5, regionAddSteps[5], func(ev Evidence) error { return w.again(ctx, ev) })
	return nil
}

// inputs is step 1: it reads the profile, the folder the Kustomization
// sovereign-region applies and the regions of the base inputs, and picks the
// code of the new region and the folder name the route gives it.
func (w *regionAddWalk) inputs(ctx context.Context, now time.Time, ev Evidence) error {
	var p regionAddCloud
	if _, err := w.api.Get(ctx, regionAddProfile, &p); err != nil {
		return err
	}
	ev["multi_region"], ev["multi_cloud_region"] = p.Capabilities.MultiRegion, p.Capabilities.MultiCloudRegion
	if !p.Capabilities.MultiRegion && !p.Capabilities.MultiCloudRegion {
		return errors.New("the cloud profile takes one region: it has neither multiRegion nor multiCloudRegion")
	}
	ks, err := w.g.object(ctx, w.region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return err
	}
	folder := ks.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(folder)
	if m == nil {
		return fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/<fqdn>/regions/<region-id>", folder)
	}
	w.fqdn, ev["fqdn"], ev["primary"] = m[1], m[1], m[2]
	inputs, err := w.g.document(ctx, w.region, "sovereign-base-inputs", "inputs.auto.tfvars.json")
	if err != nil {
		return err
	}
	codes, clouds := regionAddCodes(inputs)
	ev["codes"] = codes
	switch {
	case len(codes) < 2:
		return fmt.Errorf("the base inputs list the regions %q; a region is added from a secondary one, so the Sovereign needs two", codes)
	case len(codes) >= regionAddMost:
		return fmt.Errorf("the base inputs list %d regions, the most the route takes", len(codes))
	case strings.Count(m[2], codes[0]) != 1:
		return fmt.Errorf("the primary region's folder %s does not hold the first region's code %s once", m[2], codes[0])
	}
	if w.code, err = regionAddPick(p, codes, clouds, now); err != nil {
		return err
	}
	i := strings.Index(m[2], codes[0])
	w.newID = m[2][:i] + w.code + m[2][i+len(codes[0]):]
	ev["code"], ev["region_id"] = w.code, w.newID
	return nil
}

// regionAddCodes are the codes and cloud regions of the base inputs' regions.
func regionAddCodes(inputs map[string]any) (codes, clouds []string) {
	list, _ := inputs["regions"].([]any)
	for _, x := range list {
		r, _ := x.(map[string]any)
		code, _ := r["code"].(string)
		cloud, _ := r["cloud_region"].(string)
		codes, clouds = append(codes, code), append(clouds, cloud)
	}
	return codes, clouds
}

// regionAddPick is the code of the new region. Where the profile places each
// region in a cloud region of its own, the code is the first cloud region of
// the profile no region uses. Otherwise every region sits in the one cloud
// region the profile lists, and the code is made from the run identifier.
func regionAddPick(p regionAddCloud, codes, clouds []string, now time.Time) (string, error) {
	if p.Capabilities.MultiCloudRegion {
		for _, r := range p.Regions {
			if !slices.Contains(codes, r.Code) && !slices.Contains(clouds, r.Code) {
				return r.Code, nil
			}
		}
		return "", fmt.Errorf("the cloud profile lists no cloud region the regions %q do not use", codes)
	}
	for _, c := range clouds[1:] {
		if c != clouds[0] {
			return "", fmt.Errorf("the regions sit in the cloud regions %q; the profile keeps every region in one", clouds)
		}
	}
	if !slices.Contains(p.Regions, regionAddPlace{Code: clouds[0]}) {
		return "", fmt.Errorf("the cloud profile does not list the cloud region %q the regions sit in", clouds[0])
	}
	return regionAddCode(NewRunID(now)), nil
}

// regionAddCode is the code made from a run identifier: "g" and the four
// hexadecimal digits of its random part as the letters a to p, so the
// ClusterMesh name the route derives from the code's letters differs from
// run to run.
func regionAddCode(runID string) string {
	b := []byte("g")
	for _, r := range runID[len(runID)-4:] {
		switch {
		case r >= '0' && r <= '9':
			b = append(b, byte('a'+r-'0'))
		case r >= 'a' && r <= 'f':
			b = append(b, byte('k'+r-'a'))
		}
	}
	return string(b)
}

// regionAddAnswer is the answer of the route.
type regionAddAnswer struct {
	Commit string   `json:"commit"`
	Paths  []string `json:"paths"`
	Region string   `json:"region"`
	Error  string   `json:"error"`
}

// post sends the body of the walk's region.
func (w *regionAddWalk) post(ctx context.Context, ev Evidence) (*api.Response, regionAddAnswer, error) {
	var out regionAddAnswer
	res, err := w.api.Do(ctx, http.MethodPost, regionAddRoute, map[string]any{"code": w.code, "role": "secondary", "workerCount": 1})
	if err != nil {
		return nil, out, err
	}
	ev["status"] = res.Status
	// A body that is no JSON leaves the answer empty: the step then names
	// the status and the body.
	_ = json.Unmarshal(res.Body, &out)
	return res, out, nil
}

// add is step 2.
func (w *regionAddWalk) add(ctx context.Context, ev Evidence) error {
	res, out, err := w.post(ctx, ev)
	if err != nil {
		return err
	}
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("POST %s with the code %s answered HTTP %d %s; want 202", regionAddRoute, w.code, res.Status, api.Snippet(res.Body))
	}
	ev["commit"], ev["paths"], ev["region"] = out.Commit, out.Paths, out.Region
	if !commitSHA.MatchString(out.Commit) || out.Region != w.newID {
		return fmt.Errorf("POST %s answered the commit %q of the region %q; want a commit of the region %s", regionAddRoute, out.Commit, out.Region, w.newID)
	}
	vars := "clusters/" + w.fqdn + "/regions/" + w.newID + "/platform/root/sovereign-variables.yaml"
	if !slices.Contains(out.Paths, vars) {
		return fmt.Errorf("the commit wrote the files %q; want %s among them", out.Paths, vars)
	}
	for _, p := range out.Paths {
		if !strings.HasPrefix(p, "clusters/"+w.fqdn+"/") {
			return fmt.Errorf("the commit wrote %s, outside the Sovereign's folder clusters/%s/", p, w.fqdn)
		}
	}
	return nil
}

// based is step 3.
func (w *regionAddWalk) based(ctx context.Context, ev Evidence) error {
	last, err := poll(ctx, w.g.wait, w.g.interval, func() (bool, string, error) {
		inputs, err := w.g.document(ctx, w.region, "sovereign-base-inputs", "inputs.auto.tfvars.json")
		if err != nil {
			return false, "", err
		}
		codes, _ := regionAddCodes(inputs)
		if !slices.Contains(codes, w.code) {
			return false, fmt.Sprintf("the base inputs list the regions %q, not %s", codes, w.code), nil
		}
		ws, err := w.g.object(ctx, w.region, "get", cldG04Workspaces, "sovereign-base", "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			return false, "", err
		}
		if ws == nil {
			return false, "the Workspace sovereign-base is absent", nil
		}
		conditions, ok := cldG04Conditions(ws)
		return ok, "the Workspace sovereign-base: " + conditions, nil
	})
	ev["observed"] = last
	return err
}

// listed is step 4.
func (w *regionAddWalk) listed(ctx context.Context, ev Evidence) error {
	last, err := poll(ctx, w.g.wait, w.g.interval, func() (bool, string, error) {
		vars, err := w.g.data(ctx, w.region, "flux-system", "sovereign-variables")
		if err != nil {
			return false, "", err
		}
		var list []regionAddEntry
		var names []string
		_ = json.Unmarshal([]byte(vars[regionAddList]), &list)
		_ = json.Unmarshal([]byte(vars[regionAddNames]), &names)
		if !slices.Contains(list, regionAddEntry{CloudRegion: w.newID}) || !slices.Contains(names, w.newID) {
			return false, fmt.Sprintf("sovereign-variables has %s %s and %s %s", regionAddList, vars[regionAddList], regionAddNames, vars[regionAddNames]), nil
		}
		o, err := w.g.object(ctx, w.region, "get", regionAddKind, regionAddObject, "--ignore-not-found", "-o", "json")
		if err != nil {
			return false, "", err
		}
		var codes []string
		for _, r := range o.Objects("spec", "regions") {
			codes = append(codes, r.Str("code"))
		}
		return slices.Contains(codes, w.newID), fmt.Sprintf("the Sovereign object %s lists the regions %q", regionAddObject, codes), nil
	})
	ev["observed"] = last
	return err
}

// again is step 5.
func (w *regionAddWalk) again(ctx context.Context, ev Evidence) error {
	res, out, err := w.post(ctx, ev)
	if err != nil {
		return err
	}
	ev["error"] = out.Error
	if res.Status != http.StatusConflict || out.Error != "region-exists" || out.Commit != "" {
		return fmt.Errorf("POST %s with the code %s a second time answered HTTP %d %s; want 409 region-exists", regionAddRoute, w.code, res.Status, api.Snippet(res.Body))
	}
	return nil
}
