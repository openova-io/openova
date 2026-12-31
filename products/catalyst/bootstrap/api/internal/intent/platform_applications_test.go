package intent

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// platformApp is the platform's own Application of a spine component, as the
// render gives it.
func platformApp(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	obj := app(t, name)
	obj.SetNamespace("catalyst")
	obj.SetLabels(map[string]string{SpineLabel: "true", "openova.io/environment": "example-prod"})
	_ = unstructured.SetNestedField(obj.Object, true, "spec", "bootstrap")
	return obj
}

// livePlatformApp is platformApp as the cluster holds it: server fields, an
// owner reference, status and a label the render does not give.
func livePlatformApp(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	obj := platformApp(t, name)
	obj.SetUID("uid-1")
	obj.SetResourceVersion("7")
	obj.SetLabels(map[string]string{SpineLabel: "true", "kept": "yes"})
	obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "catalyst.openova.io/v1", Kind: "Environment", Name: "example-prod", UID: "uid-env"}})
	_ = unstructured.SetNestedField(obj.Object, "Ready", "status", "phase")
	_ = unstructured.SetNestedField(obj.Object, int64(4), "spec", "parameters", "replicas")
	return obj
}

// platformFile is the file of the platform's own Application name with its
// blob SHA, nil and "" when it is absent.
func platformFile(t *testing.T, f *flux, name string) (*unstructured.Unstructured, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), gitwrite.FleetIntent("example.invalid"), OfferRepo, PlatformApplicationPath("example.invalid", name))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, ""
	}
	if err != nil {
		t.Fatal(err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("the file of %s holds no object", name)
	}
	return obj, sha
}

// putPlatformFile writes the file of obj as another writer would.
func putPlatformFile(t *testing.T, f *flux, obj *unstructured.Unstructured) {
	t.Helper()
	b, err := intentFile(obj, "earlier")
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, PlatformApplicationPath("example.invalid", obj.GetName()), b)
}

// fiveReplicas is a change of the update route.
func fiveReplicas(obj *unstructured.Unstructured) error {
	return unstructured.SetNestedField(obj.Object, int64(5), "spec", "parameters", "replicas")
}

