package intent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const settingsPath = "clusters/example.invalid/intent/settings/platform-values.yaml"

// settingFile reads the settings ConfigMap of the platform values from the
// fake repository: the object, its data and the blob SHA.
func settingFile(t *testing.T, f *flux, d Deps) (*unstructured.Unstructured, map[string]interface{}, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), gitwrite.FleetIntent(d.FQDN), OfferRepo, SettingsPath(d.FQDN, PlatformValues.File))
	if err != nil {
		t.Fatalf("read %s: %v", settingsPath, err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("%s holds no object", settingsPath)
	}
	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	return obj, data, sha
}

// settingContent is the file of a settings ConfigMap named name with data.
func settingContent(t *testing.T, name string, data map[string]interface{}) []byte {
	t.Helper()
	b, err := yaml.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": name, "namespace": "flux-system"},
		"data":     data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSettingsPath(t *testing.T) {
	if got := SettingsPath("example.invalid", PlatformValues.File); got != settingsPath {
		t.Fatalf("SettingsPath = %q; want %q", got, settingsPath)
	}
}

func TestUpdateSettingCreatesTheFileThenChangesTheGivenValuesOnly(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	out, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": true, "marketplace.brand.name": "Acme"}, "Set the marketplace", "", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	obj, data, sha := settingFile(t, f, d)
	created := "ingress:\n  marketplace:\n    enabled: true\nmarketplace:\n  brand:\n    name: Acme\n"
	if data["values.yaml"] != created || len(data) != 1 {
		t.Fatalf("the data is %v; want values.yaml %q alone", data, created)
	}
	if obj.GetKind() != "ConfigMap" || obj.GetName() != "catalyst-platform-settings" || obj.GetNamespace() != "flux-system" ||
		obj.GetLabels()[FluxWatchLabel] != FluxWatchEnabled || obj.GetLabels()[ManagedByLabel] != ManagedByValue ||
		obj.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the file holds %v; want the ConfigMap flux-system/catalyst-platform-settings, watched, managed by flux, carrying the change", obj.Object)
	}
	commits := f.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Set the marketplace\n") || commits[0].Author != testUser || !strings.Contains(commits[0].Message, "Requested-Via: api") {
		t.Fatalf("commits %+v; want one commit \"Set the marketplace\" by the user", commits)
	}
	if !out.Applied || out.Noop || out.ETag != sha || len(out.Targets) != 1 ||
		out.Targets[0] != (Target{APIVersion: "v1", Kind: "ConfigMap", Namespace: "flux-system", Name: "catalyst-platform-settings", Path: settingsPath, Op: gitwrite.OpUpsert}) {
		t.Fatalf("outcome %+v; want applied with the ConfigMap as target", out)
	}
	if cm := c.Get(testCluster, "configmap", "flux-system", "catalyst-platform-settings"); cm == nil || cm.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the cache holds %v; want the ConfigMap with change %s", cm, out.ChangeID)
	}

	if _, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "Set the marketplace", "", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	_, data, _ = settingFile(t, f, d)
	changed := "ingress:\n  marketplace:\n    enabled: false\nmarketplace:\n  brand:\n    name: Acme\n"
	if data["values.yaml"] != changed || len(f.Commits()) != 2 {
		t.Fatalf("after the second change the data is %v and %d commits; want %q and 2", data, len(f.Commits()), changed)
	}

	again, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "Set the marketplace", "", testUser, gitwrite.ViaAPI)
	if err != nil || !again.Noop || len(f.Commits()) != 2 {
		t.Fatalf("the same change again: %+v, %v, %d commits; want a no-op and no commit", again, err, len(f.Commits()))
	}
}

func TestUpdateSettingKeepsTheOtherKeysOfTheConfigMap(t *testing.T) {
	f, _, d := newTest(t)
	f.Put(OfferRepo, settingsPath, settingContent(t, "catalyst-platform-settings", map[string]interface{}{
		"values.yaml": "console:\n  sidebar: compact\n",
		"other.yaml":  "kept: true\n",
	}))
	if _, err := UpdateSetting(context.Background(), d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": true}, "s", "", testUser, gitwrite.ViaConsole); err != nil {
		t.Fatal(err)
	}
	_, data, _ := settingFile(t, f, d)
	want := map[string]interface{}{
		"values.yaml": "console:\n  sidebar: compact\ningress:\n  marketplace:\n    enabled: true\n",
		"other.yaml":  "kept: true\n",
	}
	if !reflect.DeepEqual(data, want) {
		t.Fatalf("the data is %v; want %v", data, want)
	}
}

