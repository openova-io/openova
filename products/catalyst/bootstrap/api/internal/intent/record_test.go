package intent

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

type recordWorld struct {
	f       *flux
	d       Deps
	cluster *fake.Clientset
	now     time.Time
}

func newRecordWorld(t *testing.T) *recordWorld {
	t.Helper()
	f, _, d := newAppTest(t, nil)
	w := &recordWorld{f: f, cluster: fake.NewSimpleClientset(), now: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	d.Records = &ApplicationRecords{Namespace: "platform", Now: func() time.Time { return w.now },
		Client: func() (kubernetes.Interface, error) { return w.cluster, nil }}
	w.d = d
	return w
}

// record is the record of an Application of acme, nil without one.
func (w *recordWorld) record(t *testing.T, name string) map[string]string {
	t.Helper()
	cm, err := w.cluster.CoreV1().ConfigMaps("platform").Get(context.Background(), validate.RecordName("acme", name), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

func (w *recordWorld) create(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	if _, err := CreateApplications(context.Background(), w.d, "acme", []*unstructured.Unstructured{obj}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
}

func (w *recordWorld) update(t *testing.T, name string, params map[string]interface{}) error {
	t.Helper()
	_, err := UpdateApplication(context.Background(), w.d, "acme", name, "", func(o *unstructured.Unstructured) error {
		for k, v := range params {
			if err := unstructured.SetNestedField(o.Object, v, "spec", "parameters", k); err != nil {
				return err
			}
		}
		return nil
	}, testUser, gitwrite.ViaAPI)
	return err
}

// digestOf is the digest of one parameter of the Applications app makes.
func digestOf(t *testing.T, name string, value interface{}) string {
	t.Helper()
	blueprint, _, _ := unstructured.NestedString(app(t, "x").Object, "spec", "blueprintRef", "name")
	leaves := validate.Leaves(blueprint, map[string]interface{}{name: value})
	if len(leaves) != 1 {
		t.Fatalf("%d leaves of %s", len(leaves), name)
	}
	return leaves[0].Digest
}

// What the API writes is recorded: the Blueprint and each value at a create, the
// changed value at an update. The record holds no value in clear.
func TestRecord_HoldsWhatTheAPIWrote(t *testing.T) {
	w := newRecordWorld(t)
	w.create(t, app(t, "web"))
	blueprint, _, _ := unstructured.NestedString(app(t, "web").Object, "spec", "blueprintRef", "name")
	if _, ok := w.record(t, "web")[validate.BlueprintDigest(blueprint)]; !ok {
		t.Fatalf("the Blueprint of a create is not recorded: %v", w.record(t, "web"))
	}
	if err := w.update(t, "web", map[string]interface{}{"replicas": int64(9007199254740993)}); err != nil {
		t.Fatal(err)
	}
	rec := w.record(t, "web")
	if _, ok := rec[digestOf(t, "replicas", int64(9007199254740993))]; !ok {
		t.Errorf("the value of an update is not recorded: %v", rec)
	}
	for digest, written := range rec {
		if _, err := time.Parse(time.RFC3339, written); err != nil || len(digest) != 64 {
			t.Errorf("the record holds more than digests and times: %s=%s", digest, written)
		}
	}
}

// A value a person committed stays theirs: an edit from the console that leaves
// it alone does not record it, neither does the adoption of what the cluster
// runs.
func TestRecord_NotWhatAPersonCommitted(t *testing.T) {
	w := newRecordWorld(t)
	w.create(t, app(t, "web"))
	byHand := app(t, "web")
	_ = unstructured.SetNestedField(byHand.Object, "by-hand", "spec", "parameters", "orgDomain")
	putFile(t, w.f, byHand)
	if err := w.update(t, "web", map[string]interface{}{"replicas": int64(4)}); err != nil {
		t.Fatal(err)
	}
	rec := w.record(t, "web")
	if _, ok := rec[digestOf(t, "orgDomain", "by-hand")]; ok {
		t.Error("an edit from the console made a person's value the platform's")
	}
	if _, ok := rec[digestOf(t, "replicas", int64(4))]; !ok {
		t.Error("the edit itself is not recorded")
	}
	if _, err := AdoptApplications(context.Background(), w.d, "acme", []*unstructured.Unstructured{app(t, "found")}); err != nil {
		t.Fatal(err)
	}
	if rec := w.record(t, "found"); rec != nil {
		t.Errorf("an adoption was recorded: %v", rec)
	}
}

// A file that changed under the request fails it before anything is recorded.
func TestRecord_NothingForAFileThatChanged(t *testing.T) {
	w := newRecordWorld(t)
	w.create(t, app(t, "web"))
	before := len(w.record(t, "web"))
	content, err := Serialize(app(t, "web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range []string{"0123456789012345678901234567890123456789", gitwrite.AbsentSHA} {
		_, err = commitApplications(context.Background(), w.d, "acme", gitwrite.Change{Scope: gitwrite.OrgIntent("acme"), Repo: TenantRepo("acme"),
			ChangeID: gitwrite.NewChangeID(), Summary: "x", Author: testUser, Via: gitwrite.ViaAPI,
			Files: []gitwrite.FileChange{{Path: ApplicationPath("web"), Op: gitwrite.OpUpsert, Content: append(content, []byte("# more\n")...), IfMatch: match}}})
		if !gitwrite.IsConflict(err) {
			t.Errorf("If-Match %s: %v, want a conflict", match, err)
		}
	}
	if got := len(w.record(t, "web")); got != before {
		t.Errorf("%d entries, want %d", got, before)
	}
}

// Without a record nothing is committed: the controller would refuse what the
// platform wrote.
func TestRecord_FailsTheWriteThatCannotBeRecorded(t *testing.T) {
	w := newRecordWorld(t)
	w.cluster.PrependReactor("create", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "x", nil)
	})
	commits := len(w.f.Commits())
	_, err := CreateApplications(context.Background(), w.d, "acme", []*unstructured.Unstructured{app(t, "web")}, testUser, gitwrite.ViaAPI)
	if err == nil || len(w.f.Commits()) != commits {
		t.Errorf("err=%v, %d commits more", err, len(w.f.Commits())-commits)
	}
	w.d.Records.Client = func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }
	if err := w.update(t, "web", nil); err == nil {
		t.Error("an update passed without a cluster to record in")
	}
}

// Two writers of one record both end in it, and a value that neither file holds
// any more goes after recordKept, not before.
func TestRecord_ConflictAndAge(t *testing.T) {
	w := newRecordWorld(t)
	w.create(t, app(t, "web"))
	conflicts := 2
	w.cluster.PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		if conflicts--; conflicts >= 0 {
			return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), "x", nil)
		}
		return false, nil, nil
	})
	if err := w.update(t, "web", map[string]interface{}{"replicas": int64(5)}); err != nil {
		t.Fatal(err)
	}
	old := digestOf(t, "replicas", int64(5))
	if _, ok := w.record(t, "web")[old]; !ok {
		t.Fatal("the value is not recorded after two conflicts")
	}
	for _, step := range []struct {
		after time.Duration
		value int64
		kept  bool
	}{{time.Hour, 6, true}, {recordKept, 7, false}} {
		w.now = w.now.Add(step.after)
		if err := w.update(t, "web", map[string]interface{}{"replicas": step.value}); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.record(t, "web")[old]; ok != step.kept {
			t.Errorf("value %d: the old one kept=%v, want %v", step.value, ok, step.kept)
		}
		if _, ok := w.record(t, "web")[digestOf(t, "replicas", step.value)]; !ok {
			t.Errorf("value %d is not recorded", step.value)
		}
	}
}

