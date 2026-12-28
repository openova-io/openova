// Package storageroll moves the node Pods of a cloud's disk driver to a changed
// cloud key, one node at a time (ADR-0060, decision 3).
//
// A disk driver whose node DaemonSet updates only when a Pod is deleted
// (OnDelete) keeps the old key until each node's Pod is replaced, and a
// replaced Pod drops the mounts of its node. So a node is emptied first: the
// run takes the lock kured takes before it drains a node, marks and cordons the
// node, evicts its Pods through the eviction API, waits until no volume of the
// driver is attached, lets the driver's own node roll replace the Pod, reads
// back that the new Pod is Ready and started on the new key, and uncordons.
//
// Which clouds need it is read, not named: the pack's list of bring-up readers
// (package bringup) and the DaemonSets that read them. Where none of them
// updates OnDelete, the driver takes a changed key by itself and nothing is
// touched.
//
// The state of a run is on the node: the annotation Mark, set in the same
// write as the cordon and removed in the same write as the uncordon. Every run
// first uncordons the nodes an ended run left marked. A node cordoned without
// the mark is somebody else's and is never uncordoned.
//
// The run deletes no Pod and forces no eviction.
package storageroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// Mark is the annotation of a node a run has cordoned. Its value is the id of
// that run, which is also the holder of the lock while the run lives.
const Mark = "catalyst.openova.io/storage-roll"

// The defaults of Options. A node is cordoned for at most EmptyLimit +
// ReplaceLimit, which stays below the 15 minutes (drain timeout and lock
// release delay of kured) after which an unschedulable node counts as stuck.
const (
	DefaultEmptyLimit   = 10 * time.Minute
	DefaultReplaceLimit = 4 * time.Minute
	DefaultLockTTL      = 5 * time.Minute
	DefaultInterval     = 10 * time.Second
)

// undoTime bounds the uncordon of a run that was told to stop, unlockTime the
// release of its lock; together they are below the 30 seconds a Pod has
// between SIGTERM and SIGKILL.
const (
	undoTime   = 20 * time.Second
	unlockTime = 5 * time.Second
)

// writeTries bounds the attempts of one write that another writer raced.
const writeTries = 6

// maxNamed bounds the Pods a result names: the termination log of a container
// holds 4096 bytes.
const maxNamed = 5

// API is the Kubernetes API of one region: a GET of a path, which may carry a
// query, a JSON merge patch and a POST. The status code is the API's; err is a
// request that got no answer.
type API interface {
	Get(ctx context.Context, path string) (int, []byte, error)
	Patch(ctx context.Context, path string, body []byte) (int, []byte, error)
	Post(ctx context.Context, path string, body []byte) (int, []byte, error)
}

// Region is one region of the Sovereign.
type Region struct {
	Name string
	API  API
	// PodNamespace and PodName are the run's own Pod, in the region it runs
	// in; empty in a peer region.
	PodNamespace, PodName string
}

// Options are what a run needs besides the regions.
type Options struct {
	// Run is the id of this run: unique for each process, and no node's name
	// (RunID makes one).
	Run string
	// Readers is the pack's list of bring-up readers.
	Readers []bringup.Reader
	// SecretNamespace and SecretName are the bootstrap Secret of each region,
	// which holds the key the drivers have to run on; Keys maps each
	// credential field to its key there.
	SecretNamespace, SecretName string
	Keys                        map[string]string

	Clock                                       rotation.Clock
	EmptyLimit, ReplaceLimit, LockTTL, Interval time.Duration
	Log                                         io.Writer
}

// RunID is the id of one run in the Pod pod. The slash keeps it from being the
// name of a node, whose own lock kured would take for its own.
func RunID(pod, unique string) string { return "storage-roll/" + pod + "/" + unique }

func (o Options) check() error {
	switch {
	case !strings.Contains(o.Run, "/"):
		return fmt.Errorf("the run id %q could be the name of a node", o.Run)
	case o.EmptyLimit <= 0 || o.ReplaceLimit <= 0 || o.Interval <= 0:
		return errors.New("the limits and the interval must be above zero")
	case o.LockTTL < 6*o.Interval:
		return fmt.Errorf("the lock's time limit %s must be at least six intervals of %s, or it ends while the run lives", o.LockTTL, o.Interval)
	}
	return nil
}

// held is a node that cannot be moved to the new key: the run ends with it.
type held struct{ region, node, why string }

func (h *held) Error() string {
	return fmt.Sprintf("held: region %s node %s: %s", h.region, h.node, h.why)
}

