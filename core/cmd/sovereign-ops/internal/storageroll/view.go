package storageroll

import (
	"context"
	"encoding/base64"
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
	Annotations       map[string]string `json:"annotations"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind       string `json:"kind"`
		Controller bool   `json:"controller"`
	} `json:"ownerReferences"`
	ManagedFields []struct {
		Time time.Time `json:"time"`
	} `json:"managedFields"`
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
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase      string      `json:"phase"`
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

func (p pod) ready() bool { return isReady(p.Status.Conditions) }

// controller is the kind of the Pod's controller; "" when it has none.
func (p pod) controller() string {
	for _, o := range p.Metadata.OwnerReferences {
		if o.Controller {
			return o.Kind
		}
	}
	return ""
}

type node struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Unschedulable bool `json:"unschedulable"`
		Taints        []struct {
			Key    string `json:"key"`
			Effect string `json:"effect"`
		} `json:"taints"`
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
// n is healthy: the taints Kubernetes itself sets for a state that passes
// (node.kubernetes.io/...) do not count.
func (n node) takesPods() bool {
	for _, t := range n.Spec.Taints {
		if (t.Effect == "NoSchedule" || t.Effect == "NoExecute") && !strings.HasPrefix(t.Key, "node.kubernetes.io/") {
			return false
		}
	}
	return true
}

// set is one DaemonSet that updates OnDelete and reads the cloud key.
type set struct {
	ns, name string
	desired  int
	changed  time.Time // when the Secret it reads last changed
	pods     []pod     // its Pods that are not terminating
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

// old are the nodes with a Pod that started before the key changed, sorted.
func (v view) old() []string {
	var out []string
	for _, s := range v.sets {
		for _, p := range s.pods {
			if p.Metadata.CreationTimestamp.Before(s.changed) {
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
						Spec any `json:"spec"`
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
			has, changed, err := r.rendered(ctx, rd)
			if err != nil {
				return view{}, err
			}
			for f := range rd.Fields {
				if want[f] == "" || has[f] != want[f] {
					return view{}, ops.Transient(fmt.Errorf("the Secret %s/%s does not hold the field %s of %s/%s yet", rd.Namespace, rd.Secret, f, r.o.SecretNamespace, r.o.SecretName))
				}
			}
			s.changed = changed
			var sel []string
			for k, val := range d.Spec.Selector.MatchLabels {
				sel = append(sel, k+"="+val)
			}
			slices.Sort(sel)
			pods, err := r.pods(ctx, rd.Namespace, "labelSelector", strings.Join(sel, ","))
			if err != nil {
				return view{}, err
			}
			old := 0
			for _, p := range pods {
				if p.Metadata.DeletionTimestamp != nil {
					continue
				}
				s.pods = append(s.pods, p)
				if p.Metadata.CreationTimestamp.Before(changed) {
					old++
				}
			}
			// The node roll replaces only a Pod of an earlier template. A Pod
			// that is both old and on the last template means the template has
			// not taken the change of the Secret yet.
			if old > 0 && (d.Status.ObservedGeneration < d.Metadata.Generation || d.Status.UpdatedNumberScheduled+old > len(s.pods)) {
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

// rendered reads the values of the reader's Secret and when it last changed,
// as package bringup judges it: the latest time of its managed fields, or its
// creation. It lists by name, a right the account has.
func (r *roller) rendered(ctx context.Context, rd bringup.Reader) (map[string]string, time.Time, error) {
	var list struct {
		Items []struct {
			Metadata meta              `json:"metadata"`
			Data     map[string]string `json:"data"`
		} `json:"items"`
	}
	path := "/api/v1/namespaces/" + rd.Namespace + "/secrets?fieldSelector=" + url.QueryEscape("metadata.name="+rd.Secret)
	if err := r.get(ctx, path, &list); err != nil {
		return nil, time.Time{}, err
	}
	if len(list.Items) != 1 {
		return nil, time.Time{}, ops.Transient(fmt.Errorf("the rendered Secret %s/%s does not exist", rd.Namespace, rd.Secret))
	}
	it := list.Items[0]
	changed := it.Metadata.CreationTimestamp
	for _, m := range it.Metadata.ManagedFields {
		if m.Time.After(changed) {
			changed = m.Time
		}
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
	return out, changed, nil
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
