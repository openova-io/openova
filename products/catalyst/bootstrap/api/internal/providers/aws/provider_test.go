package aws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// moduleDir is infra/providers/aws of this repository.
func moduleDir() string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers", Name)
}

// packProfile returns a copy of the cloud profile of the pack, as the engine
// reads it (cloudprofile.Load of infra/providers).
func packProfile(t *testing.T) *cloudprofile.Profile {
	t.Helper()
	profiles, err := cloudprofile.Load(filepath.Dir(moduleDir()))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := profiles[Name]
	if !ok {
		t.Fatalf("no cloud profile %q below %s", Name, filepath.Dir(moduleDir()))
	}
	c := *p
	return &c
}

func fixtureCreds() providers.ProviderCreds {
	return providers.ProviderCreds{Raw: map[string]string{credAccessKey: "fixture-access", credSecretKey: "fixture-not-a-secret"}}
}

func fieldOf(err error) string {
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return fe.Field
	}
	return ""
}

// TestNormalize: the defaults come from the profile, and a value the profile
// does not list is refused on its field.
func TestNormalize(t *testing.T) {
	profile := packProfile(t)
	if len(profile.Spec.Regions) == 0 || profile.Spec.Compute.Defaults == nil {
		t.Fatal("the pack profile has no region or no flavor defaults")
	}
	first, def := profile.Spec.Regions[0], *profile.Spec.Compute.Defaults

	spec := providers.ProvisionSpec{Creds: fixtureCreds(), Regions: []providers.RegionSpec{{WorkerCount: 1}}}
	if err := New().Normalize(&spec, profile); err != nil {
		t.Fatalf("Normalize of an empty region: %v", err)
	}
	got := spec.Regions[0]
	if got.CloudRegion != first.Code || got.Code != first.Code || got.Zone != first.DefaultZone || got.ControlPlaneSize != def.ControlPlaneFlavor || got.WorkerSize != def.WorkerFlavor {
		t.Fatalf("defaults %+v, want region %s zone %s flavors %s/%s from the profile", got, first.Code, first.DefaultZone, def.ControlPlaneFlavor, def.WorkerFlavor)
	}

	cases := []struct {
		name  string
		edit  func(*providers.ProvisionSpec)
		field string
	}{
		{"unknown cloud region", func(s *providers.ProvisionSpec) { s.Regions[0].CloudRegion = "site-9" }, "regions[0].cloudRegion"},
		{"unknown zone", func(s *providers.ProvisionSpec) { s.Regions[0].Zone = "site-9z" }, "regions[0].zone"},
		{"unknown control-plane flavor", func(s *providers.ProvisionSpec) { s.Regions[0].ControlPlaneSize = "x9.huge" }, "regions[0].controlPlaneSize"},
		{"unknown worker flavor", func(s *providers.ProvisionSpec) { s.Regions[0].WorkerSize = "x9.huge" }, "regions[0].workerSize"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := providers.ProvisionSpec{Creds: fixtureCreds(), Regions: []providers.RegionSpec{{WorkerCount: 1}}}
			tc.edit(&s)
			if err := New().Normalize(&s, profile); fieldOf(err) != tc.field {
				t.Fatalf("Normalize: %v, want a refusal on %s", err, tc.field)
			}
		})
	}

	t.Run("worker flavor ignored without workers", func(t *testing.T) {
		s := providers.ProvisionSpec{Creds: fixtureCreds(), Regions: []providers.RegionSpec{{WorkerSize: "x9.huge"}}}
		if err := New().Normalize(&s, profile); err != nil {
			t.Fatalf("Normalize: %v", err)
		}
	})
	t.Run("missing credential", func(t *testing.T) {
		s := providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: map[string]string{credAccessKey: "fixture-access"}}, Regions: []providers.RegionSpec{{}}}
		if err := New().Normalize(&s, profile); fieldOf(err) == "" {
			t.Fatalf("Normalize without %s: %v, want a field error", credSecretKey, err)
		}
	})
	t.Run("no profile", func(t *testing.T) {
		s := providers.ProvisionSpec{Creds: fixtureCreds(), Regions: []providers.RegionSpec{{}}}
		if err := New().Normalize(&s, nil); fieldOf(err) != "provider" {
			t.Fatalf("Normalize without a profile: %v", err)
		}
	})
}

