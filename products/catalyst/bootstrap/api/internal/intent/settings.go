// Settings are the values a sovereign-admin sets for the platform of this
// Sovereign from its console: each is one ConfigMap, committed as a file
// under clusters/<fqdn>/intent/settings/ of the fleet repository. Most live in
// flux-system and are read by a kit HelmRelease through valuesFrom: the watch
// label makes helm-controller render the HelmRelease again as soon as the
// ConfigMap changes. A setting of another namespace (the console sidebar) is
// read by catalyst-api itself. A setting is never written to the cluster and
// never to the kit (clusters/_template): Flux applies the file.
package intent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// SettingsNamespace is the namespace of a settings ConfigMap a HelmRelease
// reads: a HelmRelease reads a ConfigMap of its own namespace, and the kit's
// HelmReleases live in flux-system.
const SettingsNamespace = PlacementNamespace

// Setting names one settings file: File under the settings folder of the
// Sovereign, the ConfigMap Name it holds, and the Key of its data that holds
// the document of the setting. Namespace is the namespace of the ConfigMap:
// empty is SettingsNamespace, where a HelmRelease reads it through valuesFrom.
// A ConfigMap of another namespace is read by catalyst-api and carries no
// watch label: no HelmRelease renders again when it changes.
type Setting struct {
	File      string
	Name      string
	Key       string
	Namespace string
}

// namespace is the namespace of the ConfigMap of s.
func (s Setting) namespace() string {
	if s.Namespace == "" {
		return SettingsNamespace
	}
	return s.Namespace
}

// valid refuses a setting that names no file, ConfigMap or key, or a file in
// a folder.
func (s Setting) valid() error {
	if s.File == "" || strings.Contains(s.File, "/") || s.Name == "" || s.Key == "" {
		return fmt.Errorf("%w: the setting %+v names no file, ConfigMap or key", ErrInvalid, s)
	}
	return nil
}

// PlatformValues is the setting the bp-catalyst-platform HelmRelease (kit
// slot 13) reads, optionally, after the kit defaults: chart values of the
// platform console, such as the marketplace.
var PlatformValues = Setting{File: "platform-values.yaml", Name: "catalyst-platform-settings", Key: fluxValuesKey}

// ConsoleSidebar is the setting of the menu of the Sovereign console: the
// overrides of its entries (a Blueprint name, app:<name> or page:<name>) as
// one JSON document under the key overrides.json of the ConfigMap
// catalyst-system/console-ui-sidebar, which catalyst-api reads.
var ConsoleSidebar = Setting{File: "console-sidebar.yaml", Name: "console-ui-sidebar", Key: "overrides.json", Namespace: "catalyst-system"}

// SettingsDir returns the folder of the settings of one Sovereign:
// clusters/<fqdn>/intent/settings.
func SettingsDir(sovereignFQDN string) string {
	return "clusters/" + sovereignFQDN + "/intent/settings"
}

// SettingsPath returns the repository path of the setting file of one Sovereign.
func SettingsPath(sovereignFQDN, file string) string {
	return SettingsDir(sovereignFQDN) + "/" + file
}

// settingObject is the ConfigMap of the setting s with data. base is the
// ConfigMap of the file when it exists: every other key and value of it
// (labels, annotations, binaryData, immutable) stays as it is. The label
// managed-by flux is added to its labels, and the watch label when a
// HelmRelease reads the ConfigMap.
func settingObject(s Setting, base *unstructured.Unstructured, data map[string]interface{}) *unstructured.Unstructured {
	cm := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}}
	if base != nil {
		cm = base.DeepCopy()
	}
	cm.Object["data"] = data
	cm.SetName(s.Name)
	cm.SetNamespace(s.namespace())
	labels := cm.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ManagedByLabel] = ManagedByValue
	if s.namespace() == SettingsNamespace {
		labels[FluxWatchLabel] = FluxWatchEnabled
	}
	cm.SetLabels(labels)
	return cm
}

