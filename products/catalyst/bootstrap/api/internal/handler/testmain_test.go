package handler

import (
	"os"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// pvcDirEnvs are the folders New() reads from the environment and, unset, puts under
// /var/lib/catalyst: the deployment store, the kubeconfigs and the jobs store.
var pvcDirEnvs = []string{"CATALYST_DEPLOYMENTS_DIR", "CATALYST_KUBECONFIGS_DIR", jobs.EnvDir}

// TestMain keeps every Handler that New() builds in this package off a shared disk.
//
// As a normal user /var/lib/catalyst cannot be created and New() falls back to memory.
// As root (the CI runner runs its jobs in root containers) it can, and then every New()
// of the test process shares one store: a test restores the records the tests before it
// saved and starts their background work. TestLoad_RejectsInvalidInputUnderConcurrency
// then counted the 10 deployments of TestLoad_TenConcurrentDeploymentsAreIsolated, and
// the reconciler tests raced the Phase-1 watch New() resumed for an earlier test's record.
//
// No user can create a folder under /dev/null, so New() falls back to memory for root
// too. A test that needs a store gives New() its own folder with t.Setenv.
func TestMain(m *testing.M) {
	for _, name := range pvcDirEnvs {
		if err := os.Setenv(name, "/dev/null/handler-tests/"+name); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
