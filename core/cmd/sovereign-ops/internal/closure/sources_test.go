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
// registry the Sovereign was created from, whose projects proxy the others;
// public for the public origins of the others; xpkg for the registry of the
// Crossplane packages; vendor for a registry no project stands for.
type world struct {
	*fixture
	parent, public, xpkg, vendor *fake
	third                        []release.Artifact
}

func (w *world) all() []*fake { return []*fake{w.origin, w.dest, w.parent, w.public, w.xpkg, w.vendor} }

// proxyKinds are the projects a release names, each with the registry it stands for.
var proxyKinds = map[string]string{"proxy-dockerhub": "docker.io", "proxy-quay": "quay.io", "proxy-k8s": "registry.k8s.io", "proxy-gcr": "gcr.io", "proxy-ecr": "public.ecr.aws"}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{fixture: newFixture(t), parent: newFake(t), public: newFake(t), xpkg: newFake(t), vendor: newFake(t)}
	upstream, _ := newKey(t)
	image := func(f *fake, at, listed, kind, source string) {
		d := f.image(at, "a layer of "+listed)
		f.sign(at, d, d, upstream)
		w.third = append(w.third, release.Artifact{Path: listed, Digest: d, Kind: kind, Source: source})
	}
	for project := range proxyKinds {
		image(w.public, "team/tool", project+"/team/tool", release.KindImage, "")
		w.parent.image(project+"/team/tool", "a layer of "+project+"/team/tool")
	}
	image(w.origin, "other/tool", "proxy-ghcr/other/tool", release.KindImage, "")
	image(w.xpkg, "upbound/provider", "proxy-xpkg/upbound/provider", release.KindXpkg, "")
	image(w.origin, "openova-io/tofu-providers/hashicorp/random", "tofu-providers/hashicorp/random", release.KindTofuProvider, "")
	image(w.vendor, "vendor/server", "vendor/server", release.KindImage, w.vendor.host())
	w.publish(t, version, append(slices.Clone(w.arts), w.third...), "stable")
	for _, f := range []*fake{w.origin, w.parent, w.xpkg, w.vendor} {
		f.clearLog()
	}
	return w
}

// flags are the projects in the form a child Sovereign's variables have them,
// and the stand-ins of the public origins.
// They hold every project of proxyKinds; the variables of a child whose parent
// has no document of its own hold none for public.ecr.aws.
func (w *world) flags(t *testing.T) []string {
	t.Helper()
	projects := map[string]string{w.origin.host(): "proxy-ghcr", w.parent.host(): "", xpkgName: "", "registry-1.docker.io": "proxy-dockerhub"}
	origins := map[string][]string{xpkgName: {w.xpkg.srv.URL}}
	for project, name := range proxyKinds {
		projects[name], origins[name] = project, []string{w.public.srv.URL}
	}
	return []string{"--proxy-projects", jsonOf(t, projects), "--public-origins", jsonOf(t, origins), "--xpkg-path", "proxy-xpkg"}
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
	for _, f := range w.all() {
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
// candidate, every one is copied, each from its own registry and none through a
// project of the registry the Sovereign was created from, and a second run writes
// and downloads nothing.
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
			for _, f := range []*fake{w.origin, w.xpkg, w.vendor} {
				if _, writes := f.log(); len(writes) != 0 {
					t.Errorf("the copy wrote to a source: %q", writes)
				}
			}
			staged := w.parent.tries("GET /v2/proxy-ghcr/"+candPath) + w.parent.tries("HEAD /v2/proxy-ghcr/"+candPath)
			if n := w.parent.tries(""); n != staged || (name == "promoted" && n != 0) {
				t.Errorf("the registry the Sovereign was created from was asked %d times, %d of them for the candidate's own", n, staged)
			}
			if n := w.origin.tries("GET /v2/proxy-") + w.origin.tries("HEAD /v2/proxy-"); n != 0 {
				t.Errorf("the origin was asked %d times for the path of another registry's artifact", n)
			}

			w.dest.clearLog()
			w.public.clearLog()
			if ev, err := Main(context.Background(), run, io.Discard); err != nil || !has(ev, ": 0 artifacts copied by digest, 14 were present already") {
				t.Fatalf("the second run: %q, %v", ev, err)
			}
			if _, writes := w.dest.log(); len(writes) != 0 {
				t.Errorf("the second run wrote %q", writes)
			}
			if reads, _ := w.public.log(); len(reads) != 0 {
				t.Errorf("the second run read %q", reads)
			}
		})
	}
}

