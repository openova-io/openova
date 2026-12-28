package releasebuild

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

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

// source is the host release.yaml records for r (release.Artifact.Source): the
// host that path drops, of a registry without a project, else none.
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

// firstParty is where the platform's own images are published.
const firstParty = "ghcr.io/openova-io/openova/"

// flagRe is the flag of an argument that carries its value: "--name=".
var flagRe = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9._-]*=`)

// handedImage returns the first-party image that s, an argument or the value
// of an environment variable, hands to a program: s itself or what follows its
// flag, when that is a reference with a tag or a digest. A name with neither is
// a prefix or a repository, not an image a node can pull.
func handedImage(s string) (string, bool) {
	s = s[len(flagRe.FindString(s)):]
	if !strings.HasPrefix(s, firstParty) || !strings.ContainsAny(strings.TrimPrefix(s, firstParty), ":@") {
		return "", false
	}
	_, err := parseRef(s)
	return s, err == nil
}

// handedImages returns the first-party images among the items of command and
// args and the values of env of the object o. A controller gets there the image
// of the Jobs and Pods it starts, and no rendered object has it as its image.
func handedImages(o map[string]interface{}) []string {
	var out []string
	add := func(v interface{}) {
		if s, ok := v.(string); ok {
			if im, ok := handedImage(s); ok {
				out = append(out, im)
			}
		}
	}
	for _, key := range []string{"command", "args"} {
		items, _ := o[key].([]interface{})
		for _, e := range items {
			add(e)
		}
	}
	env, _ := o["env"].([]interface{})
	for _, e := range env {
		if v, ok := e.(map[string]interface{}); ok {
			add(v["value"])
		}
	}
	return out
}

// imagesIn returns every string value of a key "image" or "imageName" in the
// YAML documents of text, the images of a Plan as planImages completes them,
// and the first-party images a container is handed (handedImages). A document
// that is not YAML is an error.
func imagesIn(text []byte) ([]string, error) {
	var out []string
	var walk func(v interface{}) error
	walk = func(v interface{}) error {
		switch t := v.(type) {
		case map[string]interface{}:
			if err := planImages(t); err != nil {
				return err
			}
			out = append(out, handedImages(t)...)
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