func TestUpdateSettingRefusals(t *testing.T) {
	enable := map[string]interface{}{"ingress.marketplace.enabled": true}
	stale := "0000000000000000000000000000000000000000"
	cases := []struct {
		name     string
		fqdn     string
		setting  Setting
		values   map[string]interface{}
		file     []byte
		ifMatch  string
		invalid  bool
		conflict bool
	}{
		{name: "no FQDN", fqdn: "", setting: PlatformValues, values: enable, invalid: true},
		{name: "an FQDN that is a path", fqdn: "a/b", setting: PlatformValues, values: enable, invalid: true},
		{name: "no value", fqdn: "example.invalid", setting: PlatformValues, values: nil, invalid: true},
		{name: "no value with If-Match", fqdn: "example.invalid", setting: PlatformValues, values: nil, ifMatch: gitwrite.AbsentSHA, invalid: true},
		{name: "an empty path segment", fqdn: "example.invalid", setting: PlatformValues, values: map[string]interface{}{"ingress..enabled": true}, invalid: true},
		{name: "an empty path", fqdn: "example.invalid", setting: PlatformValues, values: map[string]interface{}{"": true}, invalid: true},
		{name: "a path that leads into another", fqdn: "example.invalid", setting: PlatformValues, values: map[string]interface{}{"a": 1, "a.b": 2}, invalid: true},
		{name: "a path that leads two levels into another", fqdn: "example.invalid", setting: PlatformValues, values: map[string]interface{}{"a.b.c": 1, "a-b": 2, "a": 3}, invalid: true},
		{name: "a setting file in a folder", fqdn: "example.invalid", setting: Setting{File: "a/b.yaml", Name: "x", Key: "values.yaml"}, values: enable, invalid: true},
		{name: "a setting without a file", fqdn: "example.invalid", setting: Setting{Name: "x", Key: "values.yaml"}, values: enable, invalid: true},
		{name: "a setting without a ConfigMap name", fqdn: "example.invalid", setting: Setting{File: "b.yaml", Key: "values.yaml"}, values: enable, invalid: true},
		{name: "a setting without a key", fqdn: "example.invalid", setting: Setting{File: "b.yaml", Name: "x"}, values: enable, invalid: true},
		{name: "a value where a map is set", fqdn: "example.invalid", setting: PlatformValues, values: enable,
			file: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\ndata:\n  values.yaml: |\n    ingress: none\n"), invalid: true},
		{name: "a value where a map is set, with a stale If-Match", fqdn: "example.invalid", setting: PlatformValues, values: enable, ifMatch: stale,
			file: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\ndata:\n  values.yaml: |\n    ingress: none\n"), invalid: true},
		{name: "a stale If-Match", fqdn: "example.invalid", setting: PlatformValues, values: enable, ifMatch: stale, conflict: true,
			file: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\ndata: {}\n")},
		{name: "a file of another ConfigMap", fqdn: "example.invalid", setting: PlatformValues, values: enable,
			file: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n  namespace: flux-system\ndata: {}\n")},
		{name: "a file of another kind", fqdn: "example.invalid", setting: PlatformValues, values: enable,
			file: []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\n")},
		{name: "a file that is no object", fqdn: "example.invalid", setting: PlatformValues, values: enable, file: []byte(": : :\n")},
		{name: "a values key that is no document", fqdn: "example.invalid", setting: PlatformValues, values: enable,
			file: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\ndata:\n  values.yaml: \"- a\\n- b\\n\"\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, d := newTest(t)
			d.FQDN = tc.fqdn
			if tc.file != nil {
				f.Put(OfferRepo, settingsPath, tc.file)
			}
			_, err := UpdateSetting(context.Background(), d, tc.setting, tc.values, "s", tc.ifMatch, testUser, gitwrite.ViaAPI)
			if err == nil || errors.Is(err, ErrInvalid) != tc.invalid || gitwrite.IsConflict(err) != tc.conflict {
				t.Fatalf("UpdateSetting: %v; want an error, ErrInvalid %v, a conflict %v", err, tc.invalid, tc.conflict)
			}
			if n := len(f.Commits()); n != 0 {
				t.Fatalf("%d commits; want none", n)
			}
		})
	}
}

func TestUpdateSettingHonoursIfMatch(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	enable := map[string]interface{}{"ingress.marketplace.enabled": true}
	if _, err := UpdateSetting(ctx, d, PlatformValues, enable, "s", gitwrite.AbsentSHA, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatalf("create with If-Match absent: %v", err)
	}
	_, _, sha := settingFile(t, f, d)
	var conflict *gitwrite.ConflictError
	for _, stale := range []string{gitwrite.AbsentSHA, "0000000000000000000000000000000000000000"} {
		_, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "s", stale, testUser, gitwrite.ViaAPI)
		if !errors.As(err, &conflict) || conflict.Current != sha {
			t.Fatalf("update with If-Match %q: %v; want a conflict naming %s", stale, err, sha)
		}
	}
	if _, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "s", sha, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatalf("update with the current If-Match: %v", err)
	}
	if n := len(f.Commits()); n != 2 {
		t.Fatalf("%d commits; want the create and the update", n)
	}
}

// movingSettings is a repository in which another writer changes the
// settings file between the read of UpdateSetting and its commit, on the
// first times commits: change n sets console.sidebar to move-n. It counts the
// commits and the reads.
type movingSettings struct {
	*flux
	t     *testing.T
	times int
	calls int
	reads int
}

func (m *movingSettings) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	m.reads++
	return m.flux.Read(ctx, s, r, path)
}

func (m *movingSettings) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	m.calls++
	if m.calls <= m.times {
		m.Put(OfferRepo, settingsPath, settingContent(m.t, "catalyst-platform-settings", map[string]interface{}{"values.yaml": fmt.Sprintf("console:\n  sidebar: move-%d\n", m.calls)}))
	}
	return m.flux.Commit(ctx, c)
}

