// Package release is the bill of materials of a Catalyst release: the file
// release.yaml of contract 4.4 of the Sovereign lifecycle design (SOV-225).
// The builder, sovereign-ops release-build, writes it with Marshal; every
// reader parses it with Parse.
//
// Parse is strict on what a reader needs and lenient on the rest: a field it
// does not know is ignored, a required field that is missing or null is an
// error that names the field, and a value outside its pattern or list is an
// error.
//
// Marshal writes the JSON form of YAML (JSON is YAML), two-space indented,
// with the artifacts sorted by path, then digest. So one release has one byte
// form, and a reader without a YAML library (the acceptance suite) reads it
// with encoding/json.
package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// SchemaVersion is the constant value of the field schemaVersion.
const SchemaVersion = "release.catalyst.openova.io/v1"

// The kinds of an artifact.
const (
	KindChart        = "chart"
	KindImage        = "image"
	KindXpkg         = "xpkg"
	KindTofuProvider = "tofu-provider"
	KindProviderPack = "provider-pack"
	KindNodeArtifact = "node-artifact"
)

var (
	kinds    = []string{KindChart, KindImage, KindXpkg, KindTofuProvider, KindProviderPack, KindNodeArtifact}
	channels = []string{"stable", "candidate", "edge"}
)

// Release is one release.yaml.
type Release struct {
	SchemaVersion string     `json:"schemaVersion"`
	Version       string     `json:"version"`
	Channel       string     `json:"channel"`
	UpgradeFrom   []string   `json:"upgradeFrom"`
	Kubernetes    Kubernetes `json:"kubernetes"`
	Kit           Kit        `json:"kit"`
	Artifacts     []Artifact `json:"artifacts"`
}

// Kubernetes is the lowest and the highest k3s version the release runs on.
type Kubernetes struct {
	Minimum string `json:"minimum"`
	Maximum string `json:"maximum"`
}

// Kit is the Flux OCI artifact of the release's kit.
type Kit struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

// Artifact is one entry of the closure. Path is the repository path relative
// to the registry host, the same on every registry in the chain.
//
// Source is the host of the registry the artifact is published on, set only
// where Path does not say it: the host has no project of its own in
// REGISTRY_PROXY_PROJECTS_JSON, so Path is the bare repository. There it is
// <Source>/<Path>. A release built before the field existed has none.
//
// Fetch says how an installation gets the artifact. Empty: through the chain,
// the parent registry included. FetchOrigin: from Source alone, never through
// the parent, which does not carry it; Source is then always set, and the
// repository there is Path below its project. SizeMiB is the compressed size of
// such an image for one architecture. A reader that does not know the two
// fields takes the artifact as every other.
//
// Capabilities are the kit switches that start an image, by the name of their
// variable: with every one of them off, nothing of the Sovereign starts it.
// Empty: the image belongs to the base, or the builder could not decide, and it
// is always needed (Needed). A reader that does not know the field copies the
// image. Such an image is fetched later by the kit's slot capability-images,
// before the slot that starts it.
type Artifact struct {
	Path    string   `json:"path"`
	Digest  string   `json:"digest"`
	Kind    string   `json:"kind"`
	Tags    []string `json:"tags,omitempty"`
	Source  string   `json:"source,omitempty"`
	Fetch   string   `json:"fetch,omitempty"`
	SizeMiB int      `json:"sizeMiB,omitempty"`

	Capabilities []string `json:"capabilities,omitempty"`
}

// Needed reports whether a Sovereign whose switches are state must hold a. It
// is false only when a belongs to capabilities and state says of every one of
// them that it is off: a switch state does not name counts as on.
func (a Artifact) Needed(state map[string]bool) bool {
	for _, c := range a.Capabilities {
		if on, known := state[c]; on || !known {
			return true
		}
	}
	return len(a.Capabilities) == 0
}

// ParseCapabilities reads the switches of a Sovereign, <NAME>=<value> joined by
// commas. A switch is off with the value false alone; any other value counts as
// on, so what cannot be read never leaves an image out. The empty text names none.
func ParseCapabilities(s string) (map[string]bool, error) {
	state := map[string]bool{}
	if s == "" {
		return state, nil
	}
	for _, e := range strings.Split(s, ",") {
		name, value, ok := strings.Cut(e, "=")
		if !ok || !variableRe.MatchString(name) {
			return nil, fmt.Errorf("%q is not <NAME>=<value>", e)
		}
		if _, twice := state[name]; twice {
			return nil, fmt.Errorf("%s is named twice", name)
		}
		state[name] = value != "false"
	}
	return state, nil
}

// FetchOrigin is the one value of Artifact.Fetch.
const FetchOrigin = "origin"

var (
	semver    = `(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?`
	versionRe = regexp.MustCompile(`^` + semver + `$`)
	k8sRe     = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	rangeRe   = regexp.MustCompile(`^(>=|<=|>|<|=)?` + semver + `( (>=|<=|>|<|=)?` + semver + `)*$`)
	digestRe  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	pathRe    = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	// variableRe is the name of a variable of the kit.
	variableRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	hostRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
)

