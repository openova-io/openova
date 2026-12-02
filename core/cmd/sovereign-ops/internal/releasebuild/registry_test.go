package releasebuild

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolver: the digest of a manifest by tag and by digest, behind a
// Bearer challenge whose token service takes the Docker login of the host;
// a manifest the registry does not hold and a digest that differs fail.
func TestResolver(t *testing.T) {
	login := base64.StdEncoding.EncodeToString([]byte("robot:secret"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.Header.Get("Authorization") != "Basic "+login || r.URL.Query().Get("scope") != "repository:team/app:pull" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"token":"t1"}`))
		case r.Header.Get("Authorization") != "Bearer t1":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:team/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/team/app/manifests/1.0" && strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json"):
			w.Header().Set("Docker-Content-Digest", dg("1"))
		case r.URL.Path == "/v2/team/app/manifests/"+dg("1"):
			w.Header().Set("Docker-Content-Digest", dg("1"))
		case r.URL.Path == "/v2/team/app/manifests/nodigest":
			// an answer without the digest header
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":{"https://reg.example":{"auth":"`+login+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	rs := newResolver()
	rs.base = func(string) string { return srv.URL }
	ctx := context.Background()
	for _, c := range []struct {
		r          ref
		want, fail string
	}{
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0"}, dg("1"), ""},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0", Digest: dg("1")}, dg("1"), ""},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "nodigest"}, "", `the registry answered the digest ""`},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "2.0"}, "", "reg.example/team/app:2.0: the registry answered 404 Not Found"},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0", Digest: dg("2")}, "", "the registry answered 404 Not Found"},
		{ref{Host: "other.example", Repo: "team/app", Tag: "1.0"}, "", "the token service " + srv.URL + "/token answered 403 Forbidden"},
	} {
		got, err := rs.Resolve(ctx, c.r)
		if c.fail != "" {
			if err == nil || !strings.Contains(err.Error(), c.fail) {
				t.Errorf("%s: %q, %v; want the error %q", c.r, got, err, c.fail)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v; want %s", c.r, got, err, c.want)
		}
	}
}