func TestUpdateSettingRetriesAConflictThreeTimesWithoutIfMatch(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	moving := &movingSettings{flux: f, t: t, times: 3}
	d.Git = moving
	enable := map[string]interface{}{"ingress.marketplace.enabled": true}
	if _, err := UpdateSetting(ctx, d, PlatformValues, enable, "s", "", testUser, gitwrite.ViaAPI); err != nil || moving.calls != 4 {
		t.Fatalf("err %v after %d commits; want the fourth committed", err, moving.calls)
	}
	_, data, _ := settingFile(t, f, d)
	kept := "console:\n  sidebar: move-3\ningress:\n  marketplace:\n    enabled: true\n"
	if data["values.yaml"] != kept || len(f.Commits()) != 1 {
		t.Fatalf("the data is %v after %d commits; want %q, the value of the third move kept, in one commit", data, len(f.Commits()), kept)
	}

	moving.calls, moving.times, moving.reads = 0, 4, 0
	_, err := UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "s", "", testUser, gitwrite.ViaAPI)
	if !gitwrite.IsConflict(err) || moving.calls != 4 || len(f.Commits()) != 1 {
		t.Fatalf("err %v after %d commits, %d in the repository; want a conflict after four, none committed", err, moving.calls, len(f.Commits()))
	}
	perTry := moving.reads / 4
	if perTry == 0 || moving.reads%4 != 0 {
		t.Fatalf("%d reads in four tries", moving.reads)
	}

	// With If-Match the file is not read again: one try, its reads only.
	_, _, sha := settingFile(t, f, d)
	moving.calls, moving.times, moving.reads = 0, 1, 0
	_, err = UpdateSetting(ctx, d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": false}, "s", sha, testUser, gitwrite.ViaAPI)
	if !gitwrite.IsConflict(err) || moving.calls != 1 || moving.reads != perTry || len(f.Commits()) != 1 {
		t.Fatalf("with If-Match: err %v after %d commits and %d reads, %d in the repository; want a conflict after one try (%d reads), not retried",
			err, moving.calls, moving.reads, len(f.Commits()), perTry)
	}
}

func TestUpdateSettingKeepsTheMetadataOfTheFile(t *testing.T) {
	f, _, d := newTest(t)
	f.Put(OfferRepo, settingsPath, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: catalyst-platform-settings\n  namespace: flux-system\n"+
		"  labels:\n    team: platform\n  annotations:\n    note: kept\n    "+ChangeIDAnnotation+": old\n"+
		"binaryData:\n  logo.png: aGk=\nimmutable: false\ndata:\n  values.yaml: |\n    console:\n      sidebar: compact\n"))
	out, err := UpdateSetting(context.Background(), d, PlatformValues, map[string]interface{}{"ingress.marketplace.enabled": true}, "s", "", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	obj, data, _ := settingFile(t, f, d)
	labels := map[string]string{"team": "platform", ManagedByLabel: ManagedByValue, FluxWatchLabel: FluxWatchEnabled}
	annotations := map[string]string{"note": "kept", ChangeIDAnnotation: out.ChangeID}
	logo, _, _ := unstructured.NestedString(obj.Object, "binaryData", "logo.png")
	immutable, found, _ := unstructured.NestedBool(obj.Object, "immutable")
	if !reflect.DeepEqual(obj.GetLabels(), labels) || !reflect.DeepEqual(obj.GetAnnotations(), annotations) || logo != "aGk=" || !found || immutable {
		t.Fatalf("the file holds %v; want labels %v, annotations %v, binaryData and immutable kept", obj.Object, labels, annotations)
	}
	if want := "console:\n  sidebar: compact\ningress:\n  marketplace:\n    enabled: true\n"; data["values.yaml"] != want {
		t.Fatalf("the values are %q; want %q", data["values.yaml"], want)
	}
}

