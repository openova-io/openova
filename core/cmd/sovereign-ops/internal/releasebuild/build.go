// Package releasebuild is the subcommand release-build of sovereign-ops, the
// builder of a Catalyst release (contract 4.4 of the Sovereign lifecycle
// design, SOV-225). The release train runs it through scripts/release-tool,
// signs and publishes what it wrote; it never runs in a Sovereign.
//
// It reads the commit from the object store of the checkout (git archive
// into a scratch folder), so it writes no file of the source tree, and it
// writes into --out, which must be absent or empty: release.yaml (package
// core/controllers/pkg/release); kit/, the kit of the commit plus the
// generated bootstrap-kit/sovereign-release.yaml; and oci/, an OCI image
// layout with the kit artifact <REGISTRY_PATH_RELEASE>/catalyst-kit:<V>, one
// provider pack <REGISTRY_PATH_PROVIDER_PACKS>/<cloud>:<V> per pack and one
// node artifact <REGISTRY_PATH_NODE_ARTIFACTS>/<name>:<its own version> per
// install file a first boot asks the origin for (nodeartifacts.go).
//
// release.yaml lists every chart a HelmRelease of the kit or a blueprint.yaml
// pins, save an unlisted Blueprint that says its image is not built
// (unbuilt.go), and every chart of the register of charts that another
// repository builds, each with the digests its entry holds (external.go); every image of each chart rendered with helm template once per value
// set with the slot's values (a chart that is no slot, with its defaults),
// and once more per value set with the values documents its valuesFrom reads
// that the shared kit holds merged under them (layers.go: the mesh layer turns
// on Cilium's mesh API server; a layer the shared kit does not hold fails the
// build unless runtimeLayers names its writer, or the folder of each provider
// pack that holds it), and with the values of each patch of the slot's release
// over them (patches.go); a required targetPath of valuesFrom gets the value
// of the Sovereign variable it reads, else a placeholder for the value only
// the Sovereign holds (targets.go); every image those renderings hand to a
// container in an argument or an environment variable or hold in a ConfigMap,
// whoever publishes it, which is the image of the Jobs and Pods a controller
// starts (refs.go, handedImages; one that is named and cannot be a member
// fails the build);
// every image the values.yaml of a chart names, with the values of its slot over
// it, whether a rendering starts it or not, save those of leftOut (refs.go,
// ownImages);
// every image of its Chart.yaml annotation
// artifacthub.io/images, of the kit's plain manifests and of its image
// overrides. An image that a chart starts only with a capability of the Sovereign
// on carries the switches that start it (capabilities.go), so that a cutover may
// leave it out; every other image belongs to the base. Also listed: every image k3s itself starts, at the version each provider pack
// installs (k3simages.go); every Crossplane package of the kit;
// every line of each pack's tofu-providers.txt; the provider packs; and the
// node artifacts. Each
// reference is resolved to a digest at the registry it is published on, never
// at a pull-through project of the parent (package imageorigin): one that
// cannot be fails the build, and all such are named. Every image that the kit
// installs is built for linux/amd64 and linux/arm64, else it fails the build too,
// save those that nodeplatforms.go names with their reason; when its registry does
// not tell, an image of a DaemonSet fails the build and any other is a note.
// An image of release.OnDemand
// is listed with its origin and size and is fetched there alone. An OpenTofu provider package is
// asked for at the origin the cutover copies it from, by its listed digest, and
// holds a zip for linux/amd64 and linux/arm64, or its pack's list says why not
// (tofuorigin.go); --tofu-providers asks that alone.
// The cut of a candidate runs the whole build with --before-publish, before
// its first publish, and keeps nothing of it (beforepublish.go).
// The value sets are KEY=VALUE
// files of the commit; the first gives the registry keys. K3S_VERSION is in each
// the k3s of infra/node-content/manifest.yaml, which a node gets, and the charts
// are rendered for its Kubernetes version.
// Two runs on one commit write the same bytes.
package releasebuild

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

// defaultValueSets render the kit for one region, for the secondary region of
// two with the switches of a running pair, and for one region with the
// capabilities a creation may switch on (the sets of
// scripts/check-mothership-proxy-image-path.sh). A slot whose chart renders an
// image only when such a key is set gives that image only here;
// TestNoSwitchOfTheKitAddsAnImageTheReleaseLacks holds that none is left out.
var defaultValueSets = []string{"tests/fixtures/variables/today.env",
	"tests/fixtures/variables/today.env+tests/fixtures/variables/two-region-secondary.env",
	"tests/fixtures/variables/today.env+tests/fixtures/variables/model-plane.env"}

