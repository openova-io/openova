package closure

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// xpkgName is the registry the Crossplane packages are published on. Its
// packages have a path of their own in a release (--xpkg-path), which need not
// be the project of the name.
const xpkgName = "xpkg.upbound.io"

// errNoSource is an artifact no setting and no field of the release says the source of.
var errNoSource = errors.New("no source is known")

// sources says where each artifact of a release is read, by the rule the nodes
// pull by (registries.yaml, contract C5): the artifacts of the registry N, which
// a release lists below the project P of N, are read at the endpoint of N, at
// the same path. The origin itself holds them only when it is a Sovereign's
// registry, which has the whole release at the release's own paths. Nil: every
// artifact is read from --from at its path.
type sources struct {
	projects  map[string]string    // REGISTRY_PROXY_PROJECTS_JSON: registry -> its project, empty for the root
	endpoints map[string]string    // ORIGIN_PROXY_ENDPOINTS_JSON: registry -> <scheme>://<host>
	xpkgPath  string               // REGISTRY_PATH_XPKG
	open      map[string]*registry // <scheme>://<host> -> the registry read there
	ca        string
	logins    map[string]string
	log       io.Writer
}

// sourceRule reads the flags --proxy-projects, --origin-endpoints and
// --xpkg-path; without projects there is no rule.
func (c config) sourceRule(from *registry, logins map[string]string, log io.Writer) (*sources, error) {
	s := &sources{xpkgPath: c.xpkgPath, ca: c.fromCA, logins: logins, log: log,
		open: map[string]*registry{from.scheme + "://" + from.host: from}}
	for _, f := range []struct {
		flag, value string
		into        *map[string]string
	}{{"--proxy-projects", c.proxyProjects, &s.projects}, {"--origin-endpoints", c.originEndpoints, &s.endpoints}} {
		if f.value == "" {
			continue
		}
		if err := json.Unmarshal([]byte(f.value), f.into); err != nil {
			return nil, fmt.Errorf("%s is not a JSON object of strings: %w", f.flag, err)
		}
	}
	if len(s.projects) == 0 {
		return nil, nil
	}
	for name, ep := range s.endpoints {
		u, err := url.Parse(ep)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (strings.Trim(u.Path, "/") != "" && strings.Trim(u.Path, "/") != "v2") || u.RawQuery != "" {
			return nil, fmt.Errorf("--origin-endpoints: the endpoint of %s is not an address <scheme>://<host>", name)
		}
		s.endpoints[name] = u.Scheme + "://" + u.Host
	}
	return s, nil
}

// of returns the registry and the repository a is read from. An artifact whose
// source nothing names is refused with errNoSource, before a request: the origin
// answers for the path of another registry's artifact only that it has none.
// An image the release says to fetch at its origin is read there and never at
// the parent registry, neither as the origin nor as the endpoint of a registry;
// a registry of an installation, which holds the whole release, gives it as
// every other.
func (s *sources) of(a release.Artifact, from *registry, releasePath string) (*registry, string, error) {
	direct := a.Fetch == release.FetchOrigin
	if s == nil {
		if direct && imageorigin.IsParent(fluxsource.ParentRegistry, from.host) {
			return nil, "", fmt.Errorf("%w: %s does not carry it, and without --proxy-projects its repository at %s is not known", errNoSource, from, a.Source)
		}
		return from, a.Path, nil
	}
	own := path.Dir(releasePath)            // the path of the platform's own artifacts
	upstream := s.projects[from.host] != "" // the origin is a registry of the world, not a Sovereign's
	if a.Kind == release.KindTofuProvider {
		if !upstream {
			return from, a.Path, nil
		}
		// The platform publishes the providers beside its other artifacts (mirror-tofu-providers.yaml).
		dir, name := path.Split(a.Path)
		return from, path.Join(own, "tofu-providers", path.Base(dir), name), nil
	}
	name, repo := s.proxied(a)
	if direct && (upstream || imageorigin.IsParent(fluxsource.ParentRegistry, from.host)) {
		r, err := s.at("https://"+a.Source, a.Source)
		return r, repo, err
	}
	if name != "" {
		switch ep := s.endpoints[name]; {
		case ep != "":
			r, err := s.at(ep, name)
			return r, path.Join(s.projects[name], repo), err
		case from.host == name:
			return from, repo, nil
		case !upstream:
			return from, a.Path, nil
		}
		return nil, "", fmt.Errorf("%w: it is an artifact of %s, %s does not hold it, and ORIGIN_PROXY_ENDPOINTS_JSON names no endpoint for %s", errNoSource, name, from, name)
	}
	switch {
	case !upstream || strings.HasPrefix(a.Path, own+"/"):
		return from, a.Path, nil
	case a.Source != "":
		r, err := s.at("https://"+a.Source, a.Source)
		return r, a.Path, err
	}
	return nil, "", fmt.Errorf("%w: its path is below no project of REGISTRY_PROXY_PROJECTS_JSON, %s does not hold it, and the release records no source for it", errNoSource, from)
}