// Parse reads release.yaml.
func Parse(b []byte) (*Release, error) {
	j, err := yaml.YAMLToJSON(b)
	var doc map[string]interface{}
	if err == nil {
		err = json.Unmarshal(j, &doc)
	}
	if err != nil {
		return nil, fmt.Errorf("release.yaml: %w", err)
	}
	var missing []string
	need := func(m interface{}, prefix string, keys ...string) {
		obj, _ := m.(map[string]interface{})
		for _, k := range keys {
			if obj[k] == nil {
				missing = append(missing, prefix+k)
			}
		}
	}
	need(doc, "", "schemaVersion", "version", "channel", "upgradeFrom", "kubernetes", "kit", "artifacts")
	if len(missing) == 0 {
		need(doc["kubernetes"], "kubernetes.", "minimum", "maximum")
		need(doc["kit"], "kit.", "path", "digest")
		list, _ := doc["artifacts"].([]interface{})
		for i, a := range list {
			need(a, fmt.Sprintf("artifacts[%d].", i), "path", "digest", "kind")
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("release.yaml: the required field %s is missing", strings.Join(missing, ", "))
	}
	var r Release
	if err := json.Unmarshal(j, &r); err != nil {
		return nil, fmt.Errorf("release.yaml: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// Validate returns the first value of r that is outside its pattern or list.
func (r *Release) Validate() error {
	bad := func(field, value, want string) error {
		return fmt.Errorf("release.yaml: %s is %q, want %s", field, value, want)
	}
	switch {
	case r.SchemaVersion != SchemaVersion:
		return bad("schemaVersion", r.SchemaVersion, SchemaVersion)
	case !versionRe.MatchString(r.Version):
		return bad("version", r.Version, "a semantic version")
	case !contains(channels, r.Channel):
		return bad("channel", r.Channel, strings.Join(channels, " | "))
	case !k8sRe.MatchString(r.Kubernetes.Minimum):
		return bad("kubernetes.minimum", r.Kubernetes.Minimum, "v<major>.<minor>.<patch>")
	case !k8sRe.MatchString(r.Kubernetes.Maximum):
		return bad("kubernetes.maximum", r.Kubernetes.Maximum, "v<major>.<minor>.<patch>")
	case !pathRe.MatchString(r.Kit.Path):
		return bad("kit.path", r.Kit.Path, "a repository path")
	case !digestRe.MatchString(r.Kit.Digest):
		return bad("kit.digest", r.Kit.Digest, "sha256:<64 hex>")
	case len(r.Artifacts) == 0:
		return fmt.Errorf("release.yaml: artifacts is empty")
	}
	for i, s := range r.UpgradeFrom {
		if !rangeRe.MatchString(s) {
			return bad(fmt.Sprintf("upgradeFrom[%d]", i), s, "semantic-version comparators joined by one space")
		}
	}
	seen := map[string]bool{}
	for i, a := range r.Artifacts {
		f := fmt.Sprintf("artifacts[%d]", i)
		switch {
		case !pathRe.MatchString(a.Path):
			return bad(f+".path", a.Path, "a repository path")
		case !digestRe.MatchString(a.Digest):
			return bad(f+".digest", a.Digest, "sha256:<64 hex>")
		case !contains(kinds, a.Kind):
			return bad(f+".kind", a.Kind, strings.Join(kinds, " | "))
		case a.Source != "" && !hostRe.MatchString(a.Source):
			return bad(f+".source", a.Source, "a registry host")
		case a.Fetch != "" && a.Fetch != FetchOrigin:
			return bad(f+".fetch", a.Fetch, "absent or "+FetchOrigin)
		case a.Fetch == FetchOrigin && (a.Kind != KindImage || a.Source == "" || a.SizeMiB <= 0):
			return bad(f+".fetch", a.Fetch, "that of an image with a source and a sizeMiB")
		case seen[a.Path+"@"+a.Digest]:
			return fmt.Errorf("release.yaml: %s@%s is listed twice", a.Path, a.Digest)
		}
		seen[a.Path+"@"+a.Digest] = true
		for j, t := range a.Tags {
			if !tagRe.MatchString(t) {
				return bad(fmt.Sprintf("%s.tags[%d]", f, j), t, "an OCI tag")
			}
		}
		for j, c := range a.Capabilities {
			if a.Kind != KindImage || !variableRe.MatchString(c) {
				return bad(fmt.Sprintf("%s.capabilities[%d]", f, j), c, "the name of a variable, on an image")
			}
		}
	}
	return nil
}

// Marshal validates r and writes its one byte form.
func Marshal(r Release) ([]byte, error) {
	r.Artifacts = append([]Artifact(nil), r.Artifacts...)
	for i := range r.Artifacts {
		r.Artifacts[i].Tags = sortedSet(r.Artifacts[i].Tags)
		r.Artifacts[i].Capabilities = sortedSet(r.Artifacts[i].Capabilities)
	}
	sort.Slice(r.Artifacts, func(i, j int) bool {
		a, b := r.Artifacts[i], r.Artifacts[j]
		return a.Path < b.Path || (a.Path == b.Path && a.Digest < b.Digest)
	})
	if r.UpgradeFrom == nil {
		r.UpgradeFrom = []string{}
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func sortedSet(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	m := map[string]bool{}
	for _, s := range in {
		m[s] = true
	}
	out := make([]string, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