// registryKeys are the keys of the first value set a build needs.
var registryKeys = []string{"REGISTRY_PROXY_PROJECTS_JSON", "REGISTRY_HOST", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE",
	"REGISTRY_PATH_PROVIDER_PACKS", "REGISTRY_PATH_XPKG", "REGISTRY_PATH_TOFU_PROVIDERS", "REGISTRY_PATH_NODE_ARTIFACTS"}

// deps are the outside world of a build.
type deps struct {
	resolve func(ctx context.Context, r ref) (string, error)
	fetch   func(ctx context.Context, r ref, dst string) (string, error)
	render  func(ctx context.Context, kube, dir, release, namespace, values string) ([]byte, error)
	// kube is the Kubernetes version the charts are rendered for: build and
	// chartCheck set it to that of their tree (setK3s).
	kube string
	// download reads an upstream file (nodeArtifacts).
	download func(ctx context.Context, url string) ([]byte, error)
	// platforms reads what the index r, whose digest is given, is built for (nodeplatforms.go).
	platforms func(ctx context.Context, r ref, digest string) ([]string, error)
}

type input struct {
	tree, commit, created, version, channel, out string
	valueSets, upgradeFrom                       []string
	// kitOnly: write the kit artifact alone (kitOnlyBuild).
	kitOnly bool
	// tofuOnly: ask the origin for the listed provider packages alone (tofuOriginCheck).
	tofuOnly bool
	// judge: run the whole build and keep nothing of it (judgeOnly); publishes
	// are the charts that only the running cut publishes, read from repo.
	judge     bool
	publishes map[string]cutChart
	repo      string
	// outside: the paths outside the kit that it names (kitOutside).
	outside []string
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, " ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

const usage = "usage: release-build --commit <sha> --version <V> [--channel stable|candidate|edge] [--out <dir>] [--repo <checkout>] [--values <file>[+<file>]] [--upgrade-from <range>] (both repeatable) [--kit-only | --tofu-providers | --before-publish <charts of the cut>]"

// Main runs release-build with the registries, helm and git of this machine.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	rs := newResolver()
	return mainWith(ctx, args, stderr, deps{resolve: rs.Resolve, fetch: helmPull("helm"), render: helmTemplate("helm"), download: rs.Download, platforms: readPlatforms()})
}

