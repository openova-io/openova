package crossregion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

const testRegion = "hel1-1"

func newSync(primary kubernetes.Interface, follower kubernetes.Interface, dyn dynamic.Interface, d *Deliveries) InputSync {
	return InputSync{
		DeploymentID: "dep-7902",
		Primary:      primary,
		Followers: []Follower{{Key: testRegion, Client: follower,
			Dynamic: func() (dynamic.Interface, error) { return dyn, nil }}},
		Copy:        plainCopy,
		Deliveries:  d,
		CallTimeout: testTimeout,
		Log:         quietLog(),
	}
}

// TestInputSync_CopiesEveryFollowerInput: each Secret of the table reaches
// the follower with the primary's value, a missing source is skipped, the
// primary is never written, and a pass that changes nothing records no
// delivery: the Receiver token of CTL-130 and the Git server's admin
// credential of CTL-801. The Keycloak admin Secrets are no longer copied
// (SEC-224): the follower keeps its own, which its secret store writes.
func TestInputSync_CopiesEveryFollowerInput(t *testing.T) {
	ctx := context.Background()
	primary, follower := kfake.NewSimpleClientset(), kfake.NewSimpleClientset()
	seedSecret(t, primary, "keycloak", "keycloak-admin", map[string]string{"admin-password": "primary"})
	seedSecret(t, primary, "keycloak", "catalyst-kc-master-admin-credentials", map[string]string{"master-realm-admin-password": "primary"})
	seedSecret(t, primary, helmwatch.FluxNamespace, "openova-org-tenants-git-auth", map[string]string{"username": "gitea_admin", "password": "primary-token"})
	seedSecret(t, primary, "gitea", "gitea-admin-secret", map[string]string{"username": "gitea_admin", "password": "primary"})
	seedSecret(t, follower, "gitea", "gitea-admin-secret", map[string]string{"username": "gitea_admin", "password": "follower-own"})
	seedSecret(t, primary, helmwatch.FluxNamespace, "gitea-webhook-token", map[string]string{"token": "primary"})
	// harbor-admin is not made on the primary yet: skipped, not an error.
	seedSecret(t, follower, "keycloak", "keycloak-admin", map[string]string{"admin-password": "follower-own"})
	seedSecret(t, follower, "keycloak", "catalyst-kc-master-admin-credentials", map[string]string{"master-realm-admin-password": "follower-own"})
	seedSecret(t, follower, "harbor", "harbor-admin", map[string]string{"HARBOR_ADMIN_PASSWORD": "follower-own"})
	_, _ = follower.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: helmwatch.FluxNamespace}}, metav1.CreateOptions{})

	d := &Deliveries{}
	sync := newSync(primary, follower, fakeRegion(t), d)
	sync.Run(ctx)

	for _, c := range []struct{ ns, name, key, want string }{
		// SEC-224: the Keycloak admin password reaches a follower through its
		// own secret store; this sync is never its second writer.
		{"keycloak", "keycloak-admin", "admin-password", "follower-own"},
		{"keycloak", "catalyst-kc-master-admin-credentials", "master-realm-admin-password", "follower-own"},
		{"gitea", "gitea-admin-secret", "password", "primary"},
		// CTL-801: the follower's source Secret holds the admin credential,
		// not the primary's token (a row of the primary's database).
		{helmwatch.FluxNamespace, "openova-org-tenants-git-auth", "password", "primary"},
		{helmwatch.FluxNamespace, "openova-org-tenants-git-auth", "username", "gitea_admin"},
		{helmwatch.FluxNamespace, "gitea-webhook-token", "token", "primary"},
		{"harbor", "harbor-admin", "HARBOR_ADMIN_PASSWORD", "follower-own"},
	} {
		if got, _ := secretValue(t, follower, c.ns, c.name, c.key); got != c.want {
			t.Errorf("follower %s/%s %s = %q, want %q", c.ns, c.name, c.key, got, c.want)
		}
	}
	if got, _ := secretValue(t, primary, "keycloak", "keycloak-admin", "admin-password"); got != "primary" {
		t.Errorf("the primary's keycloak-admin changed to %q: the primary is the source and is never written", got)
	}
	first := d.At("dep-7902", testRegion, "")
	if first.IsZero() {
		t.Fatalf("no delivery recorded although the follower's bytes changed")
	}
	if !d.At("dep-7902", testRegion, "harbor/harbor-admin").IsZero() {
		t.Errorf("a delivery is recorded for a Secret that was not copied")
	}

	// The same pass again: nothing changes, the delivery time stays.
	sync.Now = func() time.Time { return first.Add(time.Hour) }
	sync.Run(ctx)
	if got := d.At("dep-7902", testRegion, ""); !got.Equal(first) {
		t.Errorf("a pass that changed nothing moved the delivery time from %v to %v", first, got)
	}

	// One region: nothing to do, no panic.
	InputSync{DeploymentID: "one", Primary: primary, Copy: plainCopy, Deliveries: d, CallTimeout: testTimeout, Log: quietLog()}.Run(ctx)
}

