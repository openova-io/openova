package aws

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner/destroytest"
)

// TestWipe_ItsRequestDestroys_RealEngine: the request of the wipe carries every
// key that the module asks for, and a wipe while the secret store is silent
// says that no destroy ran.
func TestWipe_ItsRequestDestroys_RealEngine(t *testing.T) {
	const id, fqdn = "0a1b2c3d4e5f6071", "t01.omani.works"
	region := providers.RegionSpec{CloudRegion: "eu-west-1", ControlPlaneSize: "m6i.xlarge", WorkerSize: "m6i.xlarge", WorkerCount: 3}
	check := destroytest.Installed(t, provisioner.Request{Provider: Name, DeploymentID: id, SovereignFQDN: fqdn,
		Credentials: maps.Clone(fixtureCreds().Raw), Region: region.CloudRegion, ObjectStorageRegion: region.CloudRegion,
		ControlPlaneSize: region.ControlPlaneSize, WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount,
		Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: region.CloudRegion, ControlPlaneSize: region.ControlPlaneSize,
			WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount}}})

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answersNoPools(w, r) {
			_, _ = w.Write([]byte(emptyAnswer(strings.Trim(r.URL.Path, "/"), r.URL.Query().Get("Action"))))
		}
	}))
	t.Cleanup(cloud.Close)
	kept := leftoverEndpoint
	t.Cleanup(func() { leftoverEndpoint = kept })
	leftoverEndpoint = func(service, _ string) string { return cloud.URL + "/" + service }
	p := New()
	p.client, p.ec2 = onlyLocal(cloud.Client()), func(string) string { return cloud.URL }
	p.autoscaling = p.ec2
	p.iam = func() string { return cloud.URL + "/iam" }
	check(func() (*providers.WipeResult, error) {
		return p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: id, SovereignFQDN: fqdn, Creds: fixtureCreds(),
			Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{region}, Workdir: id}}, nil)
	})
}
