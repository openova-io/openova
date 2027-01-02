package intent

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// appWith is the Application name with its parameter orgDomain set to value.
func appWith(t *testing.T, name, value string) *unstructured.Unstructured {
	t.Helper()
	o := app(t, name)
	if err := unstructured.SetNestedField(o.Object, value, "spec", "parameters", "orgDomain"); err != nil {
		t.Fatal(err)
	}
	return o
}

func (w *recordWorld) marked(t *testing.T) bool {
	t.Helper()
	done, err := w.d.Records.standing(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func (w *recordWorld) standing(t *testing.T, live ...*unstructured.Unstructured) (bool, error) {
	t.Helper()
	return RecordStanding(context.Background(), w.d, "acme", live)
}

// What stands is recorded once, from the repository and from the cluster, and
// nothing that comes later: the values of a file pushed afterwards stay a
// person's. A file that cannot be read as an Application stops nothing.
func TestRecordStanding_OnceWhatStands(t *testing.T) {
	w := newRecordWorld(t)
	putFile(t, w.f, appWith(t, "web", "in-git"))
	w.f.Put(testRepo, ApplicationPath("broken"), []byte("spec: [not: an\n"))
	foreign, seeded := appWith(t, "foreign", "x"), appWith(t, "seeded", "x")
	foreign.SetNamespace("globex")
	seeded.SetLabels(map[string]string{BootstrapOwnedLabel: "true"})
	live := []*unstructured.Unstructured{appWith(t, "web", "in-cluster"), appWith(t, "only-live", "in-cluster"), foreign, seeded}

	if now, err := w.standing(t, live...); err != nil || !now || !w.marked(t) {
		t.Fatalf("recorded=%v err=%v marked=%v", now, err, w.marked(t))
	}
	blueprint, _, _ := unstructured.NestedString(app(t, "web").Object, "spec", "blueprintRef", "name")
	for name, digests := range map[string][]string{
		"web":       {validate.BlueprintDigest(blueprint), digestOf(t, "orgDomain", "in-git"), digestOf(t, "orgDomain", "in-cluster")},
		"only-live": {validate.BlueprintDigest(blueprint), digestOf(t, "orgDomain", "in-cluster")},
	} {
		for _, digest := range digests {
			if _, ok := w.record(t, name)[digest]; !ok {
				t.Errorf("%s: what stood is not recorded: %v", name, w.record(t, name))
			}
		}
	}
	for _, name := range []string{"foreign", "seeded", "broken"} {
		if rec := w.record(t, name); rec != nil {
			t.Errorf("%s has a record: %v", name, rec)
		}
	}

	before := w.record(t, "web")
	putFile(t, w.f, appWith(t, "web", "later"))
	putFile(t, w.f, appWith(t, "late", "later"))
	if now, err := w.standing(t, appWith(t, "late", "later")); err != nil || now {
		t.Errorf("a second pass: recorded=%v err=%v", now, err)
	}
	if !maps.Equal(w.record(t, "web"), before) || w.record(t, "late") != nil {
		t.Error("a second pass recorded what came later")
	}
}

// A pass that fails leaves the word out that all is recorded, and the next one
// completes it without losing or doubling what is there.
func TestRecordStanding_HalfDoneIsNotDone(t *testing.T) {
	w := newRecordWorld(t)
	putFile(t, w.f, appWith(t, "a", "v"))
	putFile(t, w.f, appWith(t, "b", "v"))
	refused := true
	w.cluster.PrependReactor("create", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		cm := action.(clienttesting.CreateAction).GetObject().(*corev1.ConfigMap)
		if refused && cm.Name == validate.RecordName("acme", "b") {
			return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), cm.Name, nil)
		}
		return false, nil, nil
	})
	if now, err := w.standing(t); err == nil || now || w.marked(t) {
		t.Fatalf("a failed pass: recorded=%v err=%v marked=%v", now, err, w.marked(t))
	}
	first := w.record(t, "a")
	if len(first) == 0 {
		t.Fatal("the pass did not get as far as the second Application")
	}
	refused = false
	if now, err := w.standing(t); err != nil || !now || !w.marked(t) {
		t.Fatalf("the next pass: recorded=%v err=%v marked=%v", now, err, w.marked(t))
	}
	if !maps.Equal(w.record(t, "a"), first) || len(w.record(t, "b")) == 0 {
		t.Errorf("after the next pass a=%v b=%v", w.record(t, "a"), w.record(t, "b"))
	}
}

// Without the repository's list nothing is known to be complete; without a
// repository there is nothing to record. Both hold for a new Organization.
func TestRecordStanding_RepositoryUnreadableOrMissing(t *testing.T) {
	w := newRecordWorld(t)
	git := w.d.Git
	w.d.Git = listFails{git, gitwrite.ErrUnavailable}
	if now, err := w.standing(t, appWith(t, "web", "v")); !errors.Is(err, gitwrite.ErrUnavailable) || now || w.marked(t) {
		t.Errorf("Git is away: recorded=%v err=%v marked=%v", now, err, w.marked(t))
	}
	w.d.Git = listFails{git, gitwrite.ErrNotFound}
	if now, err := w.standing(t); err != nil || !now || !w.marked(t) {
		t.Errorf("no repository: recorded=%v err=%v marked=%v", now, err, w.marked(t))
	}
	w.d.Records = nil
	if now, err := w.standing(t); err != nil || now {
		t.Errorf("an API without records: recorded=%v err=%v", now, err)
	}
}

type listFails struct {
	gitwrite.Writer
	err error
}

func (g listFails) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, g.err
}

// Copies of the API that record at once all end well with one result, and one
// whose list is older than the word that all is recorded writes nothing.
func TestRecordStanding_TwoAtOnce(t *testing.T) {
	w := newRecordWorld(t)
	for _, name := range []string{"a", "b", "c"} {
		putFile(t, w.f, appWith(t, name, "v"))
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := RecordStanding(context.Background(), w.d, "acme", nil); err != nil {
				t.Errorf("one of several passes: %v", err)
			}
		})
	}
	wg.Wait()
	for _, name := range []string{"a", "b", "c"} {
		if _, ok := w.record(t, name)[digestOf(t, "orgDomain", "v")]; !ok || !w.marked(t) {
			t.Errorf("%s: %v, marked=%v", name, w.record(t, name), w.marked(t))
		}
	}

	w = newRecordWorld(t)
	putFile(t, w.f, appWith(t, "late", "v"))
	looks := 0
	w.cluster.PrependReactor("get", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() != validate.StandingRecordName("acme") {
			return false, nil, nil
		}
		if looks++; looks == 1 {
			return false, nil, nil // not there yet when the pass begins
		}
		return true, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: validate.StandingRecordName("acme")}}, nil
	})
	if now, err := w.standing(t); err != nil || now || w.record(t, "late") != nil {
		t.Errorf("a pass that another one overtook: recorded=%v err=%v record=%v", now, err, w.record(t, "late"))
	}
}