// TestInputSync_FollowerGitCredentialIsTheAdminCredential_CTL801: each
// region's Git server has its own database (decision record 0027 R2). The
// follower gets the primary's admin credential, one value valid in every
// region, and its Flux source Secret is made of that credential's data only:
// none of the source's labels or annotations, and never the primary's token.
func TestInputSync_FollowerGitCredentialIsTheAdminCredential_CTL801(t *testing.T) {
	ctx := context.Background()
	primary, follower := kfake.NewSimpleClientset(), kfake.NewSimpleClientset()
	seedSecret(t, primary, helmwatch.FluxNamespace, "openova-org-tenants-git-auth", map[string]string{"username": "gitea_admin", "password": "primary-token"})
	seedSecret(t, primary, "gitea", "gitea-admin-secret", map[string]string{"username": "gitea_admin", "password": "the-admin-password"})
	_, _ = follower.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: helmwatch.FluxNamespace}}, metav1.CreateOptions{})
	_, _ = follower.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gitea"}}, metav1.CreateOptions{})
	var copied []*corev1.Secret
	sync := newSync(primary, follower, fakeRegion(t), &Deliveries{})
	sync.Copy = func(ctx context.Context, src *corev1.Secret, dst kubernetes.Interface, namespace string) (bool, error) {
		copied = append(copied, src)
		return plainCopy(ctx, src, dst, namespace)
	}
	sync.Run(ctx)

	for _, key := range []string{"username", "password"} {
		admin, _ := secretValue(t, follower, "gitea", "gitea-admin-secret", key)
		source, _ := secretValue(t, follower, helmwatch.FluxNamespace, "openova-org-tenants-git-auth", key)
		if admin == "" || source != admin {
			t.Errorf("follower %s: gitea-admin-secret %q, openova-org-tenants-git-auth %q: the source Secret must hold the admin credential", key, admin, source)
		}
	}
	found := false
	for _, s := range copied {
		if s.Name != "openova-org-tenants-git-auth" {
			continue
		}
		found = true
		if s.Namespace != helmwatch.FluxNamespace || len(s.Annotations) != 0 || len(s.Labels) != 1 || s.Labels["catalyst.openova.io/copied-from"] != "gitea.gitea-admin-secret" || s.Type != corev1.SecretTypeOpaque {
			t.Errorf("the derived copy carries %s/%s labels %v annotations %v type %q", s.Namespace, s.Name, s.Labels, s.Annotations, s.Type)
		}
	}
	if !found {
		t.Fatalf("openova-org-tenants-git-auth was not copied")
	}
}

func failedJob(name string, began time.Time, mutate func(*batchv1.Job)) *batchv1.Job {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "harbor", CreationTimestamp: metav1.NewTime(began),
			Labels: map[string]string{labelReleaseName: "bp-harbor", labelReleaseNamespace: helmwatch.FluxNamespace},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{Name: "admin", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "harbor-admin"}}}},
		}}},
		Status: batchv1.JobStatus{Failed: 4, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}},
	}
	if mutate != nil {
		mutate(job)
	}
	return job
}

