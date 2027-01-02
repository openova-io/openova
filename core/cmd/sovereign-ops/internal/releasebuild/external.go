package releasebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

// externalRegister is the register of the charts that another repository builds
// (SVC-370). An entry is one more chart of the release beside those of the
// Blueprint files. It holds the digest of the chart and of each image of ours
// that the chart names, and the build refuses whatever differs from them. The
// release itself does not say which chart is registered. The form of the file
// is described at its head; tools/guards/cmd/release-cut/external.go reads it
// for the cut, which copies the chart and signs it.
const (
	externalRegister = "platform/_catalog/external.yaml"
	externalSchema   = "openova.io/catalog-external/v1"
	externalOwner    = "ghcr.io/openova-io/"
)

var (
	externalRepo    = regexp.MustCompile(`^ghcr\.io/openova-io(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+$`)
	externalVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// external is one entry of the register.
type external struct {
	externalImage
	Version   string          `json:"version"`
	Images    []externalImage `json:"images"`
	Blueprint json.RawMessage `json:"blueprint"`
}

// externalImage is an artifact by its repository and the digest of its manifest.
type externalImage struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
}

func (i externalImage) String() string { return i.Repository + "@" + i.Digest }

// name is the chart's: the last path element of its repository.
func (e external) name() string { return path.Base(e.Repository) }

// faults are the rules R1 to R3 of the register's form that the entry breaks,
// and R4, its Blueprint. n is its place, counted from 1.
func (e external) faults(n int) (out []string) {
	say := func(format string, a ...any) {
		out = append(out, fmt.Sprintf("%s: entry %d ", externalRegister, n)+fmt.Sprintf(format, a...))
	}
	for _, i := range append([]externalImage{e.externalImage}, e.Images...) {
		if !externalRepo.MatchString(i.Repository) {
			say("names the repository %q, want %s<path> without a tag or a digest", i.Repository, externalOwner)
		}
		if !digestRe.MatchString(i.Digest) {
			say("has no digest of the form sha256: and 64 hex digits for %s", i.Repository)
		}
	}
	if !externalVersion.MatchString(e.Version) {
		say("has the version %q, want three numbers", e.Version)
	}
	var bp struct {
		Metadata struct{ Name string }
		Spec     struct {
			Manifests struct{ Chart string }
		}
	}
	if err := yaml.Unmarshal(e.Blueprint, &bp); err != nil {
		say("holds no Blueprint: %v", err)
		return out
	}
	if !externalRepo.MatchString(e.Repository) {
		return out // no chart to compare the Blueprint with
	}
	for i, name := range []string{bp.Metadata.Name, bp.Spec.Manifests.Chart} {
		if name != e.name() && (i == 0 || name != "") {
			say("holds the Blueprint %q, and its chart is %s", name, e.name())
			break
		}
	}
	return out
}

// externals are the entries of the register of tree, none without the file.
// Every fault of every entry is in the error.
func externals(tree string) ([]external, error) {
	raw, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(externalRegister))) // #nosec G304 -- a file of the extracted source tree
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	first := slices.IndexFunc(strings.Split(string(raw), "\n"), func(l string) bool {
		l = strings.TrimSpace(l)
		return l != "" && !strings.HasPrefix(l, "#")
	})
	var doc struct {
		Schema  string     `json:"schema"`
		Entries []external `json:"entries"`
	}
	if first < 0 || strings.Split(string(raw), "\n")[first] != "schema: "+externalSchema {
		return nil, fmt.Errorf("%s: needs schema: %s as its first line that is no comment", externalRegister, externalSchema)
	}
	if err := yaml.UnmarshalStrict(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", externalRegister, err)
	}
	if doc.Entries == nil {
		return nil, fmt.Errorf("%s: needs the list entries", externalRegister)
	}
	var wrong []string
	seen := map[string]bool{}
	for i, e := range doc.Entries {
		wrong = append(wrong, e.faults(i+1)...)
		if e.Repository != "" && seen[e.name()] {
			wrong = append(wrong, declaredTwice(i+1, e.name()))
		}
		seen[e.name()] = true
	}
	if len(wrong) > 0 {
		return nil, errors.New(strings.Join(wrong, "\n"))
	}
	if err := outsideForm(string(raw), doc.Entries); err != nil {
		return nil, err
	}
	return doc.Entries, nil
}

