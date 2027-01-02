package givenserver

import (
	"context"
	"maps"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner/destroytest"
)

// TestWipe_ItsRequestDestroys_RealEngine: the request of the wipe carries every
// key that the module asks for, the pair of the object storage included.
// A wipe while the secret store is silent says that no destroy ran.
func TestWipe_ItsRequestDestroys_RealEngine(t *testing.T) {
	const fqdn = "sov.example.test"
	m := newStandIn(t)
	m.record, m.hasProgram = recordOf(testID, false), true
	given := m.creds()
	maps.Copy(given.Raw, map[string]string{fieldEndpoint: "https://s3.example.test", fieldRegion: "site-1", fieldBucket: "catalyst-example-bucket",
		fieldAccessKey: destroytest.StorageID, fieldSecretKey: destroytest.StorageSecret, fieldDisks: "/dev/disk/by-id/ata-one"})
	region := m.spec().Regions[0]
	check := destroytest.Installed(t, provisioner.Request{Provider: Name, DeploymentID: testID, SovereignFQDN: fqdn,
		Credentials: maps.Clone(given.Raw), Region: region.CloudRegion, ObjectStorageRegion: region.CloudRegion,
		ControlPlaneSize: region.ControlPlaneSize, WorkerSize: region.WorkerSize,
		Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: region.CloudRegion, Zone: region.Zone, ControlPlaneSize: region.ControlPlaneSize,
			WorkerSize: region.WorkerSize}}})

	p := adapter(t, newRegistry(t, "amd64", false))
	p.destroy = New().destroy
	check(func() (*providers.WipeResult, error) {
		return p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: fqdn, Creds: given,
			Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{region}, Workdir: testID}}, nil)
	})
}