// TestInputSync_RerunsJobsThatFailedBeforeTheirSecretArrived is #7902
// defect 5: the follower's Harbor setup Jobs failed on the follower's own
// admin password. After the primary's password arrives they are deleted and
// their release is asked for a fresh attempt. Everything else is left alone.
func TestInputSync_RerunsJobsThatFailedBeforeTheirSecretArrived(t *testing.T) {
	ctx := context.Background()
	primary, follower := kfake.NewSimpleClientset(), kfake.NewSimpleClientset()
	seedSecret(t, primary, "harbor", "harbor-admin", map[string]string{"HARBOR_ADMIN_PASSWORD": "primary"})
	seedSecret(t, follower, "harbor", "harbor-admin", map[string]string{"HARBOR_ADMIN_PASSWORD": "follower-own"})
	before := time.Now().Add(-time.Hour)

	jobs := []*batchv1.Job{
		failedJob("harbor-pull-robot-62d6ba9f", before, nil),
		failedJob("harbor-registry-projects-2cb40aa0", before, nil),
		// Reads another Secret.
		failedJob("other-secret", before, func(j *batchv1.Job) { j.Spec.Template.Spec.Volumes[0].Secret.SecretName = "something-else" }),
		// Not failed.
		failedJob("succeeded", before, func(j *batchv1.Job) {
			j.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
		}),
		// A Helm hook belongs to an attempt of its release.
		failedJob("hook", before, func(j *batchv1.Job) { j.Annotations = map[string]string{annotationHelmHook: "post-install"} }),
		// No release to create it again.
		failedJob("no-release", before, func(j *batchv1.Job) { j.Labels = nil }),
		// Reads the Secret through an env reference.
		failedJob("env-reader", before, func(j *batchv1.Job) {
			j.Spec.Template.Spec.Volumes = nil
			j.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Env: []corev1.EnvVar{{Name: "P", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "harbor-admin"}, Key: "HARBOR_ADMIN_PASSWORD"}}}}}}
		}),
	}
	for _, j := range jobs {
		if _, err := follower.BatchV1().Jobs("harbor").Create(ctx, j, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed Job %s: %v", j.Name, err)
		}
	}
	dyn := fakeRegion(t, readyRelease("bp-harbor"))
	d := &Deliveries{}
	sync := newSync(primary, follower, dyn, d)
	sync.Run(ctx)

	left := map[string]bool{}
	list, err := follower.BatchV1().Jobs("harbor").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list Jobs: %v", err)
	}
	for _, j := range list.Items {
		left[j.Name] = true
	}
	for _, gone := range []string{"harbor-pull-robot-62d6ba9f", "harbor-registry-projects-2cb40aa0", "env-reader"} {
		if left[gone] {
			t.Errorf("Job %s failed on the old password and is still there: nothing runs it again", gone)
		}
	}
	for _, kept := range []string{"other-secret", "succeeded", "hook", "no-release"} {
		if !left[kept] {
			t.Errorf("Job %s was deleted; it must be left alone", kept)
		}
	}
	ann := getRelease(t, dyn, "bp-harbor").GetAnnotations()
	token := ann[helmwatch.AnnotationReconcileRequestedAt]
	if token == "" || ann[helmwatch.AnnotationReconcileForceAt] != token || ann[helmwatch.AnnotationReconcileResetAt] != token {
		t.Fatalf("bp-harbor annotations = %v, want one retry token on all three: the release must create the deleted Jobs again", ann)
	}

	// A Job the release creates AFTER the delivery and that fails is a real
	// failure: it ran with the right password. It stays.
	if _, err := follower.BatchV1().Jobs("harbor").Create(ctx, failedJob("harbor-pull-robot-62d6ba9f", time.Now().Add(time.Minute), nil), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed new Job: %v", err)
	}
	sync.Run(ctx)
	if _, err := follower.BatchV1().Jobs("harbor").Get(ctx, "harbor-pull-robot-62d6ba9f", metav1.GetOptions{}); err != nil {
		t.Errorf("a Job that began after the Secret arrived was deleted (%v): its failure must stay visible", err)
	}
	if got := getRelease(t, dyn, "bp-harbor").GetAnnotations()[helmwatch.AnnotationReconcileRequestedAt]; got != token {
		t.Errorf("bp-harbor was asked for another attempt (%q → %q) by a pass that had nothing to run again", token, got)
	}
}

// stalledWithAttempt builds a stalled release whose failed attempt began at
// `began` and failed at `failed`.
func stalledWithAttempt(name string, began, failed time.Time) *unstructured.Unstructured {
	hr := release(name,
		cond("Ready", "False", "InstallFailed", failed),
		cond("Stalled", "True", "RetriesExceeded", failed),
	)
	_ = unstructured.SetNestedSlice(hr.Object, []any{
		map[string]any{"name": name, "status": "failed", "lastDeployed": began.UTC().Format(time.RFC3339)},
	}, "status", "history")
	return hr
}

func forceToken(t *testing.T, dyn dynamic.Interface, name string) string {
	t.Helper()
	return getRelease(t, dyn, name).GetAnnotations()[helmwatch.AnnotationReconcileForceAt]
}