// mainWith parses the flags, extracts the commit and runs the build with d.
func mainWith(ctx context.Context, args []string, stderr io.Writer, d deps) ([]string, error) {
	fs := flag.NewFlagSet("release-build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	in := input{}
	commit := fs.String("commit", "", "the commit to build (required)")
	fs.StringVar(&in.version, "version", "", "the release version, a semantic version (required)")
	fs.StringVar(&in.channel, "channel", "stable", "the channel of the release")
	fs.StringVar(&in.out, "out", "", "the folder to write, absent or empty (default <temp>/catalyst-release-<version>)")
	repo := fs.String("repo", ".", "the git checkout that holds the commit")
	var sets, upgrade multiFlag
	fs.Var(&sets, "values", "a value set: files of the commit joined by + (repeatable)")
	fs.BoolVar(&in.kitOnly, "kit-only", false, "write the kit artifact alone: no release.yaml, no chart, image or provider pack")
	fs.BoolVar(&in.tofuOnly, "tofu-providers", false, "ask the origin for every listed OpenTofu provider package and write nothing")
	fs.Func("before-publish", "judge the whole release and write nothing; the value names the charts that only the running cut publishes, `<name> <version> <chart folder> <commit>` a line, or is empty", func(v string) (err error) {
		in.judge = true
		in.publishes, err = parseCutCharts(v)
		return err
	})
	fs.Var(&upgrade, "upgrade-from", "a version range that may upgrade to this one (repeatable; default >=<major>.0.0 <version>)")
	if err := fs.Parse(args); err != nil || *commit == "" || in.version == "" || fs.NArg() != 0 || (in.kitOnly && in.tofuOnly) || (in.judge && (in.kitOnly || in.tofuOnly || in.out != "")) {
		return nil, errors.New(usage)
	}
	in.valueSets, in.upgradeFrom, in.repo = sets, upgrade, *repo
	if len(in.valueSets) == 0 {
		in.valueSets = defaultValueSets
	}
	if len(in.upgradeFrom) == 0 {
		in.upgradeFrom = []string{">=" + strings.SplitN(in.version, ".", 2)[0] + ".0.0 <" + in.version}
	}
	if in.out == "" {
		in.out = filepath.Join(os.TempDir(), "catalyst-release-"+in.version)
	}
	named := map[string]bool{}
	for _, s := range in.valueSets {
		for _, f := range strings.Split(s, "+") {
			named[f] = true
		}
	}
	keep := func(p string) bool {
		return strings.HasPrefix(p, kitDir+"/") || strings.HasPrefix(p, "infra/providers/") || inCatalog(p) || named[p] || p == nodeContentManifest || p == externalRegister
	}
	tree, err := os.MkdirTemp("", "release-build-src-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tree) }()
	if in.commit, in.created, err = extract(ctx, "git", *repo, *commit, tree, keep); err != nil {
		return nil, err
	}
	if in.tofuOnly {
		return tofuOriginCheck(ctx, tree, d)
	}
	// SOV-510: the kit artifact also holds every file outside the kit that a
	// kustomization.yaml of the kit names, at its path in the tree.
	outside, err := kitOutside(tree)
	if err != nil {
		return nil, err
	}
	if len(outside) > 0 {
		if _, _, err = extract(ctx, "git", *repo, in.commit, tree, func(p string) bool { return underAny(p, outside) }); err != nil {
			return nil, err
		}
	}
	in.outside = outside
	in.tree = tree
	if in.judge {
		return judgeOnly(ctx, in, d)
	}
	return build(ctx, in, d)
}

// chartJob is one chart to resolve, fetch and render, and the slots that
// install it.
type chartJob struct {
	r     ref
	where string
	slots []*slot
	// onNodes are the images the DaemonSets of its renderings run (chartImages).
	onNodes []found
	// unlisted: no catalog shows the chart, only the kit installs it.
	unlisted bool
	// later tells whether an image can still be copied after the cutover (below).
	later func(image string) bool
}

// readValueSets reads each value set of tree; the first must set every key
// of registryKeys.
func readValueSets(tree string, valueSets []string) ([]map[string]string, error) {
	var sets []map[string]string
	for _, s := range valueSets {
		vars := map[string]string{}
		for _, f := range strings.Split(s, "+") {
			b, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(f))) // #nosec G304 -- a value file of the commit
			if err == nil {
				err = parseVars(f, b, vars)
			}
			if err != nil {
				return nil, fmt.Errorf("the value set %s: %w", s, err)
			}
		}
		sets = append(sets, vars)
	}
	for _, k := range registryKeys {
		if sets[0][k] == "" {
			return nil, fmt.Errorf("the value set %s does not set %s", valueSets[0], k)
		}
	}
	return sets, nil
}

// xpkgPathOf maps a Crossplane package to its path in the release.
func xpkgPathOf(v map[string]string) func(ref) (string, error) {
	return func(r ref) (string, error) {
		return v["REGISTRY_PATH_XPKG"] + "/" + strings.TrimPrefix(r.Repo, v["REGISTRY_PATH_XPKG"]+"/"), nil
	}
}