func TestCommitPlatformApplicationsWritesOneFileEach(t *testing.T) {
	f, _, d := newTest(t)
	in := []*unstructured.Unstructured{platformApp(t, "platform-openbao"), platformApp(t, "platform-gitea")}
	committed, found, err := CommitPlatformApplications(context.Background(), d, in)
	if err != nil || !reflect.DeepEqual(committed, []string{"platform-openbao", "platform-gitea"}) || len(found) != 0 {
		t.Fatalf("committed %v, found %v, err %v", committed, found, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || commits[0].Repo != OfferRepo || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits: %+v; want one by the controller in %v", commits, OfferRepo)
	}
	paths := append([]string{}, commits[0].Paths...)
	want := []string{"clusters/example.invalid/intent/platform/applications/platform-openbao.yaml", "clusters/example.invalid/intent/platform/applications/platform-gitea.yaml"}
	if !reflect.DeepEqual(paths, want) && !reflect.DeepEqual(paths, []string{want[1], want[0]}) {
		t.Fatalf("paths %v; want %v", paths, want)
	}
	for _, o := range in {
		file, _ := platformFile(t, f, o.GetName())
		if file == nil || file.GetNamespace() != "catalyst" || file.GetLabels()[SpineLabel] != "true" || file.GetAnnotations()[ChangeIDAnnotation] == "" {
			t.Fatalf("file of %s: %v", o.GetName(), file)
		}
		if !reflect.DeepEqual(file.Object["spec"], roundTrip(t, o).Object["spec"]) {
			t.Fatalf("spec of %s: %v; want the render", o.GetName(), file.Object["spec"])
		}
	}
}

// roundTrip is obj as a file gives it back, so numbers compare.
func roundTrip(t *testing.T, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	b, err := intentFile(obj, "")
	if err != nil {
		t.Fatal(err)
	}
	out, ok := parseFile(b)
	if !ok {
		t.Fatal("no object")
	}
	return out
}

func TestCommitPlatformApplicationsNeverOverwritesAFile(t *testing.T) {
	f, _, d := newTest(t)
	kept := platformApp(t, "platform-openbao")
	_ = fiveReplicas(kept)
	putPlatformFile(t, f, kept)
	_, before := platformFile(t, f, "platform-openbao")
	committed, found, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao"), platformApp(t, "platform-gitea")})
	if err != nil || !reflect.DeepEqual(committed, []string{"platform-gitea"}) || !reflect.DeepEqual(found, []string{"platform-openbao"}) {
		t.Fatalf("committed %v, found %v, err %v", committed, found, err)
	}
	if _, after := platformFile(t, f, "platform-openbao"); after != before {
		t.Fatal("the file that existed was rewritten")
	}

	// A file that appears between the read and the commit is a conflict:
	// nothing is committed, and it is not an error.
	d.Git = platformRacer{f, PlatformApplicationPath(d.FQDN, "platform-harbor")}
	n := len(f.Commits())
	committed, _, err = CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-harbor")})
	if err != nil || len(committed) != 0 || len(f.Commits()) != n {
		t.Fatalf("committed %v, err %v, %d commits; want none and no error", committed, err, len(f.Commits())-n)
	}
	if file, _ := platformFile(t, f, "platform-harbor"); file == nil || file.GetName() != "other" {
		t.Fatalf("file %v; want the one of the other writer", file)
	}
}

// platformRacer is another writer that is faster on path.
type platformRacer struct {
	*flux
	path string
}

func (r platformRacer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.Put(OfferRepo, r.path, []byte("kind: Application\nmetadata:\n  name: other\n"))
	return r.flux.Commit(ctx, c)
}

func TestCommitPlatformApplicationsRecordsALiveOneAsItRuns(t *testing.T) {
	f, c, d := newTest(t)
	live := livePlatformApp(t, "platform-openbao")
	c.set(live)
	gone := livePlatformApp(t, "platform-gitea")
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	c.set(gone)
	committed, found, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao"), platformApp(t, "platform-gitea")})
	if err != nil || !reflect.DeepEqual(committed, []string{"platform-openbao"}) || len(found) != 0 {
		t.Fatalf("committed %v, found %v, err %v; want only the one that is not being deleted", committed, found, err)
	}
	file, _ := platformFile(t, f, "platform-openbao")
	if !reflect.DeepEqual(file.Object["spec"], roundTrip(t, live).Object["spec"]) || file.GetLabels()["kept"] != "yes" {
		t.Fatalf("file %v; want the live entry", file)
	}
	if file.GetUID() != "" || file.GetResourceVersion() != "" || file.Object["status"] != nil {
		t.Fatalf("file %v carries server fields", file)
	}
}

func TestCommitPlatformApplicationsHasNoOwnerReference(t *testing.T) {
	f, c, d := newTest(t)
	c.set(livePlatformApp(t, "platform-openbao"))
	if _, _, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao")}); err != nil {
		t.Fatal(err)
	}
	if file, _ := platformFile(t, f, "platform-openbao"); len(file.GetOwnerReferences()) != 0 {
		t.Fatalf("owner references %v", file.GetOwnerReferences())
	}
	n := len(f.Commits())
	if _, _, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{livePlatformApp(t, "platform-gitea")}); !errors.Is(err, ErrInvalid) || len(f.Commits()) != n {
		t.Fatalf("err %v; want ErrInvalid and no commit for a render with an owner reference", err)
	}
}

