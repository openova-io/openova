package operations

import (
	"context"
	"slices"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// ReasonHardeningApplied is the reason of a scan run started because the remediation of
// a hardening baseline ran on the machine.
const ReasonHardeningApplied = "hardening-applied"

// hardenAfterPatch returns the tasks of the patch Job of one machine: the patch, then the
// harden task when the policy names a hardening baseline in the mode enforce that has a
// profile for the machine. The harden task applies the remediation the content release of
// the baseline ships for the profile, the disabled rules left out. A baseline in the mode
// audit, or without a profile for the machine, adds nothing. A named baseline that does
// not exist gives a refusal message.
func (r *PatchRunReconciler) hardenAfterPatch(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, m *v1alpha1.Machine, patch Task) ([]Task, string, error) {
	tasks := []Task{patch}
	if p.Spec.HardeningBaselineRef == nil {
		return tasks, "", nil
	}
	u := newObject(v1alpha1.HardeningBaselineKind)
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: p.Spec.HardeningBaselineRef.Name}, u); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, MessageBaselineNotFound, nil
		}
		return nil, "", err
	}
	baseline, err := v1alpha1.HardeningBaselineFromUnstructured(u)
	if err != nil {
		return nil, "", err
	}
	id := ProfileFor(baseline, m)
	if !baseline.Spec.Enforces() || id == "" {
		return tasks, "", nil
	}
	args, err := r.Settings.SSHTaskArgs(runner.TaskHarden, run, m, id, baseline)
	if err != nil {
		return nil, err.Error(), nil
	}
	return append(tasks, Task{Name: runner.TaskHarden, Args: args}), "", nil
}

// patchFirst makes the first container of a Job of more than one task, the patch, its
// init container: the containers after it start only once the patch has succeeded, so
// a failed patch is never followed by the remediation. The Job then gets the deadline
// PatchHardenDeadlineSeconds, in which the patch and the remediation both fit.
func patchFirst(job *batchv1.Job) {
	spec := &job.Spec.Template.Spec
	if len(spec.Containers) < 2 {
		return
	}
	spec.InitContainers = []corev1.Container{spec.Containers[0]}
	spec.Containers = slices.Clone(spec.Containers[1:])
	deadline := PatchHardenDeadlineSeconds
	job.Spec.ActiveDeadlineSeconds = &deadline
}

// hardeningApplied starts the scans of a machine the remediation of a hardening baseline
// may have changed: every ScanPolicy with the profile hardening that selects the machine,
// in its namespace or the platform's, gets one scan run of the machine, so the hardening
// report shows the state after the remediation, whether it ended or was cut. A policy
// with the trigger patch-finished is left out when the target succeeded: the end of the
// patch run starts its scan, as it does only for a target that succeeded.
func (r *RunReconciler) hardeningApplied(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, targetSucceeded bool) error {
	if m == nil {
		return nil
	}
	namespaces := []string{m.Namespace}
	if m.Namespace != PlatformNamespace {
		namespaces = append(namespaces, PlatformNamespace)
	}
	for _, namespace := range namespaces {
		items, err := listOf(ctx, r.Client, v1alpha1.ScanPolicyKind, namespace)
		if err != nil {
			return err
		}
		for i := range items {
			sp, err := v1alpha1.ScanPolicyFromUnstructured(&items[i])
			if err != nil || !slices.Contains(sp.Spec.Profiles, v1alpha1.ProfileHardening) || targetSucceeded && sp.Spec.HasTrigger(v1alpha1.TriggerPatchFinished) {
				continue
			}
			probe := *sp
			probe.Spec.Triggers = []string{v1alpha1.TriggerMachineCreated}
			if !Selects(&probe, m) {
				continue
			}
			scan := &v1alpha1.MachineRun{
				ObjectMeta: metav1.ObjectMeta{Namespace: sp.Namespace, Name: RunName(sp.Name, string(sp.UID)+"/"+ReasonHardeningApplied+"/"+run.Name+"/"+string(m.UID), run.CreationTimestamp.Time)},
				Spec: v1alpha1.MachineRunSpec{
					Kind:        v1alpha1.RunKindScan,
					PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.ScanPolicyKind.Kind, Name: sp.Name},
					Targets:     []string{m.Namespace + "/" + m.Name},
					RequestedBy: v1alpha1.RequestedByController,
					Reason:      ReasonHardeningApplied,
				},
			}
			if err := createPolicyRun(ctx, r.Client, scan); err != nil {
				return err
			}
		}
	}
	return nil
}
