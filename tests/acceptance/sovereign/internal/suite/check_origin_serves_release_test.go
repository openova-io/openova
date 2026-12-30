package suite

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/imageorigin"
)

// The fake kubectl answers with the variables document of a scenario. The
// origin's address is the stand-in registry's, which the test knows only
// when it runs: it passes it in originHostEnv, which the fake, a new process
// of the test binary, reads in init.
const (
	originHostEnv     = "SUITE_ORIGIN_HOST"
	originProjectsEnv = "SUITE_ORIGIN_PROJECTS"
)

func init() {
	cm := obj{"metadata": obj{"namespace": "flux-system", "name": "sovereign-variables"}, "data": obj{
		"ORIGIN_REGISTRY_SCHEME": "http", "ORIGIN_REGISTRY_HOST": os.Getenv(originHostEnv),
		"REGISTRY_PATH_RELEASE": "openova-io/release", "RELEASE_CHANNEL": "stable",
		"REGISTRY_PROXY_PROJECTS_JSON": os.Getenv(originProjectsEnv)}}
	other := obj{"metadata": obj{"namespace": "flux-system", "name": "other"}, "data": obj{}}
	fakeAnswers["origin-release"] = map[string]string{"a configmaps flux-system": kubeList(other, cm)}
	fakeAnswers["origin-release-no-document"] = map[string]string{"a configmaps flux-system": kubeList(other)}
}

const originRelease = `{
  "schemaVersion": "release.catalyst.openova.io/v1",
  "version": "1.4.0",
  "channel": "stable",
  "upgradeFrom": [">=1.0.0 <1.4.0"],
  "kubernetes": {"minimum": "v1.32.9", "maximum": "v1.32.99"},
  "kit": {"path": "openova-io/release/catalyst-kit", "digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
  "artifacts": [
    {"path": "openova-io/bp-alpha", "digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "kind": "chart", "tags": ["1.0.0"]},
    {"path": "proxy-quay/fixture/standby", "digest": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "kind": "image"},
    {"path": "vendor/large", "digest": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "kind": "image", "source": "vendor.example.org", "fetch": "origin", "sizeMiB": 900}
  ]
}
`

