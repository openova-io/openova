package intent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// managed is one entry of metadata.managedFields.
func managed(manager string, op metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, APIVersion: "apps.openova.io/v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(fields)}
}

const (
	byUpdate = metav1.ManagedFieldsOperationUpdate
	byApply  = metav1.ManagedFieldsOperationApply
	extraOf  = `{"f:spec":{"f:parameters":{"f:extra":{}}}}`
	fluxOf   = `{"f:spec":{"f:parameters":{"f:replicas":{}}}}`
)

// serverOwners is an ApplicationOwners over objects in memory. It records what
// it is asked, and changes the object under the first races writes.
type serverOwners struct {
	mu      sync.Mutex
	objects map[string]*unstructured.Unstructured
	races   int
	reads   int
	patches int
	onWrite func()
}

func ownersOf(objs ...*unstructured.Unstructured) *serverOwners {
	s := &serverOwners{objects: map[string]*unstructured.Unstructured{}}
	for _, o := range objs {
		s.objects[o.GetNamespace()+"/"+o.GetName()] = o.DeepCopy()
	}
	return s
}

func (s *serverOwners) Read(_ context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if o := s.objects[namespace+"/"+name]; o != nil {
		return o.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(applicationResource.GroupResource(), name)
}

func (s *serverOwners) Replace(_ context.Context, namespace, name string, patch []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.objects[namespace+"/"+name]
	if s.races > 0 {
		s.races--
		o.SetResourceVersion(o.GetResourceVersion() + "0")
	}
	var p struct {
		Metadata struct {
			ResourceVersion string                      `json:"resourceVersion"`
			ManagedFields   []metav1.ManagedFieldsEntry `json:"managedFields"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patch, &p); err != nil {
		return err
	}
	if p.Metadata.ResourceVersion != o.GetResourceVersion() {
		return apierrors.NewConflict(applicationResource.GroupResource(), name, errors.New("changed"))
	}
	s.patches++
	o.SetManagedFields(p.Metadata.ManagedFields)
	o.SetResourceVersion(o.GetResourceVersion() + "1")
	if s.onWrite != nil {
		s.onWrite()
	}
	return nil
}

// ownership is manager/operation/subresource -> fields.
func ownership(t *testing.T, entries []metav1.ManagedFieldsEntry) map[string]interface{} {
	t.Helper()
	out := map[string]interface{}{}
	for _, e := range entries {
		var fields interface{}
		if err := json.Unmarshal(e.FieldsV1.GetRawBytes(), &fields); err != nil {
			t.Fatal(err)
		}
		out[e.Manager+"/"+string(e.Operation)+"/"+e.Subresource] = fields
	}
	if len(out) != len(entries) {
		t.Fatalf("an entry stands twice: %v", entries)
	}
	return out
}

func TestMoveOldValues(t *testing.T) {
	status := managed(oldValueWriter, byUpdate, `{"f:status":{"f:phase":{}}}`)
	status.Subresource = "status"
	flux := managed(fluxWriter, byApply, fluxOf)
	others := []metav1.ManagedFieldsEntry{status,
		managed("catalyst-api/spine-application-producer", byApply, extraOf),
		managed("application-controller", byUpdate, extraOf)}
	for _, c := range []struct {
		name        string
		old         string // the old writer's entry, "" for none
		flux, stays string // the entry of Flux and of the old writer afterwards
	}{
		{"no value", "", fluxOf, ""},
		{"no value of spec", `{"f:metadata":{"f:annotations":{"f:note":{}}}}`, fluxOf, `{"f:metadata":{"f:annotations":{"f:note":{}}}}`},
		{"one value", extraOf, `{"f:spec":{"f:parameters":{"f:replicas":{},"f:extra":{}}}}`, ""},
		{"one value both own", fluxOf, fluxOf, ""},
		{"several values", `{"f:metadata":{"f:labels":{"f:kept":{}}},"f:spec":{"f:placement":{},"f:regions":{},"f:parameters":{"f:extra":{},"f:topology":{"f:mode":{}}}}}`,
			`{"f:spec":{"f:placement":{},"f:regions":{},"f:parameters":{"f:replicas":{},"f:extra":{},"f:topology":{"f:mode":{}}}}}`, `{"f:metadata":{"f:labels":{"f:kept":{}}}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := append([]metav1.ManagedFieldsEntry{flux}, others...)
			want := append([]metav1.ManagedFieldsEntry{managed(fluxWriter, byApply, c.flux)}, others...)
			if c.old != "" {
				in = append(in, managed(oldValueWriter, byUpdate, c.old))
			}
			if c.stays != "" {
				want = append(want, managed(oldValueWriter, byUpdate, c.stays))
			}
			before := ownership(t, in)
			out, moved, err := moveOldValues(in)
			if err != nil || moved != (oldValues(in) >= 0) {
				t.Fatalf("moved %v, err %v", moved, err)
			}
			if got := ownership(t, out); !reflect.DeepEqual(got, ownership(t, want)) {
				t.Fatalf("entries %v; want %v", got, ownership(t, want))
			}
			if !reflect.DeepEqual(ownership(t, in), before) {
				t.Fatal("the entries given in were changed")
			}
			if _, again, err := moveOldValues(out); again || err != nil {
				t.Fatalf("a second run moved %v, err %v; want nothing", again, err)
			}
		})
	}

	// Without an entry of Flux nothing moves; one of another version is an error.
	old := managed(oldValueWriter, byUpdate, extraOf)
	if _, moved, err := moveOldValues([]metav1.ManagedFieldsEntry{old}); moved || err != nil {
		t.Fatalf("moved %v, err %v without an apply of Flux", moved, err)
	}
	old.APIVersion = "apps.openova.io/v2"
	if _, moved, err := moveOldValues([]metav1.ManagedFieldsEntry{flux, old}); moved || err == nil {
		t.Fatalf("moved %v, err %v; want an error for two versions", moved, err)
	}
}

// withOldValues is livePlatformApp with the value extra of the old writer, and
// with an apply of Flux when applied.
func withOldValues(t *testing.T, name string, applied bool) *unstructured.Unstructured {
	t.Helper()
	live := livePlatformApp(t, name)
	_ = unstructured.SetNestedField(live.Object, "old", "spec", "parameters", "extra")
	entries := []metav1.ManagedFieldsEntry{managed(oldValueWriter, byUpdate, extraOf)}
	if applied {
		live.SetAnnotations(map[string]string{ChangeIDAnnotation: "earlier"})
		entries = append(entries, managed(fluxWriter, byApply, fluxOf))
	}
	live.SetManagedFields(entries)
	return live
}

func TestRegistrationGivesOldValuesToFluxOnce(t *testing.T) {
	_, c, d := newTest(t)
	one, two, none := withOldValues(t, "platform-openbao", true), withOldValues(t, "platform-gitea", true), livePlatformApp(t, "platform-harbor")
	seeded := withOldValues(t, "platform-keycloak", true) // the same name in the render, but a chart's own
	seeded.SetLabels(nil)
	var rendered []*unstructured.Unstructured
	for _, o := range []*unstructured.Unstructured{one, two, none, seeded} {
		c.set(o)
		rendered = append(rendered, platformApp(t, o.GetName()))
	}
	owners := ownersOf(one, two, none, seeded)
	owners.races = 1
	d.Owners = owners
	if _, _, err := CommitPlatformApplications(context.Background(), d, rendered); err != nil {
		t.Fatal(err)
	}
	for _, o := range []*unstructured.Unstructured{one, two} {
		got := owners.objects["catalyst/"+o.GetName()]
		if oldValues(got.GetManagedFields()) >= 0 || !reflect.DeepEqual(got.Object["spec"], o.Object["spec"]) {
			t.Fatalf("%s: %v; want the values as they were and Flux as their owner", o.GetName(), got)
		}
	}
	if owners.patches != 2 || !reflect.DeepEqual(owners.objects["catalyst/platform-keycloak"].GetManagedFields(), seeded.GetManagedFields()) {
		t.Fatalf("%d writes; want one for each of the two, none for the chart's own", owners.patches)
	}

	// The next registration sees the cache of then and asks for nothing.
	for _, o := range owners.objects {
		c.set(o)
	}
	owners.reads = 0
	if _, _, err := CommitPlatformApplications(context.Background(), d, rendered); err != nil || owners.patches != 2 || owners.reads != 0 {
		t.Fatalf("err %v, %d writes, %d reads; want nothing more", err, owners.patches, owners.reads)
	}
	// Also when the cache is late.
	c.set(one)
	if _, _, err := CommitPlatformApplications(context.Background(), d, rendered[:1]); err != nil || owners.patches != 2 {
		t.Fatalf("err %v, %d writes; want nothing more", err, owners.patches)
	}
}

func TestOldValuesWaitForTheApplyOfFlux(t *testing.T) {
	f, c, d := newTest(t)
	f.off = true
	live := withOldValues(t, "platform-openbao", false)
	c.set(live)
	owners := ownersOf(live)
	d.Owners = owners
	rendered := []*unstructured.Unstructured{platformApp(t, "platform-openbao")}
	committed, _, err := CommitPlatformApplications(context.Background(), d, rendered)
	if !errors.Is(err, ErrNotReady) || len(committed) != 1 || owners.patches != 0 {
		t.Fatalf("committed %v, err %v, %d writes; want the file, ErrNotReady and no write", committed, err, owners.patches)
	}
	// The pass that follows finds the file, applied by now.
	applied := withOldValues(t, "platform-openbao", true)
	owners.objects["catalyst/platform-openbao"] = applied
	if _, found, err := CommitPlatformApplications(context.Background(), d, rendered); err != nil || len(found) != 1 || owners.patches != 1 {
		t.Fatalf("found %v, err %v, %d writes; want one write", found, err, owners.patches)
	}
	// An entry that is gone by now needs nothing.
	delete(owners.objects, "catalyst/platform-openbao")
	if _, _, err := CommitPlatformApplications(context.Background(), d, rendered); err != nil {
		t.Fatal(err)
	}
}

func dropExtra(obj *unstructured.Unstructured) error {
	unstructured.RemoveNestedField(obj.Object, "spec", "parameters", "extra")
	return nil
}

func TestAnUpdateGivesOldValuesToFluxBeforeItsCommit(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := withOldValues(t, "platform-openbao", true)
	c.set(live)
	putPlatformFile(t, f, live)
	owners := ownersOf(live)
	owners.onWrite = func() {
		if n := len(f.Commits()); n != 0 {
			t.Errorf("%d commits before the values are given to Flux", n)
		}
	}
	d.Owners = owners
	out, err := UpdatePlatformApplication(context.Background(), d, live, "", dropExtra, testUser)
	if err != nil || !out.Applied || owners.patches != 1 {
		t.Fatalf("outcome %+v, err %v, %d writes", out, err, owners.patches)
	}
	file, _ := platformFile(t, f, "platform-openbao")
	params, _, _ := unstructured.NestedMap(roundTrip(t, file).Object, "spec", "parameters")
	if _, there := params["extra"]; there || replicas(file) != "4" {
		t.Fatalf("parameters %v; want extra absent, not empty, and the rest kept", params)
	}

	// A refused change, and one whose values cannot be given, commit nothing.
	if _, err := UpdatePlatformApplication(context.Background(), d, live, "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(9), "spec", "parameters", "replicas")
	}, testUser); err == nil || owners.patches != 1 || len(f.Commits()) != 1 {
		t.Fatalf("err %v, %d writes, %d commits; want the refusal of the schema first", err, owners.patches, len(f.Commits()))
	}
	d.Owners = apiOwners{func() (dynamic.NamespaceableResourceInterface, error) { return nil, errors.New("no cluster") }}
	if _, err := UpdatePlatformApplication(context.Background(), d, live, "", dropExtra, testUser); err == nil || len(f.Commits()) != 1 {
		t.Fatalf("err %v, %d commits; want a refusal", err, len(f.Commits()))
	}
}