func build(ctx context.Context, in input, d deps) ([]string, error) {
	sets, err := readValueSets(in.tree, in.valueSets)
	if err != nil {
		return nil, err
	}
	v := sets[0]
	m, err := newMapper(v["REGISTRY_PROXY_PROJECTS_JSON"])
	if err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(in.out); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("the output folder %s is not empty", in.out)
	}
	if in.kitOnly {
		return kitOnlyBuild(in, v)
	}
	if d.kube, err = setK3s(in.tree, sets); err != nil {
		return nil, err
	}
	k8sMin, k8sMax := d.kube, d.kube[:strings.LastIndex(d.kube, ".")]+".99"
	work, err := os.MkdirTemp("", "release-build-work-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	kit, err := readKit(in.tree, sets)
	if err != nil {
		return nil, err
	}
	bps, err := blueprintCharts(in.tree, v["REGISTRY_HOST"], v["REGISTRY_PATH_CHARTS"])
	if err != nil {
		return nil, err
	}
	if bps, err = withoutUnbuilt(in.tree, bps, kit.slots); err != nil {
		return nil, err
	}
	if err := kit.readCapabilities(in.tree, sets); err != nil {
		return nil, err
	}
	onlyKit, err := unlistedCharts(in.tree, bps)
	if err != nil {
		return nil, err
	}
	registered, err := externalsByRef(in, v)
	if err != nil {
		return nil, err
	}
	jobs := map[string]*chartJob{}
	for _, s := range kit.slots {
		if jobs[s.chart.String()] == nil {
			jobs[s.chart.String()] = &chartJob{r: s.chart, where: s.where}
		}
		jobs[s.chart.String()].slots = append(jobs[s.chart.String()].slots, s)
	}
	problems := append([]string(nil), kit.problems...)
	for _, f := range bps {
		if r, err := parseRef(f.value); err != nil {
			problems = append(problems, f.where+": "+err.Error())
		} else {
			if jobs[r.String()] == nil {
				jobs[r.String()] = &chartJob{r: r, where: f.where}
			}
			jobs[r.String()].unlisted = onlyKit[f.value]
		}
	}
	keys := make([]string, 0, len(jobs))
	for key := range jobs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var arts []release.Artifact
	images := append([]found(nil), kit.images...)
	onNodes, installed := slices.Clone(kit.onNodes), slices.Clone(kit.images)
	for n, key := range keys {
		j := jobs[key]
		j.later = m.below(v["REGISTRY_PATH_RELEASE"])
		from := d
		e, external := registered[key]
		if external {
			art, err := e.take(ctx, &from, m, j, in.judge, v["REGISTRY_PATH_CHARTS"])
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			arts = append(arts, art)
		} else if c, ok := in.publishes[j.key()]; ok {
			from.fetch = func(ctx context.Context, _ ref, dst string) (string, error) {
				return fetchCutChart(ctx, in.repo, c, dst)
			}
		} else {
			var digest string
			if j.r, err = m.origin(j.r); err == nil {
				digest, err = d.resolve(ctx, j.r)
			}
			if err != nil {
				problem := j.where + ": the chart " + err.Error()
				if in.judge {
					problem += "; this cut does not publish it"
				}
				problems = append(problems, problem)
				continue
			}
			arts = append(arts, release.Artifact{Path: v["REGISTRY_PATH_CHARTS"] + "/" + path.Base(j.r.Repo), Digest: digest, Kind: release.KindChart, Tags: []string{j.r.Tag}})
		}
		found, err := chartImages(ctx, from, j, filepath.Join(work, strconv.Itoa(n)))
		if err != nil {
			problems = append(problems, j.where+": "+err.Error())
		} else if external {
			problems = append(problems, e.judgeImages(ctx, d, m, found)...)
		}
		images = append(images, found...)
		if len(j.slots) > 0 {
			onNodes, installed = append(onNodes, j.onNodes...), append(installed, found...)
		}
	}
	arts, problems = resolveAll(ctx, d, m, joined(images), m.path, release.KindImage, arts, problems)
	arts, problems = resolveAll(ctx, d, m, kit.xpkgs, xpkgPathOf(v), release.KindXpkg, arts, problems)
	packages, err := listedPackages(in.tree)
	if err != nil {
		return nil, err
	}
	tofu := askTofuOrigin(ctx, d, packages)
	judged := judgePlatforms(ctx, d, m, onNodes, installed)
	notes := append(judged.notes, tofu.notes...)
	var refused []string
	if len(problems) > 0 {
		sort.Strings(problems)
		refused = append(refused, fmt.Sprintf("%d references cannot be resolved to a digest:\n  %s", len(problems), strings.Join(problems, "\n  ")))
	}
	if bad := append(tofu.absent, tofu.unread...); len(bad) > 0 {
		refused = append(refused, fmt.Sprintf("%d faults of the listed OpenTofu provider packages at their origin:\n  %s", len(bad), strings.Join(bad, "\n  ")))
	}
	if lacking := append(judged.lacking, judged.unread...); len(lacking) > 0 {
		sort.Strings(lacking)
		refused = append(refused, fmt.Sprintf("%d images of the kit do not run on every machine, which may be %s:\n  %s",
			len(lacking), strings.Join(nodePlatforms, " or "), strings.Join(lacking, "\n  ")))
	}
	if len(refused) > 0 {
		return nil, errors.New(strings.Join(refused, "\n"))
	}
	lay := &layout{dir: filepath.Join(in.out, "oci")}
	note := map[string]string{"org.opencontainers.image.created": in.created, "org.opencontainers.image.revision": in.version + "@sha1:" + in.commit}
	packs, err := providerPacks(in.tree, v, in.version, lay, note)
	if err != nil {
		return nil, err
	}
	nodes, err := nodeArtifacts(ctx, d, in.tree, v, lay)
	if err != nil {
		return nil, err
	}
	kitDigest, err := writeKit(in, lay, v, note)
	if err != nil {
		return nil, err
	}
	rel := release.Release{SchemaVersion: release.SchemaVersion, Version: in.version, Channel: in.channel, UpgradeFrom: in.upgradeFrom,
		Kubernetes: release.Kubernetes{Minimum: k8sMin, Maximum: k8sMax},
		Kit:        release.Kit{Path: v["REGISTRY_PATH_RELEASE"] + "/catalyst-kit", Digest: kitDigest}, Artifacts: dedupe(append(append(arts, packs...), nodes...))}
	b, err := release.Marshal(rel)
	if err == nil {
		err = os.WriteFile(filepath.Join(in.out, "release.yaml"), b, 0o600)
	}
	if err == nil {
		err = lay.close()
	}
	if err != nil {
		return nil, err
	}
	written := "written to " + in.out
	if in.judge {
		written = "judged before the publish: nothing is written"
	}
	count, later := map[string]int{}, 0
	for _, a := range rel.Artifacts {
		count[a.Kind]++
		if len(a.Capabilities) > 0 {
			later++
		}
	}
	return append([]string{"commit " + in.commit, "version " + in.version + ", channel " + in.channel,
		fmt.Sprintf("release.yaml lists %d artifacts: %d chart, %d image, %d xpkg, %d tofu-provider, %d provider-pack, %d node-artifact", len(rel.Artifacts),
			count[release.KindChart], count[release.KindImage], count[release.KindXpkg], count[release.KindTofuProvider], count[release.KindProviderPack], count[release.KindNodeArtifact]),
		fmt.Sprintf("%d of the images belong to capabilities alone", later),
		"kit " + rel.Kit.Path + "@" + kitDigest, written}, append(append(notes, kit.notListed...), notJudged(in.publishes, jobs)...)...), nil
}

