package storageroll

import (
	"context"
	"crypto/sha1" // #nosec G505 -- not for security: Reloader's own fingerprint of a Secret is compared
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

type meta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid"`
	ResourceVersion   string            `json:"resourceVersion"`
	Generation        int64             `json:"generation"`
	Labels            map[string]string `json:"labels"`
	Annotations       map[string]string `json:"annotations"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind       string `json:"kind"`
		UID        string `json:"uid"`
		Controller bool   `json:"controller"`
	} `json:"ownerReferences"`
	ManagedFields []struct {
		Time time.Time `json:"time"`
	} `json:"managedFields"`
}

// written is the latest write of the object that its managed fields record, or
// its creation, as package bringup judges it. A write of a label counts too.
func (m meta) written() time.Time {
	at := m.CreationTimestamp
	for _, f := range m.ManagedFields {
		if f.Time.After(at) {
			at = f.Time
		}
	}
	return at
}

type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

func isReady(cs []condition) bool {
	return slices.Contains(cs, condition{Type: "Ready", Status: "True"})
}

type pod struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		NodeName     string            `json:"nodeName"`
		NodeSelector map[string]string `json:"nodeSelector"`
		Affinity     affinity          `json:"affinity"`
		Tolerations  []toleration      `json:"tolerations"`
		Volumes      []claim           `json:"volumes"`
	} `json:"spec"`
	Status struct {
		Phase      string      `json:"phase"`
		Conditions []condition `json:"conditions"`
	} `json:"status"`
	old bool // a driver Pod that did not start on the key of now
}

func (p pod) ready() bool { return isReady(p.Status.Conditions) }
func (p pod) id() string  { return p.Metadata.Namespace + "/" + p.Metadata.Name }

// virtualOwners is where a virtual cluster notes, on the Pod it runs in the
// host cluster, the owners the Pod has inside; the Pod itself names no
// controller, and one that is evicted is created again from the inside.
const virtualOwners = "vcluster.loft.sh/owner-references"

// controller is the kind and the UID of what would create the Pod again; ""
// when nothing does.
func (p pod) controller() (kind, uid string) {
	owners := p.Metadata.OwnerReferences
	if v := p.Metadata.Annotations[virtualOwners]; v != "" {
		inside := owners[:0:0]
		if json.Unmarshal([]byte(v), &inside) == nil {
			owners = append(slices.Clone(owners), inside...)
		}
	}
	for _, o := range owners {
		if o.Controller {
			return o.Kind, o.UID
		}
	}
	return "", ""
}

type taint struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Effect string `json:"effect"`
}

// lasting is a taint that keeps a Pod without a toleration away for good: those
// Kubernetes itself sets for a state that passes (node.kubernetes.io/...) and
// a mere preference do not.
func (t taint) lasting() bool {
	return (t.Effect == "NoSchedule" || t.Effect == "NoExecute") && !strings.HasPrefix(t.Key, "node.kubernetes.io/")
}

type node struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Unschedulable bool    `json:"unschedulable"`
		Taints        []taint `json:"taints"`
	} `json:"spec"`
	Status struct {
		Conditions      []condition `json:"conditions"`
		VolumesInUse    []string    `json:"volumesInUse"`
		VolumesAttached []struct {
			Name string `json:"name"`
		} `json:"volumesAttached"`
	} `json:"status"`
}

func (n node) mark() string { return n.Metadata.Annotations[Mark] }
func (n node) ready() bool  { return isReady(n.Status.Conditions) }

// takesPods tells whether a Pod without a toleration can be scheduled on n once
// n is healthy.
func (n node) takesPods() bool { return !slices.ContainsFunc(n.Spec.Taints, taint.lasting) }

// set is one DaemonSet that updates OnDelete and reads the cloud key.
type set struct {
	ns, name string
	desired  int
	pods     []pod // its Pods that are not terminating
}

func (s set) id() string { return s.ns + "/" + s.name }

// view is one read of the DaemonSets that need the roll.
type view struct{ sets []set }

func (v view) names() string {
	var out []string
	for _, s := range v.sets {
		out = append(out, "DaemonSet "+s.id())
	}
	return strings.Join(out, ", ")
}

// old are the nodes with a Pod that did not start on the key of now, sorted.
func (v view) old() []string {
	var out []string
	for _, s := range v.sets {
		for _, p := range s.pods {
			if p.old {
				out = append(out, p.Spec.NodeName)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// unready names a DaemonSet that has a Pod missing or not Ready, the Pod of
// the node except not counted.
func (v view) unready(except string) string {
	for _, s := range v.sets {
		if len(s.pods) < s.desired {
			return fmt.Sprintf("DaemonSet %s has %d of %d Pods", s.id(), len(s.pods), s.desired)
		}
		for _, p := range s.pods {
			if p.Spec.NodeName != except && !p.ready() {
				return fmt.Sprintf("the Pod of DaemonSet %s on node %s is not Ready", s.id(), p.Spec.NodeName)
			}
		}
	}
	return ""
}

// view reads the DaemonSets that update OnDelete and read a reader of the pack.
// It is an error that may be tried again while the rendered Secret does not
// hold the key of the bootstrap Secret, or while a DaemonSet's template has not
// taken the change: until then a replaced Pod would prove nothing, or would
// not be replaced at all.
func (r *roller) view(ctx context.Context) (view, error) {
	var v view
	var want map[string]string
	for _, rd := range r.o.Readers {
		var list struct {
			Items []struct {
				Metadata meta `json:"metadata"`
				Spec     struct {
					UpdateStrategy struct {
						Type string `json:"type"`
					} `json:"updateStrategy"`
					Selector struct {
						MatchLabels      map[string]string `json:"matchLabels"`
						MatchExpressions []json.RawMessage `json:"matchExpressions"`
					} `json:"selector"`
					Template struct {
						Metadata meta `json:"metadata"`
						Spec     any  `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
				Status struct {
					ObservedGeneration     int64 `json:"observedGeneration"`
					DesiredNumberScheduled int   `json:"desiredNumberScheduled"`
					UpdatedNumberScheduled int   `json:"updatedNumberScheduled"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := r.get(ctx, "/apis/apps/v1/namespaces/"+rd.Namespace+"/daemonsets", &list); err != nil {
			return view{}, err
		}
		for _, d := range list.Items {
			if d.Spec.UpdateStrategy.Type != "OnDelete" || !readsSecret(d.Spec.Template.Spec, rd.Secret) {
				continue
			}
			s := set{ns: rd.Namespace, name: d.Metadata.Name, desired: d.Status.DesiredNumberScheduled}
			if len(d.Spec.Selector.MatchLabels) == 0 || len(d.Spec.Selector.MatchExpressions) > 0 {
				return view{}, fmt.Errorf("DaemonSet %s selects its Pods by expressions or by nothing, which this command does not read", s.id())
			}
			if want == nil {
				var err error
				if want, err = bringup.Values(ctx, readOnly{r.API}, r.o.SecretNamespace, r.o.SecretName, r.o.Keys); err != nil {
					return view{}, err
				}
			}
			has, err := r.rendered(ctx, rd)
			if err != nil {
				return view{}, err
			}
			for f := range rd.Fields {
				if want[f] == "" || has.fields[f] != want[f] {
					return view{}, ops.Transient(fmt.Errorf("the Secret %s/%s does not hold the field %s of %s/%s yet", rd.Namespace, rd.Secret, f, r.o.SecretNamespace, r.o.SecretName))
				}
			}
			var sel []string
			for k, val := range d.Spec.Selector.MatchLabels {
				sel = append(sel, k+"="+val)
			}
			slices.Sort(sel)
			pods, err := r.pods(ctx, rd.Namespace, "labelSelector", strings.Join(sel, ","))
			if err != nil {
				return view{}, err
			}
			taken := has.takenBy(d.Spec.Template.Metadata, rd)
			never, err := r.neverRolled(ctx, d.Metadata, d.Spec.Template.Metadata, has)
			if err != nil {
				return view{}, err
			}
			old := 0
			for _, p := range pods {
				if p.Metadata.DeletionTimestamp != nil {
					continue
				}
				if p.old = !never && p.Metadata.CreationTimestamp.Before(has.written) && !has.takenBy(p.Metadata, rd); p.old {
					old++
				}
				s.pods = append(s.pods, p)
			}
			// The node roll replaces only a Pod of an earlier template. Without
			// Reloader's note on the template, a Pod that is both old and on the
			// last template means that the template has not taken the change yet.
			if old > 0 && (d.Status.ObservedGeneration < d.Metadata.Generation || !taken && d.Status.UpdatedNumberScheduled+old > len(s.pods)) {
				return view{}, ops.Transient(fmt.Errorf("the template of DaemonSet %s has not taken the change of the Secret %s yet", s.id(), rd.Secret))
			}
			v.sets = append(v.sets, s)
		}
	}
	return v, nil
}

// readsSecret tells whether a Pod spec reads the Secret name: as a volume, a
// projected source, an environment value or an environment source.
func readsSecret(v any, name string) bool {
	switch t := v.(type) {
	case []any:
		return slices.ContainsFunc(t, func(e any) bool { return readsSecret(e, name) })
	case map[string]any:
		for k, e := range t {
			if m, ok := e.(map[string]any); ok && (k == "secret" || k == "secretKeyRef" || k == "secretRef") &&
				(m["secretName"] == name || m["name"] == name) {
				return true
			}
			if readsSecret(e, name) {
				return true
			}
		}
	}
	return false
}

// secret is what a reader's Secret holds.
type secret struct {
	fields  map[string]string // the credential fields of the reader
	hash    string            // Reloader's fingerprint of the data
	written time.Time         // the last write, of the data or of anything else
}

// reloadedFrom is the annotation in which Reloader notes, on the Pod template
// of a workload and so on every Pod made from it, the Secret whose change it
// took last and the fingerprint of the data it then had.
const reloadedFrom = "reloader.stakater.com/last-reloaded-from"

// takenBy tells whether m was made from the data s holds now. The time of a
// write cannot tell that alone: a chart's upgrade writes a label of the Secret
// and changes no key.
func (s secret) takenBy(m meta, rd bringup.Reader) bool {
	var from struct{ Name, Namespace, Hash string }
	return json.Unmarshal([]byte(m.Annotations[reloadedFrom]), &from) == nil &&
		from.Name == rd.Secret && from.Namespace == rd.Namespace && from.Hash == s.hash
}

// settle is the time after a write within which Reloader has taken a change.
const settle = 5 * time.Minute

// neverRolled tells whether the DaemonSet has only ever run on the key of now:
// Reloader has noted no change on its template, and the bootstrap Secret was
// last written before the DaemonSet was created. So it is on an installation
// whose key was never replaced.
func (r *roller) neverRolled(ctx context.Context, set, template meta, has secret) (bool, error) {
	if _, noted := template.Annotations[reloadedFrom]; noted || r.o.Clock.Now().Sub(has.written) < settle {
		return false, nil
	}
	var boot struct {
		Metadata meta `json:"metadata"`
	}
	err := r.get(ctx, "/api/v1/namespaces/"+r.o.SecretNamespace+"/secrets/"+r.o.SecretName, &boot)
	at := boot.Metadata.written()
	return err == nil && !at.IsZero() && at.Before(set.CreationTimestamp), err
}

// fingerprint is Reloader's of a Secret: the SHA-1 of its sorted key=value
// pairs, joined by semicolons.
func fingerprint(data map[string]string) (string, error) {
	var kv []string
	for k, v := range data {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return "", fmt.Errorf("the key %s of the rendered Secret is not base64", k)
		}
		kv = append(kv, k+"="+string(b))
	}
	slices.Sort(kv)
	sum := sha1.Sum([]byte(strings.Join(kv, ";"))) // #nosec G401 -- see the import
	return hex.EncodeToString(sum[:]), nil
}

// rendered reads the reader's Secret. It lists by name, a right the account has.
func (r *roller) rendered(ctx context.Context, rd bringup.Reader) (secret, error) {
	var list struct {
		Items []struct {
			Metadata meta              `json:"metadata"`
			Data     map[string]string `json:"data"`
		} `json:"items"`
	}
	path := "/api/v1/namespaces/" + rd.Namespace + "/secrets?fieldSelector=" + url.QueryEscape("metadata.name="+rd.Secret)
	if err := r.get(ctx, path, &list); err != nil {
		return secret{}, err
	}
	if len(list.Items) != 1 {
		return secret{}, ops.Transient(fmt.Errorf("the rendered Secret %s/%s does not exist", rd.Namespace, rd.Secret))
	}
	it := list.Items[0]
	hash, err := fingerprint(it.Data)
	if err != nil {
		return secret{}, err
	}
	value := func(key string) string {
		b, err := base64.StdEncoding.DecodeString(it.Data[key])
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	if rd.INIKey != "" {
		ini := map[string]string{}
		for _, line := range strings.Split(value(rd.INIKey), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				ini[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		value = func(key string) string { return ini[key] }
	}
	out := map[string]string{}
	for f, k := range rd.Fields {
		out[f] = value(k)
	}
	return secret{fields: out, hash: hash, written: it.Metadata.written()}, nil
}

// readOnly is the region's API as bringup reads it; this package writes no
// Secret.
type readOnly struct{ API }

func (readOnly) Put(context.Context, string, []byte) (int, []byte, error) {
	return 0, nil, errors.New("this command writes no Secret")
}

// message is the API's reason in an answer that is no object.
func message(body []byte) string {
	var st struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &st)
	return st.Message
}

// answer turns an answer that is not 2xx into an error; 409, 429 and 5xx may
// be tried again.
func answer(method, path string, code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	err := fmt.Errorf("%s %s: HTTP %d %s", method, path, code, message(body))
	if code == http.StatusConflict || code == http.StatusTooManyRequests || code >= 500 {
		return ops.Transient(err)
	}
	return err
}

// get reads the object at path into out.
func (r *roller) get(ctx context.Context, path string, out any) error {
	code, body, err := r.API.Get(ctx, path)
	if err != nil {
		return err
	}
	if err := answer(http.MethodGet, path, code, body); err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// pods lists the Pods of ns, or of every namespace, that selector value picks.
func (r *roller) pods(ctx context.Context, ns, selector, value string) ([]pod, error) {
	path := "/api/v1/pods"
	if ns != "" {
		path = "/api/v1/namespaces/" + ns + "/pods"
	}
	var list struct {
		Items []pod `json:"items"`
	}
	err := r.get(ctx, path+"?"+selector+"="+url.QueryEscape(value), &list)
	return list.Items, err
}

func (r *roller) nodes(ctx context.Context) ([]node, error) {
	var list struct {
		Items []node `json:"items"`
	}
	err := r.get(ctx, "/api/v1/nodes", &list)
	return list.Items, err
}

func (r *roller) readNode(ctx context.Context, name string) (node, error) {
	var n node
	path := "/api/v1/nodes/" + name
	code, body, err := r.API.Get(ctx, path)
	if err != nil {
		return n, err
	}
	if code == http.StatusNotFound {
		return n, ops.Transient(fmt.Errorf("%w: node %s is gone", errLost, name))
	}
	if err := answer(http.MethodGet, path, code, body); err != nil {
		return n, err
	}
	return n, json.Unmarshal(body, &n)
}
