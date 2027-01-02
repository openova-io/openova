package huawei

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner/destroytest"
)

const engineInstallation = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: ` + testDomain + `, authURL: "", insecureTLS: true}
  regions:
    - {code: ` + testRegion + `, label: Region 1, location: Test, zones: [` + testZone + `], defaultZone: ` + testZone + `}
  compute:
    image: 00000000-0000-4000-8000-000000000002
    flavors:
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
  registry:
    mirrorEndpoint: "http://192.0.2.10:5000"
`

// TestWipe_ItsRequestDestroys_RealEngine: the request of the wipe carries every
// key that the module asks for.
// A wipe while the secret store is silent says that no destroy ran.
func TestWipe_ItsRequestDestroys_RealEngine(t *testing.T) {
	list, read := provisioner.ListInstallations, provisioner.ReadInstallation
	t.Cleanup(func() { provisioner.ListInstallations, provisioner.ReadInstallation = list, read })
	provisioner.WireInstallations(func(context.Context) ([][]byte, error) { return [][]byte{[]byte(engineInstallation)}, nil })
	region := providers.RegionSpec{CloudRegion: testRegion, ControlPlaneSize: "m7n.xlarge.8", WorkerSize: "m7n.xlarge.8", WorkerCount: 3}
	check := destroytest.Installed(t, provisioner.Request{Provider: Name, Installation: "test-installation", DeploymentID: owA, SovereignFQDN: owFQDN,
		Credentials: map[string]string{"access_key": "made-up-id", "secret_key": "made-up-secret", "project_id": "proj", "region": testRegion},
		Region:      region.CloudRegion, ObjectStorageRegion: region.CloudRegion,
		ControlPlaneSize: region.ControlPlaneSize, WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount,
		Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: region.CloudRegion, ControlPlaneSize: region.ControlPlaneSize,
			WorkerSize: region.WorkerSize, WorkerCount: region.WorkerCount}}})

	owServe(t, &owCloud{t: t, may: "A"})
	check(func() (*providers.WipeResult, error) {
		return New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN,
			Creds: providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "made-up-id", "secret_key": "made-up-secret",
				"project_id": "proj", provisioner.InstallationSetting: "test-installation"})},
			Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{region}, Workdir: owA}}, nil)
	})
}