func TestAnUpdateOfOldValuesWithoutAFileAdoptsFirst(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := withOldValues(t, "platform-openbao", false)
	c.set(live)
	owners := ownersOf(live)
	d.Owners = owners
	f.off, d.SyncWait = true, 50*time.Millisecond
	_, err := UpdatePlatformApplication(context.Background(), d, live, "", dropExtra, testUser)
	if status, _ := Refusal(err); status != http.StatusServiceUnavailable || owners.patches != 0 {
		t.Fatalf("err %v (%d), %d writes; want 503 while Flux has not applied the adoption", err, status, owners.patches)
	}
	file, _ := platformFile(t, f, "platform-openbao")
	if v, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "extra"); v != "old" || len(f.Commits()) != 1 {
		t.Fatalf("file %v; want the entry as it runs", file)
	}
	// Flux applies it, and the same request goes through.
	f.off, d.SyncWait = false, 5*time.Second
	c.set(file)
	owners.objects["catalyst/platform-openbao"] = withOldValues(t, "platform-openbao", true)
	if out, err := UpdatePlatformApplication(context.Background(), d, live, "", dropExtra, testUser); err != nil || !out.Applied || owners.patches != 1 {
		t.Fatalf("outcome %+v, err %v, %d writes; want applied", out, err, owners.patches)
	}
	if file, _ = platformFile(t, f, "platform-openbao"); len(f.Commits()) != 2 {
		t.Fatalf("%d commits; want the adoption and the change", len(f.Commits()))
	}
	if _, there, _ := unstructured.NestedString(file.Object, "spec", "parameters", "extra"); there {
		t.Fatalf("file %v still holds the value", file)
	}
}

