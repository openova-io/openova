package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const testDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestParseReference(t *testing.T) {
	good := []struct {
		image string
		want  Reference
	}{
		{"registry.example.test/vm-migration/disk-library@" + testDigest, Reference{"registry.example.test", "vm-migration/disk-library", testDigest}},
		{"registry.example.test:5000/lib@" + testDigest, Reference{"registry.example.test:5000", "lib", testDigest}},
		{"registry.example.test/vm-migration/disk-library:8.0.3@" + testDigest, Reference{"registry.example.test", "vm-migration/disk-library", testDigest}},
	}
	for _, c := range good {
		got, err := ParseReference(c.image)
		if err != nil || got != c.want {
			t.Errorf("ParseReference(%q) = %+v, %v; want %+v", c.image, got, err, c.want)
		}
	}
	for _, image := range []string{
		"registry.example.test/vm-migration/disk-library:8.0.3",
		"registry.example.test/lib@sha256:abc",
		"registry.example.test/lib@md5:" + strings.Repeat("a", 64),
		"disk-library@" + testDigest,
		"/lib@" + testDigest,
	} {
		if got, err := ParseReference(image); err == nil {
			t.Errorf("ParseReference(%q) = %+v; want an error", image, got)
		}
	}
}

// registryFor serves srv's handler and returns the reference of the test
// image on it and a checker that trusts its certificate.
func registryFor(t *testing.T, h http.HandlerFunc) (Reference, Registry) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return Reference{Host: u.Host, Repository: "vm-migration/disk-library", Digest: testDigest}, Registry{HTTP: srv.Client()}
}

func TestRegistryPresentAnswers(t *testing.T) {
	for _, c := range []struct {
		status  int
		want    bool
		wantErr bool
	}{
		{http.StatusOK, true, false},
		{http.StatusNotFound, false, false},
		{http.StatusInternalServerError, false, true},
		{http.StatusForbidden, false, true},
	} {
		var method, path, accept string
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			method, path, accept = r.Method, r.URL.Path, r.Header.Get("Accept")
			w.WriteHeader(c.status)
		})
		got, err := reg.Present(context.Background(), ref)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("HTTP %d: Present = %v, %v; want %v, error %v", c.status, got, err, c.want, c.wantErr)
		}
		if method != http.MethodHead || path != "/v2/vm-migration/disk-library/manifests/"+testDigest {
			t.Errorf("HTTP %d: request %s %s; want HEAD of the manifest by digest", c.status, method, path)
		}
		if !strings.Contains(accept, "application/vnd.oci.image.index.v1+json") || !strings.Contains(accept, "application/vnd.docker.distribution.manifest.v2+json") {
			t.Errorf("HTTP %d: Accept %q lacks the index or manifest types", c.status, accept)
		}
	}
}