// Roll moves the node Pods of every region of regions to the key its bootstrap
// Secret holds, one node of the Sovereign at a time. nil is that every node
// runs on it; an ops.ErrTransient is a run to repeat (the lock is held, the
// run's own node is left, an API did not answer); any other error needs a look,
// and names the node that cannot be emptied, also in the evidence.
//
// The region the run lives in should be the last one of regions: its own node
// ends the run.
func Roll(ctx context.Context, regions []Region, o Options) ([]string, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	var evidence []string
	var later []string
	var rs []*roller
	// Every region is cleaned first: a run that stops at one region must not
	// leave a node cordoned in the next.
	for _, g := range regions {
		r := &roller{Region: g, o: o}
		said, err := r.recover(ctx)
		evidence = append(evidence, said...)
		if err != nil {
			if !errors.Is(err, ops.ErrTransient) {
				return evidence, fmt.Errorf("region %s: %w", g.Name, err)
			}
			later = append(later, "region "+g.Name+": "+err.Error())
			continue
		}
		rs = append(rs, r)
	}
	for _, r := range rs {
		said, err := r.region(ctx)
		evidence = append(evidence, said...)
		var h *held
		switch {
		case err == nil:
		case errors.Is(err, ops.ErrTransient):
			later = append(later, "region "+r.Name+": "+err.Error())
		case errors.As(err, &h):
			return append(evidence, h.Error()), err
		default:
			return evidence, fmt.Errorf("region %s: %w", r.Name, err)
		}
	}
	if len(later) > 0 {
		return evidence, ops.Transient(errors.New(strings.Join(later, "; ")))
	}
	return evidence, nil
}

// roller is a run in one region.
type roller struct {
	Region
	o       Options
	driver  string // the CSI driver whose volumes a node must be free of
	ownNode string
	lockKey string // the annotation this run holds the lock under; "" without it
}

func (r *roller) logf(format string, a ...any) {
	if r.o.Log != nil {
		_, _ = fmt.Fprintf(r.o.Log, "region "+r.Name+": "+format+"\n", a...)
	}
}

// recover uncordons every node an ended run left marked. A run is alive while
// it holds the lock; the lock of one that died stands until its time limit, so
// recover waits until it is either renewed (alive: left alone) or expired.
func (r *roller) recover(ctx context.Context) (said []string, err error) {
	var seen time.Time
	for {
		// The nodes before the lock: a run marks after it has locked, so a mark
		// read here belongs to a run whose lock is seen below, or that ended.
		nodes, err := r.nodes(ctx)
		if err != nil {
			return said, err
		}
		nodes = slices.DeleteFunc(nodes, func(n node) bool { return n.mark() == "" })
		if len(nodes) == 0 {
			return said, nil
		}
		l, err := r.readLock(ctx)
		if err != nil {
			return said, err
		}
		alive := false
		for _, n := range nodes {
			switch l.holder {
			case n.mark():
				alive = true
				continue
			case n.Metadata.Name:
				// kured drains it now; its mark is read again by the next run.
				r.logf("node %s is marked by an ended run and drained by kured", l.holder)
				continue
			}
			if err := r.uncordon(ctx, n.Metadata.Name, n.mark()); err != nil {
				return said, err
			}
			said = append(said, fmt.Sprintf("region %s node %s: uncordoned after a run that ended without doing so", r.Name, n.Metadata.Name))
		}
		if !alive || (!seen.IsZero() && !l.created.Equal(seen)) {
			return said, nil
		}
		seen = l.created
		if err := r.o.Clock.Sleep(ctx, r.o.Interval); err != nil {
			return said, ops.Transient(err)
		}
	}
}