func TestAPIOwnersChangeOnlyTheOwners(t *testing.T) {
	live := withOldValues(t, "platform-openbao", true)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{applicationResource: "ApplicationList"}, live)
	d := Deps{Owners: apiOwners{func() (dynamic.NamespaceableResourceInterface, error) {
		return client.Resource(applicationResource), nil
	}}}
	if err := takeOverOldValues(context.Background(), d, live); err != nil {
		t.Fatal(err)
	}
	got, err := client.Resource(applicationResource).Namespace("catalyst").Get(context.Background(), "platform-openbao", metav1.GetOptions{})
	if err != nil || oldValues(got.GetManagedFields()) >= 0 || !reflect.DeepEqual(roundTrip(t, got).Object["spec"], roundTrip(t, live).Object["spec"]) {
		t.Fatalf("%v, err %v; want the same spec with Flux as its owner", got, err)
	}
}

// Entries that look like the old writer's or like Flux's apply and are not.
func TestOnlyTheOldWriterAndOnlyFluxsApply(t *testing.T) {
	old, flux := managed(oldValueWriter, byUpdate, extraOf), managed(fluxWriter, byApply, fluxOf)
	oldApply, oldStatus := managed(oldValueWriter, byApply, extraOf), managed(oldValueWriter, byUpdate, extraOf)
	oldStatus.Subresource = "status"
	fluxUpdate, fluxStatus := managed(fluxWriter, byUpdate, fluxOf), managed(fluxWriter, byApply, fluxOf)
	fluxStatus.Subresource = "status"
	for name, entries := range map[string][]metav1.ManagedFieldsEntry{
		"an apply of the old writer's name": {flux, oldApply},
		"its status":                        {flux, oldStatus},
		"an update of Flux":                 {fluxUpdate, old},
		"a status of Flux":                  {fluxStatus, old},
		"a living writer of a longer name":  {flux, managed(oldValueWriter+"/organizations", byUpdate, extraOf)},
	} {
		if out, moved, err := moveOldValues(entries); moved || err != nil || !reflect.DeepEqual(out, entries) {
			t.Errorf("%s: moved %v, err %v, entries %v; want nothing changed", name, moved, err, out)
		}
	}
}

