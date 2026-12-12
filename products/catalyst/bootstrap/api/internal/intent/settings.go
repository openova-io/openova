// Settings are the values a sovereign-admin sets for the platform of this
// Sovereign from its console: each is one ConfigMap of flux-system, committed
// as a file under clusters/<fqdn>/intent/settings/ of the fleet repository and
// read by a kit HelmRelease through valuesFrom. A setting is never written to
// the cluster and never to the kit (clusters/_template): Flux applies the
// file, and the watch label makes helm-controller render the HelmRelease
// again as soon as the ConfigMap changes.
package intent

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// SettingsNamespace is the namespace of every settings ConfigMap: a
// HelmRelease reads a ConfigMap of its own namespace, and the kit's
// HelmReleases live in flux-system.
const SettingsNamespace = PlacementNamespace

// Setting names one settings file: File under the settings folder of the
// Sovereign, the ConfigMap Name it holds, and the Key of its data that holds
// the values document the HelmRelease reads.
type Setting struct {
	File string
	Name string
	Key  string
}

// PlatformValues is the setting the bp-catalyst-platform HelmRelease (kit
// slot 13) reads, optionally, after the kit defaults: chart values of the
// platform console, such as the marketplace.
var PlatformValues = Setting{File: "platform-values.yaml", Name: "catalyst-platform-settings", Key: fluxValuesKey}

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
// (labels, annotations, binaryData, immutable) stays as it is, and the two
// labels of a setting are added to its labels.
func settingObject(s Setting, base *unstructured.Unstructured, data map[string]interface{}) *unstructured.Unstructured {
	cm := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}}
	if base != nil {
		cm = base.DeepCopy()
	}
	cm.Object["data"] = data
	cm.SetName(s.Name)
	cm.SetNamespace(SettingsNamespace)
	labels := cm.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ManagedByLabel], labels[FluxWatchLabel] = ManagedByValue, FluxWatchEnabled
	cm.SetLabels(labels)
	return cm
}

// settingValues reads the ConfigMap of the setting s, its data and the values
// document of its key from the bytes of its file. A file that holds another
// object, or a key that is no values document, is an error: the commit would
// replace what another writer put there.
func settingValues(s Setting, content []byte, path string) (*unstructured.Unstructured, map[string]interface{}, map[string]interface{}, error) {
	cm, ok := parseFile(content)
	if !ok || cm.GetKind() != "ConfigMap" || cm.GetName() != s.Name || cm.GetNamespace() != SettingsNamespace {
		return nil, nil, nil, fmt.Errorf("intent: %s holds no ConfigMap %s/%s", path, SettingsNamespace, s.Name)
	}
	data, _, err := unstructured.NestedMap(cm.Object, "data")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("intent: the data of %s: %w", path, err)
	}
	if data == nil {
		data = map[string]interface{}{}
	}
	values := map[string]interface{}{}
	if raw, present := data[s.Key]; present {
		doc, ok := raw.(string)
		if !ok {
			return nil, nil, nil, fmt.Errorf("intent: the key %s of %s is not a string", s.Key, path)
		}
		if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
			return nil, nil, nil, fmt.Errorf("intent: the key %s of %s is not a values document: %w", s.Key, path, err)
		}
		if values == nil {
			values = map[string]interface{}{}
		}
	}
	return cm, data, values, nil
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
	if s.File == "" || strings.Contains(s.File, "/") || s.Name == "" || s.Key == "" {
		return Outcome{}, fmt.Errorf("%w: the setting %+v names no file, ConfigMap or key", ErrInvalid, s)
	}
	if len(values) == 0 {
		return Outcome{}, fmt.Errorf("%w: no value to set", ErrInvalid)
	}
	paths, err := valuePaths(values)
	if err != nil {
		return Outcome{}, err
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), SettingsPath(d.FQDN, s.File)
	pathOf := func(*unstructured.Unstructured) string { return path }
	for try := 0; ; try++ {
		st, err := readState(ctx, d, scope, OfferRepo, path)
		if err != nil {
			return Outcome{}, err
		}
		var base *unstructured.Unstructured
		data, doc := map[string]interface{}{}, map[string]interface{}{}
		want := ifMatch
		if st.exists {
			if base, data, doc, err = settingValues(s, st.content, path); err != nil {
				return Outcome{}, err
			}
			if want == "" {
				want = st.sha
			}
		} else if want == "" {
			want = gitwrite.AbsentSHA
		}
		for _, p := range paths {
			if err := setValue(doc, p, values[p]); err != nil {
				return Outcome{}, err
			}
		}
		b, err := yaml.Marshal(doc)
		if err != nil {
			return Outcome{}, err
		}
		data[s.Key] = string(b)
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{settingObject(s, base, data)}, nil, pathOf, summary, author, via, want, nil)
		if gitwrite.IsConflict(err) && ifMatch == "" && try < updateRetries {
			continue
		}
		return out, err
	}
}
