// stale_provision_reap_test.go — #3898.
//
// The dedup collision path (startProvisioning) reaps an in-flight provision
// row that has gone stale — abandoned by a provisioning Pod crash/roll — so the
// in-flight guard in CreateProvisionIfAbsent (a look-up, and the unique key of
// the launch, which the reap removes) releases and the tenant can re-provision instead of wedging out of
// the #3376 funnel forever.
//
// The reap is only SAFE if the staleness threshold is strictly larger than the
// longest gap a HEALTHY workflow can leave between updated_at refreshes. The
// workflow stamps updated_at on every markStep / completeStep, and its longest
// step waits three times in a row, 17.5 minutes together (longestHealthyStep).
// If staleProvisionTimeout were ≤ that step, a perfectly healthy provision that
// happened to be mid-wait at the moment of a duplicate dispatch could be reaped
// out from under its own running goroutine — forking a second workflow and
// re-introducing the exact #3744 self-race the dedup exists to prevent.
//
// This test pins that invariant in code so a future tightening of the threshold
// can't silently re-open the race.

package handlers

import (
	"testing"
	"time"
)

// longestHealthyStep is the longest time a live runProvisioningWorkflow leaves
// its row untouched: the step of the vCluster waits for its HelmRelease (10
// minutes), its DNS (150 seconds) and its kubeconfig, one after the other. The
// step of an Application waits once, 10 minutes; its wait for the sign-in in
// front of that is longer and refreshes the row (TestSignInWaitRefreshesTheOrder).
// If a step grows, this value and staleProvisionTimeout must grow with it.
const longestHealthyStep = 10*time.Minute + 150*time.Second + vclusterKubeconfigWaitTimeout

func TestStaleProvisionTimeout_ExceedsLongestHealthyStep(t *testing.T) {
	// The margin covers a clock difference between the Pod that stamped
	// updated_at and the Pod that computes the cutoff.
	const margin = 10 * time.Minute
	if staleProvisionTimeout < longestHealthyStep+margin {
		t.Fatalf("staleProvisionTimeout (%s) must exceed the longest healthy step (%s) by at least %s; "+
			"otherwise the #3898 reaper could end a healthy provision in its wait and re-open the #3744 self-race",
			staleProvisionTimeout, longestHealthyStep, margin)
	}
}