// settingData reads the ConfigMap of the setting s and its data from the
// bytes of its file. A file that holds another object is an error: the
// commit would replace what another writer put there.
func settingData(s Setting, content []byte, path string) (*unstructured.Unstructured, map[string]interface{}, error) {
	cm, ok := parseFile(content)
	if !ok || cm.GetKind() != "ConfigMap" || cm.GetName() != s.Name || cm.GetNamespace() != s.namespace() {
		return nil, nil, fmt.Errorf("intent: %s holds no ConfigMap %s/%s", path, s.namespace(), s.Name)
	}
	data, _, err := unstructured.NestedMap(cm.Object, "data")
	if err != nil {
		return nil, nil, fmt.Errorf("intent: the data of %s: %w", path, err)
	}
	if data == nil {
		data = map[string]interface{}{}
	}
	return cm, data, nil
}

// settingValues reads the values document of the key of the setting s from
// data; a key that is no values document is an error.
func settingValues(s Setting, data map[string]interface{}, path string) (map[string]interface{}, error) {
	values := map[string]interface{}{}
	raw, present := data[s.Key]
	if !present {
		return values, nil
	}
	doc, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("intent: the key %s of %s is not a string", s.Key, path)
	}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		return nil, fmt.Errorf("intent: the key %s of %s is not a values document: %w", s.Key, path, err)
	}
	if values == nil {
		values = map[string]interface{}{}
	}
	return values, nil
}

// valuePaths returns the dotted paths of values, sorted. Two paths of which
// one leads into the other ({a: 1, a.b: 2}) are an error: the result would
// depend on the order the map is ranged in.
func valuePaths(values map[string]interface{}) ([]string, error) {
	paths := make([]string, 0, len(values))
	for p := range values {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		keys := strings.Split(p, ".")
		for i := 1; i < len(keys); i++ {
			into := strings.Join(keys[:i], ".")
			if _, both := values[into]; both {
				return nil, fmt.Errorf("%w: the values paths %s and %s overlap", ErrInvalid, into, p)
			}
		}
	}
	return paths, nil
}

// setValue sets the value at the dotted path in values, making the maps on
// the way; a segment that holds something other than a map is an error.
func setValue(values map[string]interface{}, path string, v interface{}) error {
	keys := strings.Split(path, ".")
	for _, k := range keys {
		if k == "" {
			return fmt.Errorf("%w: %q is not a dotted values path", ErrInvalid, path)
		}
	}
	m := values
	for i, k := range keys[:len(keys)-1] {
		next, present := m[k]
		if !present || next == nil {
			child := map[string]interface{}{}
			m[k] = child
			m = child
			continue
		}
		child, ok := next.(map[string]interface{})
		if !ok {
			return fmt.Errorf("%w: %s holds a value, not a map", ErrInvalid, strings.Join(keys[:i+1], "."))
		}
		m = child
	}
	m[keys[len(keys)-1]] = v
	return nil
}

// UpdateSetting commits values, each a dotted values path and its value, to
// the values document of the setting s of this Sovereign; every other value
// of the document and every other key of the ConfigMap stays as it is. A file
// that does not exist yet is created. With ifMatch the file must have that
// blob SHA (gitwrite.AbsentSHA: must not exist); without it a conflict is
// retried up to three times on the file read again. The commit has the scope
// fleet-intent of d.FQDN and the repository OfferRepo, and Submit waits up to
// SyncWait until the cache shows the ConfigMap carrying the change; a commit
// that changes nothing is a no-op. The cluster is never written.
func UpdateSetting(ctx context.Context, d Deps, s Setting, values map[string]interface{}, summary, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := offerDeps(d); err != nil {
		return Outcome{}, err
	}
	if err := s.valid(); err != nil {
		return Outcome{}, err
	}
	if len(values) == 0 {
		return Outcome{}, fmt.Errorf("%w: no value to set", ErrInvalid)
	}
	paths, err := valuePaths(values)
	if err != nil {
		return Outcome{}, err
	}
	return commitSetting(ctx, d, s, func(data map[string]interface{}, path string) error {
		doc, err := settingValues(s, data, path)
		if err != nil {
			return err
		}
		for _, p := range paths {
			if err := setValue(doc, p, values[p]); err != nil {
				return err
			}
		}
		b, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		data[s.Key] = string(b)
		return nil
	}, summary, ifMatch, author, via)
}

