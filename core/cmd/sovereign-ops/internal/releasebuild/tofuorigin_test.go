package releasebuild

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// Two packs that share one package, and the kit's list, which holds one more.
const (
	oneList = "# source, version, digest\nregistry.opentofu.org/acme/shared 1.0.0 "
	twoList = "registry.opentofu.org/acme/second 2.1.0 "
	kitMore = "registry.opentofu.org/other/third 0.3.0 "
)

// originTree commits the fixture with a second pack and the kit's list.
func originTree(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, dir, "charts"); err != nil {
		t.Fatal(err)
	}
	pack := func(source string) string {
		return "spec:\n  tofuProviders:\n    - source: registry.opentofu.org/" + source + "\n"
	}
	for p, body := range map[string]string{
		"infra/providers/example/pack.yaml":          pack("acme/shared"),
		"infra/providers/example/tofu-providers.txt": oneList + dg("d") + "\n",
		"infra/providers/other/pack.yaml":            pack("acme/second"),
		"infra/providers/other/tofu-providers.txt":   oneList + dg("d") + "\n" + twoList + dg("e") + "\n",
		"infra/providers/_none/pack.yaml":            pack("acme/never"),
		"infra/providers/_none/tofu-providers.txt":   "registry.opentofu.org/acme/never 9.9.9 " + dg("9") + "\n",
		tofuList: "apiVersion: v1\nkind: ConfigMap\ndata:\n  providers: |\n    registry.opentofu.org/acme/shared 1.0.0 " + dg("d") +
			"\n    " + twoList + dg("e") + "\n    " + kitMore + dg("f") + "\n",
	} {
		f := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, repoOf(t, dir)
}

// origin is a stand-in of the origin registry behind a login. It holds every
// package but the absent ones, and answers a package of failing with that status.
type origin struct {
	*httptest.Server
	mu      sync.Mutex
	asked   []string
	hosts   map[string]bool
	absent  map[string]bool
	failing map[string]int
	// has are the platforms of a package's index, both when it is not in it.
	has map[string][]string
}

func newOrigin(t *testing.T) *origin {
	t.Helper()
	o := &origin{hosts: map[string]bool{}, absent: map[string]bool{}, failing: map[string]int{}, has: map[string][]string{}}
	login := "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:pw"))
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.Header.Get("Authorization") != login {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t" {
			w.Header().Set("Www-Authenticate", `Bearer realm="`+o.URL+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		repo, digest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		o.mu.Lock()
		o.asked = append(o.asked, repo+"@"+digest)
		o.mu.Unlock()
		if s := o.failing[repo]; s != 0 {
			w.WriteHeader(s)
			return
		}
		if o.absent[repo] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
	}))
	t.Cleanup(o.Close)
	return o
}

// deps asks the stand-in origin for what the builder asks of the origin's
// host, and the map of the fixture for everything else.
func (o *origin) deps(t *testing.T) deps {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("GHCR_USER", "reader")
	t.Setenv("GHCR_TOKEN", "pw")
	rs := newResolver()
	rs.Wait = time.Millisecond
	rs.Base = func(host string) string {
		o.hosts[host] = true
		return o.URL
	}
	d := testDeps(registry(), filepath.Join(fixture, "charts"))
	others := d.resolve
	d.resolve = func(ctx context.Context, r ref) (string, error) {
		if strings.Contains(r.Repo, "tofu-providers") {
			return rs.Resolve(ctx, r)
		}
		return others(ctx, r)
	}
	d.platforms = func(_ context.Context, r ref, digest string) ([]string, error) {
		// The images of the kit's charts are named by tag; a package never is.
		if r.Digest != "" && digest != r.Digest || strings.Contains(r.Repo, "tofu-providers") && r.Digest == "" {
			t.Errorf("the platforms of %s were asked by the digest %s", r, digest)
		}
		if has, ok := o.has[r.Repo]; ok {
			return has, nil
		}
		return nodePlatforms, nil
	}
	return d
}

func (o *origin) repos() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := append([]string(nil), o.asked...)
	sort.Strings(out)
	return out
}

const (
	third         = "openova-io/tofu-providers-2/other/third"
	thirdByDigest = "openova-io/tofu-providers/other/third"
)

// bothWays runs the whole builder and its --tofu-providers mode; the mode
// needs no chart, no image and writes nothing.
func bothWays(t *testing.T, o *origin, check func(t *testing.T, evidence []string, err error, out string)) {
	t.Helper()
	repo, sha := originTree(t)
	for _, extra := range [][]string{nil, {"--tofu-providers"}} {
		t.Run(strings.Join(append([]string{"release-build"}, extra...), " "), func(t *testing.T) {
			o.asked = nil
			out := filepath.Join(t.TempDir(), "out")
			d := o.deps(t)
			if extra != nil {
				d.fetch, d.render = nil, nil
			}
			evidence, err := mainWith(context.Background(), append([]string{"--repo", repo, "--commit", sha, "--version", "1.4.0", "--out", out}, extra...), io.Discard, d)
			check(t, evidence, err, out)
			if _, serr := os.Stat(out); (err != nil || extra != nil) && !os.IsNotExist(serr) {
				t.Errorf("the output folder exists: %v", serr)
			}
		})
	}
}

