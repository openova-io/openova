package hetzner

import (
	"context"
	"maps"
	"testing"

	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner/destroytest"
)

// TestWipe_ItsRequestDestroys_RealEngine: the request of the wipe carries every
// key that the module asks for, the pair of the object storage included.
// A wipe while the secret store is silent says that no destroy ran.
func TestWipe_ItsRequestDestroys_RealEngine(t *testing.T) {
	const id, fqdn = "0a1b2c3d4e5f6071", "t01.omani.works"
	given := map[string]string{"hcloud_token": "made-up-token", "hcloud_project_id": "made-up-project"}
	region := providers.RegionSpec{CloudRegion: "fsn1", ControlPlaneSize: "cpx31", WorkerSize: "cpx41", WorkerCount: 3}
	check := destroytest.Installed(t, provisioner.Request{Provider: Name, DeploymentID: id, SovereignFQDN: fqdn,
		Credentials: maps.Clone(given), Region: region.CloudRegion, ObjectStorageRegion: "fsn1",
		ControlPlaneSize: region.ControlPlaneSize, WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount,
		Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: region.CloudRegion, ControlPlaneSize: region.ControlPlaneSize,
			WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount}}})

	previous := hcloudpurge.Transport
	hcloudpurge.Transport = &volumeCloud{}
	t.Cleanup(func() { hcloudpurge.Transport = previous })
	given["object_storage_access_key"], given["object_storage_secret_key"] = destroytest.StorageID, destroytest.StorageSecret
	given["object_storage_region"] = "fsn1"
	check(func() (*providers.WipeResult, error) {
		return New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: id, SovereignFQDN: fqdn,
			Creds:    providers.ProviderCreds{Raw: given},
			Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{region}, Workdir: id}}, nil)
	})
}
