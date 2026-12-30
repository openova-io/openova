package storageroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

var bg = context.Background()

// again asserts an error that asks for another run (exit code 75).
func again(t *testing.T, err error, want string) {
	t.Helper()
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), want) {
		t.Errorf("the run ended with %v, want one to repeat that says %q", err, want)
	}
}

// fatal asserts an error that ends with exit code 1.
func fatal(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("the run ended with %v, want a failure", err)
	}
	for _, s := range want {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the failure %q does not say %q", err, s)
		}
	}
}

func TestOwnNodeLastAndByTheNextRun(t *testing.T) {
	w := newWorld(t, "a", "b", "c")
	_, said, err := w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if w.onNew() != "b c" {
		t.Errorf("nodes on the new key: %s, want b c; said %q", w.onNew(), said)
	}
	w.clean("after the first run")
	_, said, err = w.run(bg, "b", 0)
	if err != nil || w.onNew() != "a b c" {
		t.Errorf("the next run ended with %v, nodes on the new key: %s; said %q", err, w.onNew(), said)
	}
	w.clean("after the second run")
	if w.maxCordons != 1 {
		t.Errorf("%d nodes were cordoned at once, want 1", w.maxCordons)
	}
	before := len(w.writes)
	if _, _, err = w.run(bg, "b", 0); err != nil || len(w.writes) != before {
		t.Errorf("a run with nothing to do ended with %v and wrote %v", err, w.writes[before:])
	}
}

// A process may die at any of its calls. The next run, from another node,
// leaves no node cordoned, and the runs end with every node on the new key.
func TestCrashAtEveryPoint(t *testing.T) {
	whole := newWorld(t, "a", "b", "c")
	p, _, _ := whole.run(bg, "a", 0)
	if p.calls < 50 {
		t.Fatalf("a whole run makes %d calls; the test would prove little", p.calls)
	}
	stages := map[string]bool{}
	for dies := 1; dies <= p.calls; dies++ {
		w := newWorld(t, "a", "b", "c")
		_, _, _ = w.run(bg, "a", dies)
		for _, n := range w.nodes {
			if n.cordon {
				switch last := w.writes[len(w.writes)-1]; {
				case !w.pod("driver-" + n.name).created.Before(w.changed):
					stages["after the Pod's replacement"] = true
				case len(n.volumes) == 0:
					stages["after the node was empty"] = true
				case strings.HasPrefix(last, "evict "):
					stages["after the eviction"] = true
				default:
					stages["after the cordon"] = true
				}
			}
		}
		_, said, err := w.run(bg, "b", 0)
		w.uncordoned(fmt.Sprintf("dead at call %d, after the next run (%v, %q)", dies, err, said))
		// A run that died between two nodes left only its lock, which ends by
		// its time limit; the caller repeats a run that asks for it.
		for _, on := range []string{"c", "b", "c"} {
			if err != nil {
				w.tick(DefaultLockTTL)
				_, _, err = w.run(bg, on, 0)
			}
		}
		if err != nil || w.onNew() != "a b c" {
			t.Errorf("dead at call %d: the last run ended with %v, on the new key: %s", dies, err, w.onNew())
		}
		w.clean(fmt.Sprintf("dead at call %d, at the end", dies))
		if w.maxCordons > 1 {
			t.Errorf("dead at call %d: %d nodes were marked at once", dies, w.maxCordons)
		}
	}
	if len(stages) != 4 {
		t.Errorf("the deaths covered only %v", stages)
	}
}

func TestStopSignalUncordons(t *testing.T) {
	w := newWorld(t, "a", "b")
	ctx, cancel := context.WithCancel(bg)
	w.onTick = cancel
	_, _, err := w.run(ctx, "a", 0)
	again(t, err, "told to stop")
	w.clean("after the signal")
	if !slices.Contains(w.writes, "node b cordon=true") {
		t.Errorf("the run was stopped before it cordoned: %v", w.writes)
	}
}

