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

// A machine of a Sovereign is of one of nodePlatforms, and every image that the
// kit installs must run on each. The build reads the platforms of each such
// image at its origin and refuses one that lacks a platform, so that it is
// found at the cut and not on the node; release-chart does the same for the
// chart of a pull request. An image of a DaemonSet runs on every node, and a
// node without it never becomes Ready: nothing excuses it, and one whose
// platforms cannot be read stops the build too. Any other image may stand in
// onePlatform until its row delivers it, and one whose platforms cannot be read
// is a note: its registry missed an answer. The images of a Blueprint
// that no slot installs are not judged: they come with what an Organization
// installs, not with the kit.

// nodePlatforms are what a machine of a Sovereign may be.
var nodePlatforms = []string{"linux/amd64", "linux/arm64"}

// exception says why an image lacks a platform of nodePlatforms and which row
// of docs/ledger/plan.yaml ends that.
type exception struct{ reason, row string }

// oneKindBuild is the reason of this project's own images that are not built for
// both yet; those of the DaemonSets are.
const oneKindBuild = "its build makes linux/amd64 alone"

// onePlatform are the images that the kit installs outside its DaemonSets and
// that lack a platform of nodePlatforms, by their repository at their origin.
// An entry goes with the change that builds its image for both: the build
// names one that is no longer needed.
var onePlatform = map[string]exception{
	"docker.io/michaelf34/infinity":                                        {"a model server; the image that the kit pins was measured without linux/arm64", "PRD-611"},
	"ghcr.io/openova-io/chargeback":                                        {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/chargeback-docrender":                              {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova-mcp":                                       {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-browser":                            {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-controller":                         {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-db-proxy":                           {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-frame-renderer":                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-session-agent":                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-tool-db-desktop":                    {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/access-tool-psql":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/admin":                                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/application-controller":                    {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/axon":                                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/capability-probe":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/catalyst-api":                              {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/catalyst-catalog":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/catalyst-ui":                               {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/conformance":                               {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/console":                                   {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/continuum-controller":                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/environment-controller":                    {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/guacd":                                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/keycloak-fapi-consent":                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/machine-runner":                            {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/marketplace":                               {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/model-granite-embedding-107m-multilingual": {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/model-mmarco-mminilmv2-l12-h384-v1":        {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/model-whisper-large-v3-turbo":              {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/organization-controller":                   {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/projector":                                 {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-alert-relay":                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-auth":                             {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-billing":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-catalog":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-domain":                           {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-gateway":                          {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-model-meter":                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-notification":                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-provisioning":                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-rule-loader":                      {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/services-tenant":                           {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/openova/useraccess-controller":                     {oneKindBuild, "INF-633"},
	"ghcr.io/openova-io/ops-records":                                       {oneKindBuild, "INF-633"},
	"ghcr.io/speaches-ai/speaches":                                         {"a model server; the image that the kit pins was measured without linux/arm64", "PRD-611"},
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

// readPlatforms returns what asks the origin of an image for the platforms of
// its index, for one run.
func readPlatforms() func(context.Context, ref, string) ([]string, error) {
	x, logins := closure.NewIndexReader(), imageorigin.DockerLogins()
	return func(ctx context.Context, r ref, digest string) ([]string, error) {
		got, err := x.Platforms(ctx, imageorigin.Endpoint(r.Host), r.Repo, digest, logins[r.Host])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r, err)
		}
		return got, nil
	}
}

// platformFaults are the findings of judgePlatforms: the images that lack a
// platform, those of a DaemonSet whose platforms cannot be read, and the notes:
// what onePlatform names, and every other image that cannot be read.
type platformFaults struct{ lacking, unread, notes []string }

// judgePlatforms judges each image of onNodes and of installed once. Only an
// image that is not in onNodes may stand in onePlatform. An image that cannot
// be resolved is a problem of resolveAll and is left out here, and so is one
// without a digest yet, which a pull request builds after its merge.
func judgePlatforms(ctx context.Context, d deps, m mapper, onNodes, installed []found) platformFaults {
	var out platformFaults
	seen := map[string]bool{}
	for i, f := range slices.Concat(onNodes, installed) {
		r, err := parseRef(f.value)
		if err == nil {
			r, err = m.origin(r)
		}
		if err != nil || seen[r.String()] {
			continue
		}
		seen[r.String()] = true
		digest, err := d.resolve(ctx, r)
		if err != nil || digest == "" {
			continue
		}
		var listed exception
		if i >= len(onNodes) {
			listed = onePlatform[r.Host+"/"+r.Repo]
		}
		got, err := d.platforms(ctx, r, digest)
		lacks := slices.DeleteFunc(slices.Clone(nodePlatforms), func(p string) bool { return slices.Contains(got, p) })
		both := strings.Join(nodePlatforms, " and ")
		switch {
		case err == nil && len(lacks) == 0 && listed.row != "":
			out.notes = append(out.notes, fmt.Sprintf("built for %s: %s: take its entry (%s) out of onePlatform", both, r, listed.row))
		case err == nil && len(lacks) == 0:
		case listed.row != "":
			out.notes = append(out.notes, fmt.Sprintf("not built for %s: %s: %s (%s)", both, r, listed.reason, listed.row))
		case err != nil && i >= len(onNodes):
			out.notes = append(out.notes, "not known to be built for "+both+": "+f.where+": the platforms of "+err.Error())
		case err != nil:
			out.unread = append(out.unread, f.where+": the platforms of "+err.Error())
		case len(got) == 0:
			out.lacking = append(out.lacking, fmt.Sprintf("%s: %s is an image of one platform, not an index of %s", f.where, r, both))
		default:
			out.lacking = append(out.lacking, fmt.Sprintf("%s: %s lacks %s", f.where, r, strings.Join(lacks, " and ")))
		}
	}
	return out
}