func TestRegistryPresentAnonymousToken(t *testing.T) {
	for _, field := range []string{"token", "access_token"} {
		var host string
		var tokenQuery url.Values
		var authorized string
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/service/token":
				if r.Header.Get("Authorization") != "" {
					t.Errorf("the token request carries a credential %q", r.Header.Get("Authorization"))
				}
				tokenQuery = r.URL.Query()
				_, _ = w.Write([]byte(`{"` + field + `":"anon-123"}`))
			default:
				if r.Header.Get("Authorization") == "Bearer anon-123" {
					authorized = r.URL.Path
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+host+`/service/token",service="harbor-registry",scope="repository:vm-migration/disk-library:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		})
		host = ref.Host
		got, err := reg.Present(context.Background(), ref)
		if err != nil || !got {
			t.Fatalf("%s: Present = %v, %v; want true", field, got, err)
		}
		if tokenQuery.Get("service") != "harbor-registry" || tokenQuery.Get("scope") != "repository:vm-migration/disk-library:pull" {
			t.Errorf("%s: token query %v; want the service and scope of the challenge", field, tokenQuery)
		}
		if authorized != "/v2/vm-migration/disk-library/manifests/"+testDigest {
			t.Errorf("%s: the bearer token reached %q; want the manifest", field, authorized)
		}
	}
}

func TestRegistryPresentRefusesForeignTokenService(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		_, _ = w.Write([]byte(`{"token":"t"}`))
	}))
	t.Cleanup(foreign.Close)
	ref, reg := registryFor(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+foreign.URL+`/token",service="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	got, err := reg.Present(context.Background(), ref)
	if err == nil || got {
		t.Fatalf("Present = %v, %v; want an error", got, err)
	}
	if !strings.Contains(err.Error(), "not on the registry host") {
		t.Errorf("error %q does not say the token service is foreign", err)
	}
	if foreignHits.Load() != 0 {
		t.Errorf("the foreign token service was asked %d times", foreignHits.Load())
	}

	t.Run("plain http on the registry host", func(t *testing.T) {
		var host string
		var tokenHits atomic.Int32
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				tokenHits.Add(1)
				_, _ = w.Write([]byte(`{"token":"t"}`))
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+host+`/token",service="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		host = ref.Host
		got, err := reg.Present(context.Background(), ref)
		if err == nil || got {
			t.Fatalf("Present = %v, %v; want an error", got, err)
		}
		if !strings.Contains(err.Error(), "not on the registry host") {
			t.Errorf("error %q does not refuse the plain http token service", err)
		}
		if tokenHits.Load() != 0 {
			t.Errorf("the token service was asked %d times over plain http", tokenHits.Load())
		}
	})
}

func TestRegistryPresentRefusesOtherChallenges(t *testing.T) {
	for _, challenge := range []string{
		`Basic realm="registry"`,
		`Bearer service="x"`,
		"",
	} {
		ref, reg := registryFor(t, func(w http.ResponseWriter, _ *http.Request) {
			if challenge != "" {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			w.WriteHeader(http.StatusUnauthorized)
		})
		if got, err := reg.Present(context.Background(), ref); err == nil || got {
			t.Errorf("challenge %q: Present = %v, %v; want an error", challenge, got, err)
		}
	}
}

func TestRegistryPresentTokenServiceFailures(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{
		{"refused", http.StatusUnauthorized, `{}`},
		{"no token", http.StatusOK, `{"expires_in":300}`},
		{"not json", http.StatusOK, `<html>`},
	} {
		var host string
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+host+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		host = ref.Host
		if got, err := reg.Present(context.Background(), ref); err == nil || got {
			t.Errorf("%s: Present = %v, %v; want an error", c.name, got, err)
		}
	}
}

func TestRegistryPresentTransportError(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	u, _ := url.Parse(srv.URL)
	srv.Close()
	reg := Registry{HTTP: srv.Client()}
	if got, err := reg.Present(context.Background(), Reference{Host: u.Host, Repository: "lib", Digest: testDigest}); err == nil || got {
		t.Fatalf("Present against a closed server = %v, %v; want an error", got, err)
	}
}

func TestRegistryRefusesARedirectToAnotherHost(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		_, _ = w.Write([]byte(`{"token":"t"}`))
	}))
	t.Cleanup(foreign.Close)

	t.Run("manifest", func(t *testing.T) {
		foreignHits.Store(0)
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, foreign.URL+r.URL.Path, http.StatusFound)
		})
		got, err := reg.Present(context.Background(), ref)
		if err == nil || got || !strings.Contains(err.Error(), "off its host") {
			t.Errorf("Present = %v, %v; want the redirect refused", got, err)
		}
		if foreignHits.Load() != 0 {
			t.Errorf("the other host was asked %d times", foreignHits.Load())
		}
	})
	t.Run("token", func(t *testing.T) {
		foreignHits.Store(0)
		var host string
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				http.Redirect(w, r, foreign.URL+"/token", http.StatusFound)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+host+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		host = ref.Host
		got, err := reg.Present(context.Background(), ref)
		if err == nil || got || !strings.Contains(err.Error(), "off its host") {
			t.Errorf("Present = %v, %v; want the redirect refused", got, err)
		}
		if foreignHits.Load() != 0 {
			t.Errorf("the other host was asked %d times", foreignHits.Load())
		}
	})
	t.Run("plain http on the same host", func(t *testing.T) {
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://"+r.Host+"/moved", http.StatusFound)
		})
		got, err := reg.Present(context.Background(), ref)
		if err == nil || got || !strings.Contains(err.Error(), "off its host") {
			t.Errorf("Present = %v, %v; want the redirect to plain http refused", got, err)
		}
	})
	t.Run("same host is followed", func(t *testing.T) {
		ref, reg := registryFor(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/moved" {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
		})
		if got, err := reg.Present(context.Background(), ref); err != nil || !got {
			t.Errorf("Present = %v, %v; want the same-host redirect followed", got, err)
		}
		if reg.HTTP.CheckRedirect != nil {
			t.Error("the caller's client was changed")
		}
	})
}

func TestRegistryWithoutAClientHasATimeout(t *testing.T) {
	if c := (Registry{}).client(); c.Timeout <= 0 || c == http.DefaultClient {
		t.Errorf("the default client has timeout %v; want a bounded request", c.Timeout)
	}
}

func TestBearerParams(t *testing.T) {
	got, ok := bearerParams(`Bearer realm="https://r.example.test/token",service="svc",scope="repository:a/b:pull,push"`)
	if !ok {
		t.Fatal("not read as a bearer challenge")
	}
	want := map[string]string{"realm": "https://r.example.test/token", "service": "svc", "scope": "repository:a/b:pull,push"}
	if len(got) != len(want) {
		t.Fatalf("params %v; want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("param %s = %q; want %q", k, got[k], v)
		}
	}
	if _, ok := bearerParams(`Bearer realm="unterminated`); ok {
		t.Error("an unterminated quote was accepted")
	}
}