func TestEvictionRefusedByABudget(t *testing.T) {
	w := newWorld(t, "a", "b", "c")
	w.pod("db-b").budget = true
	free := w.add(&fakePod{ns: "app", name: "free", node: "b", owner: "StatefulSet", created: w.changed.Add(-time.Hour), volume: "vol-free"})
	w.node("b").volumes = append(w.node("b").volumes, "vol-free")
	start := w.now
	_, said, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "app/db-b", "disruption budget")
	if len(said) == 0 || !strings.Contains(said[len(said)-1], "held: region own node b") {
		t.Errorf("the evidence does not name the node: %q", said)
	}
	w.clean("after the limit")
	if w.onNew() != "" || w.pod("db-b").node != "b" || !w.pod("db-b").ends.IsZero() {
		t.Errorf("something was touched: on the new key %q, db-b %+v", w.onNew(), w.pod("db-b"))
	}
	if !free.ends.IsZero() || w.pod("free") != free {
		t.Error("a Pod was evicted from a node that cannot be finished")
	}
	if slices.Contains(w.writes, "node c cordon=true") {
		t.Errorf("the run went on to another node: %v", w.writes)
	}
	if d := w.now.Sub(start); d > DefaultEmptyLimit+time.Minute {
		t.Errorf("the node was held for %s, the limit is %s", d, DefaultEmptyLimit)
	}
}

func TestBudgetThatHoldsForAWhile(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.pod("db-b").budget = true
	free := w.now.Add(6 * time.Minute)
	w.onTick = func() {
		if w.now.After(free) {
			w.pod("db-b").budget = false
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if w.onNew() != "b" {
		t.Errorf("nodes on the new key: %q, want b", w.onNew())
	}
	w.clean("after the run")
}

func TestVolumeStaysAttached(t *testing.T) {
	w := newWorld(t, "a", "b", "c")
	w.stuckVolume = "b"
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "VolumeAttachment csi-vol-1")
	w.clean("after the limit")
	if w.onNew() != "" {
		t.Errorf("a driver Pod was replaced: %s", w.onNew())
	}
}

func TestDriverPodNotReplacedOrNotReady(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.rollStands = true
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "disk/driver is not replaced")
	w.clean("after the limit")

	w = newWorld(t, "a", "b")
	w.newNotReady = true
	_, _, err = w.run(bg, "a", 0)
	fatal(t, err, "node b", "replaced and not Ready")
	w.clean("after the limit")
}

func TestPodWithoutAControllerHoldsTheNodeUntouched(t *testing.T) {
	w := newWorld(t, "a", "b")
	bare := w.add(&fakePod{ns: "app", name: "bare", node: "b", volume: "vol-1"})
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "app/bare")
	if slices.Contains(w.writes, "node b cordon=true") {
		t.Errorf("the node was cordoned: %v", w.writes)
	}
	w.clean("after the run")

	// The Pod of a virtual cluster names its controller in an annotation.
	bare.annotations = map[string]string{virtualOwners: `[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"x","uid":"y","controller":true}]`}
	_, _, err = w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if w.onNew() != "b" {
		t.Errorf("nodes on the new key: %q, want b", w.onNew())
	}
}

// Only a Pod with a volume of the driver leaves the node; world.post fails the
// test when any other is evicted.
func TestPodsWithoutAVolumeOfTheDriverStay(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.add(&fakePod{ns: "app", name: "bare", node: "b"})
	w.add(&fakePod{ns: "app", name: "web", node: "b", owner: "ReplicaSet", budget: true})
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if w.onNew() != "b" || w.pod("web").node != "b" || w.pod("bare").node != "b" || w.pod("db-b").node != "a" {
		t.Errorf("on the new key %q, web on %s, bare on %s, db-b on %s", w.onNew(), w.pod("web").node, w.pod("bare").node, w.pod("db-b").node)
	}
}

