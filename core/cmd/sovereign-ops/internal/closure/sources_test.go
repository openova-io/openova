package closure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// world is the registries of a release of the real shape: the fixture's origin
// stands for the registry of the world the platform publishes on, so it holds
// the first-party artifacts and nothing below a proxy path; parent for the
// parent Sovereign's registry, which proxies the others; xpkg for the registry
// of the Crossplane packages; vendor for a registry no project stands for.
type world struct {
	*fixture
	parent, xpkg, vendor *fake
	third                []release.Artifact
}

// proxyKinds are the projects a release names, each with the registry it stands for.
var proxyKinds = map[string]string{"proxy-dockerhub": "docker.io", "proxy-quay": "quay.io", "proxy-k8s": "registry.k8s.io", "proxy-gcr": "gcr.io", "proxy-ecr": "public.ecr.aws"}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{fixture: newFixture(t), parent: newFake(t), xpkg: newFake(t), vendor: newFake(t)}
	upstream, _ := newKey(t)
	image := func(f *fake, at, listed, kind, source string) {
		d := f.image(at, "a layer of "+listed)
		f.sign(at, d, d, upstream)
		w.third = append(w.third, release.Artifact{Path: listed, Digest: d, Kind: kind, Source: source})
	}
	for project := range proxyKinds {
		image(w.parent, project+"/team/tool", project+"/team/tool", release.KindImage, "")
	}
	image(w.parent, "proxy-ghcr/other/tool", "proxy-ghcr/other/tool", release.KindImage, "")
	image(w.xpkg, "upbound/provider", "proxy-xpkg/upbound/provider", release.KindXpkg, "")
	image(w.origin, "openova-io/tofu-providers/hashicorp/random", "tofu-providers/hashicorp/random", release.KindTofuProvider, "")
	image(w.vendor, "vendor/server", "vendor/server", release.KindImage, w.vendor.host())
	w.publish(t, version, append(slices.Clone(w.arts), w.third...), "stable")
	for _, f := range []*fake{w.origin, w.parent, w.xpkg, w.vendor} {
		f.clearLog()
	}
	return w
}

