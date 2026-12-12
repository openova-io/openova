package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const sidebarPath = "clusters/example.invalid/intent/settings/console-sidebar.yaml"

// sidebarFile reads the file of the console sidebar from the fake
// repository: the object, its data and the blob SHA.
func sidebarFile(t *testing.T, f *flux) (*unstructured.Unstructured, map[string]interface{}, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), gitwrite.FleetIntent("example.invalid"), OfferRepo, sidebarPath)
	if err != nil {
		t.Fatalf("read %s: %v", sidebarPath, err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("%s holds no object", sidebarPath)
	}
	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	return obj, data, sha
}

// liveSidebar is the ConfigMap of the console sidebar as a cluster holds it:
// with the fields the cluster sets and the last applied configuration.
func liveSidebar(doc string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{
			"name": "console-ui-sidebar", "namespace": "catalyst-system",
			"uid": "0b6c9b1e-0000-4000-8000-000000000001", "resourceVersion": "4711", "creationTimestamp": "2026-01-02T03:04:05Z",
			"labels": map[string]interface{}{"app.kubernetes.io/component": "console-ui-sidebar", "catalyst.openova.io/updated-by": "console"},
			"annotations": map[string]interface{}{
				"note": "kept", "kubectl.kubernetes.io/last-applied-configuration": "{}",
			},
		},
		"data":       map[string]interface{}{"overrides.json": doc},
		"binaryData": map[string]interface{}{"logo.png": "aGk="},
	}}
	return obj
}

func TestConsoleSidebarPath(t *testing.T) {
	if got := SettingsPath("example.invalid", ConsoleSidebar.File); got != sidebarPath {
		t.Fatalf("SettingsPath = %q; want %q", got, sidebarPath)
	}
}