// proxied is the registry whose project a lies below and its repository there;
// of two registries with one project the first by name, of two projects the longer.
func (s *sources) proxied(a release.Artifact) (string, string) {
	if a.Kind == release.KindXpkg && s.xpkgPath != "" {
		if repo, ok := strings.CutPrefix(a.Path, s.xpkgPath+"/"); ok {
			return xpkgName, repo
		}
	}
	names := make([]string, 0, len(s.projects))
	for n := range s.projects {
		names = append(names, n)
	}
	sort.Strings(names)
	name, repo := "", a.Path
	for _, n := range names {
		if rest, ok := strings.CutPrefix(a.Path, s.projects[n]+"/"); ok && s.projects[n] != "" && len(rest) < len(repo) {
			name, repo = n, rest
		}
	}
	return name, repo
}

// at is the registry at address, one for all artifacts. It gets the login held
// for exactly its host, and over http none, as the kit's registry does
// (config.staged). One that stands for another registry (name) is a mirror,
// whose files are waited for.
func (s *sources) at(address, name string) (*registry, error) {
	if r := s.open[address]; r != nil {
		return r, nil
	}
	scheme, host, _ := strings.Cut(address, "://")
	login := ""
	if scheme == "https" {
		login = s.logins[host]
	}
	r, err := newRegistry(host, scheme, s.ca, login)
	if err != nil {
		return nil, err
	}
	if host != name {
		r.fill = s.log
	}
	s.open[address] = r
	return r, nil
}

// namedFailures is how many failed artifacts an error names one by one. More
// are counted by project and cause; the log names each.
const namedFailures = 5

// missed is the failure of the artifact at path.
type missed struct {
	path string
	error
}

func (m missed) Unwrap() error { return m.error }

// causeOf is the cause of a failed artifact in a few words.
func causeOf(err error) string {
	for _, c := range []struct {
		is   error
		text string
	}{{ops.ErrTransient, "no answer"}, {errNoSource, errNoSource.Error()}, {errNoProject, "the project is missing or closed"}, {errNotFound, errNotFound.Error()}} {
		if errors.Is(err, c.is) {
			return c.text
		}
	}
	return "refused"
}

// grouped counts the failures by the project of their artifact and by cause,
// the largest group first: "92 proxy-dockerhub (not found), 1 nvidia (no source is known)".
func grouped(failed []error) string {
	count, keys := map[string]int{}, []string{}
	for _, err := range failed {
		project := "other"
		if m := (missed{}); errors.As(err, &m) {
			project, _, _ = strings.Cut(m.path, "/")
		}
		k := project + " (" + causeOf(err) + ")"
		if count[k]++; count[k] == 1 {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		if d := count[b] - count[a]; d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%d %s", count[k], k)
	}
	return strings.Join(keys, ", ")
}