// A Pod that tolerates the cordon comes back: it is evicted once and named.
func TestPodThatComesBackIsEvictedOnce(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.pod("db-b").tolerates = true
	start := w.now
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "app/db-b came back to the cordoned node")
	n := 0
	for _, s := range w.writes {
		if s == "evict db-b" {
			n++
		}
	}
	if n != 1 || w.now.Sub(start) > time.Minute {
		t.Errorf("db-b was evicted %d times in %s", n, w.now.Sub(start))
	}
	w.clean("after the run")
}

func TestPodThatCanRunNowhereElse(t *testing.T) {
	role := map[string]string{"role": "control-plane"}
	w := newWorld(t, "a", "b", "c")
	w.node("b").labels, w.pod("db-b").selector, w.pod("db-b").tolerates = role, role, true
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "app/db-b", "can run on no other node")
	if slices.Contains(w.writes, "node b cordon=true") || slices.Contains(w.writes, "evict db-b") {
		t.Errorf("the node was touched: %v", w.writes)
	}
	w.clean("after the run")

	// A second such node takes the Pod, once it is Ready.
	w.node("c").labels, w.node("c").ready = role, false
	_, _, err = w.run(bg, "a", 0)
	again(t, err, "no other node that Pod app/db-b can run on is Ready")
	if slices.Contains(w.writes, "node b cordon=true") {
		t.Errorf("the node was cordoned: %v", w.writes)
	}
}

// A Pod that no eviction would move holds the node before it is cordoned.
func TestPodBoundToItsNode(t *testing.T) {
	for name, p := range map[string]*fakePod{
		"static":    {owner: "Node", static: true},
		"DaemonSet": {owner: "DaemonSet"},
	} {
		w := newWorld(t, "a", "b")
		p.ns, p.name, p.node, p.volume = "app", "bound", "b", "vol-1"
		w.add(p)
		_, _, err := w.run(bg, "a", 0)
		fatal(t, err, "node b", "app/bound holds a volume of the driver and is bound to the node")
		if slices.Contains(w.writes, "node b cordon=true") {
			t.Errorf("%s: the node was cordoned: %v", name, w.writes)
		}
	}
}

