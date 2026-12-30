package releasebuild

import (
	"fmt"
	"os"
	"path"
	"path/filepath"

	"sigs.k8s.io/yaml"
)

// imageState is the annotation of a blueprint.yaml whose own image no build
// has published yet; notBuilt is its only value. platform/_schemas/
// blueprint.schema.json allows it on an unlisted Blueprint alone.
const (
	imageState = "catalyst.openova.io/image-state"
	notBuilt   = "not-built"
)

// withoutUnbuilt returns the charts of bps without those of the Blueprints that
// carry imageState: nobody can install one, so it is no member of a release.
// Being unlisted is not enough: an unlisted Blueprint without the annotation
// stays a member, and its missing image fails the build. The annotation is
// refused where the chart can be installed: on a Blueprint that is not
// unlisted, and on one whose chart a slot of the kit installs.
func withoutUnbuilt(tree string, bps []found, slots []*slot) ([]found, error) {
	installs := map[string]string{} // the name of a chart -> the slot
	for _, s := range slots {
		installs[path.Base(s.chart.Repo)] = s.where
	}
	var out []found
	for _, f := range bps {
		raw, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(f.where))) // #nosec G304 -- a file of the extracted source tree
		if err != nil {
			return nil, err
		}
		var bp struct {
			Metadata struct {
				Name        string
				Annotations map[string]string
			}
			Spec struct {
				Visibility string
				Manifests  struct{ Chart string }
			}
		}
		if err := yaml.Unmarshal(raw, &bp); err != nil {
			return nil, fmt.Errorf("%s: %w", f.where, err)
		}
		state, ok := bp.Metadata.Annotations[imageState]
		if !ok {
			out = append(out, f)
			continue
		}
		if state != notBuilt {
			return nil, fmt.Errorf("%s: the annotation %s is %q; the only value is %s", f.where, imageState, state, notBuilt)
		}
		if bp.Spec.Visibility != "unlisted" {
			return nil, fmt.Errorf("%s says its image is not built and is not unlisted (visibility %q): build the image, or make it unlisted", f.where, bp.Spec.Visibility)
		}
		// The chart by both its names: a manifests.chart may be a path.
		for _, name := range []string{bp.Metadata.Name, path.Base(bp.Spec.Manifests.Chart)} {
			if at := installs[name]; at != "" {
				return nil, fmt.Errorf("%s says its image is not built and %s installs the chart %s: build the image", f.where, at, name)
			}
		}
	}
	return out, nil
}