// The origin is a Sovereign's registry, which holds the whole release at the
// release's own paths: the platform's own artifacts are read there, and those of
// other registries at their own registry all the same.
func TestCopiesARealReleaseFromAParentsRegistry(t *testing.T) {
	w := newWorld(t)
	run := append(w.flags(t), w.args(t, w.origin)...)
	if ev, err := Main(context.Background(), run, io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	parent := w.dest
	w.dest = newFake(t)
	for _, f := range []*fake{w.origin, w.parent, parent} {
		f.clearLog()
	}
	flags := w.flags(t)
	projects := map[string]string{parent.host(): "", w.origin.host(): "proxy-ghcr", xpkgName: ""}
	for project, name := range proxyKinds {
		projects[name] = project
	}
	flags[1] = jsonOf(t, projects)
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
	if ev, err := Main(context.Background(), append(flags, args...), io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	w.whole(t, args)
	for _, p := range []string{"proxy-", "vendor/"} {
		if n := parent.tries("GET /v2/"+p) + parent.tries("HEAD /v2/"+p); n != 0 {
			t.Errorf("the parent's registry was asked %d times below %s", n, p)
		}
	}
	if n := w.origin.tries("GET /v2/openova-io/"); n != 0 {
		t.Errorf("the platform's own registry was asked %d times for what the parent hands on", n)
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

// direct is an image the release says to fetch at its origin.
func direct(path, source string) release.Artifact {
	return release.Artifact{Kind: "image", Path: path, Source: source, Fetch: release.FetchOrigin, SizeMiB: 900}
}

// An image the release says to fetch at its origin is not read at the parent
// registry: without the rule it is refused there, and a public place of a
// registry at the parent gives way to its source alone. A registry of an
// installation gives it as every other.
func TestAnImageAtItsOriginIsNeverReadAtTheParent(t *testing.T) {
	big := direct("proxy-dockerhub/team/big", "registry-1.docker.io")
	for _, c := range []struct {
		name, from, origins string
		want                string // the places in their order, empty: refused
	}{
		{"no rule, the parent", fluxsource.ParentRegistry, "", ""},
		{"no rule, an installation's", "other.example.org", "", "https://other.example.org/proxy-dockerhub/team/big"},
		{"a public place at the parent", "ghcr.io", `{"docker.io":["https://` + fluxsource.ParentRegistry + `"]}`, "https://registry-1.docker.io/team/big"},
		{"a public place at the parent and another", "ghcr.io", `{"docker.io":["https://` + fluxsource.ParentRegistry + `","https://mirror.gcr.io"]}`, "https://mirror.gcr.io/team/big"},
	} {
		t.Run(c.name, func(t *testing.T) {
			from, err := newRegistry(c.from, "https", "", "")
			if err != nil {
				t.Fatal(err)
			}
			var s *sources // no rule
			if c.origins != "" {
				if s, err = (config{proxyProjects: `{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr"}`, publicOrigins: c.origins}).sourceRule(from, nil); err != nil {
					t.Fatal(err)
				}
			}
			ps, public, err := s.of(big, from, relPath)
			got := []string{}
			for _, p := range ps {
				got = append(got, p.reg.scheme+"://"+p.String())
			}
			if c.want == "" {
				if !errors.Is(err, errNoSource) || len(ps) != 0 {
					t.Fatalf("read at %q, %v", got, err)
				}
				return
			}
			if err != nil || strings.Join(got, " ") != c.want {
				t.Fatalf("read at %q, %v; want %s", got, err, c.want)
			}
			if public != (c.origins != "") {
				t.Errorf("of another registry: %v", public)
			}
		})
	}
}

// The rule itself, for the names a stand-in cannot carry.
func TestSourceOfAnArtifact(t *testing.T) {
	child := map[string]string{"docker.io": "proxy-dockerhub", "quay.io": "proxy-quay", "ghcr.io": "proxy-ghcr", "parent.example.org": "", xpkgName: ""}
	art := func(kind, path, source string) release.Artifact {
		return release.Artifact{Kind: kind, Path: path, Source: source}
	}
	for name, c := range map[string]struct {
		from  string
		login string // of ghcr.io
		a     release.Artifact
		want  string // the places in their order, empty: refused
	}{
		"first-party":                 {"ghcr.io", "", art("image", "openova-io/openova/api", ""), "https://ghcr.io/openova-io/openova/api"},
		"docker.io has two places":    {"ghcr.io", "", art("image", "proxy-dockerhub/library/nginx", ""), "https://registry-1.docker.io/library/nginx https://mirror.gcr.io/library/nginx"},
		"a recorded mirror":           {"ghcr.io", "", art("image", "proxy-quay/team/x", "parent.example.org"), "https://quay.io/team/x"},
		"xpkg at its own registry":    {"ghcr.io", "", art("xpkg", "proxy-xpkg/upbound/p", ""), "https://" + xpkgName + "/upbound/p"},
		"tofu provider, former path":  {"ghcr.io", "", art("tofu-provider", "tofu-providers/hashicorp/random", ""), "https://ghcr.io/openova-io/tofu-providers/hashicorp/random"},
		"tofu provider":               {"ghcr.io", "", art("tofu-provider", "openova-io/tofu-providers/hashicorp/random", ""), "https://ghcr.io/openova-io/tofu-providers/hashicorp/random"},
		"recorded source":             {"ghcr.io", "", art("image", "nvidia/x", "nvcr.io"), "https://nvcr.io/nvidia/x"},
		"another's image on ghcr.io":  {"ghcr.io", "", art("image", "proxy-ghcr/team/x", ""), "https://ghcr.io/team/x"},
		"no source":                   {"ghcr.io", "", art("image", "nvidia/x", ""), ""},
		"parent, first-party":         {"parent.example.org", "", art("image", "openova-io/openova/api", ""), "https://parent.example.org/openova-io/openova/api"},
		"tofu provider, next path":    {"ghcr.io", "", art("tofu-provider", "openova-io/tofu-providers-2/hashicorp/random", ""), "https://ghcr.io/openova-io/tofu-providers/hashicorp/random"},
		"parent, tofu next path":      {"parent.example.org", "", art("tofu-provider", "openova-io/tofu-providers-2/hashicorp/random", ""), "https://parent.example.org/openova-io/tofu-providers-2/hashicorp/random"},
		"parent, tofu provider":       {"parent.example.org", "", art("tofu-provider", "openova-io/tofu-providers/hashicorp/random", ""), "https://parent.example.org/openova-io/tofu-providers/hashicorp/random"},
		"parent, former path":         {"parent.example.org", "", art("tofu-provider", "tofu-providers/hashicorp/random", ""), "https://parent.example.org/tofu-providers/hashicorp/random"},
		"parent, recorded source":     {"parent.example.org", "", art("image", "nvidia/x", "nvcr.io"), "https://nvcr.io/nvidia/x"},
		"parent, another's image":     {"parent.example.org", "", art("image", "proxy-quay/team/x", ""), "https://quay.io/team/x"},
		"parent, ours, no login":      {"parent.example.org", "", art("image", "proxy-ghcr/openova-io/x", ""), "https://parent.example.org/proxy-ghcr/openova-io/x"},
		"parent, ours, with a login":  {"parent.example.org", "x", art("image", "proxy-ghcr/openova-io/x", ""), "https://ghcr.io/openova-io/x https://parent.example.org/proxy-ghcr/openova-io/x"},
		"no project is its neighbour": {"ghcr.io", "", art("image", "proxy-dockerhub2/x", "third.example.org"), "https://third.example.org/proxy-dockerhub2/x"},
		// An image the release says to fetch at its origin: never at the parent.
		"at its origin":                          {"ghcr.io", "", direct("proxy-dockerhub/team/big", "registry-1.docker.io"), "https://registry-1.docker.io/team/big https://mirror.gcr.io/team/big"},
		"at its origin, no project":              {"ghcr.io", "", direct("nvidia/big", "nvcr.io"), "https://nvcr.io/nvidia/big"},
		"at its origin, from the parent":         {fluxsource.ParentRegistry, "", direct("proxy-ghcr/team/big", "ghcr.io"), "https://ghcr.io/team/big"},
		"at its origin, ours, from the parent":   {fluxsource.ParentRegistry, "", direct("proxy-ghcr/openova-io/big", "ghcr.io"), "https://ghcr.io/openova-io/big"},
		"at its origin, ours, with a login":      {fluxsource.ParentRegistry, "x", direct("proxy-ghcr/openova-io/big", "ghcr.io"), "https://ghcr.io/openova-io/big"},
		"at its origin, an installation's":       {"other.example.org", "", direct("proxy-ghcr/team/big", "ghcr.io"), "https://ghcr.io/team/big"},
		"at its origin, ours, an installation's": {"other.example.org", "", direct("proxy-ghcr/openova-io/big", "ghcr.io"), "https://other.example.org/proxy-ghcr/openova-io/big"},
	} {
		t.Run(name, func(t *testing.T) {
			from, err := newRegistry(c.from, "https", "", "")
			if err != nil {
				t.Fatal(err)
			}
			s, err := config{proxyProjects: jsonOf(t, child), xpkgPath: "proxy-xpkg"}.sourceRule(from, map[string]string{"ghcr.io": c.login})
			if err != nil {
				t.Fatal(err)
			}
			ps, _, err := s.of(c.a, from, relPath)
			got := []string{}
			for _, p := range ps {
				got = append(got, p.reg.scheme+"://"+p.String())
			}
			if c.want == "" {
				if !errors.Is(err, errNoSource) {
					t.Fatalf("read at %q, %v", got, err)
				}
				return
			}
			if err != nil || strings.Join(got, " ") != c.want {
				t.Fatalf("read at %q, %v; want %s", got, err, c.want)
			}
		})
	}
}

// The login of a host goes to that host over https and nowhere else.
func TestASourceGetsItsOwnLogin(t *testing.T) {
	from, err := newRegistry("ghcr.io", "https", "", "origin")
	if err != nil {
		t.Fatal(err)
	}
	s, err := config{proxyProjects: `{"ghcr.io":"proxy-ghcr"}`}.sourceRule(from, map[string]string{"ghcr.io": "origin", "parent.example.org": "parent"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, at := range []string{"https://ghcr.io", "http://ghcr.io", "https://parent.example.org", "http://parent.example.org", "https://nvcr.io"} {
		r, err := s.registry(at)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := s.registry(at); again != r {
			t.Errorf("%s has two registries", at)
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
		{proxyProjects: `{"docker.io":"p"}`, publicOrigins: `{"docker.io":["parent.example.org"]}`},
		{proxyProjects: `{"docker.io":"p"}`, publicOrigins: `{"docker.io":["https://parent.example.org/team"]}`},
		{proxyProjects: `{"docker.io":"p"}`, publicOrigins: `{"docker.io":["https://name:word@parent.example.org"]}`},
	} {
		if _, err := c.sourceRule(from, nil); err == nil || strings.Contains(err.Error(), "name:word") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	base := []string{"--version", version, "--to", "r.example.org", "--release-path", relPath}
	for _, more := range [][]string{
		{"--verify-only", "--proxy-projects", "{}"},
		{"--from", "ghcr.io", "--public-origins", "{}"},
		{"--from", "ghcr.io", "--whole", "f"},
		{"--verify-only", "--platforms", "linux/amd64"},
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
