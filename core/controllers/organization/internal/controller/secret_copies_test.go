package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const copyMarker = "marker-value-of-a-secret"

func copiedSecret(ns, name, source string, marked bool, made time.Time) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(made), Annotations: map[string]string{}},
		Data:       map[string][]byte{"config": []byte(copyMarker)},
	}
	if source != "" {
		s.Annotations[copySourceAnnotation] = source
	}
	if marked {
		s.Annotations[copyMarkAnnotation] = "False"
	}
	return s
}

// A Secret of the copy's name that another program made is named in the
// Organization's status, and no value of it is in the status or in the log.
func TestReconcile_ForeignSecretIsNamedInTheStatus(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	const (
		file      = "tenant-acme-kubeconfig"
		foreign   = "was made by another program and is not written over"
		notFilled = "was never filled from it"
	)
	for _, tc := range []struct {
		name string
		objs []client.Object
		want []string // parts of the message; none: no condition
	}{
		{"no copy yet", nil, nil},
		{"both copies are the copier's", []client.Object{
			copiedSecret("flux-system", file, "acme/"+file, true, now.Add(-time.Hour)),
			copiedSecret("acme", "ghcr-pull", "flux-system/ghcr-pull", true, now.Add(-time.Hour))}, nil},
		{"a declared copy waits for its source", []client.Object{copiedSecret("flux-system", file, "acme/"+file, false, now.Add(-time.Minute))}, nil},
		{"a declared copy is never filled", []client.Object{copiedSecret("flux-system", file, "acme/"+file, false, now.Add(-time.Hour))},
			[]string{"flux-system/" + file, notFilled}},
		{"another program's access file", []client.Object{copiedSecret("flux-system", file, "", false, now)}, []string{"flux-system/" + file, foreign}},
		{"another program's pull login", []client.Object{copiedSecret("acme", "ghcr-pull", "", false, now)}, []string{"acme/ghcr-pull", foreign}},
		{"a copy of another source", []client.Object{copiedSecret("acme", "ghcr-pull", "elsewhere/ghcr-pull", true, now)}, []string{"acme/ghcr-pull", foreign}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _, _ := makeReconciler(t, append([]client.Object{sampleOrg()}, tc.objs...)...)
			r.Now = func() time.Time { return now }
			var out strings.Builder
			r.Log = funcr.New(func(prefix, args string) { out.WriteString(prefix + args + "\n") }, funcr.Options{Verbosity: 10})
			_, err := r.Reconcile(log.IntoContext(context.Background(), r.Log), ctrl.Request{NamespacedName: client.ObjectKey{Name: "acme"}})
			if err != nil {
				t.Fatal(err)
			}
			got := getAcme(t, r)
			message := ""
			for _, c := range got.Status.Conditions {
				if c.Type == secretCopiesCondition {
					message = c.Message
					if c.Status != "False" || c.Reason != "SecretOfAnotherProgram" {
						t.Errorf("condition %+v", c)
					}
				}
			}
			if (message != "") != (len(tc.want) > 0) {
				t.Errorf("message %q, want parts %q", message, tc.want)
			}
			for _, part := range tc.want {
				if !strings.Contains(message, part) {
					t.Errorf("message %q lacks %q", message, part)
				}
			}
			status, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{copyMarker, base64.StdEncoding.EncodeToString([]byte(copyMarker))} {
				if strings.Contains(string(status), value) || strings.Contains(out.String(), value) {
					t.Errorf("the value of a Secret is in the status or in the log")
				}
			}
			if out.Len() == 0 {
				t.Error("no log was read: the search for the value proves nothing")
			}
		})
	}
}

// An Organization that is otherwise complete is looked at again while a Secret of
// another program stands there or a declared copy waits, and not otherwise.
func TestReconcile_LooksAgainForAMissingCopy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		s     *corev1.Secret
		again bool
	}{
		{"the copier's copy", copiedSecret("acme", "ghcr-pull", "flux-system/ghcr-pull", true, time.Now()), false},
		{"another program's Secret", copiedSecret("acme", "ghcr-pull", "", false, time.Now()), true},
		{"a declared copy that waits", copiedSecret("acme", "ghcr-pull", "flux-system/ghcr-pull", false, time.Now()), true},
	} {
		org := sampleOrg()
		objs := append([]client.Object{org, tc.s, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}, readyVClusterHR("acme"),
			boundaryLimitRange("acme"), boundaryResourceQuota("acme"), platformResourceQuota("acme")}, append(ownerGrantsOf(org), ownerBindingsOf(org)...)...)
		r, _, _ := makeReconciler(t, objs...)
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "acme"}})
		if err != nil {
			t.Fatal(err)
		}
		if (res.RequeueAfter != 0) != tc.again {
			t.Errorf("%s: the next look comes after %s, want one: %t", tc.name, res.RequeueAfter, tc.again)
		}
	}
}

// secretReads refuses every read of a Secret that asks for more than metadata.
type secretReads struct {
	client.Client
	t *testing.T
}

func (s secretReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, whole := obj.(*metav1.PartialObjectMetadata); !whole {
		s.t.Errorf("the check reads %T %s, want its metadata only", obj, key)
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

func TestSecretCopiesReadsMetadataOnly(t *testing.T) {
	t.Parallel()
	r, _, _ := makeReconciler(t, copiedSecret("acme", "ghcr-pull", "", false, time.Now()))
	r.PodReader = secretReads{r.Client, t}
	if conds, _ := r.secretCopiesNotInPlace(context.Background(), "acme"); len(conds) != 1 {
		t.Fatal("the foreign Secret was not found")
	}
}
