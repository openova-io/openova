// Package bringup moves the bring-up drivers of a Sovereign (the disk drivers
// and the cloud controllers its first boot installs) from one cloud key to
// another. Their releases read the cloud key from the bring-up Secret
// flux-system/cloud-credentials of each region, which first boot writes; the
// key a hand-over or a rotation revokes must leave that Secret, and every
// driver must run on the next key, before the revoke.
//
// The readers are the pack's own: a pack lists in workspaces/bring-up-readers.yaml
// of its folder each Secret its bring-up releases render from the bring-up
// Secret, with the place of each credential field in it. A region is moved in
// three steps, each one read through the API and never assumed:
//
//  1. the bring-up Secret holds the key: Write replaces it with the
//     resourceVersion it read, so a writer in between makes the write fail,
//     and labels it reconcile.fluxcd.io/watch: Enabled, the label by which
//     helm-controller renders a release again as soon as an object of its
//     valuesFrom changes;
//  2. each rendered Secret holds the key: its release was rendered again;
//  3. every Deployment and DaemonSet of the reader's namespace that reads the
//     rendered Secret has rolled: its rollout is complete and each of its Pods
//     was created at or after the rendered Secret last changed. The roll is
//     the kit's own mechanism, Reloader (kit slot 28), into which the overlay
//     of each provider pack opts the bring-up workloads; this package
//     restarts nothing.
//
// Consumers gives steps 1 to 3 of every region as rotation consumers, so the
// propagate stage of a rotation waits for them with rotation.Wait.
package bringup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// File is the list of a pack's bring-up readers, below the pack's folder.
const File = "workspaces/bring-up-readers.yaml"

// The label that makes helm-controller render the releases that read an
// object as soon as it changes, and its value.
const (
	WatchLabel = "reconcile.fluxcd.io/watch"
	WatchValue = "Enabled"
)

// Reader is one Secret a bring-up release renders from the bring-up Secret.
// Fields maps each credential field of the pack's profile to the key of the
// rendered Secret that holds it; when INIKey is set, the one key INIKey holds
// an INI document and Fields maps each credential field to its INI name.
type Reader struct {
	Namespace string            `json:"namespace"`
	Secret    string            `json:"secret"`
	INIKey    string            `json:"iniKey,omitempty"`
	Fields    map[string]string `json:"fields"`
	Report    *Report           `json:"report,omitempty"`
}

// Report is a ConfigMap in which a workload that reads the reader writes the
// outcome of its last call of the cloud: under each of Keys a JSON object
// {"reconciledAt", "error"}. A reader with a report carries the key only when
// every key reports a call after the roll without an error; an error that
// holds one of Refusals is the cloud refusing the key (rotation.ErrRefused).
type Report struct {
	ConfigMap string   `json:"configMap"`
	Keys      []string `json:"keys"`
	Refusals  []string `json:"refusals"`
}

var (
	objectName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	dataKey    = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)
)

// Load reads the pack's list from packDir. A pack without the file declares
// nothing: found is false. A pack whose drivers read no cloud key says so with
// an empty list, `readers: []`.
func Load(packDir string) (readers []Reader, found bool, err error) {
	raw, err := os.ReadFile(filepath.Join(packDir, File)) // #nosec G304 -- a file of the fetched tree
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the pack's %s: %w", File, err)
	}
	readers, err = Parse(raw)
	if err != nil {
		return nil, false, fmt.Errorf("the pack's %s: %w", File, err)
	}
	return readers, true, nil
}

// Parse reads a list in its YAML form (readers: [...]).
func Parse(raw []byte) ([]Reader, error) {
	var f struct {
		Readers []Reader `json:"readers"`
	}
	if err := yaml.UnmarshalStrict(raw, &f); err != nil {
		return nil, err
	}
	return f.Readers, check(f.Readers)
}

// Encode is the list as one line of JSON, the form a status record holds.
func Encode(readers []Reader) (string, error) {
	if err := check(readers); err != nil {
		return "", err
	}
	b, err := json.Marshal(readers)
	return string(b), err
}

// Decode reads a list Encode wrote.
func Decode(s string) ([]Reader, error) {
	var readers []Reader
	if err := json.Unmarshal([]byte(s), &readers); err != nil || readers == nil {
		return nil, fmt.Errorf("not a list of bring-up readers: %q", s)
	}
	return readers, check(readers)
}

