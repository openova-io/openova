package storageroll

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// Only the Pods that hold a volume of the driver leave a node: a replaced
// driver Pod drops the mounts of those volumes and of nothing else. Every other
// Pod stays where it is, so the reboot agent's drain is not repeated here, and
// neither the Pod of a Kubernetes upgrade nor a budget of a Pod without such a
// volume is touched.

// claim is one volume of a Pod as far as it can be one of a CSI driver.
type claim struct {
	Name string `json:"name"`
	PVC  *struct {
		ClaimName string `json:"claimName"`
	} `json:"persistentVolumeClaim"`
	Ephemeral *struct{} `json:"ephemeral"` // its claim is named <pod>-<volume>
	CSI       *struct {
		Driver string `json:"driver"`
	} `json:"csi"`
}

type toleration struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Effect   string `json:"effect"`
}

type requirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

type affinity struct {
	NodeAffinity struct {
		Required *struct {
			Terms []struct {
				Expressions []requirement `json:"matchExpressions"`
				Fields      []requirement `json:"matchFields"`
			} `json:"nodeSelectorTerms"`
		} `json:"requiredDuringSchedulingIgnoredDuringExecution"`
	} `json:"nodeAffinity"`
}

// fits tells whether p can run on n once n is healthy, by the node's labels and
// taints. Room and the zone of a volume are not judged: a Pod that waits for
// them is scheduled at the latest when its node is uncordoned.
func (p pod) fits(n node) bool {
	for _, t := range n.Spec.Taints {
		if t.lasting() && !slices.ContainsFunc(p.Spec.Tolerations, func(o toleration) bool {
			return (o.Effect == "" || o.Effect == t.Effect) && (o.Key == t.Key || o.Key == "" && o.Operator == "Exists") &&
				(o.Operator == "Exists" || o.Value == t.Value)
		}) {
			return false
		}
	}
	for k, v := range p.Spec.NodeSelector {
		if have, ok := n.Metadata.Labels[k]; !ok || have != v {
			return false
		}
	}
	req := p.Spec.Affinity.NodeAffinity.Required
	if req == nil {
		return true
	}
	for _, t := range req.Terms {
		if len(t.Expressions)+len(t.Fields) > 0 && matches(t.Expressions, n.Metadata.Labels) &&
			matches(t.Fields, map[string]string{"metadata.name": n.Metadata.Name}) {
			return true
		}
	}
	return false
}

// matches tells whether labels meet every requirement. One by order (Gt, Lt) is
// taken as not met: the Pod is then named instead of evicted.
func matches(rs []requirement, labels map[string]string) bool {
	for _, r := range rs {
		v, has := labels[r.Key]
		ok := false
		switch r.Operator {
		case "In":
			ok = has && slices.Contains(r.Values, v)
		case "NotIn":
			ok = !has || !slices.Contains(r.Values, v)
		case "Exists":
			ok = has
		case "DoesNotExist":
			ok = !has
		}
		if !ok {
			return false
		}
	}
	return true
}

type attachment struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Attacher string `json:"attacher"`
		NodeName string `json:"nodeName"`
		Source   struct {
			PersistentVolumeName string `json:"persistentVolumeName"`
		} `json:"source"`
	} `json:"spec"`
}

// attachments are the VolumeAttachments of the driver to the node.
func (r *roller) attachments(ctx context.Context, name string) ([]attachment, error) {
	var list struct {
		Items []attachment `json:"items"`
	}
	err := r.get(ctx, "/apis/storage.k8s.io/v1/volumeattachments", &list)
	return slices.DeleteFunc(list.Items, func(a attachment) bool {
		return a.Spec.Attacher != r.driver || a.Spec.NodeName != name
	}), err
}