// The cache may show an entry as the platform's own that the API server holds
// as another's by now.
func TestAnEntryThatIsNoLongerThePlatformsIsLeft(t *testing.T) {
	live := withOldValues(t, "platform-openbao", true)
	now := live.DeepCopy()
	now.SetLabels(nil)
	owners := ownersOf(now)
	if err := takeOverOldValues(context.Background(), Deps{Owners: owners}, live); err != nil || owners.reads != 1 || owners.patches != 0 {
		t.Fatalf("err %v, %d reads, %d writes; want a read and no write", err, owners.reads, owners.patches)
	}
}

// One entry that Flux has not applied does not hold up the next.
func TestAnEntryThatWaitsDoesNotStopTheNext(t *testing.T) {
	_, c, d := newTest(t)
	waits, ready := withOldValues(t, "platform-gitea", false), withOldValues(t, "platform-openbao", true)
	c.set(waits)
	c.set(ready)
	owners := ownersOf(waits, ready)
	d.Owners = owners
	_, _, err := CommitPlatformApplications(context.Background(), d, []*unstructured.Unstructured{platformApp(t, "platform-gitea"), platformApp(t, "platform-openbao")})
	if !errors.Is(err, ErrNotReady) || owners.patches != 1 || oldValues(owners.objects["catalyst/platform-openbao"].GetManagedFields()) >= 0 {
		t.Fatalf("err %v, %d writes; want ErrNotReady for the first and the second given over", err, owners.patches)
	}
}