func TestUpdatePlatformApplicationIsACommit(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := livePlatformApp(t, "platform-openbao")
	c.set(live)
	putPlatformFile(t, f, live)
	out, err := UpdatePlatformApplication(context.Background(), d, live, "", fiveReplicas, testUser)
	if err != nil || !out.Applied {
		t.Fatalf("outcome %+v, err %v; want applied", out, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || commits[0].Author != testUser || !strings.HasPrefix(commits[0].Message, "Update Application platform-openbao\n") {
		t.Fatalf("commits: %+v", commits)
	}
	file, _ := platformFile(t, f, "platform-openbao")
	if replicas(file) != "5" || c.Get(testCluster, "application", "catalyst", "platform-openbao").GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("file %v; want five replicas, applied by Flux", file)
	}

	// Flux is slow: the change is committed and says so.
	f.off, d.SyncWait = true, 50*time.Millisecond
	out, err = UpdatePlatformApplication(context.Background(), d, live, "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(3), "spec", "parameters", "replicas")
	}, testUser)
	if err != nil || out.Applied || out.State != "committed" {
		t.Fatalf("outcome %+v, err %v; want state committed", out, err)
	}
	if _, err = UpdatePlatformApplication(context.Background(), d, live, "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(9), "spec", "parameters", "replicas")
	}, testUser); err == nil || len(f.Commits()) != 2 {
		t.Fatalf("err %v, %d commits; want the refusal of the Blueprint's schema", err, len(f.Commits()))
	}
}

func TestUpdatePlatformApplicationRefusesAStaleRevision(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := livePlatformApp(t, "platform-openbao")
	c.set(live)
	putPlatformFile(t, f, live)
	_, err := UpdatePlatformApplication(context.Background(), d, live, strings.Repeat("0", 39)+"1", fiveReplicas, testUser)
	if status, _ := Refusal(err); status != http.StatusConflict || len(f.Commits()) != 0 {
		t.Fatalf("err %v (%d); want 409 and no commit", err, status)
	}
	_, sha := platformFile(t, f, "platform-openbao")
	if _, err = UpdatePlatformApplication(context.Background(), d, live, sha, fiveReplicas, testUser); err != nil {
		t.Fatalf("with the current revision: %v", err)
	}
}

func TestDeletePlatformApplicationRemovesTheFile(t *testing.T) {
	f, c, d := newTest(t)
	if _, _, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao")}); err != nil {
		t.Fatal(err)
	}
	f.wg.Wait()
	live := c.Get(testCluster, "application", "catalyst", "platform-openbao")
	out, err := DeletePlatformApplication(context.Background(), d, live, testUser)
	if err != nil || !out.Applied {
		t.Fatalf("outcome %+v, err %v; want applied", out, err)
	}
	if file, _ := platformFile(t, f, "platform-openbao"); file != nil || c.Get(testCluster, "application", "catalyst", "platform-openbao") != nil {
		t.Fatal("the file or the entry is still there")
	}
	if commits := f.Commits(); len(commits) != 2 || commits[1].Author != testUser || !strings.HasPrefix(commits[1].Message, "Delete Application platform-openbao\n") {
		t.Fatalf("commits: %+v", commits)
	}
}

func TestPlatformApplicationWithoutAFileIsAdoptedFirst(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := livePlatformApp(t, "platform-openbao")
	c.set(live)
	if _, err := UpdatePlatformApplication(context.Background(), d, live, "", fiveReplicas, testUser); err != nil {
		t.Fatal(err)
	}
	file, _ := platformFile(t, f, "platform-openbao")
	if len(f.Commits()) != 1 || replicas(file) != "5" || file.GetLabels()["kept"] != "yes" || len(file.GetOwnerReferences()) != 0 {
		t.Fatalf("%d commits, file %v; want one: the live entry with the change in it", len(f.Commits()), file)
	}

	// Flux prunes only what it applied: the deletion waits for the adoption.
	other := livePlatformApp(t, "platform-gitea")
	c.set(other)
	f.off, d.SyncWait = true, 50*time.Millisecond
	if _, err := DeletePlatformApplication(context.Background(), d, other, testUser); !errors.Is(err, ErrNotReady) {
		t.Fatalf("err %v; want ErrNotReady while Flux has not applied the adoption", err)
	}
	adopted, _ := platformFile(t, f, "platform-gitea")
	if adopted == nil || replicas(adopted) != "4" {
		t.Fatalf("file %v; want the live entry, kept", adopted)
	}
	// Flux applies it, and the same request deletes it.
	f.mu.Lock()
	f.off = false
	f.paths[PlatformApplicationPath(d.FQDN, "platform-gitea")] = [3]string{"application", "catalyst", "platform-gitea"}
	f.mu.Unlock()
	d.SyncWait = 5 * time.Second
	c.set(adopted)
	if out, err := DeletePlatformApplication(context.Background(), d, other, testUser); err != nil || !out.Applied {
		t.Fatalf("outcome %+v, err %v; want applied", out, err)
	}
	if gone, _ := platformFile(t, f, "platform-gitea"); gone != nil || len(f.Commits()) != 3 {
		t.Fatalf("file %v after %d commits; want it gone after three", gone, len(f.Commits()))
	}
}

