package local

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner/destroytest"
)

// TestWipe_ItsRequestDestroys_RealEngine: the request of the wipe carries every
// key that the create had, the pair of the object storage included.
// A wipe while the secret store is silent says that no destroy ran.
func TestWipe_ItsRequestDestroys_RealEngine(t *testing.T) {
	addr := serve(t, deployment())
	region := providers.RegionSpec{CloudRegion: "local-1", ControlPlaneSize: "small", WorkerSize: "small", WorkerCount: 1}
	check := destroytest.Installed(t, provisioner.Request{Provider: Name, DeploymentID: testID, SovereignFQDN: testFQDN,
		Credentials: map[string]string{credRunnerSocket: addr}, Region: region.CloudRegion, ObjectStorageRegion: region.CloudRegion,
		ControlPlaneSize: region.ControlPlaneSize, WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount,
		Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: region.CloudRegion, ControlPlaneSize: region.ControlPlaneSize,
			WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount}}})
	given := creds(addr)
	given.Raw["object_storage_access_key"], given.Raw["object_storage_secret_key"] = destroytest.StorageID, destroytest.StorageSecret
	check(func() (*providers.WipeResult, error) {
		return New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: given,
			Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{region}, Workdir: testID}}, nil)
	})
}
