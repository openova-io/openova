package suite

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The fake kubectl answers with the variables document of a scenario. The
// origin's address is the stand-in registry's, which the test knows only
// when it runs: it passes it in originHostEnv, which the fake, a new process
// of the test binary, reads in init.
const originHostEnv = "SUITE_ORIGIN_HOST"

func init() {
	cm := obj{"metadata": obj{"namespace": "flux-system", "name": "sovereign-variables"}, "data": obj{
		"ORIGIN_REGISTRY_SCHEME": "http", "ORIGIN_REGISTRY_HOST": os.Getenv(originHostEnv),
		"REGISTRY_PATH_RELEASE": "openova-io/release", "RELEASE_CHANNEL": "stable"}}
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
  "kit": {"path": "openova-io/release/catalyst-kit", "digest": "sha256:kit"},
  "artifacts": [
    {"path": "openova-io/bp-alpha", "digest": "sha256:chart", "kind": "chart", "tags": ["1.0.0"]},
    {"path": "proxy-quay/fixture/standby", "digest": "sha256:image", "kind": "image"}
  ]
}
`

// originRegistry serves the release: catalyst-bom at the channel and at the
// version tag (versionDigest), its layer, and the manifests in present. Every
// request needs the token of /token.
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
				if p == "/v2/"+x {
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

var allServed = []string{"openova-io/bp-alpha/manifests/sha256:chart", "proxy-quay/fixture/standby/manifests/sha256:image", "openova-io/release/catalyst-kit/manifests/sha256:kit"}

// TestOriginServesRelease: a complete release whose version tag is the
// channel's passes; a missing artifact, a version tag with another digest, a
// missing variables document fail, the steps after a failed read as not
// measured.
func TestOriginServesRelease(t *testing.T) {
	for name, c := range map[string]struct {
		scenario, versionDigest string
		present                 []string
		fails                   []string
	}{
		"complete, a plain layer": {"origin-release", "sha256:bom", allServed, nil},
		"the kit is not served": {"origin-release", "sha256:bom", allServed[:2],
			[]string{"SOV-G00.4: 1 of 3 are not served: " + "HOST/v2/openova-io/release/catalyst-kit/manifests/sha256:kit answered 404 Not Found"}},
		"the version tag is another release": {"origin-release", "sha256:older", allServed,
			[]string{"SOV-G00.3: openova-io/release/catalyst-bom:1.4.0 is sha256:older and the channel stable is sha256:bom"}},
		"the version tag is absent": {"origin-release", "", allServed,
			[]string{"SOV-G00.3: HOST/v2/openova-io/release/catalyst-bom/manifests/1.4.0 answered 404 Not Found"}},
		"no variables document": {"origin-release-no-document", "sha256:bom", allServed, []string{
			"SOV-G00.1: flux-system/sovereign-variables is not in the primary region",
			"SOV-G00.2: not measured: the variables document was not read",
			"SOV-G00.3: not measured: the release of the channel was not read",
			"SOV-G00.4: not measured: the release of the channel was not read"}},
	} {
		host := originRegistry(t, c.versionDigest, c.present...)
		t.Setenv(originHostEnv, host)
		r := runCheck(t, c.scenario, originReleaseCheck{}, &CheckContext{RunIn: RunInCloud})
		var got []string
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				got = append(got, s.ID+": "+strings.ReplaceAll(s.Error, host, "HOST"))
			}
		}
		if len(r.run.Steps) != 4 || strings.Join(got, "\n") != strings.Join(c.fails, "\n") {
			t.Errorf("%s: %d steps, failures:\n%s\nwant:\n%s", name, len(r.run.Steps), strings.Join(got, "\n"), strings.Join(c.fails, "\n"))
		}
		if c.fails == nil && (r.run.Steps[1].Evidence["version"] != "1.4.0" || r.run.Steps[3].Evidence["present"] != 3) {
			t.Errorf("%s: evidence %v %v", name, r.run.Steps[1].Evidence, r.run.Steps[3].Evidence)
		}
	}
}
