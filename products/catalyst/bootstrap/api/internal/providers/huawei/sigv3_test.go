// sigv3_test.go — pins the canonical URI trailing-slash convention
// per Wave 5.91 (#2428 Bug 2 fix).
//
// HCS expects canonical-request URIs to ALWAYS end with `/`, even when
// the request URI itself does not. The Wave 5.91 fix at sigv3.go's
// canonicalURI handles this; this test pins the behavior so a future
// "spec-compliance" refactor doesn't silently regress.

package huawei

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Every signed request names a content type and signs it, a GET without a body
// too; a type that the caller set stays.
func TestSignRequest_NamesAndSignsAContentType(t *testing.T) {
	for _, c := range []struct {
		method, given, want string
		body                []byte
	}{
		{http.MethodGet, "", "application/json", nil},
		{http.MethodPost, "", "application/json", []byte("{}")},
		{http.MethodGet, "text/plain", "text/plain", nil},
	} {
		req, err := http.NewRequest(c.method, "https://waf.example.com/v1/proj/waf/policy?page=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.given != "" {
			req.Header.Set("Content-Type", c.given)
		}
		auth, err := signRequest(req, hwCreds{AccessKey: "ak", SecretKey: "sk", ProjectID: "proj"}, c.body)
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Content-Type"); got != c.want || !strings.Contains(auth, "SignedHeaders=content-type;host;x-project-id;x-sdk-date,") {
			t.Errorf("%s with the type %q: %q, signed as %q; want %q among the signed headers", c.method, c.given, got, auth, c.want)
		}
	}
}

func TestCanonicalURI_AlwaysTrailingSlash(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty url returns root", "", "/"},
		{"already-trailing-slash preserved", "https://vpc.example.com/v1/projects/", "/v1/projects/"},
		{"trailing-slash-appended for HCS", "https://vpc.example.com/v1/projects/abc/publicips", "/v1/projects/abc/publicips/"},
		{"deep path gets trailing-slash", "https://ecs.example.com/v1/proj/cloudservers/detail", "/v1/proj/cloudservers/detail/"},
		{"root-only stays root", "https://api.example.com/", "/"},
		{"path-with-uuid trailing-slash", "https://vpc.example.com/v1/proj/vpcs/abc-123-def", "/v1/proj/vpcs/abc-123-def/"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var u *url.URL
			if c.in != "" {
				var err error
				u, err = url.Parse(c.in)
				if err != nil {
					t.Fatalf("parse %q: %v", c.in, err)
				}
			}
			got := canonicalURI(u)
			if got != c.want {
				t.Errorf("canonicalURI(%q) = %q; want %q", c.in, got, c.want)
			}
		})
	}
}