// TestHealReleases covers the restart rule of #7902 defect 3.
func TestHealReleases(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	setup := func(t *testing.T, objs ...*unstructured.Unstructured) (InputSync, *Deliveries, dynamic.Interface) {
		t.Helper()
		dyn := fakeRegion(t, objs...)
		d := &Deliveries{}
		return newSync(nil, nil, dyn, d), d, dyn
	}

	t.Run("failed-after-the-database-secrets-and-before-the-admin-secret", func(t *testing.T) {
		// The fresh installation of 15 November: the database Secrets were
		// delivered, the follower's bp-keycloak then failed on HTTP 401,
		// and the admin Secret came three minutes later. The former rule
		// (failure time against the database-Secret delivery, on that pass
		// only) left it stalled for good.
		hubAt, failedAt, adminAt := now.Add(-40*time.Minute), now.Add(-10*time.Minute), now.Add(-7*time.Minute)
		sync, d, dyn := setup(t, stalledWithAttempt("bp-keycloak", failedAt.Add(-30*time.Minute), failedAt))
		d.Note("dep-7902", testRegion, "", hubAt)
		d.Note("dep-7902", testRegion, "keycloak/keycloak-admin", adminAt)
		sync.HealReleases(ctx, testRegion, dyn)
		first := forceToken(t, dyn, "bp-keycloak")
		if first == "" {
			t.Fatalf("the stalled release was not restarted after the admin Secret arrived: Flux never retries it, and seven releases depend on it")
		}
		ann := getRelease(t, dyn, "bp-keycloak").GetAnnotations()
		if ann[helmwatch.AnnotationReconcileRequestedAt] != first || ann[helmwatch.AnnotationReconcileResetAt] != first {
			t.Errorf("annotations = %v, want one token on requestedAt, resetAt and forceAt", ann)
		}
		// One restart per delivery.
		sync.HealReleases(ctx, testRegion, dyn)
		sync.HealReleases(ctx, testRegion, dyn)
		if got := forceToken(t, dyn, "bp-keycloak"); got != first {
			t.Errorf("the release was restarted again without a new delivery (%q → %q)", first, got)
		}
	})

	t.Run("attempt-began-before-the-delivery-and-failed-after-it", func(t *testing.T) {
		// A hook pod that started before the Secret arrived keeps the old
		// value and fails after the delivery.
		deliveredAt := now.Add(-20 * time.Minute)
		sync, d, dyn := setup(t, stalledWithAttempt("bp-keycloak", deliveredAt.Add(-10*time.Minute), deliveredAt.Add(15*time.Minute)))
		d.Note("dep-7902", testRegion, "", deliveredAt)
		sync.HealReleases(ctx, testRegion, dyn)
		if forceToken(t, dyn, "bp-keycloak") == "" {
			t.Errorf("a release whose attempt began before the delivery was not restarted")
		}
	})

	t.Run("attempt-began-after-the-delivery-is-a-real-failure", func(t *testing.T) {
		deliveredAt := now.Add(-60 * time.Minute)
		sync, d, dyn := setup(t, stalledWithAttempt("bp-newapi", deliveredAt.Add(10*time.Minute), deliveredAt.Add(40*time.Minute)))
		d.Note("dep-7902", testRegion, "", deliveredAt)
		sync.HealReleases(ctx, testRegion, dyn)
		if ann := getRelease(t, dyn, "bp-newapi").GetAnnotations(); len(ann) != 0 {
			t.Errorf("a release that failed with every input present was restarted (%v): its failure must stay visible", ann)
		}
	})

	t.Run("no-delivery-no-restart", func(t *testing.T) {
		sync, _, dyn := setup(t, stalledWithAttempt("bp-keycloak", now.Add(-time.Hour), now.Add(-30*time.Minute)))
		sync.HealReleases(ctx, testRegion, dyn)
		if ann := getRelease(t, dyn, "bp-keycloak").GetAnnotations(); len(ann) != 0 {
			t.Errorf("a stalled release was restarted although nothing was delivered (%v)", ann)
		}
	})

	t.Run("healthy-and-suspended-releases-untouched", func(t *testing.T) {
		suspended := stalledWithAttempt("bp-velero", now.Add(-time.Hour), now.Add(-50*time.Minute))
		_ = unstructured.SetNestedField(suspended.Object, true, "spec", "suspend")
		sync, d, dyn := setup(t, readyRelease("bp-grafana"), suspended)
		d.Note("dep-7902", testRegion, "", now.Add(-time.Minute))
		sync.HealReleases(ctx, testRegion, dyn)
		for _, name := range []string{"bp-grafana", "bp-velero"} {
			if ann := getRelease(t, dyn, name).GetAnnotations(); len(ann) != 0 {
				t.Errorf("%s gained annotations %v", name, ann)
			}
		}
	})

	t.Run("dropped-request-is-sent-again-when-the-dependency-is-ready", func(t *testing.T) {
		// helm-controller consumed the restart while a dependency was
		// re-rendering: lastHandledReconcileAt has the token, the reset
		// and the force were never handled.
		deliveredAt := now.Add(-20 * time.Minute)
		sync, d, dyn := setup(t, stalledWithAttempt("bp-keycloak", deliveredAt.Add(-10*time.Minute), deliveredAt.Add(-time.Minute)))
		d.Note("dep-7902", testRegion, "", deliveredAt)
		sync.HealReleases(ctx, testRegion, dyn)
		first := forceToken(t, dyn, "bp-keycloak")
		if first == "" {
			t.Fatalf("no first restart")
		}
		setStatus := func(reason, message string, stalled bool) {
			cur := getRelease(t, dyn, "bp-keycloak")
			_ = unstructured.SetNestedField(cur.Object, first, "status", "lastHandledReconcileAt")
			conds := []any{map[string]any{"type": "Ready", "status": "False", "reason": reason, "message": message,
				"lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}
			if stalled {
				conds = append(conds, cond("Stalled", "True", "RetriesExceeded", time.Now()))
			}
			_ = unstructured.SetNestedSlice(cur.Object, conds, "status", "conditions")
			updateRelease(t, dyn, cur)
		}

		setStatus("DependencyNotReady", "dependency 'flux-system/bp-postgres-shared' is not ready", false)
		sync.HealReleases(ctx, testRegion, dyn)
		if got := forceToken(t, dyn, "bp-keycloak"); got != first {
			t.Fatalf("a request was sent while the dependency was not ready (%q → %q): it would be dropped again", first, got)
		}

		setStatus("InstallFailed", "Failed to install after 2 attempt(s)", true)
		sync.HealReleases(ctx, testRegion, dyn)
		second := forceToken(t, dyn, "bp-keycloak")
		if second == first {
			t.Fatalf("the dropped request was not sent again once the dependency was ready: the release stays stalled for good")
		}

		cur := getRelease(t, dyn, "bp-keycloak")
		for _, f := range []string{"lastHandledReconcileAt", "lastHandledResetAt", "lastHandledForceAt"} {
			_ = unstructured.SetNestedField(cur.Object, second, "status", f)
		}
		updateRelease(t, dyn, cur)
		sync.HealReleases(ctx, testRegion, dyn)
		if got := forceToken(t, dyn, "bp-keycloak"); got != second {
			t.Errorf("a handled request was sent again (%q → %q)", second, got)
		}
	})
}

// harborRelease is bp-harbor of 19-harbor.yaml (target namespace harbor,
// five retries) stalled with an attempt that began at `began`.
func harborRelease(began, failed time.Time) *unstructured.Unstructured {
	hr := stalledWithAttempt("bp-harbor", began, failed)
	_ = unstructured.SetNestedField(hr.Object, "harbor", "spec", "targetNamespace")
	return hr
}

// externalSecretLists counts the Lists of ExternalSecrets the fake served.
func externalSecretLists(dyn *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == helmwatch.ExternalSecretGVR.Resource {
			n++
		}
	}
	return n
}

// TestHealReleases_SecretArrival covers rule 2: a database Secret the
// External Secrets operator writes into a follower (bp-postgres pushes it to
// the peer's store) arrives without the API, so no delivery is recorded for
// it. A release that used up its retries before it arrived is restarted once.
func TestHealReleases_SecretArrival(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	began, failed := now.Add(-50*time.Minute), now.Add(-40*time.Minute)
	ctx := context.Background()
	setup := func(t *testing.T, objs ...*unstructured.Unstructured) (InputSync, *time.Time, *dynamicfake.FakeDynamicClient) {
		t.Helper()
		dyn := fakeRegion(t, objs...)
		clock := now
		s := newSync(nil, nil, dyn, &Deliveries{})
		s.Now = func() time.Time { return clock }
		return s, &clock, dyn
	}
	untouched := func(t *testing.T, dyn dynamic.Interface, name string) {
		t.Helper()
		if ann := getRelease(t, dyn, name).GetAnnotations(); len(ann) != 0 {
			t.Errorf("%s was restarted (%v)", name, ann)
		}
	}

	t.Run("stalled-before-the-arrival-is-restarted-once", func(t *testing.T) {
		sync, _, dyn := setup(t, harborRelease(began, failed),
			externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false))
		sync.HealReleases(ctx, testRegion, dyn)
		if got, want := forceToken(t, dyn, "bp-harbor"), now.Format(time.RFC3339Nano); got != want {
			t.Fatalf("the release that ran out of retries before its database Secret arrived was not restarted: forceAt %q, want %q", got, want)
		}
	})

	t.Run("arrival-before-the-attempt-is-a-real-failure", func(t *testing.T) {
		sync, _, dyn := setup(t, harborRelease(began, failed),
			externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-60*time.Minute), "", false))
		sync.HealReleases(ctx, testRegion, dyn)
		untouched(t, dyn, "bp-harbor")
	})

	t.Run("a-suspended-release-is-not-restarted", func(t *testing.T) {
		hr := harborRelease(began, failed)
		_ = unstructured.SetNestedField(hr.Object, true, "spec", "suspend")
		sync, _, dyn := setup(t, hr,
			externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false))
		sync.HealReleases(ctx, testRegion, dyn)
		untouched(t, dyn, "bp-harbor")
	})

	t.Run("a-second-pass-does-not-restart-again", func(t *testing.T) {
		sync, clock, dyn := setup(t, harborRelease(began, failed),
			externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false))
		sync.HealReleases(ctx, testRegion, dyn)
		first := forceToken(t, dyn, "bp-harbor")
		if first == "" {
			t.Fatalf("no first restart")
		}
		*clock = now.Add(5 * time.Minute)
		sync.HealReleases(ctx, testRegion, dyn)
		if got := forceToken(t, dyn, "bp-harbor"); got != first {
			t.Errorf("the release was restarted again for the same arrival (%q → %q)", first, got)
		}
	})

	t.Run("v1-not-served-falls-back-to-v1beta1", func(t *testing.T) {
		es := externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false)
		es.SetAPIVersion(helmwatch.ExternalSecretGVRBeta.GroupVersion().String())
		sync, _, dyn := setup(t, harborRelease(began, failed), es)
		dyn.PrependReactor("list", helmwatch.ExternalSecretGVR.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetResource().Version == helmwatch.ExternalSecretGVR.Version {
				return true, nil, errors.New("the server could not find the requested resource")
			}
			return false, nil, nil
		})
		sync.HealReleases(ctx, testRegion, dyn)
		if forceToken(t, dyn, "bp-harbor") == "" {
			t.Errorf("an arrival read from the v1beta1 API did not restart the release")
		}
	})

	t.Run("no-list-of-external-secrets-restarts-nothing", func(t *testing.T) {
		sync, _, dyn := setup(t, harborRelease(began, failed),
			externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false))
		dyn.PrependReactor("list", helmwatch.ExternalSecretGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("connection refused")
		})
		sync.HealReleases(ctx, testRegion, dyn)
		untouched(t, dyn, "bp-harbor")
	})

	t.Run("the-latest-arrival-of-a-namespace-counts", func(t *testing.T) {
		sync, _, dyn := setup(t, harborRelease(began, failed))
		late := externalSecret("harbor", "harbor-database-secret", "Owner", "True", now.Add(-30*time.Minute), "", false)
		early := externalSecret("harbor", "harbor-core-secret", "Owner", "True", now.Add(-90*time.Minute), "", false)
		dyn.PrependReactor("list", helmwatch.ExternalSecretGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &unstructured.UnstructuredList{
				Object: map[string]any{"apiVersion": helmwatch.ExternalSecretGVR.GroupVersion().String(), "kind": "ExternalSecretList"},
				Items:  []unstructured.Unstructured{*late, *early},
			}, nil
		})
		sync.HealReleases(ctx, testRegion, dyn)
		if forceToken(t, dyn, "bp-harbor") == "" {
			t.Errorf("an earlier arrival listed after a later one hid the later one")
		}
	})

	t.Run("one-list-per-pass-and-none-without-a-stalled-release", func(t *testing.T) {
		gitea := stalledWithAttempt("bp-gitea", began, failed)
		sync, _, dyn := setup(t, harborRelease(began, failed), gitea, readyRelease("bp-grafana"))
		dyn.ClearActions()
		sync.HealReleases(ctx, testRegion, dyn)
		if n := externalSecretLists(dyn); n != 1 {
			t.Errorf("a pass with two stalled releases listed ExternalSecrets %d times, want 1", n)
		}
		calm, _, calmDyn := setup(t, readyRelease("bp-grafana"))
		calmDyn.ClearActions()
		calm.HealReleases(ctx, testRegion, calmDyn)
		if n := externalSecretLists(calmDyn); n != 0 {
			t.Errorf("a pass without a stalled release listed ExternalSecrets %d times, want 0", n)
		}
	})

	t.Run("a-release-without-a-target-namespace-reads-its-own", func(t *testing.T) {
		sync, _, dyn := setup(t, stalledWithAttempt("bp-gitea", began, failed),
			externalSecret(helmwatch.FluxNamespace, "gitea-admin", "Owner", "True", now.Add(-30*time.Minute), "", false))
		sync.HealReleases(ctx, testRegion, dyn)
		if forceToken(t, dyn, "bp-gitea") == "" {
			t.Errorf("a release without spec.targetNamespace did not see an arrival in its own namespace")
		}
	})
}