func check(readers []Reader) error {
	if readers == nil {
		return errors.New("it has no list of readers; a pack without a reader says readers: []")
	}
	seen := map[string]bool{}
	for i, r := range readers {
		id := r.Namespace + "/" + r.Secret
		switch {
		case !objectName.MatchString(r.Namespace) || !objectName.MatchString(r.Secret):
			return fmt.Errorf("reader %d: %q is not namespace/name of a Secret", i, id)
		case seen[id]:
			return fmt.Errorf("reader %d: the Secret %s is listed twice", i, id)
		case len(r.Fields) == 0:
			return fmt.Errorf("reader %s maps no credential field", id)
		case r.INIKey != "" && !dataKey.MatchString(r.INIKey):
			return fmt.Errorf("reader %s: %q is not a key of a Secret", id, r.INIKey)
		}
		seen[id] = true
		if p := r.Report; p != nil {
			ns, name, _ := strings.Cut(p.ConfigMap, "/")
			if !objectName.MatchString(ns) || !objectName.MatchString(name) || len(p.Keys) == 0 || len(p.Refusals) == 0 {
				return fmt.Errorf("reader %s: its report names no namespace/name of a ConfigMap, no key or no refusal", id)
			}
		}
		for f, k := range r.Fields {
			if f == "" || !dataKey.MatchString(k) {
				return fmt.Errorf("reader %s maps the credential field %q to %q, which is no key", id, f, k)
			}
		}
	}
	return nil
}

// API is the Kubernetes API of one region as this package uses it: a GET of a
// path, which may carry a query, and a PUT of an object. The status code is
// the API's; err is a request that got no answer.
type API interface {
	Get(ctx context.Context, path string) (int, []byte, error)
	Put(ctx context.Context, path string, body []byte) (int, []byte, error)
}

// Region is one region of the Sovereign and its API.
type Region struct {
	Name string
	API  API
}

// ErrAbsent is a bring-up Secret that the region does not have.
var ErrAbsent = errors.New("does not exist")

func secretPath(ns, name string) string { return "/api/v1/namespaces/" + ns + "/secrets/" + name }

// apiError is the error of an answer that is not 2xx; 429 and 5xx may be
// retried.
func apiError(method, path string, code int, body []byte) error {
	var st struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &st)
	err := fmt.Errorf("%s %s: HTTP %d %s", method, path, code, st.Message)
	if code == http.StatusTooManyRequests || code >= 500 {
		return ops.Transient(err)
	}
	return err
}