// TestOnlyASpineApplicationIsAdopted: an Application a chart seeded, or one
// that carries only half of what marks the spine, gets no file from the
// registration, the update or the deletion.
func TestOnlyASpineApplicationIsAdopted(t *testing.T) {
	seeded := livePlatformApp(t, "platform-openbao")
	labels := seeded.GetLabels()
	labels[BootstrapOwnedLabel] = "true"
	seeded.SetLabels(labels)
	noLabel := livePlatformApp(t, "platform-openbao")
	noLabel.SetLabels(map[string]string{"kept": "yes"})
	noBootstrap := livePlatformApp(t, "platform-openbao")
	unstructured.RemoveNestedField(noBootstrap.Object, "spec", "bootstrap")
	for name, live := range map[string]*unstructured.Unstructured{
		"seeded by a chart": seeded, "without the spine label": noLabel, "without spec.bootstrap": noBootstrap,
	} {
		t.Run(name, func(t *testing.T) {
			f, c, d := newAppTest(t, replicasAtMost(5))
			c.set(live)
			committed, found, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao")})
			if err != nil || len(committed)+len(found) != 0 {
				t.Errorf("registration: committed %v, found %v, err %v; want none", committed, found, err)
			}
			if _, err := UpdatePlatformApplication(context.Background(), d, live, "", fiveReplicas, testUser); !errors.Is(err, ErrInvalid) {
				t.Errorf("update: %v; want ErrInvalid", err)
			}
			if _, err := DeletePlatformApplication(context.Background(), d, live, testUser); !errors.Is(err, ErrInvalid) {
				t.Errorf("deletion: %v; want ErrInvalid", err)
			}
			if n := len(f.Commits()); n != 0 {
				t.Errorf("%d commits; want none", n)
			}
		})
	}
}

// unreachable is a fleet repository that does not answer.
type unreachable struct{ *flux }

func (unreachable) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", gitwrite.ErrUnavailable
}

func (unreachable) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, gitwrite.ErrUnavailable
}

func TestPlatformApplicationIsRefusedWhenTheRepositoryIsUnreachable(t *testing.T) {
	f, c, d := newAppTest(t, nil)
	d.Git = unreachable{f}
	live := livePlatformApp(t, "platform-openbao")
	c.set(live)
	_, _, commit := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-openbao")})
	_, update := UpdatePlatformApplication(context.Background(), d, live, "", fiveReplicas, testUser)
	_, remove := DeletePlatformApplication(context.Background(), d, live, testUser)
	for what, err := range map[string]error{"registration": commit, "update": update, "deletion": remove} {
		if status, body := Refusal(err); status != http.StatusServiceUnavailable || body["error"] != "git-unavailable" {
			t.Errorf("%s: %v answers %d %v; want 503 git-unavailable", what, err, status, body)
		}
	}
	if got := c.Get(testCluster, "application", "catalyst", "platform-openbao"); !reflect.DeepEqual(got.Object, live.Object) {
		t.Errorf("the live entry changed: %v", got)
	}
}
