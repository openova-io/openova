package storageroll

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// world is a cluster in memory: its API and, at each tick of its clock, the
// controllers a run waits for (a workload's controller and the scheduler, the
// volume's detach, the driver's node roll).
type world struct {
	t       *testing.T
	now     time.Time
	changed time.Time // when the rendered Secret took the new key
	serial  int
	nodes   []*fakeNode
	pods    []*fakePod

	driver        string // CLOUD_STORAGE_DRIVER
	strategy      string // the driver DaemonSet's update strategy
	rendered      string // the access key in the rendered Secret
	templateTaken bool   // the DaemonSet's template has the new key's hash
	stuckVolume   string // a node whose volumes never detach
	rollStands    bool   // the driver's node roll replaces nothing
	newNotReady   bool   // a replaced driver Pod does not get Ready

	kured     map[string]string // annotations; nil is no DaemonSet kured
	kuredArgs []string
	kuredRV   int

	onTick     func()
	onPatch    func(path string) // before a patch is judged
	evictCode  int               // answer of every eviction, when set
	writes     []string
	maxCordons int
}

type fakeNode struct {
	name    string
	rv      int
	cordon  bool
	mark    string
	ready   bool
	taint   string
	volumes []string // volume handles attached
}

type fakePod struct {
	ns, name, uid, node, owner string
	created                    time.Time
	ends                       time.Time // when a terminating Pod is gone; zero is running
	readyAt                    time.Time
	volume                     string
	budget                     bool // a PodDisruptionBudget refuses its eviction
	static                     bool
}

const (
	oldKey, newKey = "OLD-ID", "NEW-ID"
	testDriver     = "disk.csi.example.test"
	lockKey        = "example.test/lock"
)

func newWorld(t *testing.T, nodes ...string) *world {
	w := &world{t: t, now: time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC), driver: testDriver, strategy: "OnDelete",
		rendered: newKey, templateTaken: true, kured: map[string]string{}, kuredArgs: []string{"--period=1h", "--lock-annotation=" + lockKey}, kuredRV: 1}
	w.changed = w.now.Add(-time.Hour)
	for i, n := range nodes {
		vol := fmt.Sprintf("vol-%d", i)
		w.nodes = append(w.nodes, &fakeNode{name: n, rv: 1, ready: true, volumes: []string{vol}})
		w.add(&fakePod{ns: "disk", name: "driver-" + n, node: n, owner: "DaemonSet", created: w.changed.Add(-time.Hour)})
		w.add(&fakePod{ns: "app", name: "db-" + n, node: n, owner: "StatefulSet", created: w.changed.Add(-time.Hour), volume: vol})
		w.add(&fakePod{ns: "kube-system", name: "static-" + n, node: n, owner: "Node", static: true})
	}
	return w
}

func (w *world) add(p *fakePod) *fakePod {
	w.serial++
	p.uid = fmt.Sprintf("uid-%d", w.serial)
	w.pods = append(w.pods, p)
	return p
}

func (w *world) node(name string) *fakeNode {
	for _, n := range w.nodes {
		if n.name == name {
			return n
		}
	}
	w.t.Fatalf("no node %s", name)
	return nil
}

func (w *world) pod(name string) *fakePod {
	for _, p := range w.pods {
		if p.name == name {
			return p
		}
	}
	w.t.Fatalf("no Pod %s", name)
	return nil
}

func isDriver(p *fakePod) bool { return p.ns == "disk" }

