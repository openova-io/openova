package releasebuild

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// TestTheBuilderAsksNoPullThroughProject runs the whole builder and the chart
// check against a stand-in for every registry. A request to the parent
// registry, one below a project of ours, one for a blob or one that reads a
// manifest is a failure: the parent would fetch the whole image for it. The
// fixture names one image, busybox, at the parent; it is asked at the registry
// it is published on.
func TestTheBuilderAsksNoPullThroughProject(t *testing.T) {
	var mu sync.Mutex
	var asked, bad []string
	known := map[string]string{}
	for r, d := range registry() {
		p, err := parseRef(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{p.Tag, p.Digest} {
			if v != "" {
				known[p.Host+"/v2/"+p.Repo+"/manifests/"+v] = d
			}
		}
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/token/") {
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		// The base below puts the host in front of the path.
		host, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, host+"/"+path)
		if r.Method != http.MethodHead || imageorigin.IsParent(fluxsource.ParentRegistry, host) || strings.Contains(path, "/blobs/") || strings.HasPrefix(path, "v2/proxy-") {
			bad = append(bad, r.Method+" "+host+"/"+path)
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token/`+host+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		d, ok := known[host+"/"+path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
	}))
	defer srv.Close()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	resolve := func() *resolver {
		rs := newResolver()
		rs.Wait = time.Millisecond
		rs.Base = func(host string) string { return srv.URL + "/" + host }
		return rs
	}
	repo, sha := fixtureRepo(t)
	d := testDeps(nil, filepath.Join(fixture, "charts"))
	d.resolve = resolve().Resolve
	if _, err := mainWith(t.Context(), []string{"--repo", repo, "--commit", sha, "--version", "1.4.0", "--out", filepath.Join(t.TempDir(), "out")}, io.Discard, d); err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("the builder asked %q", bad)
	}
	if want := "docker.io/v2/library/busybox/manifests/1.36"; !slices.Contains(asked, want) {
		t.Errorf("asked %q, want %s among them", asked, want)
	}
	// A reference that reaches the resolver untranslated is refused there.
	n := len(asked)
	for _, r := range []ref{{Host: fluxsource.ParentRegistry, Repo: "proxy-ghcr/team/app", Tag: "1"}, {Host: "ghcr.io", Repo: "proxy-ghcr/team/app", Tag: "1"}} {
		rs := newResolver()
		if r.Host != fluxsource.ParentRegistry {
			rs.Base = func(string) string { return srv.URL }
		}
		if _, err := rs.Resolve(t.Context(), r); !errors.Is(err, imageorigin.ErrRefused) {
			t.Errorf("%s: %v; want a refusal", r, err)
		}
	}
	if len(asked) != n {
		t.Errorf("a refused question was sent: %q", asked[n:])
	}
}

// TestHelmPullTakesNoChartFromTheParent: helm is started for a chart at its
// origin alone.
func TestHelmPullTakesNoChartFromTheParent(t *testing.T) {
	pull := helmPull("echo")
	_, err := pull(t.Context(), ref{Host: fluxsource.ParentRegistry, Repo: "proxy-ghcr/team/chart", Tag: "1"}, t.TempDir())
	if !errors.Is(err, imageorigin.ErrRefused) {
		t.Errorf("%v; want a refusal", err)
	}
}

// TestAnImageAboveTheLimitIsListedAtItsOrigin: such an image carries the host
// that serves it and its size, whichever host the chart names it at, also when
// a second reference to it is merged; every other image carries neither.
func TestAnImageAboveTheLimitIsListedAtItsOrigin(t *testing.T) {
	m, err := newMapper(`{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr"}`)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	d := deps{resolve: func(_ context.Context, r ref) (string, error) {
		asked = append(asked, r.String())
		return dg("1"), nil
	}}
	arts, problems := resolveAll(t.Context(), d, m, []found{
		{value: "michaelf34/infinity:1"}, {value: fluxsource.ParentRegistry + "/proxy-dockerhub/michaelf34/infinity:2"},
		{value: fluxsource.ParentRegistry + "/proxy-ghcr/speaches-ai/speaches:1"}, {value: "nvcr.io/nvidia/tritonserver:1"},
		{value: "ghcr.io/team/small:1"}, {value: fluxsource.ParentRegistry + "/proxy-unknown/team/app:1"},
	}, m.path, release.KindImage, nil, nil)
	if len(problems) != 1 || !strings.Contains(problems[0], "proxy-unknown/team/app") {
		t.Errorf("problems %q", problems)
	}
	if want := []string{"docker.io/michaelf34/infinity:1", "docker.io/michaelf34/infinity:2", "ghcr.io/speaches-ai/speaches:1", "nvcr.io/nvidia/tritonserver:1", "ghcr.io/team/small:1"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}
	image := func(path, source, fetch string, size int, tags ...string) release.Artifact {
		return release.Artifact{Path: path, Digest: dg("1"), Kind: release.KindImage, Tags: tags, Source: source, Fetch: fetch, SizeMiB: size}
	}
	want := []release.Artifact{
		image("proxy-dockerhub/michaelf34/infinity", "registry-1.docker.io", release.FetchOrigin, 743, "1", "2"),
		image("proxy-ghcr/speaches-ai/speaches", "ghcr.io", release.FetchOrigin, 813, "1"),
		image("nvidia/tritonserver", "nvcr.io", release.FetchOrigin, 6620, "1"),
		image("proxy-ghcr/team/small", "", "", 0, "1"),
	}
	if got := dedupe(arts); !reflect.DeepEqual(got, want) {
		t.Errorf("listed %+v\nwant %+v", got, want)
	}
}