// TestHealReleases_SecretArrivalCombinations is every combination of the
// inputs of rule 2: a restart only for a stalled, running release whose
// attempt began before a Ready ExternalSecret (creationPolicy Owner or
// unset) of its target namespace, or mirrored into it by the reflector,
// arrived, and that was not restarted since.
func TestHealReleases_SecretArrivalCombinations(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	began, failed := now.Add(-50*time.Minute), now.Add(-40*time.Minute)
	ctx := context.Background()
	type place struct {
		namespace, mirrors  string
		autoEnabled, counts bool
	}
	places := map[string]place{
		"own":               {namespace: "harbor", counts: true},
		"reflected-auto":    {namespace: "databases", mirrors: "gitea, harbor", autoEnabled: true, counts: true},
		"reflected-no-auto": {namespace: "databases", mirrors: "gitea, harbor"},
		"other":             {namespace: "gitea"},
	}
	type arrival struct {
		ready string
		at    time.Time
		after bool
	}
	arrivals := map[string]arrival{
		"none":   {ready: "False", at: now.Add(-30 * time.Minute)},
		"before": {ready: "True", at: now.Add(-60 * time.Minute)},
		"after":  {ready: "True", at: now.Add(-30 * time.Minute), after: true},
	}
	for _, stalled := range []bool{true, false} {
		for _, suspended := range []bool{true, false} {
			for arrivalName, arr := range arrivals {
				for _, restarted := range []bool{true, false} {
					for where, p := range places {
						for _, policy := range []string{"Owner", "", "Merge"} {
							name := fmt.Sprintf("stalled=%t/suspended=%t/arrival=%s/restarted=%t/%s/policy=%q",
								stalled, suspended, arrivalName, restarted, where, policy)
							want := stalled && !suspended && arr.after && !restarted && p.counts && policy != "Merge"
							t.Run(name, func(t *testing.T) {
								hr := harborRelease(began, failed)
								if !stalled {
									_ = unstructured.SetNestedSlice(hr.Object, []any{cond("Ready", "True", "UpgradeSucceeded", failed)}, "status", "conditions")
								}
								if suspended {
									_ = unstructured.SetNestedField(hr.Object, true, "spec", "suspend")
								}
								initial := ""
								if restarted {
									initial = now.Add(-20 * time.Minute).Format(time.RFC3339Nano)
									hr.SetAnnotations(map[string]string{helmwatch.AnnotationReconcileForceAt: initial})
								}
								dyn := fakeRegion(t, hr, externalSecret(p.namespace, "harbor-database-secret", policy, arr.ready, arr.at, p.mirrors, p.autoEnabled))
								s := newSync(nil, nil, dyn, &Deliveries{})
								s.Now = func() time.Time { return now }
								s.HealReleases(ctx, testRegion, dyn)
								if got := forceToken(t, dyn, "bp-harbor") != initial; got != want {
									t.Errorf("restarted = %t, want %t", got, want)
								}
							})
						}
					}
				}
			}
		}
	}
}

