package operations

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// Eraser destroys one version of an entry of the key-value store of OpenBao, leaving
// every other version of it. A version or an entry that is already gone is not an error.
type Eraser interface {
	Destroy(ctx context.Context, path string, version int64) error
}

// Enrolled reports whether a Machine has been enrolled: a facts or enrol run that
// succeeded has pinned its host keys.
func Enrolled(m *v1alpha1.Machine) bool {
	return len(m.Status.HostKeys) > 0 || m.Status.PinnedFingerprint != nil
}

// EnrolLive reports whether run is an enrol run of the machine target that has not
// ended: while it lives it may still read the credential it was made with.
func EnrolLive(run *v1alpha1.MachineRun, target string) bool {
	return run.Spec.Kind == v1alpha1.RunKindEnrol && slices.Contains(run.Spec.Targets, target) && !testFinal(run.Status.Phase)
}

// eraseCredential destroys the one-time credential an enrol run was made with once the
// run has ended, whatever its outcome: the credential is used by one run only. The run
// names its version (spec.credentialVersion), so the credential of a later enrolment of
// the same machine stays. It is called on every reconcile of an ended enrol run until
// the run is deleted, so a destroy that failed is tried again; a destroy of a gone
// version succeeds.
func (r *RunReconciler) eraseCredential(ctx context.Context, run *v1alpha1.MachineRun) error {
	if run.Spec.Kind != v1alpha1.RunKindEnrol || !final(run.Status.Phase) {
		return nil
	}
	if r.Eraser == nil {
		return fmt.Errorf("erase the enrolment credential of MachineRun %s/%s: OpenBao is not configured", run.Namespace, run.Name)
	}
	for _, target := range run.Spec.Targets {
		ns, name, ok := strings.Cut(target, "/")
		if !ok {
			continue // the CRD's pattern refuses such a target; nothing was stored for it
		}
		if err := r.Eraser.Destroy(ctx, runner.EnrolSecret(runner.Ref{Namespace: ns, Name: name}), run.Spec.CredentialVersion); err != nil {
			return fmt.Errorf("erase version %d of the enrolment credential of %s: %w", run.Spec.CredentialVersion, target, err)
		}
	}
	return nil
}