// TestTfVarsAreInputsOfTheModule: TfVars writes the two credentials verbatim,
// each a variable the module declares, with or without a profile (the wipe
// handler calls it with marked credentials and no profile).
func TestTfVarsAreInputsOfTheModule(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleDir(), "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)"`).FindAllStringSubmatch(string(raw), -1) {
		declared[m[1]] = true
	}
	for _, profile := range []*cloudprofile.Profile{packProfile(t), nil} {
		vars, err := New().TfVars(providers.ProvisionSpec{Creds: fixtureCreds()}, profile)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{credAccessKey: "fixture-access", credSecretKey: "fixture-not-a-secret"}
		if len(vars) != len(want) {
			t.Fatalf("TfVars wrote %v, want only %v", vars, want)
		}
		for k, v := range want {
			if !declared[k] {
				t.Errorf("TfVars writes %s, which variables.tf does not declare", k)
			}
			if vars[k] != v {
				t.Errorf("TfVars %s = %v, want %q", k, vars[k], v)
			}
		}
	}
}

// TestWipe: the destroy runs with both credentials; the result never claims
// a verification that did not run, so the wipe handler keeps the workdir.
func TestWipe(t *testing.T) {
	var got provisioner.Request
	p := New()
	p.destroy = func(_ context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
		got = req
		events <- provisioner.Event{Message: "destroyed"}
		return nil
	}
	var progress []string
	res, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: "0a1b2c3d4e5f6071", SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}, func(m string) { progress = append(progress, m) })
	if err != nil {
		t.Fatal(err)
	}
	if !res.TofuDestroyed || res.VerifiedZeroOrphans {
		t.Fatalf("result %+v: want TofuDestroyed and no verified zero orphans", res)
	}
	if got.Provider != Name || got.Credentials[credAccessKey] != "fixture-access" || got.Credentials[credSecretKey] != "fixture-not-a-secret" {
		t.Fatalf("destroy request %+v", got)
	}
	if len(progress) != 1 || !strings.Contains(strings.Join(res.Errors, "\n"), "verification not run") {
		t.Fatalf("progress %v errors %v", progress, res.Errors)
	}

	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		return errors.New("recorded")
	}
	res, err = p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: "0a1b2c3d4e5f6071", SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}, nil)
	if err != nil || res.TofuDestroyed {
		t.Fatalf("a failed destroy: %+v, %v", res, err)
	}

	called := false
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { called = true; return nil }
	for _, spec := range []providers.WipeSpec{
		{DeploymentID: "0a1b2c3d4e5f6071"},
		{SovereignFQDN: "t01.omani.works"},
		{SovereignFQDN: "t01.omani.works", DeploymentID: "0a1b2c3d"},
		{SovereignFQDN: "t01.omani.works", DeploymentID: "0a1b2c3d4e5f607*"},
	} {
		if _, err := p.Wipe(context.Background(), spec, nil); err == nil || called {
			t.Fatalf("a wipe of %q %q: %v, destroy called %v", spec.SovereignFQDN, spec.DeploymentID, err, called)
		}
	}
}

func TestListServersIsNotSupported(t *testing.T) {
	if _, err := New().ListServers(context.Background(), "0a1b2c3d", "t01.omani.works", fixtureCreds()); !errors.Is(err, providers.ErrNotSupported) {
		t.Fatalf("ListServers: %v", err)
	}
}

// TestValidateCreds: one signed GetCallerIdentity; the status decides.
func TestValidateCreds(t *testing.T) {
	var status atomic.Value
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, sigAlgorithm+" Credential=fixture-access/20251201/"+stsRegion+"/"+stsService+"/aws4_request") || r.URL.Query().Get("Action") != "GetCallerIdentity" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		code, _ := status.Load().(int)
		w.WriteHeader(code)
		_, _ = w.Write([]byte("<Error>recorded</Error>"))
	}))
	defer srv.Close()
	p := New()
	p.client = srv.Client()
	p.sts = func() string { return srv.URL }
	p.now = func() time.Time { return time.Date(2025, 12, 1, 8, 0, 0, 0, time.UTC) }

	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusOK, ""},
		{http.StatusForbidden, "rejected (status 403)"},
		{http.StatusUnauthorized, "rejected (status 401)"},
		{http.StatusInternalServerError, "unexpected status 500"},
	} {
		status.Store(tc.status)
		err := p.ValidateCreds(context.Background(), fixtureCreds())
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("status %d: %v", tc.status, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("status %d: %v, want %q", tc.status, err, tc.want)
		}
	}
	before := requests.Load()
	if err := p.ValidateCreds(context.Background(), providers.ProviderCreds{Raw: map[string]string{credAccessKey: "fixture-access"}}); err == nil || requests.Load() != before {
		t.Fatalf("an empty secret key: %v, %d requests sent", err, requests.Load()-before)
	}
}