// flags are the two maps in the form a child Sovereign's variables have: every
// registry is read on the parent's, but the Crossplane packages at their own.
// They hold every project of proxyKinds; the variables of a child whose parent
// has no document of its own hold none for public.ecr.aws.
func (w *world) flags(t *testing.T) []string {
	t.Helper()
	projects := map[string]string{w.origin.host(): "proxy-ghcr", w.parent.host(): "", xpkgName: "", "registry-1.docker.io": "proxy-dockerhub"}
	endpoints := map[string]string{w.origin.host(): w.parent.srv.URL, "registry-1.docker.io": w.parent.srv.URL, xpkgName: w.xpkg.srv.URL}
	for project, name := range proxyKinds {
		projects[name], endpoints[name] = project, w.parent.srv.URL
	}
	return []string{"--proxy-projects", jsonOf(t, projects), "--origin-endpoints", jsonOf(t, endpoints), "--xpkg-path", "proxy-xpkg"}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// args are the arguments of a copy that trusts every registry of the world.
func (w *world) args(t *testing.T, from *fake) []string {
	t.Helper()
	t.Setenv("RELEASE_PUBLIC_KEY_B64", w.keyB64)
	var all []byte
	for _, f := range []*fake{w.origin, w.dest, w.parent, w.xpkg, w.vendor} {
		b, err := os.ReadFile(f.ca)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	ca := filepath.Join(t.TempDir(), "all.pem")
	if err := os.WriteFile(ca, all, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"--version", version, "--from", from.host(), "--to", w.dest.host(), "--release-path", relPath, "--from-ca", ca, "--to-ca", ca}
}

// whole fails unless the Sovereign's registry holds every artifact of the list
// with its signature, and verifies.
func (w *world) whole(t *testing.T, args []string) {
	t.Helper()
	got := w.dest.state()
	for _, a := range append(slices.Clone(w.arts), w.third...) {
		if !has(got, "manifest "+a.Path+"@"+a.Digest) {
			t.Errorf("the Sovereign's registry does not hold %s", a.Path)
		}
		if a.Kind != release.KindProviderPack && !has(got, "tag "+a.Path+":"+attachmentTag(a.Digest, ".sig")) {
			t.Errorf("the Sovereign's registry does not hold the signature of %s", a.Path)
		}
	}
	verify := []string{"--version", version, "--verify-only", "--to", w.dest.host(), "--release-path", relPath, "--to-ca", args[len(args)-1]}
	if ev, err := Main(context.Background(), verify, io.Discard); err != nil {
		t.Errorf("the copied release does not verify: %q, %v", ev, err)
	}
}

// A release lists artifacts of other registries by the path the Sovereign's
// registry serves them at. From a registry of the world, promoted and as a
// candidate, every one is copied, each from where a node pulls it, and a second
// run writes and downloads nothing.
func TestCopiesEveryArtifactOfARealRelease(t *testing.T) {
	for _, name := range []string{"promoted", "candidate"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			args := w.args(t, w.origin)
			if name == "candidate" {
				// The kit is handed on by the parent's registry, and the promoted three are not there.
				w.origin.locked(func() {
					w.parent.locked(func() {
						for from, to := range map[string]string{bomRepo: "/catalyst-bom", kitRepo: "/catalyst-kit", packRep: "/provider-packs/local"} {
							to = "proxy-ghcr/" + candPath + to
							w.parent.manifests[to], w.parent.tags[to], w.parent.blobs[to] = w.origin.manifests[from], w.origin.tags[from], w.origin.blobs[from]
							delete(w.origin.manifests, from)
							delete(w.origin.tags, from)
							delete(w.origin.blobs, from)
						}
						bom := w.parent.tags["proxy-ghcr/"+candPath+"/catalyst-bom"]
						bom[candID] = bom[version]
					})
				})
				args = append([]string{"--candidate", candID, "--candidate-kit", w.parent.srv.URL + "/proxy-ghcr/" + candPath + "/catalyst-kit"}, args...)
			}
			run := append(w.flags(t), args...)
			ev, err := Main(context.Background(), run, io.Discard)
			if err != nil {
				t.Fatalf("%q, %v", ev, err)
			}
			w.whole(t, args)
			for _, f := range []*fake{w.origin, w.parent, w.xpkg, w.vendor} {
				if _, writes := f.log(); len(writes) != 0 {
					t.Errorf("the copy wrote to a source: %q", writes)
				}
			}
			if n := w.origin.tries("GET /v2/proxy-") + w.origin.tries("HEAD /v2/proxy-"); n != 0 {
				t.Errorf("the origin was asked %d times for the path of another registry's artifact", n)
			}

			w.dest.clearLog()
			w.parent.clearLog()
			if ev, err := Main(context.Background(), run, io.Discard); err != nil || !has(ev, ": 0 artifacts copied by digest, 14 were present already") {
				t.Fatalf("the second run: %q, %v", ev, err)
			}
			if _, writes := w.dest.log(); len(writes) != 0 {
				t.Errorf("the second run wrote %q", writes)
			}
			reads, _ := w.parent.log()
			for _, r := range reads {
				if !strings.Contains(r, candPath) {
					t.Errorf("the second run read %s", r)
				}
			}
		})
	}
}

