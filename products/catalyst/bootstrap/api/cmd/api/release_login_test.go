package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	loginKitVersion = "2.2.0"
	loginCandidate  = "20261120T060000Z-4be7a11"
	loginPullToken  = "fixture-pull-token"
)

// privateRegistry serves the signed kits of the release and of the candidates
// repository the way a registry keeps a private package: every read without a
// bearer token is answered 401 with a challenge, and the realm of the
// challenge gives a token only to the user openova-bot with loginPullToken. No
// login gets 401 and another login 403, with a body that repeats what it was
// sent. It returns the PEM of the key the kits are signed with and the
// Authorization headers the realm received.
func privateRegistry(t *testing.T) (srv *httptest.Server, publicKey []byte, logins *[]string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	hexOf := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	files := map[string][]byte{}
	for repo, tag := range map[string]string{"openova-io/release/catalyst-kit": loginKitVersion, "openova-io/release-candidates/catalyst-kit": loginCandidate} {
		manifest := []byte(`{"schemaVersion":2,"layers":[],"annotations":{"kit":"` + repo + `"}}`)
		payload := []byte(`{"critical":{"image":{"docker-manifest-digest":"sha256:` + hexOf(manifest) + `"}}}`)
		sum := sha256.Sum256(payload)
		sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		files["/v2/"+repo+"/manifests/"+tag] = manifest
		files["/v2/"+repo+"/blobs/sha256:"+hexOf(payload)] = payload
		files["/v2/"+repo+"/manifests/sha256-"+hexOf(manifest)+".sig"] = []byte(`{"schemaVersion":2,"layers":[{"digest":"sha256:` + hexOf(payload) +
			`","annotations":{"dev.cosignproject.cosign/signature":"` + base64.StdEncoding.EncodeToString(sig) + `"}}]}`)
	}
	logins = &[]string{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent := r.Header.Get("Authorization")
		if r.URL.Path == "/token" {
			*logins = append(*logins, sent)
			switch user, password, ok := r.BasicAuth(); {
			case !ok:
				http.Error(w, "authentication required", http.StatusUnauthorized)
			case user != "openova-bot" || password != loginPullToken:
				http.Error(w, "denied: "+sent+" "+password, http.StatusForbidden)
			default:
				_, _ = w.Write([]byte(`{"token":"signed-in"}`))
			}
			return
		}
		if sent != "Bearer signed-in" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="fixture"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), logins
}

// TestReleaseSourceSignsIn: the release source of this process reads a kit its
// registry keeps private with the pull login the parent holds
// (CATALYST_GHCR_PULL_TOKEN), for a release and for a candidate. Without the
// login it stays anonymous and the create is refused release-not-verified;
// with a login the realm denies, the refusal names the realm's answer and
// nothing of the login.
func TestReleaseSourceSignsIn(t *testing.T) {
	const wrong = "fixture-other-token"
	for _, tc := range []struct{ name, token, refusal string }{
		{"the pull login", loginPullToken, ""},
		{"no pull login", "", "the token realm answered 401"},
		{"a blank pull login", " \n", "the token realm answered 401"},
		{"a login the realm denies", wrong, "the token realm answered 403"},
	} {
		for _, version := range []string{loginKitVersion, loginCandidate} {
			t.Run(tc.name+"/"+version, func(t *testing.T) {
				srv, publicKey, logins := privateRegistry(t)
				t.Setenv("CATALYST_RELEASE_CANDIDATES", "openova-io/release-candidates")
				t.Setenv("CATALYST_GHCR_PULL_TOKEN", tc.token)
				s := releaseSource()
				s.Scheme, s.Host, s.PublicKey, s.Client = "http", strings.TrimPrefix(srv.URL, "http://"), publicKey, srv.Client()
				err := s.Resolve(context.Background(), &provisioner.Request{ReleaseVersion: version})
				if anonymous := strings.TrimSpace(tc.token) == ""; len(*logins) == 0 || anonymous != ((*logins)[0] == "") {
					t.Errorf("the realm was asked %d times, anonymous want %v", len(*logins), anonymous)
				}
				if tc.refusal == "" {
					if err != nil {
						t.Fatalf("refused with the login: %v", err)
					}
					return
				}
				var rr *provisioner.ReleaseRefusal
				if !errors.As(err, &rr) || rr.Status != http.StatusBadGateway || rr.Code != "release-not-verified" || !strings.HasSuffix(rr.Message, "cannot be read: "+tc.refusal) {
					t.Fatalf("got %v, want release-not-verified: %s", err, tc.refusal)
				}
				for _, secret := range []string{wrong, "openova-bot", base64.StdEncoding.EncodeToString([]byte("openova-bot:" + wrong))} {
					if strings.Contains(rr.Message, secret) {
						t.Errorf("the refusal holds the login: %s", rr.Message)
					}
				}
			})
		}
	}
}
