package storageroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The lock kured takes before it drains a node: a JSON value in an annotation
// of its own DaemonSet, whose name is the flag --lock-annotation. The flag is
// read at each look, because the kit changes it: until an installation has
// settled the DaemonSet names an annotation that holds a lock without end.
const (
	kuredPath             = "/apis/apps/v1/namespaces/kube-system/daemonsets/kured"
	defaultLockAnnotation = "weave.works/kured-node-lock"
)

// errLost is a run that lost the lock or the node it empties: it does not wait
// any longer.
var errLost = errors.New("the run lost what it held")

// lockValue is kured's lock (pkg/daemonsetlock, LockAnnotationValue): free
// once created + TTL has passed; without a TTL it never is.
type lockValue struct {
	NodeID  string        `json:"nodeID"`
	Created time.Time     `json:"created"`
	TTL     time.Duration `json:"TTL"`
}

// lockState is one read of kured's DaemonSet.
type lockState struct {
	rv, key string
	holder  string // of the live lock; "" when it is free
	created time.Time
	ttl     time.Duration
	unfit   string // why this run cannot take the lock at all
}

func (r *roller) readLock(ctx context.Context) (lockState, error) {
	code, body, err := r.API.Get(ctx, kuredPath)
	if err != nil {
		return lockState{}, err
	}
	if code == http.StatusNotFound {
		return lockState{unfit: "the region has no DaemonSet kube-system/kured, whose lock keeps two nodes from being emptied at once"}, nil
	}
	if err := answer(http.MethodGet, kuredPath, code, body); err != nil {
		return lockState{}, err
	}
	var d struct {
		Metadata meta `json:"metadata"`
		Spec     struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Command []string `json:"command"`
						Args    []string `json:"args"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return lockState{}, fmt.Errorf("GET %s: %w", kuredPath, err)
	}
	st := lockState{rv: d.Metadata.ResourceVersion, key: defaultLockAnnotation}
	for _, c := range d.Spec.Template.Spec.Containers {
		args := append(append([]string{}, c.Command...), c.Args...)
		if v := flagValue(args, "--lock-annotation"); v != "" {
			st.key = v
		}
		if n, err := strconv.Atoi(flagValue(args, "--concurrency")); err == nil && n > 1 {
			st.unfit = "kured takes more than one lock at once (--concurrency above 1), which one run cannot hold"
			return st, nil
		}
	}
	raw, ok := d.Metadata.Annotations[st.key]
	if !ok {
		return st, nil
	}
	var l lockValue
	if err := json.Unmarshal([]byte(raw), &l); err != nil || l.NodeID == "" {
		st.unfit = "the annotation " + st.key + " of DaemonSet kube-system/kured holds a value that is no lock"
		return st, nil
	}
	if l.TTL <= 0 || r.o.Clock.Now().Sub(l.Created) < l.TTL {
		st.holder, st.created, st.ttl = l.NodeID, l.Created, l.TTL
	}
	return st, nil
}

func flagValue(args []string, flag string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// writeLock patches the annotation key; the API refuses it (409, ok false)
// when anybody changed the DaemonSet since st was read.
func (r *roller) writeLock(ctx context.Context, st lockState, key string, value any) (ok bool, err error) {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": st.rv, "annotations": map[string]any{key: value}}})
	if err != nil {
		return false, err
	}
	code, out, err := r.API.Patch(ctx, kuredPath, body)
	if err != nil {
		return false, err
	}
	if code == http.StatusConflict {
		return false, nil
	}
	return true, answer(http.MethodPatch, kuredPath, code, out)
}

func (r *roller) ownLock() (string, error) {
	b, err := json.Marshal(lockValue{NodeID: r.o.Run, Created: r.o.Clock.Now().UTC(), TTL: r.o.LockTTL})
	return string(b), err
}

// lock takes the lock. A lock another holder has is a run to repeat.
func (r *roller) lock(ctx context.Context) error {
	for range writeTries {
		st, err := r.readLock(ctx)
		if err != nil {
			return err
		}
		if st.unfit != "" {
			return errors.New(st.unfit)
		}
		if st.holder != "" && st.holder != r.o.Run {
			until := "without a time limit"
			if st.ttl > 0 {
				until = "until " + st.created.Add(st.ttl).UTC().Format(time.RFC3339) + " unless renewed"
			}
			return ops.Transient(fmt.Errorf("the lock of the reboot agent is held by %s %s", st.holder, until))
		}
		v, err := r.ownLock()
		if err != nil {
			return err
		}
		ok, err := r.writeLock(ctx, st, st.key, v)
		if ok || err != nil {
			if ok && err == nil {
				r.lockKey = st.key
			}
			return err
		}
	}
	return ops.Transient(errors.New("the lock of the reboot agent could not be written: DaemonSet kube-system/kured keeps changing"))
}

// keepLock proves that the lock is this run's, and renews it once a third of
// its time limit has passed.
func (r *roller) keepLock(ctx context.Context) error {
	for range writeTries {
		st, err := r.readLock(ctx)
		if err != nil {
			return err
		}
		if st.unfit != "" || st.holder != r.o.Run || st.key != r.lockKey {
			return ops.Transient(fmt.Errorf("%w: the lock of the reboot agent is no longer this run's", errLost))
		}
		if r.o.Clock.Now().Sub(st.created) < r.o.LockTTL/3 {
			return nil
		}
		v, err := r.ownLock()
		if err != nil {
			return err
		}
		ok, err := r.writeLock(ctx, st, st.key, v)
		if ok || err != nil {
			return err
		}
	}
	return ops.Transient(errors.New("the lock of the reboot agent could not be renewed: DaemonSet kube-system/kured keeps changing"))
}

// unlock removes the lock under the annotation it was taken under, when it is
// still this run's.
func (r *roller) unlock(ctx context.Context) error {
	for range writeTries {
		code, body, err := r.API.Get(ctx, kuredPath)
		if err != nil || code == http.StatusNotFound {
			return err
		}
		if err := answer(http.MethodGet, kuredPath, code, body); err != nil {
			return err
		}
		var d struct {
			Metadata meta `json:"metadata"`
		}
		var l lockValue
		if err := json.Unmarshal(body, &d); err != nil {
			return err
		}
		if json.Unmarshal([]byte(d.Metadata.Annotations[r.lockKey]), &l) != nil || l.NodeID != r.o.Run {
			return nil
		}
		ok, err := r.writeLock(ctx, lockState{rv: d.Metadata.ResourceVersion}, r.lockKey, nil)
		if ok || err != nil {
			return err
		}
	}
	return errors.New("DaemonSet kube-system/kured keeps changing")
}

func (r *roller) patchNode(ctx context.Context, n node, mark, unschedulable any) error {
	path := "/api/v1/nodes/" + n.Metadata.Name
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": n.Metadata.ResourceVersion, "annotations": map[string]any{Mark: mark}},
		"spec":     map[string]any{"unschedulable": unschedulable}})
	if err != nil {
		return err
	}
	code, out, err := r.API.Patch(ctx, path, body)
	if err != nil {
		return err
	}
	return answer(http.MethodPatch, path, code, out)
}

// cordon marks and cordons the node in one write, so that no crash can leave
// one without the other. A node cordoned meanwhile is somebody else's.
func (r *roller) cordon(ctx context.Context, name string) error {
	var last error
	for range writeTries {
		n, err := r.readNode(ctx, name)
		if err != nil {
			return err
		}
		if n.mark() == r.o.Run && n.Spec.Unschedulable {
			return nil // an earlier try whose answer was lost
		}
		if n.Spec.Unschedulable || n.mark() != "" {
			return ops.Transient(fmt.Errorf("node %s was cordoned by somebody else", name))
		}
		if last = r.patchNode(ctx, n, r.o.Run, true); last == nil || !errors.Is(last, ops.ErrTransient) {
			return last
		}
	}
	return last
}

// uncordon removes the mark run and the cordon in one write. A node without
// that mark is not this run's to uncordon, so it is done.
//
// An API that does not answer or refuses is asked again, with a growing pause:
// for half the lock's time limit, within which nobody else can take the lock,
// or for undoTime once the run was told to stop. So a restart of the API server
// leaves no node cordoned. A node that stays cordoned is said in the error.
func (r *roller) uncordon(ctx context.Context, name, run string) error {
	// The calls outlive the stop signal by undoTime.
	uctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(undoTime, cancel) })()
	end, stopped, pause := r.o.Clock.Now().Add(r.o.LockTTL/2), false, time.Second
	var last error
	for {
		if ctx.Err() != nil && !stopped {
			stopped, pause = true, time.Second
			if soon := r.o.Clock.Now().Add(undoTime); soon.Before(end) {
				end = soon
			}
		}
		code, body, err := r.API.Get(uctx, "/api/v1/nodes/"+name)
		if err == nil && code == http.StatusNotFound {
			return nil
		}
		if err == nil {
			err = answer(http.MethodGet, "/api/v1/nodes/"+name, code, body)
		}
		var n node
		if err == nil {
			err = json.Unmarshal(body, &n)
		}
		if err == nil {
			if n.mark() != run {
				return nil
			}
			err = r.patchNode(uctx, n, nil, nil)
		}
		if err == nil {
			return nil
		}
		last = err
		if !r.o.Clock.Now().Add(pause).Before(end) || uctx.Err() != nil {
			return ops.Transient(fmt.Errorf("node %s is LEFT CORDONED, the next run uncordons it: %w", name, last))
		}
		if stopped {
			_ = r.o.Clock.Sleep(uctx, pause)
		} else {
			_ = r.o.Clock.Sleep(ctx, pause) // ends at once when the run is told to stop
		}
		pause = min(2*pause, maxPause)
	}
}

// stillOurs fails once somebody uncordoned the node or took the mark off it:
// Pods may land on it again, so it can no longer be emptied safely.
func (r *roller) stillOurs(ctx context.Context, name string) error {
	n, err := r.readNode(ctx, name)
	if err != nil {
		return err
	}
	if n.mark() != r.o.Run || !n.Spec.Unschedulable {
		return ops.Transient(fmt.Errorf("%w: node %s was uncordoned by somebody else", errLost, name))
	}
	return nil
}
