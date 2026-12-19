package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

const ftNamespace = "vm-migration-system"

// ftController stands for the controller: each pause lets it write the
// Ready condition the case gives for that pause.
type ftController struct {
	t      *testing.T
	c      client.Client
	ready  func(pause int, generation int64) *metav1.Condition
	pauses int
	cancel bool
}

func (f *ftController) sleep(ctx context.Context, _ time.Duration) error {
	f.pauses++
	if f.cancel {
		return context.Canceled
	}
	list := &migrationv1alpha1.SourceProviderList{}
	if err := f.c.List(ctx, list, client.InNamespace(ftNamespace)); err != nil {
		f.t.Fatalf("list: %v", err)
	}
	for i := range list.Items {
		sp := &list.Items[i]
		if f.ready == nil || !sp.DeletionTimestamp.IsZero() {
			continue
		}
		if c := f.ready(f.pauses, sp.Generation); c != nil {
			meta.SetStatusCondition(&sp.Status.Conditions, *c)
			if err := f.c.Status().Update(ctx, sp); err != nil {
				f.t.Fatalf("status update: %v", err)
			}
		}
	}
	return nil
}

func ftReady(status metav1.ConditionStatus, reason string, generation int64) *metav1.Condition {
	return &metav1.Condition{Type: migrationv1alpha1.ConditionReady, Status: status, Reason: reason,
		Message: "fixture", ObservedGeneration: generation}
}

// ftRun runs the function test against a fake cluster and returns its exit
// code, its output, the controller stand-in and the SourceProviders left.
func ftRun(t *testing.T, args []string, env map[string]string, funcs interceptor.Funcs,
	ready func(int, int64) *metav1.Condition, cancel bool) (int, string, *ftController, int) {
	t.Helper()
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&migrationv1alpha1.SourceProvider{}).
		WithInterceptorFuncs(funcs).Build()
	ctl := &ftController{t: t, c: c, ready: ready, cancel: cancel}
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return start.Add(time.Duration(ctl.pauses) * functionTestInterval) }
	var out bytes.Buffer
	code := runFunctionTest(context.Background(), args, func(k string) string { return env[k] }, &out,
		functionTestDeps{client: func() (client.Client, error) { return c, nil }, now: now, sleep: ctl.sleep})
	left := &migrationv1alpha1.SourceProviderList{}
	if err := c.List(context.Background(), left, client.InNamespace(ftNamespace)); err != nil {
		t.Fatal(err)
	}
	return code, out.String(), ctl, len(left.Items)
}

var ftArgs = []string{"--pass-line", "FUNCTION-TEST pass bp-vm-migration {reason}", "--fail-line", "FUNCTION-TEST fail bp-vm-migration {reason}"}

var ftEnv = map[string]string{"POD_NAMESPACE": ftNamespace}

func TestFunctionTest_PassesWhenTheControllerMarksTheProviderReadyAndRemovesIt(t *testing.T) {
	ready := func(pause int, gen int64) *metav1.Condition {
		if pause == 1 {
			return ftReady(metav1.ConditionFalse, "Pending", gen)
		}
		return ftReady(metav1.ConditionTrue, "Ready", gen)
	}
	code, out, ctl, left := ftRun(t, ftArgs, ftEnv, interceptor.Funcs{}, ready, false)
	if code != 0 || !strings.HasPrefix(out, "FUNCTION-TEST pass bp-vm-migration the controller made the image SourceProvider vm-migration-system/function-test-") {
		t.Fatalf("code %d, output %q", code, out)
	}
	if ctl.pauses != 2 || left != 0 {
		t.Fatalf("pauses %d, SourceProviders left %d; want 2 and 0", ctl.pauses, left)
	}
}

func TestFunctionTest_CreatesAnImageProviderInTheNamespace(t *testing.T) {
	var made *migrationv1alpha1.SourceProvider
	funcs := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if sp, ok := obj.(*migrationv1alpha1.SourceProvider); ok {
			made = sp.DeepCopy()
		}
		return c.Create(ctx, obj, opts...)
	}}
	ready := func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) }
	if code, out, _, _ := ftRun(t, append([]string{"--namespace", ftNamespace}, ftArgs...), nil, funcs, ready, false); code != 0 {
		t.Fatalf("code %d, output %q", code, out)
	}
	if made == nil || made.Spec.Type != migrationv1alpha1.SourceProviderTypeImage || made.Namespace != ftNamespace ||
		made.GenerateName != functionTestPrefix || made.Spec.URL != "" {
		t.Fatalf("made %+v; want an image SourceProvider named %s* in %s and nothing else", made, functionTestPrefix, ftNamespace)
	}
}