// SOV-672: with every listed package at the origin the build goes on. Each
// package is asked for by its digest, once at the path tofu init reads and once
// at the path the copy reads (INF-642), at the origin's own host, with the read
// login; what no list names is not asked for.
func TestTofuPackagesAllAtTheOrigin(t *testing.T) {
	o := newOrigin(t)
	bothWays(t, o, func(t *testing.T, evidence []string, err error, _ string) {
		if err != nil || len(evidence) == 0 {
			t.Fatalf("%q, %v", evidence, err)
		}
		want := []string{"openova-io/tofu-providers-2/acme/second@" + dg("e"), "openova-io/tofu-providers-2/acme/shared@" + dg("d"), third + "@" + dg("f"),
			"openova-io/tofu-providers/acme/second@" + dg("e"), "openova-io/tofu-providers/acme/shared@" + dg("d"), thirdByDigest + "@" + dg("f")}
		if got := o.repos(); !reflect.DeepEqual(got, want) {
			t.Errorf("asked for %q, want %q", got, want)
		}
		if !reflect.DeepEqual(o.hosts, map[string]bool{"ghcr.io": true}) {
			t.Errorf("asked the hosts %v, want the origin alone", o.hosts)
		}
	})
}

// SOV-672: two packages the origin lacks refuse the build, both named with
// version, digest and lists; the one it holds is not named.
func TestTofuPackagesAbsentAtTheOriginAreNamed(t *testing.T) {
	o := newOrigin(t)
	o.absent["openova-io/tofu-providers-2/acme/shared"], o.absent[third] = true, true
	bothWays(t, o, func(t *testing.T, _ []string, err error, _ string) {
		if err == nil || errors.Is(err, ops.ErrTransient) {
			t.Fatalf("error %v, want a refusal that is not transient", err)
		}
		for _, want := range []string{
			"the OpenTofu provider registry.opentofu.org/acme/shared 1.0.0 (" + dg("d") +
				"), listed in infra/providers/example/tofu-providers.txt, infra/providers/other/tofu-providers.txt, opentofu-providers.yaml: the origin does not hold it",
			"the OpenTofu provider registry.opentofu.org/other/third 0.3.0 (" + dg("f") + "), listed in opentofu-providers.yaml: the origin does not hold it",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not say %q:\n%v", want, err)
			}
		}
		if strings.Contains(err.Error(), "acme/second") {
			t.Errorf("a package that is there is named:\n%v", err)
		}
	})
}

// INF-642: a package that the origin holds at one of the two paths alone refuses
// the build, and the error names the missing address: without the first tofu init
// finds nothing before the cutover, without the second no copy reads it.
func TestTofuPackagesAtOnePathAlone(t *testing.T) {
	for missing, tag := range map[string]string{third: ":0.3.0@", thirdByDigest: ":" + strings.Replace(dg("f"), "sha256:", "digest-", 1) + "@"} {
		o := newOrigin(t)
		o.absent[missing] = true
		bothWays(t, o, func(t *testing.T, _ []string, err error, _ string) {
			if err == nil || errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "other/third 0.3.0") ||
				!strings.Contains(err.Error(), "at ghcr.io/"+missing+": ghcr.io/"+missing+tag) || strings.Contains(err.Error(), "acme/") {
				t.Errorf("%s is missing: %v", missing, err)
			}
		})
	}
}

// SOV-672: an origin that does not answer, answers 503 or refuses the login is
// a failure that says the package was not read, never a pass and never "absent".
func TestTofuPackagesNotReadAreNeverAPass(t *testing.T) {
	for name, breakIt := range map[string]func(*origin, *testing.T){
		"no answer": func(o *origin, _ *testing.T) { o.Close() },
		"503":       func(o *origin, _ *testing.T) { o.failing[third] = http.StatusServiceUnavailable },
		"403":       func(o *origin, _ *testing.T) { o.failing[third] = http.StatusForbidden },
	} {
		t.Run(name, func(t *testing.T) {
			o := newOrigin(t)
			breakIt(o, t)
			bothWays(t, o, func(t *testing.T, _ []string, err error, _ string) {
				if err == nil || !strings.Contains(err.Error(), "registry.opentofu.org/other/third 0.3.0") ||
					!strings.Contains(err.Error(), "not read at the origin") || strings.Contains(err.Error(), "does not hold it") {
					t.Fatalf("error:\n%v", err)
				}
				if strings.Contains(t.Name(), "--tofu-providers") && !errors.Is(err, ops.ErrTransient) {
					t.Errorf("not transient, so the caller takes it for an absent package: %v", err)
				}
			})
		})
	}
}

