package huawei

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// probeSecret is the secret of the probe's credentials; no error may hold it.
const probeSecret = "probe-secret-value-0123456789"

func probeCreds() providers.ProviderCreds {
	return providers.ProviderCreds{Raw: map[string]string{
		"access_key": "AKPROBE", "secret_key": probeSecret, "project_id": "proj-1", "region": "region-1",
		provisioner.CloudAPIDomainKey: "cloud.test", provisioner.CloudAPIInsecureTLSKey: "true",
	}}
}

// TestProbeKeyAnswers holds ProbeKey to the three answers the spike on a
// scoped identity measured: 200 accepted, 401 APIGW.0301 rejected, any other
// answer (among them 404 APIGW.0101, "not published") not known.
func TestProbeKeyAnswers(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		accepted bool
		known    bool
	}{
		{"200: accepted", 200, `{"vpcs":[]}`, true, true},
		{"401 APIGW.0301, an unknown key: rejected", 401, `{"error_msg":"Incorrect IAM authentication information: ak AKPROBE not exist","error_code":"APIGW.0301"}`, false, true},
		{"401 APIGW.0301, a wrong project: rejected", 401, `{"error_msg":"Incorrect IAM authentication information: get token error,status:400","error_code":"APIGW.0301"}`, false, true},
		{"401 APIGW.0301, a wrong secret half: rejected", 401, `{"error_msg":"Incorrect IAM authentication information: verify aksk signature fail","error_code":"APIGW.0301"}`, false, true},
		{"401 with another code: not known", 401, `{"error_code":"APIGW.0399"}`, false, false},
		{"404 APIGW.0101, not published: not known", 404, `{"error_msg":"The API does not exist or has not been published in the environment","error_code":"APIGW.0101"}`, false, false},
		{"403: not known", 403, `{"error_code":"APIGW.0302"}`, false, false},
		{"429, a rate limit: not known", 429, `{"error_code":"APIGW.0308"}`, false, false},
		{"500: not known", 500, `oops`, false, false},
		{"503: not known", 503, ``, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var path, query, auth, method string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, query, auth, method = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Method
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			orig := endpointFor
			endpointFor = func(service, region, domain string) string {
				if service != "vpc" || region != "region-1" || domain != "cloud.test" {
					t.Errorf("endpoint of %s %s %s", service, region, domain)
				}
				return srv.URL
			}
			defer func() { endpointFor = orig }()
			ok, err := New().ProbeKey(context.Background(), probeCreds())
			if ok != c.accepted || (err == nil) != c.known {
				t.Fatalf("accepted %v, error %v; want accepted %v, known %v", ok, err, c.accepted, c.known)
			}
			if err != nil && strings.Contains(err.Error(), probeSecret) {
				t.Fatalf("the error holds the secret: %v", err)
			}
			if method != http.MethodGet || path != "/v1/proj-1/vpcs" || query != "limit=1" || !strings.HasPrefix(auth, hwAlgorithm+" Access=AKPROBE,") {
				t.Fatalf("the probe sent %s %s?%s with %q; want a signed read of one network", method, path, query, auth)
			}
		})
	}
}

// TestProbeKeyNotKnownWithoutAnswer: no answer, a cancelled call and
// credentials the probe cannot sign with are not known.
func TestProbeKeyNotKnownWithoutAnswer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	url := srv.URL
	srv.Close()
	orig := endpointFor
	endpointFor = func(string, string, string) string { return url }
	defer func() { endpointFor = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	noSecret := probeCreds()
	delete(noSecret.Raw, "secret_key")
	for name, c := range map[string]struct {
		ctx   context.Context
		creds providers.ProviderCreds
	}{
		"no answer":             {context.Background(), probeCreds()},
		"a cancelled call":      {ctx, probeCreds()},
		"no secret key to sign": {context.Background(), noSecret},
	} {
		ok, err := New().ProbeKey(c.ctx, c.creds)
		if ok || err == nil {
			t.Errorf("%s: accepted %v, error %v; want not known", name, ok, err)
		}
		if err != nil && strings.Contains(err.Error(), probeSecret) {
			t.Errorf("%s: the error holds the secret: %v", name, err)
		}
	}
}

// TestNoIdentityManager: the spike answered "supplied", so the adapter mints
// nothing; it probes only.
func TestNoIdentityManager(t *testing.T) {
	cp, err := providers.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cp.(providers.IdentityManager); ok {
		t.Fatal("the adapter implements IdentityManager; the spike on a scoped identity answered supplied")
	}
	if _, ok := cp.(providers.KeyProber); !ok {
		t.Fatal("the adapter does not implement KeyProber")
	}
}