func TestWriteSettingCommitsTheSidebarAsItsFile(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	doc := "{\n  \"entries\": {\n    \"page:jobs\": {\n      \"hidden\": true\n    }\n  }\n}"
	out, err := WriteSetting(ctx, d, ConsoleSidebar, doc, "Console sidebar overrides", "", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	obj, data, sha := sidebarFile(t, f)
	if !reflect.DeepEqual(data, map[string]interface{}{"overrides.json": doc}) {
		t.Fatalf("the data is %v; want overrides.json %q alone", data, doc)
	}
	if obj.GetKind() != "ConfigMap" || obj.GetName() != "console-ui-sidebar" || obj.GetNamespace() != "catalyst-system" ||
		!reflect.DeepEqual(obj.GetLabels(), map[string]string{ManagedByLabel: ManagedByValue}) ||
		!reflect.DeepEqual(obj.GetAnnotations(), map[string]string{ChangeIDAnnotation: out.ChangeID}) {
		t.Fatalf("the file holds %v; want the ConfigMap catalyst-system/console-ui-sidebar, managed by flux, without the watch label, carrying the change", obj.Object)
	}
	commits := f.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Console sidebar overrides\n") || commits[0].Author != testUser ||
		!strings.Contains(commits[0].Message, "Requested-Via: api") || !reflect.DeepEqual(commits[0].Paths, []string{sidebarPath}) {
		t.Fatalf("commits %+v; want one commit of %s by the user", commits, sidebarPath)
	}
	if !out.Applied || out.Noop || out.ETag != sha || len(out.Targets) != 1 ||
		out.Targets[0] != (Target{APIVersion: "v1", Kind: "ConfigMap", Namespace: "catalyst-system", Name: "console-ui-sidebar", Path: sidebarPath, Op: gitwrite.OpUpsert}) {
		t.Fatalf("outcome %+v; want applied with the ConfigMap as target", out)
	}
	if cm := c.Get(testCluster, "configmap", "catalyst-system", "console-ui-sidebar"); cm == nil || cm.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the cache holds %v; want the ConfigMap with change %s", cm, out.ChangeID)
	}

	next := "{\n  \"entries\": {}\n}"
	if _, err := WriteSetting(ctx, d, ConsoleSidebar, next, "s", "", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if _, data, _ = sidebarFile(t, f); !reflect.DeepEqual(data, map[string]interface{}{"overrides.json": next}) || len(f.Commits()) != 2 {
		t.Fatalf("after the second write the data is %v and %d commits; want %q in 2", data, len(f.Commits()), next)
	}
	again, err := WriteSetting(ctx, d, ConsoleSidebar, next, "s", "", testUser, gitwrite.ViaAPI)
	if err != nil || !again.Noop || len(f.Commits()) != 2 {
		t.Fatalf("the same document again: %+v, %v, %d commits; want a no-op and no commit", again, err, len(f.Commits()))
	}
}

func TestWriteSettingKeepsTheOtherKeysAndTheMetadata(t *testing.T) {
	f, _, d := newTest(t)
	f.Put(OfferRepo, sidebarPath, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console-ui-sidebar\n  namespace: catalyst-system\n"+
		"  labels:\n    team: platform\n  annotations:\n    note: kept\n    "+ChangeIDAnnotation+": old\n"+
		"binaryData:\n  logo.png: aGk=\ndata:\n  overrides.json: '{}'\n  other.json: '{\"kept\": true}'\n"))
	out, err := WriteSetting(context.Background(), d, ConsoleSidebar, `{"entries":{}}`, "s", "", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	obj, data, _ := sidebarFile(t, f)
	if want := map[string]interface{}{"overrides.json": `{"entries":{}}`, "other.json": `{"kept": true}`}; !reflect.DeepEqual(data, want) {
		t.Fatalf("the data is %v; want %v", data, want)
	}
	labels := map[string]string{"team": "platform", ManagedByLabel: ManagedByValue}
	annotations := map[string]string{"note": "kept", ChangeIDAnnotation: out.ChangeID}
	logo, _, _ := unstructured.NestedString(obj.Object, "binaryData", "logo.png")
	if !reflect.DeepEqual(obj.GetLabels(), labels) || !reflect.DeepEqual(obj.GetAnnotations(), annotations) || logo != "aGk=" {
		t.Fatalf("the file holds %v; want labels %v, annotations %v and binaryData kept", obj.Object, labels, annotations)
	}
}

func TestWriteSettingRefusals(t *testing.T) {
	cases := []struct {
		name     string
		fqdn     string
		setting  Setting
		file     string
		ifMatch  string
		invalid  bool
		conflict bool
	}{
		{name: "no FQDN", setting: ConsoleSidebar, invalid: true},
		{name: "a setting without a key", fqdn: "example.invalid", setting: Setting{File: "console-sidebar.yaml", Name: "console-ui-sidebar", Namespace: "catalyst-system"}, invalid: true},
		{name: "a stale If-Match", fqdn: "example.invalid", setting: ConsoleSidebar, ifMatch: "0000000000000000000000000000000000000000", conflict: true,
			file: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console-ui-sidebar\n  namespace: catalyst-system\ndata: {}\n"},
		{name: "If-Match absent on a file that exists", fqdn: "example.invalid", setting: ConsoleSidebar, ifMatch: gitwrite.AbsentSHA, conflict: true,
			file: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console-ui-sidebar\n  namespace: catalyst-system\ndata: {}\n"},
		{name: "a file of the ConfigMap in another namespace", fqdn: "example.invalid", setting: ConsoleSidebar,
			file: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console-ui-sidebar\n  namespace: flux-system\ndata: {}\n"},
		{name: "a file of another ConfigMap", fqdn: "example.invalid", setting: ConsoleSidebar,
			file: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n  namespace: catalyst-system\ndata: {}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, d := newTest(t)
			d.FQDN = tc.fqdn
			if tc.file != "" {
				f.Put(OfferRepo, sidebarPath, []byte(tc.file))
			}
			_, err := WriteSetting(context.Background(), d, tc.setting, "{}", "s", tc.ifMatch, testUser, gitwrite.ViaAPI)
			if err == nil || errors.Is(err, ErrInvalid) != tc.invalid || gitwrite.IsConflict(err) != tc.conflict {
				t.Fatalf("WriteSetting: %v; want an error, ErrInvalid %v, a conflict %v", err, tc.invalid, tc.conflict)
			}
			if n := len(f.Commits()); n != 0 {
				t.Fatalf("%d commits; want none", n)
			}
		})
	}
}

func TestAdoptSettingCommitsTheLiveSidebarOnce(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	doc := `{"entries":{"app:wordpress":{"label":"Sites"}}}`
	committed, err := AdoptSetting(ctx, d, ConsoleSidebar, liveSidebar(doc))
	if err != nil || !committed {
		t.Fatalf("AdoptSetting: %v, %v; want committed", committed, err)
	}
	obj, data, _ := sidebarFile(t, f)
	if !reflect.DeepEqual(data, map[string]interface{}{"overrides.json": doc}) {
		t.Fatalf("the data is %v; want the live data", data)
	}
	logo, _, _ := unstructured.NestedString(obj.Object, "binaryData", "logo.png")
	labels := map[string]string{"app.kubernetes.io/component": "console-ui-sidebar", "catalyst.openova.io/updated-by": "console", ManagedByLabel: ManagedByValue}
	change := obj.GetAnnotations()[ChangeIDAnnotation]
	if obj.GetKind() != "ConfigMap" || obj.GetName() != "console-ui-sidebar" || obj.GetNamespace() != "catalyst-system" || logo != "aGk=" ||
		!reflect.DeepEqual(obj.GetLabels(), labels) || change == "" ||
		!reflect.DeepEqual(obj.GetAnnotations(), map[string]string{"note": "kept", ChangeIDAnnotation: change}) {
		t.Fatalf("the file holds %v; want the live ConfigMap with labels %v, its annotation note and a change, without the last applied configuration", obj.Object, labels)
	}
	if _, created, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "creationTimestamp"); obj.GetUID() != "" || obj.GetResourceVersion() != "" || created {
		t.Fatalf("the file holds the fields the cluster sets: %v", obj.Object)
	}
	commits := f.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt the existing setting console-sidebar.yaml\n") ||
		!strings.Contains(commits[0].Message, "Requested-Via: controller") || !strings.Contains(commits[0].Message, change) ||
		!reflect.DeepEqual(commits[0].Paths, []string{sidebarPath}) {
		t.Fatalf("commits %+v; want one adoption of %s by the controller carrying change %s", commits, sidebarPath, change)
	}

	again, err := AdoptSetting(ctx, d, ConsoleSidebar, liveSidebar(`{"entries":{}}`))
	if err != nil || again || len(f.Commits()) != 1 {
		t.Fatalf("a second adoption: %v, %v, %d commits; want the file left as it is", again, err, len(f.Commits()))
	}
	if _, data, _ = sidebarFile(t, f); data["overrides.json"] != doc {
		t.Fatalf("the file changed to %v", data)
	}
}

// readsAbsent is a repository whose reads find no file or fail with err, while
// its commits go to the repository underneath.
type readsAbsent struct {
	*flux
	err error
}

func (r readsAbsent) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", r.err
}

func TestAdoptSettingLeavesTheSettingAlone(t *testing.T) {
	deleting := liveSidebar("{}")
	deleting.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
	other := liveSidebar("{}")
	other.SetNamespace("flux-system")
	secret := liveSidebar("{}")
	secret.SetKind("Secret")
	unavailable := errors.New("the repository is unavailable")
	const existing = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console-ui-sidebar\n  namespace: catalyst-system\ndata:\n  overrides.json: kept\n"
	cases := []struct {
		name    string
		setting Setting
		live    *unstructured.Unstructured
		file    string
		read    error // the error every read of the repository returns
		err     error
	}{
		{name: "no live ConfigMap", setting: ConsoleSidebar},
		{name: "a ConfigMap being deleted", setting: ConsoleSidebar, live: deleting},
		{name: "a file that exists", setting: ConsoleSidebar, live: liveSidebar(`{"entries":{}}`), file: existing},
		{name: "a file another writer created first", setting: ConsoleSidebar, live: liveSidebar(`{"entries":{}}`), file: existing, read: gitwrite.ErrNotFound},
		{name: "a read that fails", setting: ConsoleSidebar, live: liveSidebar("{}"), read: unavailable, err: unavailable},
		{name: "a ConfigMap of another namespace", setting: ConsoleSidebar, live: other, err: ErrInvalid},
		{name: "another kind", setting: ConsoleSidebar, live: secret, err: ErrInvalid},
		{name: "a setting without a name", setting: Setting{File: "console-sidebar.yaml", Key: "overrides.json"}, live: liveSidebar("{}"), err: ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, d := newTest(t)
			if tc.file != "" {
				f.Put(OfferRepo, sidebarPath, []byte(tc.file))
			}
			if tc.read != nil {
				d.Git = readsAbsent{flux: f, err: tc.read}
			}
			committed, err := AdoptSetting(context.Background(), d, tc.setting, tc.live)
			if committed || !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Fatalf("AdoptSetting: %v, %v; want nothing committed and the error %v", committed, err, tc.err)
			}
			if n := len(f.Commits()); n != 0 {
				t.Fatalf("%d commits; want none", n)
			}
			if tc.file != "" {
				if _, data, _ := sidebarFile(t, f); data["overrides.json"] != "kept" {
					t.Fatalf("the file changed to %v", data)
				}
			}
		})
	}
}