// outsideForm refuses a register whose lines are not those of entries, which a
// YAML reader found in text. The cut has no YAML reader: it reads the lines and
// skips what stands below blueprint:. So the lines it reads must be the entries
// written in the fixed form, each line and no other. A quoted text over several
// lines inside a Blueprint could otherwise hold an entry that the cut alone
// sees, copies and signs. Every cut runs this build on its commit before it
// publishes or signs.
func outsideForm(text string, entries []external) error {
	want := []string{"schema: " + externalSchema, "entries:"}
	if len(entries) == 0 {
		want[1] += " []"
	}
	for _, e := range entries {
		want = append(want, "  - repository: "+e.Repository, "    version: "+e.Version, "    digest: "+e.Digest)
		switch {
		case len(e.Images) > 0:
			want = append(want, "    images:")
		case e.Images != nil:
			want = append(want, "    images: []")
		}
		for _, i := range e.Images {
			want = append(want, "      - repository: "+i.Repository, "        digest: "+i.Digest)
		}
		want = append(want, "    blueprint:")
	}
	below := false // the line before is blueprint: or stands below it
	for i, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") || (below && strings.HasPrefix(l, "      ")) {
			continue
		}
		if len(want) == 0 || l != want[0] {
			return fmt.Errorf("%s:%d is not a line of the register's form: %s", externalRegister, i+1, l)
		}
		below, want = l == "    blueprint:", want[1:]
	}
	if len(want) > 0 {
		return fmt.Errorf("%s: an entry is not written in the register's form, no line of its own is: %s", externalRegister, want[0])
	}
	return nil
}

// declaredTwice is the rule R8: a chart stands in one entry and in no folder of
// this repository.
func declaredTwice(n int, name string) string {
	return fmt.Sprintf("%s: entry %d: the chart %s is declared twice", externalRegister, n, name)
}

// withExternals returns bps, the charts of the Blueprint files, with the chart
// of each entry. declared are the names those files declare.
func withExternals(tree, host, chartsPath string, bps []found, declared map[string]bool) ([]found, error) {
	list, err := externals(tree)
	if err != nil {
		return nil, err
	}
	var wrong []string
	for i, e := range list {
		if declared[e.name()] {
			wrong = append(wrong, declaredTwice(i+1, e.name()))
		}
		bps = append(bps, found{value: e.published(host, chartsPath), where: externalRegister})
	}
	if len(wrong) > 0 {
		return nil, errors.New(strings.Join(wrong, "\n"))
	}
	return bps, nil
}

// published is the reference the cut copies the chart to.
func (e external) published(host, chartsPath string) string {
	return host + "/" + chartsPath + "/" + e.name() + ":" + e.Version
}

// blueprintOf reads the Blueprint behind a chart of blueprintCharts: its file,
// or the one its entry holds.
func blueprintOf(tree string, f found) ([]byte, error) {
	if f.where != externalRegister {
		return os.ReadFile(filepath.Join(tree, filepath.FromSlash(f.where))) // #nosec G304 -- a file of the extracted source tree
	}
	list, err := externals(tree)
	if err != nil {
		return nil, err
	}
	for _, e := range list {
		if strings.HasSuffix(f.value, "/"+e.name()+":"+e.Version) {
			return e.Blueprint, nil
		}
	}
	return nil, fmt.Errorf("%s holds no entry for %s", externalRegister, f.value)
}

// externalsByRef are the entries by the reference their chart is published at.
// A chart the running cut publishes from a folder of the tree is no entry's.
func externalsByRef(in input, v map[string]string) (map[string]external, error) {
	list, err := externals(in.tree)
	if err != nil {
		return nil, err
	}
	out := map[string]external{}
	for i, e := range list {
		for key := range in.publishes {
			if strings.HasPrefix(key, e.name()+" ") {
				return nil, errors.New(declaredTwice(i+1, e.name()))
			}
		}
		out[e.published(v["REGISTRY_HOST"], v["REGISTRY_PATH_CHARTS"])] = e
	}
	return out, nil
}