func (w *world) tick(d time.Duration) {
	w.now = w.now.Add(d)
	if w.onTick != nil {
		w.onTick()
	}
	cordons := 0
	for _, n := range w.nodes {
		if n.mark != "" {
			cordons++
		}
	}
	w.maxCordons = max(w.maxCordons, cordons)
	// The driver's node roll: a Pod of an earlier template, on a cordoned node
	// with no volume, while every other one is Ready.
	for _, p := range slices.Clone(w.pods) {
		n := w.node(p.node)
		if w.rollStands || !w.templateTaken || !isDriver(p) || !p.created.Before(w.changed) || !n.cordon || len(n.volumes) > 0 {
			continue
		}
		if slices.ContainsFunc(w.pods, func(q *fakePod) bool { return isDriver(q) && q != p && q.readyAt.After(w.now) }) {
			continue
		}
		w.pods = slices.DeleteFunc(w.pods, func(q *fakePod) bool { return q == p })
		ready := w.now.Add(20 * time.Second)
		if w.newNotReady {
			ready = w.now.Add(1000 * time.Hour)
		}
		w.add(&fakePod{ns: p.ns, name: p.name, node: p.node, owner: p.owner, created: w.now, readyAt: ready})
	}
	for _, p := range slices.Clone(w.pods) {
		if p.ends.IsZero() || p.ends.After(w.now) {
			continue
		}
		w.pods = slices.DeleteFunc(w.pods, func(q *fakePod) bool { return q == p })
		if from := w.node(p.node); p.volume != "" && w.stuckVolume != p.node {
			from.volumes = slices.DeleteFunc(from.volumes, func(v string) bool { return v == p.volume })
		}
		for _, n := range w.nodes {
			if !n.cordon && n.name != p.node {
				w.add(&fakePod{ns: p.ns, name: p.name, node: n.name, owner: p.owner, created: w.now, volume: p.volume, budget: p.budget})
				if p.volume != "" {
					n.volumes = append(n.volumes, p.volume)
				}
				break
			}
		}
	}
}

type obj = map[string]any

func ready(ok bool) []obj {
	s := "False"
	if ok {
		s = "True"
	}
	return []obj{{"type": "Ready", "status": s}}
}

func (w *world) nodeJSON(n *fakeNode) obj {
	m := obj{"name": n.name, "resourceVersion": fmt.Sprint(n.rv)}
	if n.mark != "" {
		m["annotations"] = obj{Mark: n.mark}
	}
	spec := obj{"unschedulable": n.cordon}
	if n.taint != "" {
		spec["taints"] = []obj{{"key": n.taint, "effect": "NoSchedule"}}
	}
	return obj{"metadata": m, "spec": spec, "status": obj{"conditions": ready(n.ready)}}
}