// The origin is a Sovereign's registry: it holds the whole release at the
// release's own paths, also what the release records another source for, and no
// other registry is asked.
func TestCopiesARealReleaseFromAParentsRegistry(t *testing.T) {
	w := newWorld(t)
	run := append(w.flags(t), w.args(t, w.origin)...)
	if ev, err := Main(context.Background(), run, io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	parent := w.dest
	w.dest = newFake(t)
	for _, f := range []*fake{w.origin, w.parent, w.xpkg, w.vendor} {
		f.clearLog()
	}
	projects := map[string]string{parent.host(): "", xpkgName: ""}
	for project, name := range proxyKinds {
		projects[name] = project
	}
	args := w.args(t, w.origin)
	b, err := os.ReadFile(parent.ca)
	if err != nil {
		t.Fatal(err)
	}
	all, err := os.ReadFile(args[len(args)-1])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(args[len(args)-1], append(all, b...), 0o600); err != nil {
		t.Fatal(err)
	}
	args[3], args[5] = parent.host(), w.dest.host()
	if ev, err := Main(context.Background(), append([]string{"--proxy-projects", jsonOf(t, projects), "--xpkg-path", "proxy-xpkg"}, args...), io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	w.whole(t, args)
	for _, f := range []*fake{w.origin, w.parent, w.xpkg, w.vendor} {
		if n := f.tries(""); n != 0 {
			t.Errorf("a registry beyond the parent's was asked %d times", n)
		}
	}
}

// An artifact whose source nothing names is refused by name before a request
// for it; one that a copy from outside brought already is present, and the
// release completes.
func TestRefusesAnArtifactWithoutASource(t *testing.T) {
	w := newWorld(t)
	i := slices.IndexFunc(w.third, func(a release.Artifact) bool { return a.Source != "" })
	w.third[i].Source = "" // a release built before the field
	w.publish(t, version, append(slices.Clone(w.arts), w.third...))
	args := w.args(t, w.origin)
	run := append(w.flags(t), args...)
	_, err := Main(context.Background(), run, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "vendor/server@") || !strings.Contains(err.Error(), "records no source") || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("error %v", err)
	}
	if n := w.origin.tries("GET /v2/vendor/") + w.origin.tries("HEAD /v2/vendor/"); n != 0 {
		t.Errorf("the origin was asked %d times for an artifact it cannot hold", n)
	}
	w.vendor.locked(func() {
		w.dest.locked(func() {
			w.dest.manifests["vendor/server"], w.dest.blobs["vendor/server"], w.dest.tags["vendor/server"] = w.vendor.manifests["vendor/server"], w.vendor.blobs["vendor/server"], w.vendor.tags["vendor/server"]
		})
	})
	if ev, err := Main(context.Background(), run, io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	w.whole(t, args)

	// A registry without an endpoint, from an origin that is none of a Sovereign's.
	run[3] = "{}"
	w.dest = newFake(t)
	run = append(run[:4:4], append([]string{"--xpkg-path", "proxy-xpkg"}, w.args(t, w.origin)...)...)
	if _, err = Main(context.Background(), run, io.Discard); err == nil || !strings.Contains(err.Error(), "ORIGIN_PROXY_ENDPOINTS_JSON names no endpoint for ") {
		t.Fatalf("error %v", err)
	}
}

// lockedLog takes the lines of workers that write at one time.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// Without the rule, as a release's own copy ran before it, the origin has none
// of the others: the first line counts the failures by project and cause and
// the log names each one.
func TestCountsTheFailuresByKind(t *testing.T) {
	w := newWorld(t)
	var log lockedLog
	ev, err := Main(context.Background(), w.args(t, w.origin), &log)
	if err == nil {
		t.Fatal("the copy passed")
	}
	const groups = "1 proxy-dockerhub (not found), 1 proxy-ecr (not found), 1 proxy-gcr (not found), 1 proxy-ghcr (not found), " +
		"1 proxy-k8s (not found), 1 proxy-quay (not found), 1 proxy-xpkg (not found), 1 tofu-providers (not found), 1 vendor (not found)"
	if want := "copied 4, failed 9 of 14 artifacts: " + groups; !has(ev, want) {
		t.Errorf("evidence %q; want %q", ev, want)
	}
	if !strings.Contains(err.Error(), "so catalyst-bom was not copied: "+groups+"; the log names each, the first is ") {
		t.Errorf("error %v", err)
	}
	if n := strings.Count(err.Error(), "@sha256:"); n > 3 {
		t.Errorf("the error names %d digests", n)
	}
	for _, a := range w.third {
		if !regexp.MustCompile(`(?m)^closure-copy: not copied: ` + regexp.QuoteMeta(a.Path+"@"+a.Digest) + `: `).MatchString(log.b.String()) {
			t.Errorf("the log does not name %s", a.Path)
		}
	}
	if has(w.dest.state(), "tag "+bomRepo+":"+version+" ") {
		t.Error("a part of a release has its bill of materials")
	}
}

// A project the Sovereign's registry does not hold is named: Harbor answers 401
// without a challenge below it.
func TestNamesTheMissingProject(t *testing.T) {
	w := newWorld(t)
	w.dest.login = base64.StdEncoding.EncodeToString([]byte("admin:pw"))
	w.dest.projects = []string{"openova-io", "tofu-providers", "vendor", "proxy-dockerhub", "proxy-ecr", "proxy-gcr", "proxy-ghcr", "proxy-k8s", "proxy-quay"}
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(jsonOf(t, map[string]any{"auths": map[string]any{w.dest.host(): map[string]string{"auth": w.dest.login}}})), 0o600); err != nil {
		t.Fatal(err)
	}
	run := append(append(w.flags(t), w.args(t, w.origin)...), "--auth-file", file)
	ev, err := Main(context.Background(), run, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `the project "proxy-xpkg" of `+w.dest.host()+` does not exist there`) || strings.Contains(err.Error(), `challenge ""`) {
		t.Fatalf("error %v", err)
	}
	if !has(ev, "failed 1 of 14 artifacts: 1 proxy-xpkg (the project is missing or closed)") {
		t.Errorf("evidence %q", ev)
	}
	w.dest.projects = append(w.dest.projects, "proxy-xpkg")
	if ev, err := Main(context.Background(), run, io.Discard); err != nil {
		t.Fatalf("with the project: %q, %v", ev, err)
	}
}

// The rule itself, for the names a stand-in cannot carry.
func TestSourceOfAnArtifact(t *testing.T) {
	child := map[string]string{"docker.io": "proxy-dockerhub", "ghcr.io": "proxy-ghcr", "parent.example.org": "", xpkgName: ""}
	ends := map[string]string{"docker.io": "http://parent.example.org:5000/v2", "ghcr.io": "http://parent.example.org:5000", xpkgName: "https://" + xpkgName}
	art := func(kind, path, source string) release.Artifact {
		return release.Artifact{Kind: kind, Path: path, Source: source}
	}
	direct := func(path, source string) release.Artifact {
		return release.Artifact{Kind: "image", Path: path, Source: source, Fetch: release.FetchOrigin, SizeMiB: 900}
	}
	ours := map[string]string{"docker.io": "https://" + fluxsource.ParentRegistry, "ghcr.io": "https://" + fluxsource.ParentRegistry}
	for name, c := range map[string]struct {
		from      string
		projects  map[string]string
		endpoints map[string]string
		a         release.Artifact
		want      string // empty: refused
	}{
		"first-party":                            {"ghcr.io", child, ends, art("image", "openova-io/openova/api", ""), "https://ghcr.io/openova-io/openova/api"},
		"proxied":                                {"ghcr.io", child, ends, art("image", "proxy-dockerhub/library/nginx", ""), "http://parent.example.org:5000/proxy-dockerhub/library/nginx"},
		"xpkg at its own registry":               {"ghcr.io", child, ends, art("xpkg", "proxy-xpkg/upbound/p", ""), "https://" + xpkgName + "/upbound/p"},
		"tofu provider, former path":             {"ghcr.io", child, ends, art("tofu-provider", "tofu-providers/hashicorp/random", ""), "https://ghcr.io/openova-io/tofu-providers/hashicorp/random"},
		"tofu provider":                          {"ghcr.io", child, ends, art("tofu-provider", "openova-io/tofu-providers/hashicorp/random", ""), "https://ghcr.io/openova-io/tofu-providers/hashicorp/random"},
		"recorded source":                        {"ghcr.io", child, ends, art("image", "nvidia/x", "nvcr.io"), "https://nvcr.io/nvidia/x"},
		"ghcr.io without endpoint":               {"ghcr.io", child, nil, art("image", "proxy-ghcr/team/x", ""), "https://ghcr.io/team/x"},
		"no endpoint":                            {"ghcr.io", child, nil, art("image", "proxy-dockerhub/library/nginx", ""), ""},
		"no source":                              {"ghcr.io", child, ends, art("image", "nvidia/x", ""), ""},
		"parent, tofu provider":                  {"parent.example.org", child, nil, art("tofu-provider", "openova-io/tofu-providers/hashicorp/random", ""), "https://parent.example.org/openova-io/tofu-providers/hashicorp/random"},
		"parent, former path":                    {"parent.example.org", child, nil, art("tofu-provider", "tofu-providers/hashicorp/random", ""), "https://parent.example.org/tofu-providers/hashicorp/random"},
		"parent, recorded source":                {"parent.example.org", child, nil, art("image", "nvidia/x", "nvcr.io"), "https://parent.example.org/nvidia/x"},
		"parent, not in the map":                 {"other.example.org", child, nil, art("image", "proxy-dockerhub/library/nginx", ""), "https://other.example.org/proxy-dockerhub/library/nginx"},
		"at its origin alone":                    {"ghcr.io", child, ours, direct("proxy-dockerhub/team/big", "registry-1.docker.io"), "https://registry-1.docker.io/team/big"},
		"at its origin alone, no project":        {"ghcr.io", child, ours, direct("nvidia/big", "nvcr.io"), "https://nvcr.io/nvidia/big"},
		"at its origin alone, from the parent":   {fluxsource.ParentRegistry, child, ours, direct("proxy-ghcr/team/big", "ghcr.io"), "https://ghcr.io/team/big"},
		"at its origin alone, no projects":       {fluxsource.ParentRegistry, nil, nil, direct("proxy-ghcr/team/big", "ghcr.io"), ""},
		"at its origin alone, an installation's": {"other.example.org", child, nil, direct("proxy-ghcr/team/big", "ghcr.io"), "https://other.example.org/proxy-ghcr/team/big"},
		"no project is its neighbour":            {"ghcr.io", child, ends, art("image", "proxy-dockerhub2/x", "third.example.org"), "https://third.example.org/proxy-dockerhub2/x"},
	} {
		t.Run(name, func(t *testing.T) {
			from, err := newRegistry(c.from, "https", "", "")
			if err != nil {
				t.Fatal(err)
			}
			cfg := config{proxyProjects: jsonOf(t, c.projects), originEndpoints: jsonOf(t, c.endpoints), xpkgPath: "proxy-xpkg"}
			s, err := cfg.sourceRule(from, nil, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			r, repo, err := s.of(c.a, from, relPath)
			if c.want == "" {
				if !errors.Is(err, errNoSource) {
					t.Fatalf("read at %v/%s, %v", r, repo, err)
				}
				return
			}
			if err != nil || r.scheme+"://"+r.host+"/"+repo != c.want {
				t.Fatalf("read at %v/%s, %v; want %s", r, repo, err, c.want)
			}
		})
	}
}

// The login of a host goes to that host over https and nowhere else, and only a
// registry that stands for another is waited for.
func TestASourceGetsItsOwnLogin(t *testing.T) {
	from, err := newRegistry("ghcr.io", "https", "", "origin")
	if err != nil {
		t.Fatal(err)
	}
	s, err := config{proxyProjects: `{"ghcr.io":"proxy-ghcr"}`}.sourceRule(from, map[string]string{"ghcr.io": "origin", "parent.example.org": "parent"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, at := range []string{"https://ghcr.io", "http://ghcr.io", "https://parent.example.org", "http://parent.example.org", "https://nvcr.io"} {
		r, err := s.at(at, "nvcr.io")
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := s.at(at, "nvcr.io"); again != r {
			t.Errorf("%s has two registries", at)
		}
		if (r.fill != nil) != (at != "https://ghcr.io" && at != "https://nvcr.io") {
			t.Errorf("%s is waited for: %t", at, r.fill != nil)
		}
		got[at] = r.login
	}
	want := map[string]string{"https://ghcr.io": "origin", "http://ghcr.io": "", "https://parent.example.org": "parent", "http://parent.example.org": "", "https://nvcr.io": ""}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("logins %v", got)
	}
}

func TestRefusesAWrongSourceFlag(t *testing.T) {
	from, err := newRegistry("ghcr.io", "https", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []config{
		{proxyProjects: "docker.io"},
		{proxyProjects: `{"docker.io":"p"}`, originEndpoints: `{"docker.io":"parent.example.org"}`},
		{proxyProjects: `{"docker.io":"p"}`, originEndpoints: `{"docker.io":"https://parent.example.org/team"}`},
		{proxyProjects: `{"docker.io":"p"}`, originEndpoints: `{"docker.io":"https://name:word@parent.example.org"}`},
	} {
		if _, err := c.sourceRule(from, nil, io.Discard); err == nil || strings.Contains(err.Error(), "name:word") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	base := []string{"--version", version, "--to", "r.example.org", "--release-path", relPath}
	for _, more := range [][]string{
		{"--verify-only", "--proxy-projects", "{}"},
		{"--from", "ghcr.io", "--origin-endpoints", "{}"},
		{"--from", "ghcr.io", "--xpkg-path", "proxy-xpkg"},
	} {
		if _, err := parse(append(slices.Clone(base), more...), io.Discard); err == nil {
			t.Errorf("%q was taken", more)
		}
	}
}

// The pull Secret may hold a login for a path of a host, the Sovereign's own
// for the first-party images' public name: it is never the host's login.
func TestLoginsOfLeavesOutTheLoginOfAPath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	body := `{"auths":{"ghcr.io":{"auth":"aG9zdA=="},"ghcr.io/openova-io/openova":{"auth":"cGF0aA=="},"https://index.example.invalid/v1/":{"auth":"djE="},"only.example.invalid/a/b":{"auth":"eA=="}}}`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loginsOf([]string{file})
	if want := map[string]string{"ghcr.io": "aG9zdA==", "index.example.invalid": "djE="}; err != nil || !maps.Equal(got, want) {
		t.Errorf("logins %v, %v; want %v", got, err, want)
	}
}