// region rolls the nodes of the region.
func (r *roller) region(ctx context.Context) (said []string, err error) {
	v, err := r.view(ctx)
	if err != nil {
		return nil, err
	}
	if len(v.sets) == 0 {
		return []string{"region " + r.Name + ": no DaemonSet that updates only when its Pod is deleted reads the cloud key; nothing to roll"}, nil
	}
	if len(v.old()) > 0 {
		if err := r.prepare(ctx); err != nil {
			return nil, err
		}
		if err := r.lock(ctx); err != nil {
			return nil, err
		}
		defer func() {
			uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTime)
			defer cancel()
			if uerr := r.unlock(uctx); uerr != nil {
				r.logf("the lock is not released and ends by its time limit: %v", uerr)
			}
		}()
	}
	var left []string // nodes this run does not touch, with the reason
	skip := map[string]bool{}
	for {
		if v, err = r.view(ctx); err != nil {
			return said, err
		}
		old := v.old()
		if len(old) == 0 {
			if why := v.unready(""); why != "" {
				return said, ops.Transient(errors.New(why))
			}
			return append(said, fmt.Sprintf("region %s: every Pod of %s started on the key of %s/%s and is Ready", r.Name, v.names(), r.o.SecretNamespace, r.o.SecretName)), nil
		}
		nodes, err := r.nodes(ctx)
		if err != nil {
			return said, err
		}
		next := ""
		for _, name := range old {
			if skip[name] || name == r.ownNode {
				continue
			}
			i := slices.IndexFunc(nodes, func(n node) bool { return n.Metadata.Name == name })
			switch {
			case i < 0:
				left = append(left, "node "+name+" is gone and its Pod is not yet")
			case !nodes[i].ready():
				left = append(left, "node "+name+" is not Ready")
			case nodes[i].Spec.Unschedulable:
				left = append(left, "node "+name+" is cordoned by somebody else and is left alone")
			default:
				next = name
			}
			if next != "" {
				break
			}
			skip[name] = true
		}
		if next == "" {
			if slices.Contains(old, r.ownNode) {
				if !slices.ContainsFunc(nodes, func(n node) bool { return n.Metadata.Name != r.ownNode && n.takesPods() }) {
					return said, &held{r.Name, r.ownNode, "this run is on it and no other node can take a run"}
				}
				left = append(left, "node "+r.ownNode+" is the one this run is on; the next run does it from another node")
			}
			return said, ops.Transient(errors.New(strings.Join(left, "; ")))
		}
		if why := v.unready(next); why != "" {
			// The driver's node roll replaces a Pod only while all others are Ready.
			return said, ops.Transient(errors.New(why))
		}
		if err := r.node(ctx, next, v); err != nil {
			return said, err
		}
		said = append(said, fmt.Sprintf("region %s node %s: emptied, its driver Pod replaced on the new key, uncordoned", r.Name, next))
	}
}

// prepare reads what emptying a node needs: the driver's name, which the
// region's kit variables hold, and the node of the run's own Pod.
func (r *roller) prepare(ctx context.Context) error {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := r.get(ctx, "/api/v1/namespaces/flux-system/configmaps/sovereign-variables", &cm); err != nil {
		return err
	}
	if r.driver = cm.Data["CLOUD_STORAGE_DRIVER"]; r.driver == "" {
		return errors.New("the ConfigMap flux-system/sovereign-variables names no CLOUD_STORAGE_DRIVER: whose volumes a node must be free of is not known")
	}
	if r.PodName == "" {
		return nil
	}
	pods, err := r.pods(ctx, r.PodNamespace, "fieldSelector", "metadata.name="+r.PodName)
	if err != nil {
		return err
	}
	if len(pods) != 1 || pods[0].Spec.NodeName == "" {
		return fmt.Errorf("the run's own Pod %s/%s is not found: which node it is on is not known", r.PodNamespace, r.PodName)
	}
	r.ownNode = pods[0].Spec.NodeName
	return nil
}

// node rolls one node; whatever ends it, the node is uncordoned.
func (r *roller) node(ctx context.Context, name string, v view) error {
	// A Pod nothing would create again is not evicted: the node is held before
	// it is touched.
	if _, err := r.toEvict(ctx, name); err != nil {
		return err
	}
	if err := r.keepLock(ctx); err != nil {
		return err
	}
	err := r.cordon(ctx, name)
	if err == nil {
		r.logf("node %s: cordoned", name)
		if err = r.empty(ctx, name); err == nil {
			r.logf("node %s: empty", name)
			err = r.replaced(ctx, name, v)
		}
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTime)
	defer cancel()
	if uerr := r.uncordon(uctx, name, r.o.Run); uerr != nil {
		msg := fmt.Sprintf("node %s is still cordoned (%v); the next run uncordons it", name, uerr)
		if err != nil {
			msg += "; before that: " + err.Error()
		}
		return ops.Transient(errors.New(msg))
	}
	return err
}

// wait calls done every interval until it says "" and no error, for at most
// limit. The reason done gives is what holds the node when limit has passed.
// While it waits it keeps the lock and checks that the node is still cordoned
// by this run. An API that does not answer is asked again.
func (r *roller) wait(ctx context.Context, name string, limit time.Duration, done func() (string, error)) error {
	end := r.o.Clock.Now().Add(limit)
	for {
		why := ""
		err := r.keepLock(ctx)
		if err == nil {
			err = r.stillOurs(ctx, name)
		}
		if err == nil {
			why, err = done()
		}
		switch {
		case err == nil && why == "":
			return nil
		case err != nil && (errors.Is(err, errLost) || !errors.Is(err, ops.ErrTransient)):
			return err
		}
		if !r.o.Clock.Now().Before(end) {
			if err != nil {
				return err
			}
			return &held{r.Name, name, fmt.Sprintf("within %s %s", limit, why)}
		}
		if err := r.o.Clock.Sleep(ctx, r.o.Interval); err != nil {
			return ops.Transient(fmt.Errorf("node %s: the run was told to stop: %w", name, err))
		}
	}
}