// chartImages fetches the chart of j and returns the images of its
// annotation, of its own values and of each rendering. It keeps those the
// DaemonSets of the renderings run in j.onNodes.
func chartImages(ctx context.Context, d deps, j *chartJob, dst string) ([]found, error) {
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return nil, err
	}
	dir, err := d.fetch(ctx, j.r, dst)
	if err != nil {
		return nil, err
	}
	chartYAML, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- the chart just fetched
	if err != nil {
		return nil, err
	}
	annotated, err := annotatedImages(chartYAML)
	if err != nil {
		return nil, err
	}
	var out []found
	for _, im := range annotated {
		out = append(out, found{value: im, where: j.where + ": " + j.r.String() + " Chart.yaml"})
	}
	where := j.where + ": " + j.r.String() + " values.yaml"
	defaults, err := readValues(filepath.Join(dir, "values.yaml"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	type rendering struct {
		release, namespace, where string
		values                    map[string]interface{}
	}
	var todo []rendering
	for _, s := range j.slots {
		for si, own := range s.values {
			values, err := s.withTargets(si, own)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.where, err)
			}
			todo = append(todo, rendering{s.releaseName, s.namespace, fmt.Sprintf("%s rendered with value set %d", s.where, si+1), values})
		}
		for _, l := range s.layered {
			values, err := s.withTargets(l.set, l.values)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.where, err)
			}
			todo = append(todo, rendering{s.releaseName, s.namespace, fmt.Sprintf("%s rendered with value set %d and the values of %s", s.where, l.set+1, l.from), values})
		}
	}
	if len(j.slots) == 0 {
		todo = append(todo, rendering{path.Base(j.r.Repo), "default", j.where + " rendered with its defaults", nil})
	}
	// A rendering shows only what its values switch on. A chart may start more
	// on an installation (a binding, a switch, the form an Organization gets of
	// a chart that is also a slot): the values it is installed with, the slot's
	// over its own, name those images. A default that every slot replaces is
	// pulled by nothing.
	seen := map[string]bool{}
	for _, t := range todo {
		own, err := ownImages(mergeValues(defaults, t.values))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		for _, im := range own {
			if !seen[im] {
				seen[im] = true
				out = append(out, found{value: im, where: where})
			}
		}
	}
	for i, t := range todo {
		file := ""
		if t.values != nil {
			file = filepath.Join(dst, fmt.Sprintf("values-%d.yaml", i))
			b, err := yaml.Marshal(t.values)
			if err == nil {
				err = os.WriteFile(file, b, 0o600)
			}
			if err != nil {
				return nil, err
			}
		}
		text, err := d.render(ctx, d.kube, dir, t.release, t.namespace, file)
		var ims, nodes []string
		if err == nil {
			ims, err = imagesIn(text)
		}
		if err == nil {
			nodes, err = nodeImages(text)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.where, err)
		}
		for _, im := range ims {
			out = append(out, found{value: im, where: t.where})
		}
		for _, im := range nodes {
			j.onNodes = append(j.onNodes, found{value: im, where: t.where})
		}
	}
	on := j.capabilityImages(ctx, d, dir, dst)
	for i := range out {
		out[i].on = on[out[i].value]
	}
	for _, im := range slices.Sorted(maps.Keys(on)) {
		out = append(out, found{value: im, where: j.where + " rendered with a capability on", on: on[im]})
	}
	return out, nil
}