// originRegistry serves the release: catalyst-bom at the channel and at the
// version tag (versionDigest), its layer, and the manifests in present. Every
// request needs the token of /token. A request below a pull-through project
// that is not in present, and a read of a manifest or a blob of an artifact,
// fails the test: such a project would fetch the image for it.
func originRegistry(t *testing.T, versionDigest string, present ...string) string {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bom := "/v2/openova-io/release/catalyst-bom/"
		switch p := r.URL.Path; {
		case p == "/token":
			_, _ = w.Write([]byte(`{"token":"t"}`))
		case r.Header.Get("Authorization") != "Bearer t":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="origin"`)
			w.WriteHeader(http.StatusUnauthorized)
		case p == bom+"manifests/stable" || (p == bom+"manifests/1.4.0" && versionDigest != ""):
			w.Header().Set("Docker-Content-Digest", map[bool]string{true: "sha256:bom", false: versionDigest}[strings.HasSuffix(p, "stable")])
			_, _ = w.Write([]byte(`{"schemaVersion":2,"layers":[{"digest":"sha256:layer"}]}`))
		case p == bom+"blobs/sha256:layer":
			_, _ = w.Write([]byte(originRelease))
		default:
			for _, x := range present {
				if p == "/v2/"+x && r.Method == http.MethodHead {
					w.Header().Set("Docker-Content-Digest", p[strings.LastIndex(p, "/")+1:])
					return
				}
			}
			if r.Method != http.MethodHead || strings.HasPrefix(p, "/v2/proxy-") {
				t.Errorf("the check asked %s %s", r.Method, p)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// atTheirOrigin are the images as the registries that publish them serve them.
var atTheirOrigin = []string{"fixture/standby/manifests/sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "vendor/large/manifests/sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}

var allServed = []string{"openova-io/bp-alpha/manifests/sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "openova-io/release/catalyst-kit/manifests/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}

// TestOriginServesRelease: a complete release whose version tag is the
// channel's passes; a missing artifact, a version tag with another digest, a
// missing variables document fail, the steps after a failed read as not
// measured.
func TestOriginServesRelease(t *testing.T) {
	for name, c := range map[string]struct {
		scenario, versionDigest string
		present, elsewhere      []string
		holds                   bool // the origin is a registry of an installation
		fails                   []string
	}{
		"complete, a plain layer": {"origin-release", "sha256:bom", allServed, atTheirOrigin, false, nil},
		"complete, at an installation": {"origin-release", "sha256:bom", append([]string{"proxy-quay/fixture/standby/manifests/sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
			"vendor/large/manifests/sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}, allServed...), nil, true, nil},
		"an image is not where it is published": {"origin-release", "sha256:bom", allServed, atTheirOrigin[1:], false,
			[]string{"SOV-G00.4: 1 of 4 are not served: quay.io/fixture/standby@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc: the registry answered 404 Not Found"}},
		"the kit is not served": {"origin-release", "sha256:bom", allServed[:1], atTheirOrigin, false,
			[]string{"SOV-G00.4: 1 of 4 are not served: HOST/openova-io/release/catalyst-kit@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa: the registry answered 404 Not Found"}},
		"the version tag is another release": {"origin-release", "sha256:older", allServed, atTheirOrigin, false,
			[]string{"SOV-G00.3: openova-io/release/catalyst-bom:1.4.0 is sha256:older and the channel stable is sha256:bom"}},
		"the version tag is absent": {"origin-release", "", allServed, atTheirOrigin, false,
			[]string{"SOV-G00.3: HOST/v2/openova-io/release/catalyst-bom/manifests/1.4.0 answered 404 Not Found"}},
		"no variables document": {"origin-release-no-document", "sha256:bom", allServed, nil, false, []string{
			"SOV-G00.1: flux-system/sovereign-variables is not in the primary region",
			"SOV-G00.2: not measured: the variables document was not read",
			"SOV-G00.3: not measured: the release of the channel was not read",
			"SOV-G00.4: not measured: the release of the channel was not read"}},
	} {
		host := originRegistry(t, c.versionDigest, c.present...)
		elsewhere := originRegistry(t, "", c.elsewhere...)
		projects := `{"quay.io":"proxy-quay"}`
		if !c.holds {
			projects = `{"quay.io":"proxy-quay","` + host + `":"proxy-origin"}`
		}
		t.Setenv(originHostEnv, host)
		t.Setenv(originProjectsEnv, projects)
		r := runCheck(t, c.scenario, originReleaseCheck{base: func(string) string { return "http://" + elsewhere }}, &CheckContext{RunIn: RunInCloud})
		var got []string
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				got = append(got, s.ID+": "+strings.ReplaceAll(s.Error, host, "HOST"))
			}
		}
		if len(r.run.Steps) != 4 || strings.Join(got, "\n") != strings.Join(c.fails, "\n") {
			t.Errorf("%s: %d steps, failures:\n%s\nwant:\n%s", name, len(r.run.Steps), strings.Join(got, "\n"), strings.Join(c.fails, "\n"))
		}
		if c.fails == nil && (r.run.Steps[1].Evidence["version"] != "1.4.0" || r.run.Steps[3].Evidence["present"] != 4) {
			t.Errorf("%s: evidence %v %v", name, r.run.Steps[1].Evidence, r.run.Steps[3].Evidence)
		}
	}
}

// TestTheParentIsNotAskedForAnArtifact: an origin that is the parent registry
// answers for the release's own documents alone; each artifact is asked where
// it is published.
func TestTheParentIsNotAskedForAnArtifact(t *testing.T) {
	projects := map[string]string{"quay.io": "proxy-quay", imageorigin.Parent: ""}
	for _, c := range []struct {
		a    bomArtifact
		want string
	}{
		{bomArtifact{Path: "proxy-quay/fixture/standby"}, "quay.io/fixture/standby"},
		{bomArtifact{Path: "openova-io/bp-alpha"}, "ghcr.io/openova-io/bp-alpha"},
		{bomArtifact{Path: "vendor/large", Source: "vendor.example.org"}, "vendor.example.org/vendor/large"},
		{bomArtifact{Path: "vendor/large"}, ""},
	} {
		at, repo, err := c.a.askedAt(projects, imageorigin.Parent)
		if got := at + "/" + repo; (c.want == "") != (err != nil) || (err == nil && got != c.want) {
			t.Errorf("%s: %s, %v; want %s", c.a.Path, got, err, c.want)
		}
	}
}