// SOV-672: a kit list that names nothing is an error, never "all there"; the
// two modes exclude each other.
func TestTofuPackagesOfAnEmptyList(t *testing.T) {
	dir, _ := originTree(t)
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(tofuList)), []byte("data: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listedPackages(dir); err == nil || !strings.Contains(err.Error(), "names no package") {
		t.Errorf("an empty list: %v", err)
	}
	if _, err := listedPackages(t.TempDir()); err == nil {
		t.Error("a tree without any list is read as a pass")
	}
	_, err := mainWith(context.Background(), []string{"--commit", "x", "--version", "1.0.0", "--kit-only", "--tofu-providers"}, io.Discard, deps{})
	if err == nil || err.Error() != usage {
		t.Errorf("--kit-only --tofu-providers: %v", err)
	}
}

// INF-642: a package whose index holds the zip of one platform alone refuses the
// build and names the platform, unless a pack's list says why there is none: then
// the evidence names the provider, the reason and the packs it matters on. A
// reason beside a zip that is there is refused too.
func TestTofuPackagesOfOnePlatform(t *testing.T) {
	const second = "openova-io/tofu-providers-2/acme/second"
	const why = "its authors publish linux/amd64 alone"
	for _, c := range []struct {
		name, line string
		has        []string
		want, note string
	}{
		{"both are there", "", nodePlatforms, "", ""},
		{"arm64 is missing", "", []string{"linux/amd64"}, "acme/second 2.1.0 (" + dg("e") + "), listed in infra/providers/other/tofu-providers.txt, opentofu-providers.yaml: it holds no zip for linux/arm64, and no list says why", ""},
		{"amd64 is missing", "", []string{"linux/arm64"}, "it holds no zip for linux/amd64, and no list says why", ""},
		{"no index", "", nil, "it holds no zip for linux/arm64, and no list says why", ""},
		{"arm64 is missing and the list says why", "  linux/arm64 none " + why + "\n", []string{"linux/amd64"}, "",
			"no OpenTofu provider registry.opentofu.org/acme/second 2.1.0 for linux/arm64, which matters on other: " + why},
		{"a line without a reason explains nothing", "  linux/arm64 none\n", []string{"linux/amd64"}, "it holds no zip for linux/arm64, and no list says why", ""},
		{"the list says why and it is there", "  linux/arm64 none " + why + "\n", nodePlatforms, "it holds a zip for linux/arm64, and the list of other says there is none", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newOrigin(t)
			o.has[second] = c.has
			dir, _ := originTree(t)
			list := filepath.Join(dir, "infra/providers/other/tofu-providers.txt")
			if err := os.WriteFile(list, []byte(string(readFile(list))+"  linux/amd64 11 "+dg("1")+"\n"+c.line), 0o600); err != nil {
				t.Fatal(err)
			}
			packages, err := listedPackages(dir)
			if err != nil {
				t.Fatal(err)
			}
			a := askTofuOrigin(t.Context(), o.deps(t), packages)
			evidence, err := tofuOriginCheck(t.Context(), dir, o.deps(t))
			if c.want == "" {
				if err != nil || len(a.absent)+len(a.unread) != 0 || !strings.Contains(evidence[0], "holds all 3 listed OpenTofu provider packages") {
					t.Fatalf("%q %v", evidence, err)
				}
				if said := strings.Join(a.notes, "\n"); said != c.note || strings.Contains(strings.Join(evidence, "\n"), why) != (c.note != "") {
					t.Errorf("notes %q, evidence %q, want %q", said, evidence, c.note)
				}
				return
			}
			if err == nil || errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
		})
	}
	dir, _ := originTree(t)
	if err := os.WriteFile(filepath.Join(dir, "infra/providers/other/tofu-providers.txt"), []byte("  linux/arm64 none x\n"+twoList+dg("e")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listedPackages(dir); err == nil || !strings.Contains(err.Error(), "stands above every package") {
		t.Errorf("a reason above every package: %v", err)
	}
}

// The whole builder refuses such a package too, and names the reason of an
// explained one in its evidence.
func TestTheBuildJudgesThePlatformsOfTofuPackages(t *testing.T) {
	o := newOrigin(t)
	o.has[third] = []string{"linux/amd64"}
	bothWays(t, o, func(t *testing.T, _ []string, err error, _ string) {
		if err == nil || !strings.Contains(err.Error(), "other/third 0.3.0 ("+dg("f")+"), listed in opentofu-providers.yaml: it holds no zip for linux/arm64") {
			t.Fatalf("error %v", err)
		}
	})
}
