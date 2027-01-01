package closure

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// sources says where each artifact of a release is read: at its own registry.
// What a release lists below the project P of the registry N is an artifact of
// N, and is read at the public places of N under its name there, never below P:
// P is a project of the registry the Sovereign was created from, and a read there
// fills that registry's cache. Only the platform's own artifacts are read from
// --from. Nil: every artifact is read from --from at its path.
type sources struct {
	projects map[string]string    // REGISTRY_PROXY_PROJECTS_JSON: registry -> its project, empty for the root
	public   map[string][]string  // --public-origins: registry -> the addresses it is read at, in this order
	xpkgPath string               // REGISTRY_PATH_XPKG
	open     map[string]*registry // <scheme>://<host> -> the registry read there
	ca       string
	logins   map[string]string
}

// publicOrigins are the places of the registries that are not read at
// https://<name>, or not there alone. Docker Hub serves its images under another
// host and only 100 manifests in six hours to a reader without a login, fewer
// than a release lists; mirror.gcr.io holds the same images by the same digests.
var publicOrigins = map[string][]string{"docker.io": {"https://registry-1.docker.io", "https://mirror.gcr.io"}}

// sourceRule reads the flags --proxy-projects, --public-origins and
// --xpkg-path; without projects there is no rule.
func (c config) sourceRule(from *registry, logins map[string]string) (*sources, error) {
	s := &sources{xpkgPath: c.xpkgPath, ca: c.fromCA, logins: logins, public: maps.Clone(publicOrigins),
		open: map[string]*registry{from.scheme + "://" + from.host: from}}
	for _, f := range []struct {
		flag, value string
		into        any
	}{{"--proxy-projects", c.proxyProjects, &s.projects}, {"--public-origins", c.publicOrigins, &s.public}} {
		if f.value == "" {
			continue
		}
		if err := json.Unmarshal([]byte(f.value), f.into); err != nil {
			return nil, fmt.Errorf("%s is not its JSON object: %w", f.flag, err)
		}
	}
	if len(s.projects) == 0 {
		return nil, nil
	}
	for name, at := range s.public {
		var clean []string
		for i, a := range at {
			u, err := url.Parse(a)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
				return nil, fmt.Errorf("--public-origins: address %d of %s is not <scheme>://<host>", i+1, name)
			}
			clean = append(clean, u.Scheme+"://"+u.Host)
		}
		s.public[name] = clean
	}
	return s, nil
}

// at returns the places of repo, an artifact of the registry name.
func (s *sources) at(name, repo string) (places, error) {
	addresses := s.public[name]
	if len(addresses) == 0 {
		addresses = []string{"https://" + name}
	}
	var out places
	for _, a := range addresses {
		r, err := s.registry(a)
		if err != nil {
			return nil, err
		}
		out = append(out, place{r, repo})
	}
	return out, nil
}

// of returns the places a is read at, and whether they are those of another
// registry than --from. An artifact whose source nothing names is refused with
// errNoSource, before a request: the origin answers for the path of another
// registry's artifact only that it has none. An image the release says to fetch
// at its origin is never read at the parent registry (fetched).
func (s *sources) of(a release.Artifact, from *registry, releasePath string) (places, bool, error) {
	ps, public, err := s.placesOf(a, from, releasePath)
	if err == nil && a.Fetch == release.FetchOrigin {
		return s.fetched(a, ps, public)
	}
	return ps, public, err
}

// fetched are the places of an image the release says to fetch at its origin:
// never the parent registry, which does not carry it, neither as --from nor as
// a place of a registry; when no other place is left, its source alone. A
// registry of an installation, which holds the whole release, gives it as every
// other.
func (s *sources) fetched(a release.Artifact, ps places, public bool) (places, bool, error) {
	atParent := func(p place) bool { return imageorigin.IsParent(fluxsource.ParentRegistry, p.reg.host) }
	if !slices.ContainsFunc(ps, atParent) {
		return ps, public, nil
	}
	if ps = slices.DeleteFunc(slices.Clone(ps), atParent); len(ps) > 0 {
		return ps, true, nil
	}
	if s == nil {
		return nil, false, fmt.Errorf("%w: the parent registry does not carry it, and without --proxy-projects its repository at %s is not known", errNoSource, a.Source)
	}
	if a.Source == "" || imageorigin.IsParent(fluxsource.ParentRegistry, a.Source) {
		return nil, false, fmt.Errorf("%w: the parent registry does not carry it, and the release records no other source for it", errNoSource)
	}
	r, err := s.registry("https://" + a.Source)
	if err != nil {
		return nil, false, err
	}
	_, repo := s.proxied(a)
	return places{{r, repo}}, true, nil
}

// placesOf is the rule of type sources for every artifact.
func (s *sources) placesOf(a release.Artifact, from *registry, releasePath string) (places, bool, error) {
	here := places{{from, a.Path}}
	if s == nil {
		return here, false, nil
	}
	own := path.Dir(releasePath)            // the path of the platform's own artifacts
	upstream := s.projects[from.host] != "" // the origin is a registry of the world, not a Sovereign's
	if a.Kind == release.KindTofuProvider {
		if !upstream {
			return here, false, nil
		}
		// Whatever path a release lists a provider under, the origin holds it here by its
		// digest (mirror-tofu-providers.yaml, DIGESTS). This path never changes: the copy
		// of an installation of an earlier release reads the next one's packages at it.
		dir, name := path.Split(a.Path)
		return places{{from, path.Join(own, "tofu-providers", path.Base(dir), name)}}, false, nil
	}
	if name, repo := s.proxied(a); name != "" {
		ours := strings.HasPrefix(repo, own+"/") // the platform's own, which may need a login
		if ours && !upstream && s.logins[name] == "" {
			return here, false, nil // a Sovereign's registry hands on the platform's own artifacts
		}
		ps, err := s.at(name, repo)
		if ours && !upstream { // the login may be refused by now
			ps = append(ps, here...)
		}
		return ps, !ours, err
	}
	switch {
	case strings.HasPrefix(a.Path, own+"/"):
		return here, false, nil
	case a.Source != "":
		ps, err := s.at(a.Source, a.Path)
		return ps, true, err
	case !upstream:
		return here, false, nil
	}
	return nil, false, fmt.Errorf("%w: its path is below no project of REGISTRY_PROXY_PROJECTS_JSON, %s does not hold it, and the release records no source for it", errNoSource, from)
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

// registry is the one at address, one for all artifacts. It gets the login held
// for exactly its host, and over http none, as the kit's registry does
// (config.staged): a public registry is read without one.
func (s *sources) registry(address string) (*registry, error) {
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
	r.open, s.open[address] = true, r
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
