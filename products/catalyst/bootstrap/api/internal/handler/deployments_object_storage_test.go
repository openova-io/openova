package handler

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestFillObjectStorageFromAccountKeys holds the result per provider shape: a
// pack whose account keys are access_key, secret_key and region gets them as
// its Object Storage keys; separate keys in a body win; a pack that declares
// none of those keys keeps its fields exactly as the body gave them.
func TestFillObjectStorageFromAccountKeys(t *testing.T) {
	cases := []struct {
		name                string
		provider            string
		creds               map[string]string
		access, secret, reg string
		wantAccess, wantSec string
		wantReg             string
	}{
		{
			name:       "account keys fill the empty fields",
			provider:   "huawei",
			creds:      map[string]string{"access_key": "ak", "secret_key": "sk", "region": "r1"},
			wantAccess: "ak", wantSec: "sk", wantReg: "r1",
		},
		{
			name:     "keys in the body win",
			provider: "huawei",
			creds:    map[string]string{"access_key": "ak", "secret_key": "sk", "region": "r1"},
			access:   "body-ak", secret: "body-sk", reg: "body-r",
			wantAccess: "body-ak", wantSec: "body-sk", wantReg: "body-r",
		},
		{
			name:     "a pack without account keys keeps its fields",
			provider: "hetzner",
			creds:    map[string]string{"hcloud_token": "t"},
			access:   "os-ak", secret: "os-sk", reg: "os-r",
			wantAccess: "os-ak", wantSec: "os-sk", wantReg: "os-r",
		},
		{
			name:     "no keys anywhere leaves the fields empty",
			provider: "local",
			creds:    map[string]string{"runner_socket": "/run/x.sock"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := provisioner.Request{
				Provider:               tc.provider,
				ObjectStorageAccessKey: tc.access,
				ObjectStorageSecretKey: tc.secret,
				ObjectStorageRegion:    tc.reg,
			}
			for k, v := range tc.creds {
				req.SetCredential(k, v)
			}
			fillObjectStorageFromAccountKeys(&req)
			if req.ObjectStorageAccessKey != tc.wantAccess || req.ObjectStorageSecretKey != tc.wantSec || req.ObjectStorageRegion != tc.wantReg {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)",
					req.ObjectStorageAccessKey, req.ObjectStorageSecretKey, req.ObjectStorageRegion,
					tc.wantAccess, tc.wantSec, tc.wantReg)
			}
		})
	}
}
