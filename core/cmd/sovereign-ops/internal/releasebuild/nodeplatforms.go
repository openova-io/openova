package releasebuild

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
)

// A DaemonSet of the kit runs on every node, so a machine whose processor one
// of its images does not know never becomes Ready. The build reads the
// platforms of each such image at its origin and refuses one that lacks a
// platform of nodePlatforms, so that it is found at the cut and not on the
// node. The DaemonSets of a Blueprint that no slot installs are not judged:
// they come with what an Organization installs, not with the node.

// nodePlatforms are what a machine of a Sovereign may be.
var nodePlatforms = []string{"linux/amd64", "linux/arm64"}

// onePlatform are the images of other projects that a DaemonSet of the kit
// runs and that lack a platform of nodePlatforms, by their repository at their
// origin, each with its reason. An image of this repository never stands here:
// it is built for both (tools/guards/cmd/node-platforms). An entry is refused
// by TestOnePlatformNamesWhatTheKitRuns once no DaemonSet runs it.
var onePlatform = map[string]string{
	"ghcr.io/corazawaf/coraza-proxy-wasm": "the project publishes linux/amd64 alone; the image holds one WebAssembly file, " +
		"which is the same on every processor, and the DaemonSet coraza-filter places it on the node by starting that image",
}

// nodeImages returns the images of the containers and init containers of every
// DaemonSet in the YAML documents of text, also of those in a List.
func nodeImages(text []byte) ([]string, error) {
	type containers []struct{ Image string }
	type object struct {
		Kind  string
		Items []yamlRaw
		Spec  struct {
			Template struct {
				Spec struct{ Containers, InitContainers containers }
			}
		}
	}
	var out []string
	var read func(doc []byte) error
	read = func(doc []byte) error {
		var h struct{ Kind string }
		if err := yaml.Unmarshal(doc, &h); err != nil {
			return err
		}
		if h.Kind != "DaemonSet" && h.Kind != "List" && h.Kind != "DaemonSetList" {
			return nil
		}
		var o object
		if err := yaml.Unmarshal(doc, &o); err != nil {
			return err
		}
		for _, item := range o.Items {
			if err := read(item); err != nil {
				return err
			}
		}
		pod := o.Spec.Template.Spec
		for _, c := range append(pod.InitContainers, pod.Containers...) {
			out = append(out, c.Image)
		}
		return nil
	}
	for i, doc := range splitDocs(text) {
		if err := read(doc); err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
	}
	return out, nil
}

// yamlRaw keeps the bytes of one item of a List.
type yamlRaw []byte

func (r *yamlRaw) UnmarshalJSON(b []byte) error { *r = slices.Clone(b); return nil }

// readPlatforms asks the origin of r for the platforms of its index.
func readPlatforms(ctx context.Context, r ref, digest string) ([]string, error) {
	got, err := closure.Platforms(ctx, imageorigin.Endpoint(r.Host), r.Repo, digest, imageorigin.DockerLogins()[r.Host])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r, err)
	}
	return got, nil
}

// judgePlatforms returns one problem for each image of list, once, that lacks
// a platform of nodePlatforms or whose platforms cannot be read, and one note
// for each that onePlatform names. An image that cannot be resolved is a
// problem of resolveAll and is left out here.
func judgePlatforms(ctx context.Context, d deps, m mapper, list []found) (problems, notes []string) {
	seen := map[string]bool{}
	for _, f := range list {
		if seen[f.value] {
			continue
		}
		seen[f.value] = true
		r, err := parseRef(f.value)
		if err == nil {
			r, err = m.origin(r)
		}
		if err != nil {
			continue
		}
		if why := onePlatform[r.Host+"/"+r.Repo]; why != "" {
			notes = append(notes, fmt.Sprintf("not built for %s: %s: %s", strings.Join(nodePlatforms, " and "), r, why))
			continue
		}
		digest, err := d.resolve(ctx, r)
		if err != nil {
			continue
		}
		got, err := d.platforms(ctx, r, digest)
		if err != nil {
			problems = append(problems, f.where+": the platforms of "+err.Error())
			continue
		}
		if len(got) == 0 {
			problems = append(problems, fmt.Sprintf("%s: %s is an image of one platform, not an index of %s", f.where, r, strings.Join(nodePlatforms, " and ")))
			continue
		}
		var lacks []string
		for _, p := range nodePlatforms {
			if !slices.Contains(got, p) {
				lacks = append(lacks, p)
			}
		}
		if len(lacks) > 0 {
			problems = append(problems, fmt.Sprintf("%s: %s lacks %s", f.where, r, strings.Join(lacks, " and ")))
		}
	}
	return problems, notes
}