// secretObject reads a Secret as the API holds it; nil when it does not exist.
func secretObject(ctx context.Context, api API, ns, name string) (map[string]interface{}, error) {
	path := secretPath(ns, name)
	code, body, err := api.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if code < 200 || code > 299 {
		return nil, apiError(http.MethodGet, path, code, body)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return obj, nil
}

// decoded is the value of one key of a Secret's data, trimmed; "" when absent.
func decoded(data map[string]interface{}, key string) string {
	s, _ := data[key].(string)
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Values reads the bring-up Secret ns/name of one region under keys
// (credential field to Secret key): the value of each field, "" for one the
// Secret does not hold. A Secret that does not exist is an error.
func Values(ctx context.Context, api API, ns, name string, keys map[string]string) (map[string]string, error) {
	obj, err := secretObject(ctx, api, ns, name)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("the bring-up Secret %s/%s %w", ns, name, ErrAbsent)
	}
	data, _ := obj["data"].(map[string]interface{})
	out := map[string]string{}
	for f, k := range keys {
		out[f] = decoded(data, k)
	}
	return out, nil
}

// Write makes the bring-up Secret ns/name of one region hold key: the value
// of each credential field of keys goes under its Secret key, every other key
// and every other field of the object stays, and the Secret carries the watch
// label. It changes nothing when the Secret holds both already. Else it
// replaces the Secret with the resourceVersion it read: a writer in between
// makes the API refuse the write, an error a later run gets past by reading
// again. It returns whether it wrote.
func Write(ctx context.Context, api API, ns, name string, keys, key map[string]string) (bool, error) {
	path := secretPath(ns, name)
	obj, err := secretObject(ctx, api, ns, name)
	if err != nil {
		return false, err
	}
	if obj == nil {
		return false, fmt.Errorf("the bring-up Secret %s/%s %w", ns, name, ErrAbsent)
	}
	data, _ := obj["data"].(map[string]interface{})
	if data == nil {
		data = map[string]interface{}{}
	}
	changed := false
	for _, f := range sortedKeys(keys) {
		v := strings.TrimSpace(key[f])
		if v == "" {
			return false, fmt.Errorf("the key written into %s/%s has no credential field %s", ns, name, f)
		}
		if decoded(data, keys[f]) != v {
			data[keys[f]] = base64.StdEncoding.EncodeToString([]byte(v))
			changed = true
		}
	}
	meta, _ := obj["metadata"].(map[string]interface{})
	if meta == nil {
		return false, fmt.Errorf("GET %s: the answer has no metadata", path)
	}
	labels, _ := meta["labels"].(map[string]interface{})
	if labels == nil {
		labels = map[string]interface{}{}
	}
	if labels[WatchLabel] != WatchValue {
		labels[WatchLabel] = WatchValue
		changed = true
	}
	if !changed {
		return false, nil
	}
	if v, _ := meta["resourceVersion"].(string); v == "" {
		return false, fmt.Errorf("GET %s: the answer has no resourceVersion, so the write could overwrite another writer", path)
	}
	meta["labels"], obj["data"] = labels, data
	body, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}
	code, out, err := api.Put(ctx, path, body)
	if err != nil {
		return false, err
	}
	if code == http.StatusConflict {
		return false, ops.Transient(fmt.Errorf("PUT %s: another writer changed the Secret after it was read; the next run reads it again", path))
	}
	if code < 200 || code > 299 {
		return false, apiError(http.MethodPut, path, code, out)
	}
	return true, nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Fingerprint is what a consumer of this package is compared by: the
// rotation.Fingerprint of every credential field of key with its value, in the
// order of the fields' names. It never holds the key.
func Fingerprint(key map[string]string) string {
	var b strings.Builder
	for _, f := range sortedKeys(key) {
		b.WriteString(f + "=" + strings.TrimSpace(key[f]) + "\n")
	}
	return rotation.Fingerprint(b.String())
}

// Consumers are steps 1 to 3 of every region as rotation consumers: per region
// the bring-up Secret ns/name read under keys, then each reader. Every reader
// must map the credential fields keys maps, or the fingerprints could not be
// compared.
func Consumers(regions []Region, ns, name string, keys map[string]string, readers []Reader) ([]rotation.Consumer, error) {
	want := strings.Join(sortedKeys(keys), ",")
	for _, r := range readers {
		if got := strings.Join(sortedKeys(r.Fields), ","); got != want {
			return nil, fmt.Errorf("the bring-up reader %s/%s maps the credential fields %s, and the bring-up Secret holds %s", r.Namespace, r.Secret, got, want)
		}
	}
	var out []rotation.Consumer
	for _, g := range regions {
		out = append(out, bringUpSecret{region: g, ns: ns, name: name, keys: keys})
		for _, r := range readers {
			out = append(out, reader{region: g, r: r})
		}
	}
	return out, nil
}

// Pinned are consumers that compare with fingerprint whatever a wait asks: so
// one wait reads consumers of different values, each against its own.
func Pinned(cs []rotation.Consumer, fingerprint string) []rotation.Consumer {
	out := make([]rotation.Consumer, 0, len(cs))
	for _, c := range cs {
		out = append(out, pinned{c, fingerprint})
	}
	return out
}

type pinned struct {
	rotation.Consumer
	fingerprint string
}

func (p pinned) Carries(ctx context.Context, _ string) (bool, error) {
	return p.Consumer.Carries(ctx, p.fingerprint)
}

// bringUpSecret is step 1 of one region.
type bringUpSecret struct {
	region   Region
	ns, name string
	keys     map[string]string
}

func (b bringUpSecret) Name() string {
	return "region " + b.region.Name + ": the bring-up Secret " + b.ns + "/" + b.name
}

func (b bringUpSecret) Carries(ctx context.Context, fingerprint string) (bool, error) {
	v, err := Values(ctx, b.region.API, b.ns, b.name, b.keys)
	if err != nil {
		return false, err
	}
	return Fingerprint(v) == fingerprint, nil
}

// reader is steps 2 and 3 of one reader in one region.
type reader struct {
	region Region
	r      Reader
}

func (c reader) Name() string {
	return "region " + c.region.Name + ": Secret " + c.r.Namespace + "/" + c.r.Secret + " and the workloads that read it"
}

// Carries is false while the rendered Secret holds another key, and an error
// that names what has not rolled while a workload that reads it has not.
func (c reader) Carries(ctx context.Context, fingerprint string) (bool, error) {
	values, changed, err := c.rendered(ctx)
	if err != nil {
		return false, err
	}
	if Fingerprint(values) != fingerprint {
		return false, nil
	}
	lag, rolledAt, err := c.rolled(ctx, changed)
	if err != nil {
		return false, err
	}
	if lag != "" {
		return false, errors.New(lag)
	}
	if c.r.Report != nil {
		return c.reported(ctx, rolledAt)
	}
	return true, nil
}

// reported reads the reader's report: true when every key reports a call of
// the cloud at or after rolledAt without an error; rotation.ErrRefused when
// such a call failed with one of the report's refusals.
func (c reader) reported(ctx context.Context, rolledAt time.Time) (bool, error) {
	p := c.r.Report
	ns, name, _ := strings.Cut(p.ConfigMap, "/")
	path := "/api/v1/namespaces/" + ns + "/configmaps/" + name
	code, body, err := c.region.API.Get(ctx, path)
	if err != nil {
		return false, err
	}
	if code == http.StatusNotFound {
		return false, fmt.Errorf("the ConfigMap %s does not exist yet", p.ConfigMap)
	}
	if code < 200 || code > 299 {
		return false, apiError(http.MethodGet, path, code, body)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &cm); err != nil {
		return false, fmt.Errorf("GET %s: %w", path, err)
	}
	for _, k := range p.Keys {
		var r struct {
			ReconciledAt time.Time `json:"reconciledAt"`
			Error        string    `json:"error"`
		}
		if err := json.Unmarshal([]byte(cm.Data[k]), &r); err != nil {
			return false, fmt.Errorf("the ConfigMap %s holds no report under %s", p.ConfigMap, k)
		}
		if r.ReconciledAt.Before(rolledAt) {
			return false, fmt.Errorf("the ConfigMap %s reports no call of the cloud under %s since the roll at %s", p.ConfigMap, k, rolledAt.UTC().Format(time.RFC3339))
		}
		if r.Error == "" {
			continue
		}
		msg := r.Error
		if len(msg) > 300 {
			msg = msg[:300]
		}
		for _, refusal := range p.Refusals {
			if strings.Contains(r.Error, refusal) {
				return false, fmt.Errorf("%w: the ConfigMap %s reports under %s at %s: %s", rotation.ErrRefused, p.ConfigMap, k, r.ReconciledAt.UTC().Format(time.RFC3339), msg)
			}
		}
		return false, fmt.Errorf("the ConfigMap %s reports an error under %s: %s", p.ConfigMap, k, msg)
	}
	return true, nil
}

// objectMeta is the part of an object's metadata this package reads.
type objectMeta struct {
	Name              string    `json:"name"`
	Generation        int64     `json:"generation"`
	CreationTimestamp time.Time `json:"creationTimestamp"`
	ManagedFields     []struct {
		Time time.Time `json:"time"`
	} `json:"managedFields"`
}

// rendered reads the rendered Secret through a list of its namespace by its
// name (the list of Secrets is a right the step has in every region; a get of
// each rendered Secret would be one more) and returns the value of each
// credential field and when the Secret last changed: the latest time of its
// managed fields, or its creation when it has none.
func (c reader) rendered(ctx context.Context) (map[string]string, time.Time, error) {
	path := "/api/v1/namespaces/" + c.r.Namespace + "/secrets?fieldSelector=" + url.QueryEscape("metadata.name="+c.r.Secret)
	code, body, err := c.region.API.Get(ctx, path)
	if err != nil {
		return nil, time.Time{}, err
	}
	if code < 200 || code > 299 {
		return nil, time.Time{}, apiError(http.MethodGet, path, code, body)
	}
	var list struct {
		Items []struct {
			Metadata objectMeta             `json:"metadata"`
			Data     map[string]interface{} `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, time.Time{}, fmt.Errorf("GET %s: %w", path, err)
	}
	if len(list.Items) != 1 {
		return nil, time.Time{}, fmt.Errorf("the rendered Secret %s/%s does not exist", c.r.Namespace, c.r.Secret)
	}
	it := list.Items[0]
	changed := it.Metadata.CreationTimestamp
	for _, m := range it.Metadata.ManagedFields {
		if m.Time.After(changed) {
			changed = m.Time
		}
	}
	values := map[string]string{}
	if c.r.INIKey == "" {
		for f, k := range c.r.Fields {
			values[f] = decoded(it.Data, k)
		}
		return values, changed, nil
	}
	ini := iniValues(decoded(it.Data, c.r.INIKey))
	for f, k := range c.r.Fields {
		values[f] = ini[k]
	}
	return values, changed, nil
}

// iniValues are the name=value lines of an INI document, by name, trimmed;
// sections are not told apart.
func iniValues(doc string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// workload is the part of a Deployment or a DaemonSet this package reads.
type workload struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		Replicas       *int64 `json:"replicas"`
		UpdateStrategy struct {
			Type string `json:"type"`
		} `json:"updateStrategy"`
		Selector struct {
			MatchLabels      map[string]string `json:"matchLabels"`
			MatchExpressions []json.RawMessage `json:"matchExpressions"`
		} `json:"selector"`
		Template struct {
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		// Deployment
		Replicas          int64 `json:"replicas"`
		UpdatedReplicas   int64 `json:"updatedReplicas"`
		AvailableReplicas int64 `json:"availableReplicas"`
		// DaemonSet
		DesiredNumberScheduled int64 `json:"desiredNumberScheduled"`
		UpdatedNumberScheduled int64 `json:"updatedNumberScheduled"`
		NumberAvailable        int64 `json:"numberAvailable"`
	} `json:"status"`
}

type container struct {
	Env []struct {
		ValueFrom *struct {
			SecretKeyRef *struct {
				Name string `json:"name"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	} `json:"env"`
	EnvFrom []struct {
		SecretRef *struct {
			Name string `json:"name"`
		} `json:"secretRef"`
	} `json:"envFrom"`
}

type podSpec struct {
	Containers     []container `json:"containers"`
	InitContainers []container `json:"initContainers"`
	Volumes        []struct {
		Secret *struct {
			SecretName string `json:"secretName"`
		} `json:"secret"`
		Projected *struct {
			Sources []struct {
				Secret *struct {
					Name string `json:"name"`
				} `json:"secret"`
			} `json:"sources"`
		} `json:"projected"`
	} `json:"volumes"`
}

// reads tells whether a Pod of the spec reads the Secret name, as a volume,
// a projected source, an environment value or an environment source.
func (s podSpec) reads(name string) bool {
	for _, v := range s.Volumes {
		if v.Secret != nil && v.Secret.SecretName == name {
			return true
		}
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.Secret != nil && src.Secret.Name == name {
					return true
				}
			}
		}
	}
	for _, c := range append(append([]container{}, s.Containers...), s.InitContainers...) {
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Name == name {
				return true
			}
		}
		for _, e := range c.EnvFrom {
			if e.SecretRef != nil && e.SecretRef.Name == name {
				return true
			}
		}
	}
	return false
}

