// The wiring between two regions, held in Git (SOV-650).
//
// Before the hand-over the parent writes ConfigMap flux-system/sovereign-wiring
// of a region (package crossregion). seed-repo then commits it once, and from
// there on Flux owns it: the Sovereign's own API changes the file
// clusters/<fqdn>/regions/<region-id>/platform/root/sovereign-wiring.yaml of
// the fleet repository, as kitkeys.go changes its file, and nothing in the
// cluster.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

const (
	// wiringConfigMap is crossregion.WiringConfigMap; that package reads this
	// one, so it cannot be imported here. The test holds the two equal.
	wiringConfigMap = "sovereign-wiring"
	wiringRootDir   = "platform/root/"
	wiringFileName  = wiringConfigMap + ".yaml"

	// wiringTimeout bounds one call, so that a Git server that does not answer
	// never holds the loop that heals the wiring.
	wiringTimeout = time.Minute
)

var errRegionNotSeeded = errors.New("region is not seeded")

// WiringFile writes wiring values into the region folders of one Sovereign.
type WiringFile struct {
	Git  gitwrite.Writer
	FQDN string // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Log  *slog.Logger
}

// SetWiring sets the given keys in the wiring file of the region that cs
// reaches and says whether it made a commit. Other keys stay; equal values
// make no commit. A file that changed since it was read is returned as the
// conflict of the commit library: the next pass of the loop reads again.
func (f *WiringFile) SetWiring(ctx context.Context, cs kubernetes.Interface, values map[string]string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, wiringTimeout)
	defer cancel()
	region, err := f.region(ctx, cs)
	if err != nil {
		return false, err
	}
	dir := "clusters/" + f.FQDN + "/regions/" + region + "/" + wiringRootDir
	change := gitwrite.Change{
		Scope:    gitwrite.RegionPlatform(f.FQDN, []string{"root"}, []string{region}),
		Repo:     FleetRepo,
		Summary:  "wiring: set the values between the regions",
		ChangeID: gitwrite.NewChangeID(),
		Via:      gitwrite.ViaController,
	}
	content, sha, err := f.Git.Read(ctx, change.Scope, FleetRepo, dir+wiringFileName)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		list, listErr := f.listWiring(ctx, change.Scope, dir+"kustomization.yaml")
		if listErr != nil {
			return false, fmt.Errorf("region %s: %w", region, listErr)
		}
		change.Files = list
		content, sha = nil, gitwrite.AbsentSHA
	case err != nil:
		return false, fmt.Errorf("read %s: %w", dir+wiringFileName, err)
	}
	out, changed, err := setWiringValues(content, values, change.ChangeID)
	if err != nil {
		return false, fmt.Errorf("%s: %w", dir+wiringFileName, err)
	}
	if !changed {
		return false, nil
	}
	change.Files = append(change.Files, gitwrite.FileChange{Path: dir + wiringFileName, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
	res, err := f.Git.Commit(ctx, change)
	if err != nil {
		return false, fmt.Errorf("commit the wiring of region %s: %w", region, err)
	}
	if f.Log != nil {
		f.Log.Info("wiring set by commit", "region", region, "commit", res.Commit, "committed", res.Committed)
	}
	return res.Committed, nil
}

// region returns the region's folder name in Git. The region names itself in
// its own cluster, never by the slot of a kubeconfig, and must belong to this
// Sovereign and have a folder.
func (f *WiringFile) region(ctx context.Context, cs kubernetes.Interface) (string, error) {
	cm, err := cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Get(ctx, "sovereign-variables", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read ConfigMap sovereign-variables of the region: %w", err)
	}
	if got := cm.Data["SOVEREIGN_FQDN"]; got == "" || got != f.FQDN {
		return "", fmt.Errorf("the region belongs to %q, not to %q", got, f.FQDN)
	}
	region := cm.Data["SOVEREIGN_REGION_CANONICAL_LABEL"]
	if region == "" {
		return "", errors.New("ConfigMap sovereign-variables of the region has no SOVEREIGN_REGION_CANONICAL_LABEL")
	}
	all, err := gitwrite.Regions(ctx, f.Git, FleetRepo, f.FQDN)
	if err != nil {
		return "", fmt.Errorf("list the regions: %w", err)
	}
	if !slices.Contains(all, region) {
		return "", fmt.Errorf("region %s: %w", region, errRegionNotSeeded)
	}
	return region, nil
}

// listWiring returns the change that adds the wiring file to the resources of
// the region's root, right after the variables, and no change when it is
// listed already.
func (f *WiringFile) listWiring(ctx context.Context, scope gitwrite.Scope, path string) ([]gitwrite.FileChange, error) {
	content, sha, err := f.Git.Read(ctx, scope, FleetRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, fmt.Errorf("no %s: %w", path, errRegionNotSeeded)
	} else if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("%s: not YAML: %w", path, err)
	}
	resources, ok := doc["resources"].([]interface{})
	if doc["kind"] != "Kustomization" || !ok {
		return nil, fmt.Errorf("%s: not a Kustomization with resources", path)
	}
	if slices.Contains(resources, interface{}(wiringFileName)) {
		return nil, nil
	}
	at := slices.Index(resources, interface{}(strings.TrimPrefix(VariablesFile, wiringRootDir))) + 1
	doc["resources"] = slices.Insert(resources, at, interface{}(wiringFileName))
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha}}, nil
}

// setWiringValues returns the document with the given keys set and says
// whether one of them differed. Without content it starts the document in the
// form seed-repo writes.
func setWiringValues(content []byte, values map[string]string, changeID string) ([]byte, bool, error) {
	doc := map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{
		"name": wiringConfigMap, "namespace": helmwatch.FluxNamespace,
		"labels":      map[string]interface{}{"app.kubernetes.io/managed-by": "flux"},
		"annotations": map[string]interface{}{"kustomize.toolkit.fluxcd.io/substitute": "disabled"},
	}}
	if content != nil {
		doc = nil
		if err := yaml.Unmarshal(content, &doc); err != nil {
			return nil, false, fmt.Errorf("not YAML: %w", err)
		}
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	if doc["apiVersion"] != "v1" || doc["kind"] != "ConfigMap" || meta["name"] != wiringConfigMap {
		return nil, false, errors.New("not the ConfigMap " + wiringConfigMap)
	}
	data, _ := doc["data"].(map[string]interface{})
	if data == nil {
		data = map[string]interface{}{}
	}
	changed := false
	for key, value := range values {
		if current, ok := data[key].(string); !ok || current != value {
			data[key], changed = value, true
		}
	}
	if !changed {
		return content, false, nil
	}
	doc["data"] = data
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	out, err := yaml.Marshal(doc)
	return out, true, err
}
