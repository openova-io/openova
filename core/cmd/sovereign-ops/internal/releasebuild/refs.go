package releasebuild

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"sigs.k8s.io/yaml"
)

// ref is one reference to an artifact in a registry.
type ref struct{ Host, Repo, Tag, Digest string }

func (r ref) String() string {
	s := r.Host + "/" + r.Repo
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

var (
	repoRe   = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// parseRef reads a reference the way containerd names it: a first part with
// no dot and no colon that is not localhost is a repository of docker.io, a
// one-part repository of docker.io is under library/, and a reference with
// neither tag nor digest means the tag latest.
func parseRef(s string) (ref, error) {
	var r ref
	rest := s
	if i := strings.Index(rest, "@"); i >= 0 {
		rest, r.Digest = rest[:i], rest[i+1:]
	}
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		rest, r.Tag = rest[:i], rest[i+1:]
	}
	if first, more, ok := strings.Cut(rest, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host, r.Repo = first, more
	} else {
		r.Host, r.Repo = "docker.io", rest
	}
	if r.Host == "docker.io" && !strings.Contains(r.Repo, "/") {
		r.Repo = "library/" + r.Repo
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	if !repoRe.MatchString(r.Repo) || (r.Tag != "" && !tagRe.MatchString(r.Tag)) || (r.Digest != "" && !digestRe.MatchString(r.Digest)) {
		return ref{}, fmt.Errorf("%q is not a reference to a registry artifact", s)
	}
	return r, nil
}

// hostedRewrites are the node rewrites of the platform's own hosted project:
// a first-party image of ghcr.io stays at its path, every other image of
// ghcr.io goes to the proxy project. They are the rules that the provider
// module renders in infra/providers/huawei/main.tf, locals
// node_registry_hosted_rewrites (contract 4.2: the hosted-project rewrites
// stay as the modules render them); TestHostedRewritesAreTheModuleRules
// keeps the two equal.
var hostedRewrites = map[string]map[string]string{"ghcr.io": {
	`^openova-io/openova/(.*)`: `openova-io/openova/$1`,
	`^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)`: `proxy-ghcr/$0`,
}}

// mapper maps a reference to its path in the release, the path a node asks
// the local registry for. A host that is a key of REGISTRY_PROXY_PROJECTS_JSON
// with project P takes the first of its hosted rewrites that matches, else
// P/<repository> (the repository alone when P is empty). Any other host is
// asked for the repository as it is (the wildcard entry has no rewrite).
type mapper map[string]string

func newMapper(proxyJSON string) (mapper, error) {
	m := mapper{}
	if err := yaml.Unmarshal([]byte(proxyJSON), &m); err != nil || len(m) == 0 {
		return m, fmt.Errorf("REGISTRY_PROXY_PROJECTS_JSON %q is not a non-empty JSON object of strings", proxyJSON)
	}
	return m, nil
}

func (m mapper) path(r ref) (string, error) {
	p, proxied := m[r.Host]
	rules := hostedRewrites[r.Host]
	switch {
	case !proxied:
		return r.Repo, nil
	case rules != nil:
		patterns := make([]string, 0, len(rules))
		for pat := range rules {
			patterns = append(patterns, pat)
		}
		sort.Strings(patterns)
		for _, pat := range patterns {
			if re := regexp.MustCompile(pat); re.MatchString(r.Repo) {
				return re.ReplaceAllString(r.Repo, rules[pat]), nil
			}
		}
		return "", fmt.Errorf("no hosted rewrite of %s matches %s", r.Host, r.Repo)
	case p == "":
		return r.Repo, nil
	}
	return p + "/" + r.Repo, nil
}

// origin is r at the registry it is published on. A chart may name an image at
// a pull-through project of the parent registry; that one is never asked.
func (m mapper) origin(r ref) (ref, error) {
	var err error
	r.Host, r.Repo, err = imageorigin.Origin(fluxsource.ParentRegistry, m, r.Host, r.Repo)
	return r, err
}

// source is the host release.yaml records for r, a reference at its origin
// (release.Artifact.Source): the host that path drops, of a registry without a
// project, else none.
func (m mapper) source(r ref) string {
	if _, proxied := m[r.Host]; proxied {
		return ""
	}
	return r.Host
}

// planImages writes into a Plan of the system-upgrade-controller the images
// the controller runs: spec.upgrade.image and spec.prepare.image without tag
// and digest get spec.version as the tag, "+" written as "-". Such an image in
// a Plan without spec.version (its version comes from a channel at run time)
// is an error: no release can hold it.
func planImages(o map[string]interface{}) error {
	api, _ := o["apiVersion"].(string)
	if o["kind"] != "Plan" || !strings.HasPrefix(api, "upgrade.cattle.io/") {
		return nil
	}
	spec, _ := o["spec"].(map[string]interface{})
	version, _ := spec["version"].(string)
	for _, step := range []string{"prepare", "upgrade"} {
		c, _ := spec[step].(map[string]interface{})
		image, _ := c["image"].(string)
		if image == "" || strings.Contains(image, "@") || strings.LastIndex(image, ":") > strings.LastIndex(image, "/") {
			continue
		}
		if version == "" {
			meta, _ := o["metadata"].(map[string]interface{})
			return fmt.Errorf("the Plan %v: spec.%s.image %s has no tag and the Plan no spec.version", meta["name"], step, image)
		}
		c["image"] = image + ":" + strings.ReplaceAll(version, "+", "-")
	}
	return nil
}

// flagRe is the flag of an argument that carries its value: "--name=".
// bareFlagRe is a flag whose value is the next argument.
var (
	flagRe     = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9._-]*=`)
	bareFlagRe = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// namesImage says whether a flag, an environment variable or a key of a
// ConfigMap is named as one that holds an image: its last word is image or
// imageRef, in any case and with any separator.
func namesImage(name string) bool {
	n := strings.ToLower(strings.NewReplacer("-", "", "_", "", ".", "", "=", "").Replace(name))
	return strings.HasSuffix(n, "image") || strings.HasSuffix(n, "imageref")
}

// versioned says whether the reference s carries a tag or a digest.
func versioned(s string) bool {
	return strings.Contains(s, "@") || strings.LastIndex(s, ":") > strings.LastIndex(s, "/")
}

// handedImage returns the image that a chart hands to a program as value under
// name, "" when it hands none. Under the name of an image every value is one,
// and a value that is no reference with a tag or a digest is an error: the
// release cannot hold what it cannot name. An empty value and one that the
// kubelet fills from another variable ("$(NAME)") name no image. Under any
// other name a value is an image when it is a whole reference that begins with
// its registry and has a tag or a digest; without them it is a prefix or a
// repository, not an image a node can pull.
func handedImage(name, value string) (string, error) {
	if value == "" || strings.Contains(value, "$(") {
		return "", nil
	}
	_, err := parseRef(value)
	usable := err == nil && versioned(value)
	if namesImage(name) {
		if !usable {
			return "", fmt.Errorf("%s names the image %q, which is no reference with a tag or a digest: the release cannot hold it", strings.TrimSuffix(name, "="), value)
		}
		return value, nil
	}
	host, _, ok := strings.Cut(value, "/")
	if usable && ok && strings.Contains(host, ".") {
		return value, nil
	}
	return "", nil
}

// handedImages returns the images among the items of command and args and the
// values of env of the object o, and those a ConfigMap holds (configImages). A
// controller gets there the image of the Jobs and Pods it starts, and no
// rendered object has it as its image.
func handedImages(o map[string]interface{}) ([]string, error) {
	out, err := configImages(o)
	if err != nil {
		return nil, err
	}
	add := func(name, value string) error {
		im, err := handedImage(name, value)
		if im != "" {
			out = append(out, im)
		}
		return err
	}
	for _, key := range []string{"command", "args"} {
		items, _ := o[key].([]interface{})
		before := "" // the flag whose value this item is
		for _, e := range items {
			s, _ := e.(string)
			name := flagRe.FindString(s)
			if name == "" && !strings.HasPrefix(s, "-") {
				name = before
			}
			before = ""
			if bareFlagRe.MatchString(s) {
				before = s
				continue
			}
			if err := add(name, strings.TrimPrefix(s, flagRe.FindString(s))); err != nil {
				return nil, err
			}
		}
	}
	env, _ := o["env"].([]interface{})
	for _, e := range env {
		if v, ok := e.(map[string]interface{}); ok {
			name, _ := v["name"].(string)
			value, _ := v["value"].(string)
			if err := add(name, value); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// configImages returns the images a ConfigMap holds for a controller that
// reads them there: the value of each key named as an image (namesImage), and
// each pair of keys <name>.repository and <name>.tag, joined. Any other value
// is left alone: a ConfigMap also holds references to artifacts that are no
// images, such as the rules of a scanner.
func configImages(o map[string]interface{}) ([]string, error) {
	data, _ := o["data"].(map[string]interface{})
	if o["kind"] != "ConfigMap" {
		return nil, nil
	}
	var out []string
	for key, v := range data {
		value, _ := v.(string)
		if name, ok := strings.CutSuffix(key, ".repository"); ok {
			tag, _ := data[name+".tag"].(string)
			if value == "" || tag == "" {
				continue
			}
			key, value = name+".image", value+":"+tag
		}
		if !namesImage(key) {
			continue
		}
		im, err := handedImage(key, value)
		if err != nil {
			return nil, err
		}
		if im != "" {
			out = append(out, im)
		}
	}
	return out, nil
}

// imagesIn returns every string value of a key "image" or "imageName" in the
// YAML documents of text, the images of a Plan as planImages completes them,
// and the images a container is handed or a ConfigMap holds (handedImages). A
// document that is not YAML is an error.
func imagesIn(text []byte) ([]string, error) {
	var out []string
	var walk func(v interface{}) error
	walk = func(v interface{}) error {
		switch t := v.(type) {
		case map[string]interface{}:
			if err := planImages(t); err != nil {
				return err
			}
			handed, err := handedImages(t)
			if err != nil {
				return err
			}
			out = append(out, handed...)
			for k, e := range t {
				if s, ok := e.(string); ok && (k == "image" || k == "imageName") {
					out = append(out, s)
				} else if err := walk(e); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, e := range t {
				if err := walk(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i, doc := range splitDocs(text) {
		var v interface{}
		if err := yaml.Unmarshal(doc, &v); err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
		if err := walk(v); err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
	}
	return out, nil
}

// annotatedImages reads the Chart.yaml annotation artifacthub.io/images: a
// YAML list of objects whose field image is a reference.
func annotatedImages(chartYAML []byte) ([]string, error) {
	var c struct{ Annotations map[string]string }
	var list []struct{ Image string }
	err := yaml.Unmarshal(chartYAML, &c)
	if err == nil {
		err = yaml.Unmarshal([]byte(c.Annotations["artifacthub.io/images"]), &list)
	}
	var out []string
	for i, e := range list {
		if e.Image == "" && err == nil {
			err = fmt.Errorf("entry %d names no image", i+1)
		}
		out = append(out, e.Image)
	}
	if err != nil {
		return nil, fmt.Errorf("the Chart.yaml annotation artifacthub.io/images: %w", err)
	}
	return out, nil
}

// leftOut are the images a chart's values name that no release lists, by their
// path without a registry, each with its reason. An entry is refused by
// TestTheReleaseListsEveryImageAnInstallationCanPull once no values name it.
var leftOut = map[string]string{
	"vllm/vllm-openai": "more than five gigabytes compressed, and an image of the list is copied into the registry of every " +
		"installation: whether each one carries it is a decision of its own",
	"openova-io/catalyst-migrator": "no build has published it, and the switch of its Job stays off until one has",
}

// isLeftOut says whether leftOut names the image r.
func isLeftOut(r ref) bool {
	for name := range leftOut {
		if r.Repo == name || strings.HasSuffix(r.Repo, "/"+name) {
			return true
		}
	}
	return false
}

// readValues reads the values file of a chart; a chart without one has none.
func readValues(file string) (map[string]interface{}, error) {
	raw, err := os.ReadFile(file) // #nosec G304 -- the values of the chart just fetched
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var values map[string]interface{}
	return values, yaml.Unmarshal(raw, &values)
}

// valuesImages returns the images the values of a chart name: each map
// with a repository and a tag or a digest, joined, with its registry in front
// when it has one, and each text that is a whole reference (handedImage). They
// are the images the chart can start, whatever its switches say today.
func valuesImages(values map[string]interface{}) []string {
	var out []string
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch t := v.(type) {
		case map[string]interface{}:
			if im := pairedImage(t); im != "" {
				out = append(out, im)
			}
			for _, e := range t {
				walk(e)
			}
		case []interface{}:
			for _, e := range t {
				walk(e)
			}
		case string:
			if im, _ := handedImage("", t); im != "" { // no name, so no error
				out = append(out, im)
			}
		}
	}
	walk(values)
	return out
}

// pairedImage joins the registry, repository, tag and digest of one map of a
// values file; "" when it names no repository or no version of it.
func pairedImage(m map[string]interface{}) string {
	image, _ := m["repository"].(string)
	registry, _ := m["registry"].(string)
	tag, _ := m["tag"].(string)
	digest, _ := m["digest"].(string)
	if image == "" || (tag == "" && digest == "") {
		return ""
	}
	if registry != "" {
		image = registry + "/" + image
	}
	if tag != "" {
		image += ":" + tag
	}
	if digest != "" && !strings.Contains(image, "@") {
		image += "@" + digest
	}
	return image
}

// ownImages are the images of valuesImages that name their registry, without
// those of leftOut. A name without one gets its registry from another value of
// the chart, which only a rendering joins: it is no reference by itself.
func ownImages(values map[string]interface{}) ([]string, error) {
	var out []string
	for _, im := range valuesImages(values) {
		host, _, _ := strings.Cut(im, "/")
		r, err := parseRef(im)
		if err != nil {
			return nil, err
		}
		if strings.Contains(host, ".") && r.Host == host && !isLeftOut(r) {
			out = append(out, im)
		}
	}
	return out, nil
}

// splitDocs splits a YAML stream at its document separators and drops the
// documents that hold only comments or nothing.
func splitDocs(text []byte) [][]byte {
	var out [][]byte
	for _, d := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(text), -1) {
		keep := false
		for _, l := range strings.Split(d, "\n") {
			if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
				keep = true
				break
			}
		}
		if keep {
			out = append(out, []byte(d))
		}
	}
	return out
}