// continuumTokenSecrets reads from the Continuum chart the Secret the writer
// region mounts (own), the one every other region mounts (copied) and the key.
func continuumTokenSecrets(t *testing.T) (own, copied, key string) {
	t.Helper()
	raw, err := os.ReadFile("../../../../../continuum/chart/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Continuum struct {
			Git struct {
				TokenSecret           struct{ Name, Key string }
				WriterTokenSecretName string
			}
		}
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	git := values.Continuum.Git
	if git.TokenSecret.Name == "" || git.TokenSecret.Key == "" || git.WriterTokenSecretName == "" || git.WriterTokenSecretName == git.TokenSecret.Name {
		t.Fatalf("the Continuum chart must name two different token Secrets and a key: %+v", git)
	}
	return git.TokenSecret.Name, git.WriterTokenSecretName, git.TokenSecret.Key
}

// TestInputSync_AFollowersContinuumGetsTheWritersGitToken: Continuum runs in
// every region and reads the writer's Git server with the Secret its chart
// names. A follower has no other source of it. Without the token a follower
// takes no part in a move of the Primary, which then waits twenty minutes.
func TestInputSync_AFollowersContinuumGetsTheWritersGitToken(t *testing.T) {
	own, copied, key := continuumTokenSecrets(t)
	const ns = "catalyst-system"
	ctx := context.Background()
	primary, follower := kfake.NewSimpleClientset(), kfake.NewSimpleClientset()
	seedSecret(t, primary, ns, own, map[string]string{key: "", "token": "the-control-planes-token", "url": "http://git", "admin-username": "a", "admin-password": "p"})
	if key == "token" {
		t.Errorf("Continuum mounts the key token of %s: the control plane's token", own)
	}
	if _, err := follower.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	sync := newSync(primary, follower, fakeRegion(t), &Deliveries{})
	var annotated bool
	sync.Copy = func(ctx context.Context, src *corev1.Secret, dst kubernetes.Interface, namespace string) (bool, error) {
		annotated = annotated || src.Name == copied && len(src.Annotations) != 0
		return plainCopy(ctx, src, dst, namespace)
	}
	setToken := func(value string) {
		t.Helper()
		src, err := primary.CoreV1().Secrets(ns).Get(ctx, own, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		src.Annotations = map[string]string{"helm.sh/hook": "pre-install", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled": "true"}
		src.Data[key] = []byte(value)
		if _, err := primary.CoreV1().Secrets(ns).Update(ctx, src, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// The chart creates the Secret empty and mints the token later: nothing
	// is copied before the mint, the pass after it delivers the token, and a
	// pass that finds the source empty again keeps the copy.
	sync.Run(ctx)
	if _, err := follower.CoreV1().Secrets(ns).Get(ctx, copied, metav1.GetOptions{}); err == nil {
		t.Errorf("an empty token was copied to the follower")
	}
	for _, value := range []string{"the-writers-token", ""} {
		setToken(value)
		sync.Run(ctx)
		got, err := follower.CoreV1().Secrets(ns).Get(ctx, copied, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("source token %q: %v", value, err)
		}
		// The token and nothing else: the source also holds the Git server's
		// admin password, and its annotations are hooks and a mirror of the
		// primary's chart.
		if len(got.Data) != 1 || string(got.Data[key]) != "the-writers-token" {
			t.Errorf("source token %q: the copy has %d keys, %s = %q, want the writer's token alone", value, len(got.Data), key, got.Data[key])
		}
		if annotated {
			t.Errorf("the copy carries the source's annotations")
		}
	}
	// A follower that holds the control plane's token from an earlier version
	// loses it with the next copy.
	old := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: copied, Namespace: ns}, Data: map[string][]byte{"token": []byte("the-control-planes-token")}}
	if _, err := follower.CoreV1().Secrets(ns).Update(ctx, old, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	setToken("the-writers-token")
	sync.Run(ctx)
	got, err := follower.CoreV1().Secrets(ns).Get(ctx, copied, metav1.GetOptions{})
	if err != nil || len(got.Data) != 1 || string(got.Data[key]) != "the-writers-token" {
		t.Errorf("the copy over an earlier one: %d keys (error %v), want Continuum's own token alone", len(got.Data), err)
	}
	// The name the follower's own platform chart looks for stays free: with a
	// token there it would never mint its own.
	if _, err := follower.CoreV1().Secrets(ns).Get(ctx, own, metav1.GetOptions{}); err == nil {
		t.Errorf("the follower holds %s/%s: its own platform chart would keep the writer's token after a promotion", ns, own)
	}
}

// TestInputSync_AChangeOfTheWriterKeepsEachRegionsOwnGitToken: after a
// follower became the writer and the writer a follower, each region still
// holds the token its own Git server minted, and the new follower holds the
// new writer's under the copy's name.
func TestInputSync_AChangeOfTheWriterKeepsEachRegionsOwnGitToken(t *testing.T) {
	own, copied, key := continuumTokenSecrets(t)
	const ns = "catalyst-system"
	ctx := context.Background()
	a, b := kfake.NewSimpleClientset(), kfake.NewSimpleClientset()
	seedSecret(t, a, ns, own, map[string]string{key: "token-of-a"})
	if _, err := b.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	want := func(when string, region kubernetes.Interface, name, value string) {
		t.Helper()
		if got, ok := secretValue(t, region, ns, name, key); got != value || !ok {
			t.Errorf("%s: %s = %q (exists %v), want %q", when, name, got, ok, value)
		}
	}

	newSync(a, b, fakeRegion(t), &Deliveries{}).Run(ctx)
	want("A writes", b, copied, "token-of-a")

	// B is promoted: its platform chart runs now and finds no token of its
	// own name, so it mints one. A pass that still takes A as the writer
	// leaves that token alone.
	if _, err := b.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: own, Namespace: ns},
		Data: map[string][]byte{key: []byte("token-of-b")}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("B cannot mint its own token: %v", err)
	}
	newSync(a, b, fakeRegion(t), &Deliveries{}).Run(ctx)
	want("B was promoted, a late pass", b, own, "token-of-b")

	newSync(b, a, fakeRegion(t), &Deliveries{}).Run(ctx)
	want("B writes", b, own, "token-of-b")
	want("B writes", a, copied, "token-of-b")
	want("B writes", a, own, "token-of-a")
}