// rolled names what has not rolled since changed: "" when every Deployment and
// DaemonSet of the namespace that reads the rendered Secret has a complete
// rollout and Pods created at or after changed only. No workload that reads
// it is a lag too: the key reaches no driver. rolledAt is when the newest of
// those Pods was created.
func (c reader) rolled(ctx context.Context, changed time.Time) (lag string, rolledAt time.Time, err error) {
	ns := c.r.Namespace
	var lags []string
	found := 0
	rolledAt = changed
	for _, kind := range []string{"Deployment", "DaemonSet"} {
		path := "/apis/apps/v1/namespaces/" + ns + "/" + strings.ToLower(kind) + "s"
		code, body, err := c.region.API.Get(ctx, path)
		if err != nil {
			return "", rolledAt, err
		}
		if code < 200 || code > 299 {
			return "", rolledAt, apiError(http.MethodGet, path, code, body)
		}
		var list struct {
			Items []workload `json:"items"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return "", rolledAt, fmt.Errorf("GET %s: %w", path, err)
		}
		for _, w := range list.Items {
			if !w.Spec.Template.Spec.reads(c.r.Secret) {
				continue
			}
			found++
			lag, newest, err := c.workloadLag(ctx, kind, w, changed)
			if err != nil {
				return "", rolledAt, err
			}
			if lag != "" {
				lags = append(lags, lag)
			}
			if newest.After(rolledAt) {
				rolledAt = newest
			}
		}
	}
	if found == 0 {
		return c.noWorkload(), rolledAt, nil
	}
	return strings.Join(lags, "; "), rolledAt, nil
}

// noWorkload is the lag of a rendered Secret that no workload reads.
func (c reader) noWorkload() string {
	return "no Deployment or DaemonSet of namespace " + c.r.Namespace + " reads the Secret " + c.r.Secret
}

// podObj is the part of a Pod this package reads.
type podObj struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
}

// workloadLag names what of one workload has not rolled since changed, and
// returns when its newest Pod was created. A DaemonSet that updates OnDelete
// replaces a node Pod only when the Pod is deleted; for it the lag names each
// node whose Pod still runs on the old key and the one safe way to move it.
func (c reader) workloadLag(ctx context.Context, kind string, w workload, changed time.Time) (string, time.Time, error) {
	id := kind + " " + c.r.Namespace + "/" + w.Metadata.Name
	if len(w.Spec.Selector.MatchExpressions) > 0 || len(w.Spec.Selector.MatchLabels) == 0 {
		return "", time.Time{}, fmt.Errorf("%s selects its Pods by expressions or by nothing, which this step does not read", id)
	}
	sel := make([]string, 0, len(w.Spec.Selector.MatchLabels))
	for _, k := range sortedKeys(w.Spec.Selector.MatchLabels) {
		sel = append(sel, k+"="+w.Spec.Selector.MatchLabels[k])
	}
	path := "/api/v1/namespaces/" + c.r.Namespace + "/pods?labelSelector=" + url.QueryEscape(strings.Join(sel, ","))
	code, body, err := c.region.API.Get(ctx, path)
	if err != nil {
		return "", time.Time{}, err
	}
	if code < 200 || code > 299 {
		return "", time.Time{}, apiError(http.MethodGet, path, code, body)
	}
	var pods struct {
		Items []podObj `json:"items"`
	}
	if err := json.Unmarshal(body, &pods); err != nil {
		return "", time.Time{}, fmt.Errorf("GET %s: %w", path, err)
	}
	var oldNodes []string
	old := 0
	var newest time.Time
	for _, p := range pods.Items {
		if p.Metadata.CreationTimestamp.After(newest) {
			newest = p.Metadata.CreationTimestamp
		}
		if p.Metadata.CreationTimestamp.Before(changed) {
			old++
			oldNodes = append(oldNodes, p.Spec.NodeName)
		}
	}
	sort.Strings(oldNodes)
	if kind == "DaemonSet" && w.Spec.UpdateStrategy.Type == "OnDelete" && old > 0 {
		return fmt.Sprintf("%s updates OnDelete and its Pods on the nodes %s still run on the old key: drain one of these nodes at a time "+
			"(kubectl cordon <node>; kubectl drain <node> --ignore-daemonsets --delete-emptydir-data), wait until its Pod of %s is replaced "+
			"(the Event NodePodReplaced of the node roll), uncordon it, then the next (the runbooks, section 2.28); deleting such a Pod on a node that holds volumes drops their stage mounts",
			id, strings.Join(oldNodes, ", "), w.Metadata.Name), newest, nil
	}
	st := w.Status
	if st.ObservedGeneration < w.Metadata.Generation {
		return id + " has not observed its last change", newest, nil
	}
	if kind == "Deployment" {
		want := int64(1)
		if w.Spec.Replicas != nil {
			want = *w.Spec.Replicas
		}
		if st.UpdatedReplicas != want || st.AvailableReplicas != want || st.Replicas != want {
			return fmt.Sprintf("%s has %d of %d Pods updated and %d available, %d in all", id, st.UpdatedReplicas, want, st.AvailableReplicas, st.Replicas), newest, nil
		}
	} else if st.UpdatedNumberScheduled != st.DesiredNumberScheduled || st.NumberAvailable != st.DesiredNumberScheduled {
		return fmt.Sprintf("%s has %d of %d node Pods on its last template and %d available", id, st.UpdatedNumberScheduled, st.DesiredNumberScheduled, st.NumberAvailable), newest, nil
	}
	if old > 0 {
		return fmt.Sprintf("%s has %d of %d Pods that started before the Secret %s changed at %s", id, old, len(pods.Items), c.r.Secret, changed.UTC().Format(time.RFC3339)), newest, nil
	}
	return "", newest, nil
}