// take resolves the chart of the entry for the job j and returns its artifact,
// and sets how the chart is fetched. Before the publish the chart is read at
// its source, by its digest. After it, it is read as every other published
// chart, by its version, and another digest there is refused.
func (e external) take(ctx context.Context, d *deps, m mapper, j *chartJob, judge bool, chartsPath string) (release.Artifact, error) {
	var err error
	if judge {
		j.r, err = parseRef(e.String())
	} else {
		j.r, err = m.origin(j.r)
	}
	var digest string
	if err == nil {
		digest, err = d.resolve(ctx, j.r)
	}
	switch {
	case err != nil && judge:
		return release.Artifact{}, e.unread(j.r, err)
	case err != nil:
		return release.Artifact{}, fmt.Errorf("%s: the chart %w", j.where, err)
	case digest != e.Digest && judge:
		return release.Artifact{}, e.unread(j.r, fmt.Errorf("the registry answered the digest %s", digest))
	case digest != e.Digest:
		return release.Artifact{}, fmt.Errorf("the chart %s %s of %s is published with the digest %s, and the register holds %s", e.name(), e.Version, externalRegister, digest, e.Digest)
	}
	fetch := d.fetch
	d.fetch = func(ctx context.Context, r ref, dst string) (string, error) {
		dir, err := fetch(ctx, r, dst)
		if err != nil {
			if judge {
				err = e.unread(r, err)
			}
			return "", err
		}
		return dir, e.isChart(dir)
	}
	return release.Artifact{Path: chartsPath + "/" + e.name(), Digest: e.Digest, Kind: release.KindChart, Tags: []string{e.Version}}, nil
}

// unread is the refusal of a chart that its source does not give.
func (e external) unread(r ref, err error) error {
	return fmt.Errorf("the chart %s of %s cannot be read at its source: %s", e, externalRegister, strings.TrimPrefix(err.Error(), r.String()+": "))
}

// isChart refuses a pulled chart of another name or version than the entry's.
func (e external) isChart(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- the chart just fetched
	if err != nil {
		return err
	}
	var chart struct{ Name, Version string }
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		return fmt.Errorf("the Chart.yaml of %s: %w", e, err)
	}
	if chart.Name != e.name() || chart.Version != e.Version {
		return fmt.Errorf("the chart %s is %s %s, and %s holds %s %s", e, chart.Name, chart.Version, externalRegister, e.name(), e.Version)
	}
	return nil
}

// judgeImages compares the images of ours that the chart names with those of
// the entry: the same repositories, each with the entry's digest. An image
// named by a tag has the digest the tag resolves to; one that cannot be
// resolved is refused by the build itself.
func (e external) judgeImages(ctx context.Context, d deps, m mapper, images []found) (out []string) {
	named := map[string][]string{} // repository: the digests the chart names it with
	for _, f := range images {
		r, err := parseRef(f.value)
		if err == nil {
			r, err = m.origin(r)
		}
		repository := r.Host + "/" + r.Repo
		if err != nil || !strings.HasPrefix(repository, externalOwner) {
			continue
		}
		digest := r.Digest
		if digest == "" {
			digest, _ = d.resolve(ctx, r)
		}
		if !slices.Contains(named[repository], digest) {
			named[repository] = append(named[repository], digest)
		}
	}
	listed := map[string]bool{}
	for _, i := range e.Images {
		listed[i.Repository] = true
		if len(named[i.Repository]) == 0 {
			out = append(out, fmt.Sprintf("the image %s of %s is not named by the chart %s", i.Repository, externalRegister, e.name()))
		}
		for _, digest := range named[i.Repository] {
			if digest != "" && digest != i.Digest {
				out = append(out, fmt.Sprintf("the image %s of the chart %s has the digest %s, and %s holds %s", i.Repository, e.name(), digest, externalRegister, i.Digest))
			}
		}
	}
	for repository := range named {
		if !listed[repository] {
			out = append(out, fmt.Sprintf("the chart %s names the image %s, which its entry in %s does not list", e.name(), repository, externalRegister))
		}
	}
	return out
}