// claims are the claims, namespace/name, bound to a volume of the driver that
// is attached to the node.
func (r *roller) claims(ctx context.Context, name string) (map[string]bool, error) {
	as, err := r.attachments(ctx, name)
	if err != nil || len(as) == 0 {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata meta `json:"metadata"`
			Spec     struct {
				VolumeName string `json:"volumeName"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := r.get(ctx, "/api/v1/persistentvolumeclaims", &list); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range list.Items {
		if c.Spec.VolumeName != "" && slices.ContainsFunc(as, func(a attachment) bool { return a.Spec.Source.PersistentVolumeName == c.Spec.VolumeName }) {
			out[c.Metadata.Namespace+"/"+c.Metadata.Name] = true
		}
	}
	return out, nil
}

// toEvict are the Pods of the node that hold a volume of the driver and have
// not ended. One that no eviction would move holds the node: a Pod of a
// DaemonSet, a static Pod, and one nothing would create again.
func (r *roller) toEvict(ctx context.Context, name string) ([]pod, error) {
	claims, err := r.claims(ctx, name)
	if err != nil {
		return nil, err
	}
	all, err := r.pods(ctx, "", "fieldSelector", "spec.nodeName="+name)
	if err != nil {
		return nil, err
	}
	var out []pod
	for _, p := range all {
		uses := slices.ContainsFunc(p.Spec.Volumes, func(v claim) bool {
			switch {
			case v.PVC != nil:
				return claims[p.Metadata.Namespace+"/"+v.PVC.ClaimName]
			case v.Ephemeral != nil:
				return claims[p.Metadata.Namespace+"/"+p.Metadata.Name+"-"+v.Name]
			}
			return v.CSI != nil && v.CSI.Driver == r.driver
		})
		if !uses || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		if p.Metadata.DeletionTimestamp == nil {
			_, static := p.Metadata.Annotations["kubernetes.io/config.mirror"]
			switch kind, _ := p.controller(); {
			case static || kind == "DaemonSet":
				return nil, &held{r.Name, name, "Pod " + p.id() + " holds a volume of the driver and is bound to the node"}
			case kind == "":
				return nil, &held{r.Name, name, "Pod " + p.id() + " has no controller that would create it again"}
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// movable fails while a Pod the node must lose could not run elsewhere. It asks
// before the node is touched.
func (r *roller) movable(ctx context.Context, name string, nodes []node) error {
	pods, err := r.toEvict(ctx, name)
	if err != nil {
		return err
	}
	for _, p := range pods {
		others := slices.DeleteFunc(slices.Clone(nodes), func(n node) bool { return n.Metadata.Name == name || !p.fits(n) })
		if len(others) == 0 {
			return &held{r.Name, name, "Pod " + p.id() + " holds a volume of the driver and can run on no other node"}
		}
		if !slices.ContainsFunc(others, node.ready) {
			return ops.Transient(fmt.Errorf("node %s: no other node that Pod %s can run on is Ready", name, p.id()))
		}
	}
	return nil
}

// empty evicts the Pods that hold a volume of the driver, each one once, until
// none is left and no volume of the driver is attached to the node.
//
// None is evicted before the API would allow the eviction of every one of them,
// asked as a dry run: a node that cannot be finished loses no Pod, however
// often it is tried. The question comes after the cordon because the cordon can
// change the answer: a database operator moves its primary off a cordoned node,
// and only then does the primary's budget allow the eviction.
func (r *roller) empty(ctx context.Context, name string) error {
	var first map[string]bool    // the Pods of the first look, by UID
	allowed := false             // every eviction was allowed at once
	evicted := map[string]bool{} // by UID
	owners := map[string]bool{}  // the controllers of the evicted Pods
	return r.wait(ctx, name, r.o.EmptyLimit, func() (string, error) {
		pods, err := r.toEvict(ctx, name)
		if err != nil {
			return "", err
		}
		if first == nil {
			first = map[string]bool{}
			for _, p := range pods {
				first[p.Metadata.UID] = true
			}
		}
		var why []string
		ask := func(dry bool) error {
			for _, p := range pods {
				_, owner := p.controller()
				owner = p.Metadata.Namespace + "/" + owner
				if !first[p.Metadata.UID] && owners[owner] {
					return &held{r.Name, name, "Pod " + p.id() + " came back to the cordoned node after its eviction"}
				}
				if p.Metadata.DeletionTimestamp == nil && !evicted[p.Metadata.UID] {
					refused, err := r.evict(ctx, p, dry)
					if err != nil {
						return err
					}
					if refused != "" {
						why = append(why, "the eviction of Pod "+p.id()+" is refused: "+refused)
						continue
					}
					if !dry {
						evicted[p.Metadata.UID], owners[owner] = true, true
					}
				}
				if !dry {
					why = append(why, "Pod "+p.id()+" has not ended")
				}
			}
			return nil
		}
		if !allowed {
			if err := ask(true); err != nil || len(why) > 0 {
				return few(why), err
			}
			allowed = true
		}
		if err := ask(false); err != nil || len(why) > 0 {
			return few(why), err
		}
		return r.attached(ctx, name)
	})
}

// few joins at most maxNamed reasons.
func few(why []string) string {
	if n := len(why); n > maxNamed {
		why = append(why[:maxNamed:maxNamed], fmt.Sprintf("and %d more", n-maxNamed))
	}
	return strings.Join(why, ", ")
}

// evict asks the eviction API to end p, or with dry whether it would. refused
// is the API's reason when a PodDisruptionBudget does not allow it now.
func (r *roller) evict(ctx context.Context, p pod, dry bool) (refused string, err error) {
	path := "/api/v1/namespaces/" + p.Metadata.Namespace + "/pods/" + p.Metadata.Name + "/eviction"
	if dry {
		path += "?dryRun=All"
	}
	body, err := json.Marshal(map[string]any{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata": map[string]any{"name": p.Metadata.Name, "namespace": p.Metadata.Namespace},
		// The Pod that was judged, never one of the same name on another node.
		"deleteOptions": map[string]any{"preconditions": map[string]any{"uid": p.Metadata.UID}},
	})
	if err != nil {
		return "", err
	}
	code, out, err := r.API.Post(ctx, path, body)
	switch {
	case err != nil:
		return "", err
	case code == http.StatusNotFound || code == http.StatusConflict:
		return "", nil // gone, or another Pod by now: the next look tells
	case code == http.StatusTooManyRequests || code == http.StatusInternalServerError:
		// 500 is also the answer for a Pod that two budgets select.
		if refused = message(out); refused == "" {
			refused = fmt.Sprintf("HTTP %d", code)
		}
		return refused, nil
	}
	return "", answer(http.MethodPost, path, code, out)
}

// attached names what still ties a volume of the driver to the node, by the
// same three signs the driver's node roll reads.
func (r *roller) attached(ctx context.Context, name string) (string, error) {
	as, err := r.attachments(ctx, name)
	if err != nil {
		return "", err
	}
	if len(as) > 0 {
		return "the volume of VolumeAttachment " + as[0].Metadata.Name + " is not detached", nil
	}
	n, err := r.readNode(ctx, name)
	if err != nil {
		return "", err
	}
	prefix := "kubernetes.io/csi/" + r.driver + "^"
	for _, u := range n.Status.VolumesInUse {
		if strings.HasPrefix(u, prefix) {
			return "the volume " + u + " is still in use", nil
		}
	}
	for _, a := range n.Status.VolumesAttached {
		if strings.HasPrefix(a.Name, prefix) {
			return "the volume " + a.Name + " is still attached", nil
		}
	}
	return "", nil
}
