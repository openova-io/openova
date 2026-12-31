package releasebuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
)

// raise is what a pull request makes of one chart. The image of a raised
// version is built from main after the merge, so its registry cannot hold it
// before; release-chart --base takes such an image, and only such an image,
// without its digest. release-build has none: at a cut every image stands
// at its registry.
type raise struct {
	tree, chart   string // the checkout, and the chart's path in it
	base          string
	before, after chartVersions
	builds        map[string][]imageBuild // by the image's name without tag, or <name>@<digest>
	later         []string                // what resolve took, one line each
}

// imageBuild is a workflow that publishes an image's versions, and the file it
// builds the image from.
type imageBuild struct{ workflow, file string }

// chartVersions is what one commit of a chart can give an image as its tag:
// the appVersion and the strings of values.yaml.
type chartVersions struct {
	app    string
	values map[string]bool
}

func (v chartVersions) hold(tag string) bool { return v.app == tag || v.values[tag] }

// newRaise reads the chart dir of the checkout tree at base and at HEAD, and
// the list of builds: lines "<image>\t<workflow>\t<build file>" as
// `published-pins --images` of tools/guards prints them. An image whose digest
// follows from its build file alone, so that the tree states it before the
// build, is listed as <image>@<digest> (`model-images list`). Both are committed
// states, so a pin that a step wrote into the working tree is no raised one.
func newRaise(ctx context.Context, tree, dir, base, list string) (raise, error) {
	c := raise{tree: tree, builds: map[string][]imageBuild{}}
	raw, err := os.ReadFile(list) // #nosec G304 -- the list the caller names
	if err != nil {
		return c, err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 3 || slices.Contains(f, "") {
			return c, fmt.Errorf("%s: %q is no line of image, workflow and build file", list, l)
		}
		c.builds[f[0]] = append(c.builds[f[0]], imageBuild{f[1], f[2]})
	}
	if c.chart, err = pathIn(tree, dir); err != nil {
		return c, err
	}
	sha, err := run(ctx, "git", "-C", tree, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return c, err
	}
	c.base = strings.TrimSpace(string(sha))
	if c.before, err = c.versionsAt(ctx, c.base); err != nil {
		return c, err
	}
	c.after, err = c.versionsAt(ctx, "HEAD")
	return c, err
}

// pathIn returns the path of dir in the folder tree.
func pathIn(tree, dir string) (string, error) {
	var abs [2]string
	for i, p := range []string{tree, dir} {
		p, err := filepath.Abs(p)
		if err == nil {
			p, err = filepath.EvalSymlinks(p)
		}
		if err != nil {
			return "", err
		}
		abs[i] = p
	}
	rel, err := filepath.Rel(abs[0], abs[1])
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("the chart %s is not in the tree %s", dir, tree)
	}
	return filepath.ToSlash(rel), nil
}

