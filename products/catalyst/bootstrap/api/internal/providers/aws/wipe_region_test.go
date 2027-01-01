package aws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// A wipe through the engine's own Destroy runs tofu with the cloud region of
// the create, whether or not the record names it, and never with the first
// region of the cloud profile; a record that names another region stops it
// before any tofu command.
func TestWipe_DestroysInTheCreatedRegion(t *testing.T) {
	infra, err := filepath.Abs(filepath.Dir(moduleDir()))
	if err != nil {
		t.Fatal(err)
	}
	previous := provisioner.ProvidersDir
	provisioner.ProvidersDir = infra
	t.Cleanup(func() { provisioner.ProvidersDir = previous })
	variables := provisioner.OwnVariables
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) {
		return upstream.Variables{}, false, nil
	}
	t.Cleanup(func() { provisioner.OwnVariables = variables })

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answersNoPools(w, r) {
			_, _ = w.Write([]byte(emptyAnswer(strings.Trim(r.URL.Path, "/"), r.URL.Query().Get("Action"))))
		}
	}))
	t.Cleanup(cloud.Close)
	kept := leftoverEndpoint
	t.Cleanup(func() { leftoverEndpoint = kept })
	leftoverEndpoint = func(service, _ string) string { return cloud.URL + "/" + service }

	const id, created = "0a1b2c3d4e5f6071", "eu-west-1"
	region := func(name string) []providers.RegionSpec {
		return []providers.RegionSpec{{CloudRegion: name, ControlPlaneSize: "m6i.xlarge", WorkerSize: "m6i.xlarge", WorkerCount: 3}}
	}
	for name, tc := range map[string]struct {
		recorded providers.RecordedPlace
		refused  bool
	}{
		"the record names the region":     {recorded: providers.RecordedPlace{Regions: region(created), Workdir: id}},
		"the record names no region":      {},
		"the record names another region": {recorded: providers.RecordedPlace{Regions: region("us-east-1"), Workdir: id}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			work, bin := t.TempDir(), t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", work)
			t.Setenv("CATALYST_TF_PLUGIN_CACHE_DIR", t.TempDir())
			t.Setenv("CATALYST_TOFU_MODULE_PATH", filepath.Join(infra, Name))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\necho \"$1\" >> '" + bin + "/verbs'\n[ \"$1\" = destroy ] && [ -f tofu.auto.tfvars.json ] && cp tofu.auto.tfvars.json '" + bin + "/used.json'\nexit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0o700); err != nil { //nolint:gosec // a stand-in program of the test
				t.Fatal(err)
			}
			dir := filepath.Join(work, id)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			kept := `{"sovereign_fqdn":"t01.omani.works","catalyst_api_url":"https://console.parent.example/sovereign","regions":[{"code":"eu-west-1","cloud_region":"eu-west-1","role":"primary","control_plane_size":"m6i.xlarge","worker_size":"m6i.xlarge","worker_count":3}]}`
			if err := os.WriteFile(filepath.Join(dir, "tofu.auto.tfvars.json"), []byte(kept), 0o600); err != nil {
				t.Fatal(err)
			}

			p := New()
			p.client, p.ec2 = onlyLocal(cloud.Client()), func(string) string { return cloud.URL }
			p.autoscaling = p.ec2
			p.iam = func() string { return cloud.URL + "/iam" }
			res, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: id, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds(), Recorded: tc.recorded}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				_, ran := os.Stat(filepath.Join(bin, "verbs"))
				if res.TofuDestroyed || ran == nil || !strings.Contains(strings.Join(res.Errors, "\n"), "names [us-east-1]") {
					t.Fatalf("result %+v, tofu ran %t: want a refusal that names both regions", res, ran == nil)
				}
				return
			}
			if !res.TofuDestroyed {
				t.Fatalf("result %+v", res)
			}
			raw, err := os.ReadFile(filepath.Clean(filepath.Join(bin, "used.json")))
			if err != nil {
				t.Fatal(err)
			}
			var used struct {
				Regions []struct {
					CloudRegion string `json:"cloud_region"`
				} `json:"regions"`
			}
			if err := json.Unmarshal(raw, &used); err != nil {
				t.Fatal(err)
			}
			if len(used.Regions) != 1 || used.Regions[0].CloudRegion != created {
				t.Fatalf("the destroy ran in %+v, the create in %s", used.Regions, created)
			}
		})
	}
}