// TestSetValueCombinations covers what a dotted path finds on its way.
func TestSetValueCombinations(t *testing.T) {
	cases := []struct {
		name   string
		before string
		path   string
		value  interface{}
		after  string
		err    bool
	}{
		{name: "an empty document", before: "{}", path: "a.b", value: true, after: "a:\n  b: true\n"},
		{name: "a sibling kept", before: "a:\n  c: 1\n", path: "a.b", value: "x", after: "a:\n  b: x\n  c: 1\n"},
		{name: "a value replaced", before: "a:\n  b: false\n", path: "a.b", value: true, after: "a:\n  b: true\n"},
		{name: "a map replaced by a value", before: "a:\n  b:\n    c: 1\n", path: "a.b", value: 2, after: "a:\n  b: 2\n"},
		{name: "a null on the way", before: "a: null\n", path: "a.b", value: 1, after: "a:\n  b: 1\n"},
		{name: "a top-level value", before: "a: 1\n", path: "b", value: 2, after: "a: 1\nb: 2\n"},
		{name: "a value on the way", before: "a: 1\n", path: "a.b", value: 2, err: true},
		{name: "a list on the way", before: "a:\n- 1\n", path: "a.b", value: 2, err: true},
		{name: "a trailing dot", before: "{}", path: "a.", value: 1, err: true},
		{name: "a leading dot", before: "{}", path: ".a", value: 1, err: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]interface{}{}
			if err := yaml.Unmarshal([]byte(tc.before), &values); err != nil {
				t.Fatal(err)
			}
			err := setValue(values, tc.path, tc.value)
			if tc.err {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("setValue: %v; want ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := yaml.Marshal(values)
			if string(b) != tc.after {
				t.Fatalf("the document is %q; want %q", b, tc.after)
			}
		})
	}
}

// TestKitPlatformReleaseReadsTheSettingsAfterTheDefaults holds slot 13 of the
// kit to the order that lets a setting win: the kit defaults first, the
// settings of the Sovereign next (optional, since a Sovereign that never set
// one has no file), and no inline value of the same key, since inline values
// win over every valuesFrom entry.
func TestKitPlatformReleaseReadsTheSettingsAfterTheDefaults(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(kitDir, "13-bp-catalyst-platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var hr, defaults *unstructured.Unstructured
	for _, part := range strings.Split("\n"+string(raw), "\n---") {
		doc := map[string]interface{}{}
		if err := yaml.Unmarshal([]byte(part), &doc); err != nil {
			t.Fatal(err)
		}
		obj := &unstructured.Unstructured{Object: doc}
		switch {
		case obj.GetKind() == "HelmRelease" && obj.GetName() == "bp-catalyst-platform":
			hr = obj
		case obj.GetKind() == "ConfigMap" && obj.GetName() == "catalyst-platform-defaults":
			defaults = obj
		}
	}
	if hr == nil || defaults == nil {
		t.Fatalf("slot 13 holds HelmRelease %v and ConfigMap %v; want both", hr != nil, defaults != nil)
	}
	from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	want := []interface{}{
		map[string]interface{}{"kind": "ConfigMap", "name": "catalyst-platform-defaults", "valuesKey": "values.yaml"},
		map[string]interface{}{"kind": "ConfigMap", "name": PlatformValues.Name, "valuesKey": PlatformValues.Key, "optional": true},
	}
	if len(from) < len(want) || !reflect.DeepEqual(from[:len(want)], want) {
		t.Fatalf("bp-catalyst-platform reads %v first; want %v", from, want)
	}
	if _, ok, _ := unstructured.NestedFieldNoCopy(hr.Object, "spec", "values", "ingress", "marketplace", "enabled"); ok {
		t.Fatal("bp-catalyst-platform sets ingress.marketplace.enabled inline; an inline value wins over the settings")
	}
	if defaults.GetNamespace() != hr.GetNamespace() || defaults.GetLabels()[FluxWatchLabel] != FluxWatchEnabled {
		t.Fatalf("the defaults ConfigMap is %s/%s with labels %v; want the namespace of the HelmRelease and the watch label", defaults.GetNamespace(), defaults.GetName(), defaults.GetLabels())
	}
	doc, _, _ := unstructured.NestedString(defaults.Object, "data", "values.yaml")
	values := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := unstructured.NestedFieldNoCopy(values, "ingress", "marketplace", "enabled"); !ok || v != "${MARKETPLACE_ENABLED:-true}" {
		t.Fatalf("the defaults set ingress.marketplace.enabled to %v; want ${MARKETPLACE_ENABLED:-true}", v)
	}
}
