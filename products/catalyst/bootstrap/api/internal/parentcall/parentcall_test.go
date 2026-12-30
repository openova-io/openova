package parentcall

import (
	"context"
	"crypto/rsa"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

const own = "child.example.test"

func newSigner(t *testing.T) *handoverjwt.Signer {
	t.Helper()
	priv, _, err := handoverjwt.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	s, err := handoverjwt.New(priv, "https://parent.example.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// receiver serves a route for JobsImport and counts the requests let through.
func receiver(t *testing.T, name string, key func() (*rsa.PublicKey, error)) (url string, served *int) {
	t.Helper()
	served = new(int)
	v := Verifier{OwnFQDN: func() string { return name }, ParentKey: key, Gate: func(context.Context) error { return nil }}
	srv := httptest.NewServer(v.Only(JobsImport)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { *served++ })))
	t.Cleanup(srv.Close)
	return srv.URL, served
}

func post(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Post(url, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck // the body of a test answer
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestClientOpensOnlyItsOwnRoute(t *testing.T) {
	s := newSigner(t)
	for _, tc := range []struct {
		name    string
		signer  *handoverjwt.Signer
		fqdn    string
		own     string
		purpose Purpose
		want    int
	}{
		{"its route", s, own, own, JobsImport, http.StatusOK},
		{"a name in another spelling", s, "Child.Example.Test.", own, JobsImport, http.StatusOK},
		{"another route", s, own, own, DeploymentsImport, http.StatusUnauthorized},
		{"another Sovereign", s, "other.example.test", own, JobsImport, http.StatusUnauthorized},
		{"a parent without a signer", nil, own, own, JobsImport, http.StatusUnauthorized},
		{"a receiver without a name", s, "", "", JobsImport, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, served := receiver(t, tc.own, s.PublicRSAKey)
			status, body := post(t, Client(&http.Client{}, tc.signer, tc.fqdn, tc.purpose), url)
			if status != tc.want || (*served == 1) != (tc.want == http.StatusOK) {
				t.Fatalf("status %d served %d, want %d; body=%s", status, *served, tc.want, body)
			}
		})
	}
}

// TestUnreadableParentKeyServesNobody: without the key nobody is let through,
// and the answer is one the parent's retry waits on.
func TestUnreadableParentKeyServesNobody(t *testing.T) {
	url, served := receiver(t, own, func() (*rsa.PublicKey, error) { return nil, errors.New("no file") })
	status, body := post(t, Client(&http.Client{}, newSigner(t), own, JobsImport), url)
	if status != http.StatusServiceUnavailable || *served != 0 || !strings.Contains(body, "parent-key-unavailable") {
		t.Fatalf("status %d served %d body=%s", status, *served, body)
	}
}

// TestOnlyTheParentsAlgorithmAndAnExpiry: a token of another algorithm and a
// token that never ends are refused.
func TestOnlyTheParentsAlgorithmAndAnExpiry(t *testing.T) {
	s := newSigner(t)
	key, err := s.PublicRSAKey()
	if err != nil {
		t.Fatal(err)
	}
	endless, err := s.SignCustomClaims(jwt.MapClaims{"aud": own, "purpose": string(JobsImport)})
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"aud": own, "purpose": string(JobsImport), "exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"no expiry": endless, "no signature": unsigned} {
		if err := verify(token, key, own, JobsImport); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestRedirectGetsNoToken: the token goes to the address the parent chose and
// to no other.
func TestRedirectGetsNoToken(t *testing.T) {
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	post(t, Client(&http.Client{}, newSigner(t), own, JobsImport), first.URL)
	if len(got) != 2 || !strings.HasPrefix(got[0], "Bearer ") || got[1] != "" {
		t.Fatalf("Authorization per hop: set=%v", []bool{len(got) > 0 && got[0] != "", len(got) > 1 && got[1] != ""})
	}
}