// An update that adopts and is applied at once changes the file it adopted.
func TestAnUpdateAdoptsAndChangesInOneCall(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	live := withOldValues(t, "platform-openbao", false)
	c.set(live)
	owners := ownersOf(withOldValues(t, "platform-openbao", true))
	d.Owners = owners
	out, err := UpdatePlatformApplication(context.Background(), d, live, "", dropExtra, testUser)
	if err != nil || !out.Applied || owners.patches != 1 || len(f.Commits()) != 2 {
		t.Fatalf("outcome %+v, err %v, %d writes, %d commits; want the adoption and the change", out, err, owners.patches, len(f.Commits()))
	}
	file, _ := platformFile(t, f, "platform-openbao")
	if _, there, _ := unstructured.NestedString(file.Object, "spec", "parameters", "extra"); there {
		t.Fatalf("file %v still holds the value", file)
	}
}

// meetingOwners lets no caller write before all have read: each holds the same
// version of the object.
type meetingOwners struct {
	*serverOwners
	first sync.WaitGroup
	left  chan struct{}
}

func (m *meetingOwners) Read(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	o, err := m.serverOwners.Read(ctx, namespace, name)
	select {
	case <-m.left:
		m.first.Done()
		m.first.Wait()
	default: // a read after a conflict
	}
	return o, err
}

// The registration and updates meet on one entry: one of them moves the values,
// the others read it again and find nothing left.
func TestCallsThatMeetMoveTheValuesOnce(t *testing.T) {
	const callers = 4
	live := withOldValues(t, "platform-openbao", true)
	owners := &meetingOwners{serverOwners: ownersOf(live), left: make(chan struct{}, callers)}
	owners.first.Add(callers)
	for range callers {
		owners.left <- struct{}{}
	}
	errs := make(chan error, callers)
	for range callers {
		go func() { errs <- takeOverOldValues(context.Background(), Deps{Owners: owners}, live) }()
	}
	for range callers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	got := owners.objects["catalyst/platform-openbao"]
	want := map[string]interface{}{"kustomize-controller/Apply/": map[string]interface{}{"f:spec": map[string]interface{}{
		"f:parameters": map[string]interface{}{"f:replicas": map[string]interface{}{}, "f:extra": map[string]interface{}{}}}}}
	if owners.patches != 1 || owners.reads != 2*callers-1 || !reflect.DeepEqual(ownership(t, got.GetManagedFields()), want) {
		t.Fatalf("%d writes, %d reads, entries %v; want one write", owners.patches, owners.reads, got.GetManagedFields())
	}
}