func TestFunctionTest_FailuresNameTheirCauseAndRemoveTheProvider(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "migration.openova.io", Resource: "sourceproviders"}, "x", errors.New("no"))
	cases := []struct {
		name   string
		ready  func(int, int64) *metav1.Condition
		funcs  interceptor.Funcs
		cancel bool
		code   int
		want   string
		left   int
	}{
		{name: "no condition", code: 1, want: "is Ready: not within 3m0s; last state: no Ready condition"},
		{name: "not ready", code: 1,
			ready: func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionFalse, "InvalidSpec", gen) },
			want:  "last state: Ready=False reason InvalidSpec for generation 0 of 0: fixture"},
		{name: "ready for another generation", code: 1,
			ready: func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen+1) },
			want:  "last state: Ready=True reason Ready for generation 1 of 0: fixture"},
		{name: "create refused", code: 1,
			funcs: interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return forbidden }},
			want:  "create an image SourceProvider in vm-migration-system: sourceproviders.migration.openova.io \"x\" is forbidden"},
		{name: "remove refused", code: 1, left: 1,
			ready: func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) },
			funcs: interceptor.Funcs{Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return forbidden }},
			want:  "remove SourceProvider function-test-"},
		{name: "never gone", code: 1, left: 1,
			ready: func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) },
			funcs: interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				obj.SetFinalizers([]string{"migration.openova.io/held"})
				return c.Create(ctx, obj, opts...)
			}},
			want: "is gone: not within 3m0s; last state: still present"},
		{name: "cancelled", code: 1, cancel: true, want: "is Ready: context canceled; last state: no Ready condition"},
		{name: "the Ready read fails", code: 1,
			funcs: interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("etcdserver: request timed out")
			}},
			want: "is Ready: not within 3m0s; last state: etcdserver: request timed out"},
		{name: "the removal read fails", code: 1,
			ready: func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) },
			funcs: ftReadFailsAfterTheDelete(),
			want:  "is gone: not within 3m0s; last state: etcdserver: request timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, _, left := ftRun(t, ftArgs, ftEnv, tc.funcs, tc.ready, tc.cancel)
			if code != tc.code || !strings.HasPrefix(out, "FUNCTION-TEST fail bp-vm-migration ") || !strings.Contains(out, tc.want) {
				t.Fatalf("code %d, output %q; want code %d and a fail line with %q", code, out, tc.code, tc.want)
			}
			if left != tc.left {
				t.Fatalf("SourceProviders left %d, want %d; output %q", left, tc.left, out)
			}
		})
	}
}

// ftReadFailsAfterTheDelete lets every read pass until the SourceProvider is
// deleted, and then fails each one.
func ftReadFailsAfterTheDelete() interceptor.Funcs {
	deleted := false
	return interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = true
			return c.Delete(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if deleted {
				return errors.New("etcdserver: request timed out")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
}

// TestFunctionTest_AProviderAlreadyGoneCountsAsRemoved: a removal answered
// NotFound because the provider is already gone is a removal.
func TestFunctionTest_AProviderAlreadyGoneCountsAsRemoved(t *testing.T) {
	ready := func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) }
	funcs := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if err := c.Delete(ctx, obj, opts...); err != nil {
			return err
		}
		return apierrors.NewNotFound(schema.GroupResource{Group: "migration.openova.io", Resource: "sourceproviders"}, obj.GetName())
	}}
	code, out, _, left := ftRun(t, ftArgs, ftEnv, funcs, ready, false)
	if code != 0 || !strings.HasPrefix(out, "FUNCTION-TEST pass bp-vm-migration ") || left != 0 {
		t.Fatalf("code %d, output %q, SourceProviders left %d; want a pass and none left", code, out, left)
	}
}

// TestFunctionTest_NoClientFailsWithItsCause: without a client nothing is
// made and the fail line names why.
func TestFunctionTest_NoClientFailsWithItsCause(t *testing.T) {
	var out bytes.Buffer
	pauses := 0
	deps := functionTestDeps{
		client: func() (client.Client, error) {
			return nil, errors.New("kubernetes client configuration: no in-cluster config")
		},
		now:   func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
		sleep: func(context.Context, time.Duration) error { pauses++; return nil },
	}
	code := runFunctionTest(context.Background(), ftArgs, func(k string) string { return ftEnv[k] }, &out, deps)
	if want := "FUNCTION-TEST fail bp-vm-migration kubernetes client configuration: no in-cluster config\n"; code != 1 || out.String() != want || pauses != 0 {
		t.Fatalf("code %d, output %q, pauses %d; want 1, %q and no pause", code, out.String(), pauses, want)
	}
}

func TestFunctionTest_RefusesWrongFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{name: "no lines", args: []string{"--namespace", ftNamespace}, env: ftEnv, want: "--pass-line and --fail-line are required, each with {reason} in it"},
		{name: "a line without the reason", args: []string{"--pass-line", "FUNCTION-TEST pass bp-vm-migration", "--fail-line", "FUNCTION-TEST fail bp-vm-migration {reason}"}, env: ftEnv, want: "each with {reason} in it"},
		{name: "a fail line without the reason", args: []string{"--pass-line", "FUNCTION-TEST pass bp-vm-migration {reason}", "--fail-line", "FUNCTION-TEST fail bp-vm-migration"}, env: ftEnv, want: "each with {reason} in it"},
		{name: "no namespace", args: ftArgs, want: "no namespace: set --namespace or POD_NAMESPACE"},
		{name: "wait too short", args: append([]string{"--wait", "500ms"}, ftArgs...), env: ftEnv, want: "--wait 500ms is outside 1s to 1h"},
		{name: "wait too long", args: append([]string{"--wait", "2h"}, ftArgs...), env: ftEnv, want: "--wait 2h0m0s is outside 1s to 1h"},
		{name: "extra argument", args: append(append([]string{}, ftArgs...), "extra"), env: ftEnv, want: "unexpected arguments [\"extra\"]"},
		{name: "unknown flag", args: []string{"--bogus"}, env: ftEnv, want: "flag provided but not defined: -bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, ctl, left := ftRun(t, tc.args, tc.env, interceptor.Funcs{}, nil, false)
			if code != 2 || !strings.Contains(out, tc.want) || ctl.pauses != 0 || left != 0 {
				t.Fatalf("code %d, output %q, pauses %d, left %d; want 2 with %q and nothing made", code, out, ctl.pauses, left, tc.want)
			}
		})
	}
}

func TestFunctionTest_PauseEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pause(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("pause = %v, want context.Canceled", err)
	}
	if err := pause(context.Background(), time.Nanosecond); err != nil {
		t.Fatalf("pause = %v, want nil", err)
	}
}