// WriteSetting commits doc as the whole document under the key of the
// setting s of this Sovereign; every other key of the ConfigMap and its
// metadata stay as they are. A file that does not exist yet is created.
// ifMatch, the retries, the wait and the no-op are those of UpdateSetting.
// The cluster is never written.
func WriteSetting(ctx context.Context, d Deps, s Setting, doc, summary, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := offerDeps(d); err != nil {
		return Outcome{}, err
	}
	if err := s.valid(); err != nil {
		return Outcome{}, err
	}
	return commitSetting(ctx, d, s, func(data map[string]interface{}, _ string) error {
		data[s.Key] = doc
		return nil
	}, summary, ifMatch, author, via)
}

// commitSetting reads the file of the setting s, lets edit change the data of
// its ConfigMap (empty when there is no file), and submits the ConfigMap.
// With ifMatch the file must have that blob SHA; without it a conflict is
// retried up to three times on the file read again.
func commitSetting(ctx context.Context, d Deps, s Setting, edit func(data map[string]interface{}, path string) error, summary, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	scope, path := gitwrite.FleetIntent(d.FQDN), SettingsPath(d.FQDN, s.File)
	pathOf := func(*unstructured.Unstructured) string { return path }
	for try := 0; ; try++ {
		st, err := readState(ctx, d, scope, OfferRepo, path)
		if err != nil {
			return Outcome{}, err
		}
		var base *unstructured.Unstructured
		data := map[string]interface{}{}
		want := ifMatch
		if st.exists {
			if base, data, err = settingData(s, st.content, path); err != nil {
				return Outcome{}, err
			}
			if want == "" {
				want = st.sha
			}
		} else if want == "" {
			want = gitwrite.AbsentSHA
		}
		if err := edit(data, path); err != nil {
			return Outcome{}, err
		}
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{settingObject(s, base, data)}, nil, pathOf, summary, author, via, want, nil)
		if gitwrite.IsConflict(err) && ifMatch == "" && try < updateRetries {
			continue
		}
		return out, err
	}
}

// AdoptSetting records what runs: when the setting s of this Sovereign has
// no file yet and live, its ConfigMap as the cluster holds it, exists and is
// not marked for deletion, it commits live as the file, by the controller,
// with its data, binaryData, labels and annotations (never the cluster's
// uid, resourceVersion or the last applied configuration) and the labels of
// a setting. It reports whether it committed. A file that exists, or a file
// another writer created first, is left as it is. It does not wait for Flux.
func AdoptSetting(ctx context.Context, d Deps, s Setting, live *unstructured.Unstructured) (bool, error) {
	if err := offerDeps(d); err != nil {
		return false, err
	}
	if err := s.valid(); err != nil {
		return false, err
	}
	if live == nil || live.GetDeletionTimestamp() != nil {
		return false, nil
	}
	if live.GetKind() != "ConfigMap" || live.GetName() != s.Name || live.GetNamespace() != s.namespace() {
		return false, fmt.Errorf("%w: %s %s/%s is not the ConfigMap %s/%s", ErrInvalid, live.GetKind(), live.GetNamespace(), live.GetName(), s.namespace(), s.Name)
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), SettingsPath(d.FQDN, s.File)
	if _, _, err := d.Git.Read(ctx, scope, OfferRepo, path); !errors.Is(err, gitwrite.ErrNotFound) {
		return false, err
	}
	data, _, err := unstructured.NestedMap(live.Object, "data")
	if err != nil {
		return false, fmt.Errorf("intent: the data of %s/%s: %w", live.GetNamespace(), live.GetName(), err)
	}
	if data == nil {
		data = map[string]interface{}{}
	}
	base := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}}
	if bin, ok := live.Object["binaryData"]; ok {
		base.Object["binaryData"] = bin
	}
	changeID := gitwrite.NewChangeID()
	ann := live.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
	ann[ChangeIDAnnotation] = changeID
	base.SetLabels(live.GetLabels())
	base.SetAnnotations(ann)
	b, err := Serialize(settingObject(s, base, data))
	if err != nil {
		return false, err
	}
	_, err = d.Git.Commit(ctx, gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: "Adopt the existing setting " + s.File, ChangeID: changeID, Via: gitwrite.ViaController,
		Files: []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA}}})
	if gitwrite.IsConflict(err) {
		return false, nil
	}
	return err == nil, err
}