func (w *world) podJSON(p *fakePod) obj {
	m := obj{"name": p.name, "namespace": p.ns, "uid": p.uid, "creationTimestamp": p.created.Format(time.RFC3339)}
	if p.owner != "" {
		m["ownerReferences"] = []obj{{"kind": p.owner, "controller": true}}
	}
	if p.static {
		m["annotations"] = obj{"kubernetes.io/config.mirror": "x"}
	}
	if !p.ends.IsZero() {
		m["deletionTimestamp"] = p.ends.Format(time.RFC3339)
	}
	return obj{"metadata": m, "spec": obj{"nodeName": p.node}, "status": obj{"phase": "Running", "conditions": ready(!p.readyAt.After(w.now))}}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func answerJSON(code int, v any) (int, []byte, error) {
	b, err := json.Marshal(v)
	return code, b, err
}

func (w *world) get(path string) (int, []byte, error) {
	u, err := url.Parse(path)
	if err != nil {
		w.t.Fatal(err)
	}
	field, label := u.Query().Get("fieldSelector"), u.Query().Get("labelSelector")
	list := func(items []obj) (int, []byte, error) { return answerJSON(200, obj{"items": items}) }
	switch u.Path {
	case "/api/v1/nodes":
		var out []obj
		for _, n := range w.nodes {
			out = append(out, w.nodeJSON(n))
		}
		return list(out)
	case "/api/v1/pods", "/api/v1/namespaces/disk/pods", "/api/v1/namespaces/catalyst/pods":
		var out []obj
		for _, p := range w.pods {
			ns := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/api/v1/namespaces/"), "/pods")
			if u.Path != "/api/v1/pods" && p.ns != ns || field != "" && field != "spec.nodeName="+p.node && field != "metadata.name="+p.name {
				continue
			}
			if label != "" && (label != "app=driver" || !isDriver(p)) {
				continue
			}
			out = append(out, w.podJSON(p))
		}
		return list(out)
	case "/api/v1/namespaces/flux-system/configmaps/sovereign-variables":
		return answerJSON(200, obj{"data": obj{"CLOUD_STORAGE_DRIVER": w.driver}})
	case "/api/v1/namespaces/flux-system/secrets/cloud-credentials":
		return answerJSON(200, obj{"metadata": obj{"name": "cloud-credentials"}, "data": obj{"ak": b64(newKey), "sk": b64("new-secret")}})
	case "/api/v1/namespaces/disk/secrets":
		return list([]obj{{"metadata": obj{"name": "cloud-config", "creationTimestamp": w.changed.Add(-9 * time.Hour).Format(time.RFC3339),
			"managedFields": []obj{{"time": w.changed.Format(time.RFC3339)}}},
			"data": obj{"cloud.conf": b64("[Global]\naccess-key = " + w.rendered + "\nsecret-key=new-secret\n")}}})
	case "/apis/storage.k8s.io/v1/volumeattachments":
		var out []obj
		for _, n := range w.nodes {
			for _, v := range n.volumes {
				out = append(out, obj{"metadata": obj{"name": "csi-" + v}, "spec": obj{"attacher": testDriver, "nodeName": n.name}})
			}
		}
		return list(out)
	case "/apis/apps/v1/namespaces/disk/daemonsets":
		updated, total := 0, 0
		for _, p := range w.pods {
			if isDriver(p) {
				total++
				if !w.templateTaken || !p.created.Before(w.changed) {
					updated++
				}
			}
		}
		return list([]obj{{"metadata": obj{"name": "driver", "generation": 2},
			"spec": obj{"updateStrategy": obj{"type": w.strategy}, "selector": obj{"matchLabels": obj{"app": "driver"}},
				"template": obj{"spec": obj{"volumes": []obj{{"name": "c", "secret": obj{"secretName": "cloud-config"}}}}}},
			"status": obj{"observedGeneration": 2, "desiredNumberScheduled": total, "updatedNumberScheduled": updated}}})
	case kuredPath:
		if w.kured == nil {
			return answerJSON(404, obj{"message": "not found"})
		}
		return answerJSON(200, obj{"metadata": obj{"resourceVersion": fmt.Sprint(w.kuredRV), "annotations": w.kured},
			"spec": obj{"template": obj{"spec": obj{"containers": []obj{{"command": []string{"/usr/bin/kured"}, "args": w.kuredArgs}}}}}})
	}
	for _, n := range w.nodes {
		if u.Path == "/api/v1/nodes/"+n.name {
			return answerJSON(200, w.nodeJSON(n))
		}
	}
	w.t.Errorf("the run reads %s, which it needs no right for", path)
	return answerJSON(403, obj{"message": "forbidden"})
}

func (w *world) patch(path string, body []byte) (int, []byte, error) {
	if w.onPatch != nil {
		w.onPatch(path)
	}
	var p struct {
		Metadata struct {
			ResourceVersion string             `json:"resourceVersion"`
			Annotations     map[string]*string `json:"annotations"`
		} `json:"metadata"`
		Spec *struct {
			Unschedulable *bool `json:"unschedulable"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Metadata.ResourceVersion == "" {
		w.t.Errorf("patch of %s without a resourceVersion: %s", path, body)
	}
	if path == kuredPath {
		if p.Metadata.ResourceVersion != fmt.Sprint(w.kuredRV) {
			return answerJSON(409, obj{"message": "conflict"})
		}
		w.kuredRV++
		for k, v := range p.Metadata.Annotations {
			if delete(w.kured, k); v != nil {
				w.kured[k] = *v
			}
		}
		w.writes = append(w.writes, "lock")
		return answerJSON(200, obj{})
	}
	n := w.node(strings.TrimPrefix(path, "/api/v1/nodes/"))
	if p.Metadata.ResourceVersion != fmt.Sprint(n.rv) {
		return answerJSON(409, obj{"message": "conflict"})
	}
	n.rv++
	n.mark, n.cordon = "", p.Spec.Unschedulable != nil && *p.Spec.Unschedulable
	if v := p.Metadata.Annotations[Mark]; v != nil {
		n.mark = *v
	}
	if n.cordon != (n.mark != "") {
		w.t.Errorf("node %s: the mark and the cordon are not one write: %s", n.name, body)
	}
	w.writes = append(w.writes, fmt.Sprintf("node %s cordon=%t", n.name, n.cordon))
	return answerJSON(200, obj{})
}

func (w *world) post(path string, body []byte) (int, []byte, error) {
	for _, p := range w.pods {
		if path != "/api/v1/namespaces/"+p.ns+"/pods/"+p.name+"/eviction" {
			continue
		}
		var e struct {
			DeleteOptions struct {
				GracePeriodSeconds *int `json:"gracePeriodSeconds"`
				Preconditions      struct {
					UID string `json:"uid"`
				} `json:"preconditions"`
			} `json:"deleteOptions"`
		}
		if err := json.Unmarshal(body, &e); err != nil || e.DeleteOptions.Preconditions.UID != p.uid || e.DeleteOptions.GracePeriodSeconds != nil {
			w.t.Errorf("eviction of %s is not of the Pod that was judged, or shortens its end: %s", p.name, body)
		}
		if !w.node(p.node).cordon || p.owner == "DaemonSet" || p.static || p.ns == "catalyst" {
			w.t.Errorf("Pod %s of node %s must not be evicted now", p.name, p.node)
		}
		if w.evictCode != 0 {
			return answerJSON(w.evictCode, obj{"message": "no"})
		}
		if p.budget {
			return answerJSON(429, obj{"message": "Cannot evict pod as it would violate the pod's disruption budget."})
		}
		if p.ends.IsZero() {
			p.ends = w.now.Add(15 * time.Second)
			w.writes = append(w.writes, "evict "+p.name)
		}
		return answerJSON(201, obj{})
	}
	return answerJSON(404, obj{"message": "not found"})
}

var errDead = errors.New("the process is dead")

// process is one run of the command: its API and its clock. It dies before
// call number dies (0: never): nothing it does after that has an effect.
type process struct {
	w           *world
	calls, dies int
}

func (p *process) dead() bool {
	p.calls++
	return p.dies > 0 && p.calls >= p.dies
}

func (p *process) Get(_ context.Context, path string) (int, []byte, error) {
	if p.dead() {
		return 0, nil, ops.Transient(errDead)
	}
	return p.w.get(path)
}

func (p *process) Patch(_ context.Context, path string, body []byte) (int, []byte, error) {
	if p.dead() {
		return 0, nil, ops.Transient(errDead)
	}
	return p.w.patch(path, body)
}

func (p *process) Post(_ context.Context, path string, body []byte) (int, []byte, error) {
	if p.dead() {
		return 0, nil, ops.Transient(errDead)
	}
	return p.w.post(path, body)
}

func (p *process) Now() time.Time { return p.w.now }

func (p *process) Sleep(ctx context.Context, d time.Duration) error {
	if p.dead() {
		return errDead
	}
	p.w.tick(d)
	return ctx.Err()
}

// run starts one process of the command in a Pod on the node on.
func (w *world) run(ctx context.Context, on string, dies int) (*process, []string, error) {
	w.serial++
	name := fmt.Sprintf("run-%d", w.serial)
	w.pods = slices.DeleteFunc(w.pods, func(p *fakePod) bool { return p.ns == "catalyst" })
	w.add(&fakePod{ns: "catalyst", name: name, node: on, owner: "Job"})
	p := &process{w: w, dies: dies}
	said, err := Roll(ctx, []Region{{Name: "own", API: p, PodNamespace: "catalyst", PodName: name}}, w.options(p, name))
	return p, said, err
}

func (w *world) options(p *process, name string) Options {
	return Options{Run: RunID(name, "1"), Clock: p,
		Readers:         []bringup.Reader{{Namespace: "disk", Secret: "cloud-config", INIKey: "cloud.conf", Fields: map[string]string{"access": "access-key", "secret": "secret-key"}}},
		SecretNamespace: "flux-system", SecretName: "cloud-credentials", Keys: map[string]string{"access": "ak", "secret": "sk"},
		EmptyLimit: DefaultEmptyLimit, ReplaceLimit: DefaultReplaceLimit, LockTTL: DefaultLockTTL, Interval: DefaultInterval}
}

// clean fails when a node is cordoned or marked, or the lock is held.
func (w *world) clean(what string) {
	w.t.Helper()
	w.uncordoned(what)
	if len(w.kured) > 0 {
		w.t.Errorf("%s: the lock is left: %v", what, w.kured)
	}
}

func (w *world) uncordoned(what string) {
	w.t.Helper()
	for _, n := range w.nodes {
		if n.cordon || n.mark != "" {
			w.t.Errorf("%s: node %s is left cordoned=%t mark=%q", what, n.name, n.cordon, n.mark)
		}
	}
}

// onNew are the nodes whose driver Pod runs on the new key.
func (w *world) onNew() string {
	var out []string
	for _, p := range w.pods {
		if isDriver(p) && !p.created.Before(w.changed) {
			out = append(out, p.node)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (w *world) setLock(key, holder string, ttl time.Duration) {
	b, err := json.Marshal(lockValue{NodeID: holder, Created: w.now, TTL: ttl})
	if err != nil {
		w.t.Fatal(err)
	}
	w.kured[key] = string(b)
	w.kuredRV++
}