// versionsAt reads the chart at a commit; a chart the commit does not hold has
// no versions.
func (c *raise) versionsAt(ctx context.Context, commit string) (chartVersions, error) {
	v := chartVersions{values: map[string]bool{}}
	var chart struct{ AppVersion string }
	var values any
	for name, into := range map[string]any{"Chart.yaml": &chart, "values.yaml": &values} {
		p := "./" + path.Join(c.chart, name)
		held, err := run(ctx, "git", "-C", c.tree, "ls-tree", "--name-only", commit, "--", p)
		if err != nil {
			return v, err
		}
		if len(held) == 0 {
			continue
		}
		text, err := run(ctx, "git", "-C", c.tree, "show", commit+":"+p)
		if err != nil {
			return v, err
		}
		if err := yaml.Unmarshal(text, into); err != nil {
			return v, fmt.Errorf("%s at %s: %w", p, commit, err)
		}
	}
	v.app = chart.AppVersion
	var walk func(any)
	walk = func(x any) {
		switch x := x.(type) {
		case string:
			v.values[x] = true
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(values)
	return v, nil
}

// resolve asks the registry with ask, and takes an image the registry does not
// hold when it is built after the merge. Every other answer stands.
func (c *raise) resolve(ask func(context.Context, ref) (string, error)) func(context.Context, ref) (string, error) {
	return func(ctx context.Context, r ref) (string, error) {
		digest, err := ask(ctx, r)
		if err == nil || !c.notHeld(ctx, r, err) {
			return digest, err
		}
		b, why := c.built(ctx, r)
		if why != nil {
			return "", fmt.Errorf("%w (and it is not built after the merge: %w)", err, why)
		}
		c.later = append(c.later, fmt.Sprintf("%s: is built after the merge (%s, from %s)", r, b.workflow, b.file))
		return "", nil
	}
}

// notHeld says whether the answer err means that the registry does not hold r:
// a 404, or a 403 for a repository the base names nowhere, because ghcr.io
// refuses the token of a package that was never published with 403. Of a package
// the base names, a 403 is a fault of the login and stands.
func (c *raise) notHeld(ctx context.Context, r ref, err error) bool {
	if errors.Is(err, imageorigin.ErrNotHeld) {
		return true
	}
	if !strings.HasSuffix(err.Error(), "answered 403 Forbidden") {
		return false
	}
	named, gitErr := c.baseNames(ctx, r.Repo)
	return gitErr == nil && !named
}

// baseNames says whether a file of the base, prose aside, holds text as a word.
func (c *raise) baseNames(ctx context.Context, text string) (bool, error) {
	_, err := run(ctx, "git", "-C", c.tree, "grep", "-q", "-w", "-F", "-e", text, c.base, "--", ":!docs", ":!*.md")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// built returns the build that publishes r once the change is merged, or why
// none does.
func (c *raise) built(ctx context.Context, r ref) (imageBuild, error) {
	if r.Digest != "" {
		return c.builtByDigest(ctx, r)
	}
	builds := c.builds[r.Host+"/"+r.Repo]
	switch {
	case len(builds) == 0:
		return imageBuild{}, errors.New("no workflow of this repository builds it and publishes its versions")
	case c.before.hold(r.Tag):
		return imageBuild{}, errors.New("the base has this version already")
	case !c.after.hold(r.Tag):
		return imageBuild{}, errors.New("the change does not raise the chart's appVersion or a value of its values.yaml to this version")
	}
	// Another file of the base may name the image in full.
	if named, err := c.baseNames(ctx, r.String()); err != nil {
		return imageBuild{}, err
	} else if named {
		return imageBuild{}, errors.New("the base names it already")
	}
	var why error
	for _, b := range builds {
		text, err := os.ReadFile(filepath.Join(c.tree, filepath.FromSlash(b.workflow))) // #nosec G304 -- a workflow of the tree
		if err != nil {
			return imageBuild{}, err
		}
		takes := c.after.app == r.Tag && states(text, c.chart+"/Chart.yaml") || c.after.values[r.Tag] && states(text, r.Tag)
		if !takes {
			why = fmt.Errorf("%s does not take this version from the chart", b.workflow)
			continue
		}
		if info, err := os.Stat(filepath.Join(c.tree, filepath.FromSlash(b.file))); err != nil || !info.Mode().IsRegular() {
			why = fmt.Errorf("%s, from which %s builds it, is not in the tree", b.file, b.workflow)
			continue
		}
		return b, nil
	}
	return imageBuild{}, why
}

// builtByDigest is built for an image named by its digest. The list must hold
// that digest, the change must bring it into the build file, and a push that
// changes the build file must start the workflow.
func (c *raise) builtByDigest(ctx context.Context, r ref) (imageBuild, error) {
	builds := c.builds[r.Host+"/"+r.Repo+"@"+r.Digest]
	if len(builds) == 0 {
		return imageBuild{}, errors.New("a digest is known only after its build, and no build file of the tree states this one")
	}
	b := builds[0]
	if named, err := c.baseNames(ctx, r.Digest); err != nil {
		return b, err
	} else if named {
		return b, errors.New("the base names this digest already")
	}
	file, err := run(ctx, "git", "-C", c.tree, "show", "HEAD:./"+b.file)
	if err != nil {
		return b, err
	}
	if !strings.Contains(string(file), r.Digest) {
		return b, fmt.Errorf("the change does not state this digest in %s", b.file)
	}
	text, err := os.ReadFile(filepath.Join(c.tree, filepath.FromSlash(b.workflow))) // #nosec G304 -- a workflow of the tree
	if err != nil {
		return b, err
	}
	// The key "on" is a boolean in YAML 1.1, so it is read as "true".
	var w struct {
		On struct{ Push struct{ Paths []string } } `json:"true"`
	}
	if err := yaml.Unmarshal(text, &w); err != nil {
		return b, fmt.Errorf("%s: %w", b.workflow, err)
	}
	if !slices.Contains(w.On.Push.Paths, path.Dir(b.file)+"/**") {
		return b, fmt.Errorf("a push that changes %s does not start %s", b.file, b.workflow)
	}
	return b, nil
}

// states says whether a line of a workflow holds s as a whole word, before any
// comment. A workflow reads the version it publishes from the appVersion of a
// Chart.yaml it names, or states it itself.
func states(workflow []byte, s string) bool {
	return regexp.MustCompile(`(?m)^(?:[^#\n]*[^#\n\w./-])?` + regexp.QuoteMeta(s) + `(?:[^\w./-]|$)`).Match(workflow)
}