func TestFits(t *testing.T) {
	n := node{Metadata: meta{Name: "n", Labels: map[string]string{"zone": "z1"}}}
	n.Spec.Taints = []taint{{Key: "k", Value: "v", Effect: "NoSchedule"}, {Key: "node.kubernetes.io/not-ready", Effect: "NoExecute"}, {Key: "p", Effect: "PreferNoSchedule"}}
	for name, c := range map[string]struct {
		spec string
		want bool
	}{
		"no toleration":         {`{}`, false},
		"another value":         {`{"tolerations":[{"key":"k","value":"w"}]}`, false},
		"another effect":        {`{"tolerations":[{"key":"k","operator":"Exists","effect":"NoExecute"}]}`, false},
		"tolerated by value":    {`{"tolerations":[{"key":"k","value":"v","effect":"NoSchedule"}]}`, true},
		"tolerates all":         {`{"tolerations":[{"operator":"Exists"}]}`, true},
		"selector":              {`{"tolerations":[{"operator":"Exists"}],"nodeSelector":{"zone":"z2"}}`, false},
		"affinity in":           {`{"tolerations":[{"operator":"Exists"}],"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"zone","operator":"In","values":["z1"]}]}]}}}}`, true},
		"affinity not in":       {`{"tolerations":[{"operator":"Exists"}],"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"zone","operator":"NotIn","values":["z1"]}]}]}}}}`, false},
		"affinity exists":       {`{"tolerations":[{"operator":"Exists"}],"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"x","operator":"Exists"}]}]}}}}`, false},
		"affinity to a node":    {`{"tolerations":[{"operator":"Exists"}],"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["m"]}]}]}}}}`, false},
		"the second term holds": {`{"tolerations":[{"operator":"Exists"}],"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"x","operator":"Exists"}]},{"matchExpressions":[{"key":"x","operator":"DoesNotExist"}]}]}}}}`, true},
	} {
		var p pod
		if err := json.Unmarshal([]byte(`{"spec":`+c.spec+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if p.fits(n) != c.want {
			t.Errorf("%s: fits=%t, want %t", name, !c.want, c.want)
		}
	}
}

func TestEvictionForbiddenEndsTheRun(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.evictCode = 403
	start := w.now
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "HTTP 403")
	w.clean("after the refusal")
	if w.now.Sub(start) > time.Minute {
		t.Error("a missing right was waited for")
	}
}

// While somebody else has a node out, or a Kubernetes upgrade runs, nothing is
// written: a second node would be out beside it.
func TestNoNodeIsTakenBesideAnother(t *testing.T) {
	for want, change := range map[string]func(*world){
		"node b is cordoned by somebody else": func(w *world) { w.node("b").cordon = true },
		"a Kubernetes upgrade runs on node b": func(w *world) { w.upgrade = "b" },
	} {
		w := newWorld(t, "a", "b", "c")
		change(w)
		_, _, err := w.run(bg, "a", 0)
		again(t, err, want)
		if len(w.writes) != 0 || w.onNew() != "" {
			t.Errorf("%s: the run wrote %v", want, w.writes)
		}

		// The same between two nodes: b is done, c is not taken.
		w = newWorld(t, "a", "b", "c", "d")
		w.onTick = func() {
			if w.onNew() == "b" && !w.node("d").cordon && w.upgrade == "" {
				w.node("d").cordon = true
			}
		}
		_, _, err = w.run(bg, "a", 0)
		again(t, err, "node d is cordoned by somebody else")
		if w.onNew() != "b" || !w.node("d").cordon {
			t.Errorf("on the new key %q, node d cordoned=%t", w.onNew(), w.node("d").cordon)
		}
	}
}

// A write of the rendered Secret that changes no data asks for nothing.
func TestLabelOfTheSecretChanges(t *testing.T) {
	for name, set := range map[string]func(*world){
		"after a roll": func(w *world) { w.reloader = true },
		"on an installation whose key was never replaced": func(w *world) { w.neverKey = true },
	} {
		w := newWorld(t, "a", "b")
		set(w)
		if w.reloader {
			for _, on := range []string{"a", "b"} {
				_, _, _ = w.run(bg, on, 0)
			}
			if w.onNew() != "a b" {
				t.Fatalf("%s: on the new key %q", name, w.onNew())
			}
		}
		w.now = w.now.Add(24 * time.Hour)
		w.relabeled = w.now.Add(-time.Hour)
		before := len(w.writes)
		if _, said, err := w.run(bg, "a", 0); err != nil || len(w.writes) != before {
			t.Errorf("%s: ended with %v, wrote %v, said %q", name, err, w.writes[before:], said)
		}
	}
	// Just after a write Reloader may not have taken it: nothing is taken for proven.
	w := newWorld(t, "a", "b")
	w.neverKey, w.templateTaken, w.relabeled = true, false, w.now.Add(-time.Second)
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "has not taken the change")
	// Nor on a DaemonSet that is older than the key.
	w = newWorld(t, "a", "b")
	w.templateTaken = false
	_, _, err = w.run(bg, "a", 0)
	again(t, err, "has not taken the change")
}