// The record goes with the Application, and the one of a newer Application of
// the same name stays.
func TestRecord_GoesWithTheApplication(t *testing.T) {
	w := newRecordWorld(t)
	w.create(t, app(t, "web"))
	if _, err := DeleteApplication(context.Background(), w.d, "acme", "web", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if rec := w.record(t, "web"); rec != nil {
		t.Errorf("the record outlived the Application: %v", rec)
	}
	w.cluster.ClearActions()
	w.create(t, app(t, "web"))
	if err := w.update(t, "web", map[string]interface{}{"replicas": int64(4)}); err != nil {
		t.Fatal(err)
	}
	cm := w.d.Records.get(context.Background(), "acme", "web")
	cm.ResourceVersion, cm.UID = "older", "older"
	w.d.Records.drop(context.Background(), []corev1.ConfigMap{*cm})
	for _, a := range w.cluster.Actions() {
		if del, ok := a.(clienttesting.DeleteActionImpl); ok {
			p := del.DeleteOptions.Preconditions
			if p == nil || p.ResourceVersion == nil || *p.ResourceVersion != "older" || *p.UID != "older" {
				t.Errorf("the record is deleted without the version that was read: %+v", del.DeleteOptions)
			}
			return
		}
	}
	t.Error("no delete was sent")
}

func TestApplicationOfPath(t *testing.T) {
	for path, want := range map[string]string{
		"intent/applications/web.yaml": "web", "intent/applications/web.yml": "web", "intent/applications/a/b.yaml": "",
		"intent/applications/web.txt": "", "intent/binding-epochs.yaml": "", "regions/a/apps/web.yaml": "",
	} {
		if got, ok := applicationOfPath(path); ok != (want != "") || (ok && got != want) {
			t.Errorf("%s: %q %v", path, got, ok)
		}
	}
}