// empty evicts the Pods of the node until none is left and no volume of the
// driver is attached to it.
func (r *roller) empty(ctx context.Context, name string) error {
	return r.wait(ctx, name, r.o.EmptyLimit, func() (string, error) {
		pods, err := r.toEvict(ctx, name)
		if err != nil {
			return "", err
		}
		var why []string
		for _, p := range pods {
			id := p.Metadata.Namespace + "/" + p.Metadata.Name
			if p.Metadata.DeletionTimestamp != nil {
				why = append(why, "Pod "+id+" has not ended")
				continue
			}
			refused, err := r.evict(ctx, p)
			if err != nil {
				return "", err
			}
			if refused != "" {
				why = append(why, "the eviction of Pod "+id+" is refused: "+refused)
			} else {
				why = append(why, "Pod "+id+" has not ended")
			}
		}
		if n := len(why); n > maxNamed {
			why = append(why[:maxNamed], fmt.Sprintf("and %d more", n-maxNamed))
		}
		if len(why) > 0 {
			return strings.Join(why, ", "), nil
		}
		return r.attached(ctx, name)
	})
}

// toEvict are the Pods of the node a drain moves: not those of a DaemonSet, a
// static Pod or one that has ended.
func (r *roller) toEvict(ctx context.Context, name string) ([]pod, error) {
	all, err := r.pods(ctx, "", "fieldSelector", "spec.nodeName="+name)
	if err != nil {
		return nil, err
	}
	var out []pod
	for _, p := range all {
		id := p.Metadata.Namespace + "/" + p.Metadata.Name
		owner := p.controller()
		_, static := p.Metadata.Annotations["kubernetes.io/config.mirror"]
		switch {
		case static || owner == "DaemonSet" || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed":
			continue
		case r.PodName != "" && p.Metadata.Namespace == r.PodNamespace && p.Metadata.Name == r.PodName:
			return nil, &held{r.Name, name, "it runs this run's own Pod " + id}
		case owner == "" && p.Metadata.DeletionTimestamp == nil:
			return nil, &held{r.Name, name, "Pod " + id + " has no controller that would create it again"}
		}
		out = append(out, p)
	}
	return out, nil
}

// evict asks the eviction API to end p. refused is the API's reason when a
// PodDisruptionBudget does not allow it now.
func (r *roller) evict(ctx context.Context, p pod) (refused string, err error) {
	path := "/api/v1/namespaces/" + p.Metadata.Namespace + "/pods/" + p.Metadata.Name + "/eviction"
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
		return message(out), nil
	}
	return "", answer(http.MethodPost, path, code, out)
}

// attached names what still ties a volume of the driver to the node, by the
// same three signs the driver's node roll reads.
func (r *roller) attached(ctx context.Context, name string) (string, error) {
	var vas struct {
		Items []struct {
			Metadata meta `json:"metadata"`
			Spec     struct {
				Attacher string `json:"attacher"`
				NodeName string `json:"nodeName"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := r.get(ctx, "/apis/storage.k8s.io/v1/volumeattachments", &vas); err != nil {
		return "", err
	}
	for _, a := range vas.Items {
		if a.Spec.Attacher == r.driver && a.Spec.NodeName == name {
			return "the volume of VolumeAttachment " + a.Metadata.Name + " is not detached", nil
		}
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

// replaced waits until each driver Pod of the node is another one than in
// before, Ready, and started after the Secret took the new key.
func (r *roller) replaced(ctx context.Context, name string, before view) error {
	was := map[string]bool{}
	for _, s := range before.sets {
		for _, p := range s.pods {
			if p.Spec.NodeName == name && p.Metadata.CreationTimestamp.Before(s.changed) {
				was[p.Metadata.UID] = true
			}
		}
	}
	return r.wait(ctx, name, r.o.ReplaceLimit, func() (string, error) {
		v, err := r.view(ctx)
		if err != nil {
			return "", err
		}
		for _, s := range v.sets {
			id := "the Pod of DaemonSet " + s.id()
			i := slices.IndexFunc(s.pods, func(p pod) bool { return p.Spec.NodeName == name })
			switch {
			case i < 0:
				return id + " is not created again", nil
			case was[s.pods[i].Metadata.UID] || s.pods[i].Metadata.CreationTimestamp.Before(s.changed):
				return id + " is not replaced by the driver's node roll", nil
			case !s.pods[i].ready():
				return id + " is replaced and not Ready", nil
			}
		}
		return "", nil
	})
}