// The budget of a database's primary allows the eviction only after the operator has moved the primary off the cordoned node.
func TestBudgetFreedByTheCordon(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.pod("db-b").budget = true
	w.onTick = func() {
		if w.node("b").cordon {
			w.pod("db-b").budget = false
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if w.onNew() != "b" {
		t.Errorf("nodes on the new key: %q, want b", w.onNew())
	}
}

// The API server refuses every write of a node while it restarts.
func TestUncordonOutlastsARestartOfTheAPI(t *testing.T) {
	for name, c := range map[string]struct {
		down time.Duration
		left bool
	}{"two minutes": {2 * time.Minute, false}, "for ever": {time.Hour, true}} {
		w := newWorld(t, "a", "b", "c")
		var since time.Time
		w.refuseNode = func() bool {
			if !w.node("b").cordon {
				return false
			}
			if since.IsZero() {
				since = w.now
			}
			return w.now.Sub(since) < c.down
		}
		_, _, err := w.run(bg, "a", 0)
		if !c.left {
			again(t, err, "node a is the one this run is on")
			w.clean(name)
			continue
		}
		again(t, err, "node b is LEFT CORDONED")
		if d := w.now.Sub(since); d > DefaultLockTTL/2 {
			t.Errorf("%s: tried for %s", name, d)
		}
		w.refuseNode = nil
		_, _, _ = w.run(bg, "c", 0)
		w.clean("after the next run")
	}
	// Told to stop, the run has less time.
	w := newWorld(t, "a", "b")
	ctx, cancel := context.WithCancel(bg)
	w.onTick = cancel
	w.refuseNode = func() bool { return w.node("b").cordon }
	start := w.now
	_, _, err := w.run(ctx, "a", 0)
	again(t, err, "node b is LEFT CORDONED")
	if d := w.now.Sub(start); d > DefaultInterval+undoTime {
		t.Errorf("a stopped run went on for %s", d)
	}
}

func TestMarkOfAnotherRunStays(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.onTick = func() {
		if n := w.node("b"); n.cordon {
			n.mark, n.rv = "storage-roll/other/1", n.rv+1
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node b was uncordoned by somebody else")
	if n := w.node("b"); !n.cordon || n.mark != "storage-roll/other/1" {
		t.Errorf("the other run's node was uncordoned: %+v", n)
	}
}

func TestVolumeStillInUse(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.inUse = "b"
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "is still in use")
	w.clean("after the limit")
}

func TestEvictionAnsweredWith500IsARefusal(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.evictCode = 500
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node b", "the eviction of Pod app/db-b is refused: no")
	w.clean("after the limit")
}

func TestNodeThatIsNotReadyIsLeft(t *testing.T) {
	w := newWorld(t, "a", "b", "c")
	w.node("b").ready = false
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node b is not Ready")
	if w.onNew() != "c" || slices.Contains(w.writes, "node b cordon=true") {
		t.Errorf("on the new key %q, wrote %v", w.onNew(), w.writes)
	}
}

// With every Pod on the new key the answer is still not 0 while one is missing,
// ending or not Ready.
func TestEveryDriverPodIsThereAndReady(t *testing.T) {
	for want, change := range map[string]func(*world, *fakePod){
		"has 2 of 3 Pods":        func(w *world, _ *fakePod) { w.missing = 1 },
		"has 1 of 2 Pods":        func(w *world, p *fakePod) { p.ends = w.now.Add(time.Hour) },
		"on node b is not Ready": func(w *world, p *fakePod) { p.readyAt = w.now.Add(time.Hour) },
	} {
		w := newWorld(t, "a", "b")
		w.pod("driver-a").created, w.pod("driver-b").created = w.now, w.now
		change(w, w.pod("driver-b"))
		_, _, err := w.run(bg, "a", 0)
		again(t, err, want)
	}
}

func TestNodeUncordonedBySomebodyElse(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.pod("db-b").budget = true
	w.onTick = func() {
		if n := w.node("b"); n.cordon {
			n.cordon, n.rv = false, n.rv+1
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node b was uncordoned by somebody else")
	w.clean("after the run")
}

func TestLockHeldByAnother(t *testing.T) {
	for name, c := range map[string]struct {
		holder string
		ttl    time.Duration
	}{
		"kured drains a node":       {"c", time.Hour},
		"a hold without time limit": {"install-hold", 0},
		"another run":               {"storage-roll/other/1", time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "a", "b", "c")
			w.setLock(lockKey, c.holder, c.ttl)
			_, _, err := w.run(bg, "a", 0)
			again(t, err, "held by "+c.holder)
			if len(w.writes) != 0 {
				t.Errorf("the run wrote %v", w.writes)
			}
		})
	}
}

// Two runs: the second leaves the node of the first alone while the first
// renews its lock, and the first then finishes.
func TestTwoRunsAtOnce(t *testing.T) {
	w := newWorld(t, "a", "b", "c")
	ran := false
	w.onTick = func() {
		n := w.node("b")
		if ran || !n.cordon {
			return
		}
		ran = true
		first := n.mark
		w.onTick = func() { w.setLock(lockKey, first, DefaultLockTTL) } // the first run is alive
		p := &process{w: w}
		w.add(&fakePod{ns: "catalyst", name: "second", node: "c", owner: "Job"})
		_, err := Roll(bg, []Region{{Name: "own", API: p, PodNamespace: "catalyst", PodName: "second"}}, w.options(p, "second"))
		w.onTick = nil
		w.pods = slices.DeleteFunc(w.pods, func(p *fakePod) bool { return p.name == "second" })
		again(t, err, "node b is cordoned by the run "+first)
		if !n.cordon || n.mark != first {
			t.Errorf("the second run touched the first one's node: %+v", n)
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node a is the one this run is on")
	if !ran || w.onNew() != "b c" || w.maxCordons != 1 {
		t.Errorf("second run started=%t, on the new key: %s, cordoned at once: %d", ran, w.onNew(), w.maxCordons)
	}
	w.clean("after both")
}

// Both read a free lock; the other writes first.
func TestLockRace(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.onPatch = func(path string) {
		if path == kuredPath {
			w.onPatch = nil
			w.setLock(lockKey, "b", time.Hour)
		}
	}
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "held by b")
	if len(w.writes) != 0 {
		t.Errorf("the run wrote %v", w.writes)
	}
}

func TestLockLostWhileTheNodeIsEmptied(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.pod("db-b").budget = true
	w.onTick = func() { w.setLock(lockKey, "a", time.Hour) }
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "no longer this run's")
	if w.node("b").cordon || w.node("b").mark != "" {
		t.Error("node b is left cordoned")
	}
	if !strings.Contains(w.kured[lockKey], `"nodeID":"a"`) {
		t.Errorf("the other holder's lock was removed: %v", w.kured)
	}
}

func TestLockIsTheOneKuredUses(t *testing.T) {
	// The kit changes the annotation when the installation has settled.
	for _, args := range [][]string{{"--lock-annotation", "after.example.test/lock"}, {"--lock-annotation=after.example.test/lock"}} {
		w := newWorld(t, "a", "b")
		w.kuredArgs = args
		w.setLock("after.example.test/lock", "b", time.Hour)
		_, _, err := w.run(bg, "a", 0)
		again(t, err, "held by b")
	}
	w := newWorld(t, "a", "b")
	w.kuredArgs = nil
	w.setLock(defaultLockAnnotation, "b", time.Hour)
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "held by b")
}

func TestLockThatCannotBeTaken(t *testing.T) {
	for want, change := range map[string]func(*world){
		"no DaemonSet":            func(w *world) { w.kured = nil },
		"more than one lock":      func(w *world) { w.kuredArgs = append(w.kuredArgs, "--concurrency=2") },
		"a value that is no lock": func(w *world) { w.kured[lockKey] = "x" },
	} {
		w := newWorld(t, "a", "b")
		change(w)
		_, _, err := w.run(bg, "a", 0)
		fatal(t, err, want)
		if len(w.writes) != 0 {
			t.Errorf("%s: the run wrote %v", want, w.writes)
		}
	}
}

func TestMarkedNodeThatKuredDrainsStaysCordoned(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.node("b").cordon, w.node("b").mark = true, "storage-roll/dead/1"
	w.setLock(lockKey, "b", time.Hour)
	_, _, err := w.run(bg, "a", 0)
	again(t, err, "node b is cordoned by the run storage-roll/dead/1")
	if !w.node("b").cordon {
		t.Error("the node kured drains was uncordoned")
	}
}

func TestDriverThatTakesTheKeyByItself(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.strategy = "RollingUpdate"
	_, said, err := w.run(bg, "a", 0)
	if err != nil || len(w.writes) != 0 || !strings.Contains(strings.Join(said, ""), "nothing to roll") {
		t.Errorf("ended with %v, wrote %v, said %q", err, w.writes, said)
	}
	// A pack that lists no reader.
	w = newWorld(t, "a", "b")
	p := &process{w: w}
	o := w.options(p, "x")
	o.Readers = nil
	if _, err := Roll(bg, []Region{{Name: "own", API: p}}, o); err != nil || len(w.writes) != 0 {
		t.Errorf("ended with %v, wrote %v", err, w.writes)
	}
}

func TestNothingIsTouchedBeforeTheKeyIsThere(t *testing.T) {
	for want, change := range map[string]func(*world){
		"does not hold the field access": func(w *world) { w.rendered = oldKey },
		"has not taken the change":       func(w *world) { w.templateTaken = false },
	} {
		w := newWorld(t, "a", "b")
		change(w)
		_, _, err := w.run(bg, "a", 0)
		again(t, err, want)
		if len(w.writes) != 0 {
			t.Errorf("%s: the run wrote %v", want, w.writes)
		}
	}
	w := newWorld(t, "a", "b")
	w.driver = ""
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "CLOUD_STORAGE_DRIVER")
}

func TestOnlyNodeThatTakesARun(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.node("b").taint = "example.test/dedicated"
	_, _, err := w.run(bg, "a", 0)
	fatal(t, err, "node a", "no other node can take a run")
	if w.onNew() != "b" {
		t.Errorf("on the new key: %q, want b", w.onNew())
	}
	w.clean("after the run")
}

// A peer region is rolled whole, the own region's node is left; a held node in
// the peer stops the run before the own region.
func TestTwoRegions(t *testing.T) {
	roll := func(peer, own *world) error {
		// One clock for both worlds: the peer's process ticks the own world.
		peer.onTick = func() { own.now = peer.now }
		po, pp := &process{w: own}, &process{w: peer}
		own.add(&fakePod{ns: "catalyst", name: "run", node: "a", owner: "Job"})
		o := own.options(pp, "run")
		o.Clock = twoClocks{pp, po}
		_, err := Roll(bg, []Region{{Name: "peer", API: pp}, {Name: "own", API: po, PodNamespace: "catalyst", PodName: "run"}}, o)
		return err
	}
	peer, own := newWorld(t, "a", "x"), newWorld(t, "a", "b")
	again(t, roll(peer, own), "region own: ")
	if peer.onNew() != "a x" || own.onNew() != "b" {
		t.Errorf("on the new key: peer %q, own %q", peer.onNew(), own.onNew())
	}
	peer, own = newWorld(t, "a", "x"), newWorld(t, "a", "b")
	peer.pod("db-a").budget = true
	own.node("b").cordon, own.node("b").mark = true, "storage-roll/dead/1"
	fatal(t, roll(peer, own), "region peer node a")
	own.clean("the own region, cleaned before the peer was rolled")
	if own.onNew() != "" {
		t.Errorf("the own region was rolled: %s", own.onNew())
	}
}

type twoClocks struct{ peer, own *process }

func (c twoClocks) Now() time.Time { return c.peer.Now() }
func (c twoClocks) Sleep(ctx context.Context, d time.Duration) error {
	if err := c.peer.Sleep(ctx, d); err != nil {
		return err
	}
	c.own.w.tick(0)
	return nil
}

func TestOptionsThatWouldLeaveTheLock(t *testing.T) {
	w := newWorld(t, "a", "b")
	o := w.options(&process{w: w}, "x")
	o.LockTTL = o.Interval
	if _, err := Roll(bg, nil, o); err == nil {
		t.Error("a lock that ends while the run lives was accepted")
	}
	o = w.options(&process{w: w}, "x")
	o.Run = "a"
	if _, err := Roll(bg, nil, o); err == nil {
		t.Error("a run id that is the name of a node was accepted")
	}
	if DefaultEmptyLimit+DefaultReplaceLimit >= 15*time.Minute {
		t.Error("the default limits hold a node as long as the acceptance check calls stuck")
	}
}