// resolveAll parses, maps and resolves each reference of list once, at its
// origin, and appends one artifact to arts for each, or one problem to
// problems. An image that is fetched at its origin alone (release.OnDemand)
// carries that origin and its size.
func resolveAll(ctx context.Context, d deps, m mapper, list []found, pathOf func(ref) (string, error), kind string, arts []release.Artifact, problems []string) ([]release.Artifact, []string) {
	seen := map[string]bool{}
	for _, f := range list {
		if seen[f.value] {
			continue
		}
		seen[f.value] = true
		r, p, err := place(f.value, pathOf)
		if err == nil {
			r, err = m.origin(r)
		}
		var digest string
		if err == nil {
			digest, err = d.resolve(ctx, r)
		}
		if err != nil {
			problems = append(problems, f.where+": "+err.Error())
			continue
		}
		a := release.Artifact{Path: p, Digest: digest, Kind: kind}
		if kind == release.KindImage {
			a.Capabilities = f.on
			a.Source = m.source(r)
			if size, ok := release.OnDemand(r.Host + "/" + r.Repo); ok {
				a.Source, a.Fetch, a.SizeMiB = imageorigin.Endpoint(r.Host), release.FetchOrigin, size
			}
		}
		if r.Tag != "" {
			a.Tags = []string{r.Tag}
		}
		arts = append(arts, a)
	}
	return arts, problems
}

// place parses one reference and maps it to its path in the release: what
// the build does with a reference before it asks a registry.
func place(s string, pathOf func(ref) (string, error)) (ref, string, error) {
	r, err := parseRef(s)
	if err != nil {
		return r, "", err
	}
	p, err := pathOf(r)
	return r, p, err
}

// dedupe merges the artifacts with one path and digest; their tags join, and
// of two sources, which hold the same bytes, the first by name stays. Their
// capabilities join, unless one of them belongs to the base: so does the other.
func dedupe(in []release.Artifact) []release.Artifact {
	by := map[string]int{}
	var out []release.Artifact
	for _, a := range in {
		if i, ok := by[a.Path+"@"+a.Digest]; ok {
			out[i].Tags = append(out[i].Tags, a.Tags...)
			if out[i].Source == "" || (a.Source != "" && a.Source < out[i].Source) {
				out[i].Source = a.Source
			}
			if len(out[i].Capabilities) == 0 || len(a.Capabilities) == 0 {
				out[i].Capabilities = nil
			} else {
				out[i].Capabilities = both(out[i].Capabilities, a.Capabilities)
			}
			if out[i].Fetch == "" {
				out[i].Fetch, out[i].SizeMiB = a.Fetch, a.SizeMiB
			}
			continue
		}
		by[a.Path+"@"+a.Digest] = len(out)
		out = append(out, a)
	}
	return out
}
