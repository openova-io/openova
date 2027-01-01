package pivot

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
)

// Many cases begin at the same point of a replacement: the new key is made and
// every reader holds it. The runs up to there are made once for the whole
// package, and each case goes on from a copy.

// ckPreparation is one beginning. world is nil until the first case asked for it.
type ckPreparation struct {
	once  sync.Once
	world *ckWorld
}

var ckPreparations sync.Map // the name of a beginning: its *ckPreparation

// ckWorldAt is a new world whose replacement went on until step is done.
func ckWorldAt(t *testing.T, step int) *ckWorld {
	t.Helper()
	return ckPrepared(t, fmt.Sprintf("step %d", step), func(c *ckWorld) { c.upTo(step) })
}

// ckPrepared is a new world after prepare, which runs once for each name.
func ckPrepared(t *testing.T, name string, prepare func(c *ckWorld)) *ckWorld {
	t.Helper()
	at, _ := ckPreparations.LoadOrStore(name, &ckPreparation{})
	p := at.(*ckPreparation)
	p.once.Do(func() {
		c := newCkWorld(t)
		prepare(c)
		p.world = c
	})
	if p.world == nil {
		t.Fatalf("the beginning %q failed in the first test that asked for it", name)
	}
	return p.world.copyTo(newCkWorld(t))
}

// copyTo gives the new world n everything the runs changed in c. What a world has
// of its own stays: its test, its folders, its Git and the calls that lead to it.
// TestAPreparedWorldIsAWholeCopy fails on a field that is missing here.
func (c *ckWorld) copyTo(n *ckWorld) *ckWorld {
	// The Sovereign.
	n.cms, n.secrets, n.packs = copy2(c.cms), copy2(c.secrets), copy2(c.packs)
	n.kv, n.peer, n.versions = copyKV(c.kv), copyKV(c.peer), maps.Clone(c.versions)
	n.bucket, n.pushes, n.pushed = c.bucket, slices.Clone(c.pushes), c.pushed
	n.buckets, n.unitPush = maps.Clone(c.buckets), maps.Clone(c.unitPush)
	n.planVars, n.planDir, n.plans = c.planVars, c.planDir, maps.Clone(c.plans)
	n.tofuArgs, n.envs, n.gitFiles, n.looked = slices.Clone(c.tofuArgs), slices.Clone(c.envs), slices.Clone(c.gitFiles), slices.Clone(c.looked)
	n.upLog = slices.Clone(c.upLog)
	for id, u := range c.up {
		to := n.up[id]
		clock, log := to.clock, to.log
		*to = *u
		to.clock, to.log = clock, log
		to.data, to.labels, to.changed, to.report = copy2(u.data), maps.Clone(u.labels), maps.Clone(u.changed), maps.Clone(u.report)
		to.cpNodes, to.loaded = maps.Clone(u.cpNodes), maps.Clone(u.loaded)
		to.units, to.config = maps.Clone(u.units), maps.Clone(u.config)
	}
	// The cloud.
	n.cloud.names, n.cloud.log, n.cloud.gone = maps.Clone(c.cloud.names), slices.Clone(c.cloud.log), maps.Clone(c.cloud.gone)
	n.cloud.address = c.cloud.address
	n.cloud.keys = map[string]*ckCloudKey{}
	for ak, k := range c.cloud.keys {
		of := *k
		n.cloud.keys[ak] = &of
	}
	// The runs.
	if c.lf.l != nil {
		l := *c.lf.l
		n.lf.l = &l
	}
	n.lf.rv, n.lf.puts, n.lf.writes = c.lf.rv, c.lf.puts, slices.Clone(c.lf.writes)
	n.now, n.req, n.effects = c.now, c.req, c.effects
	n.ev, n.code, n.err = slices.Clone(c.ev), c.code, c.err
	n.rolls, n.versionsHad = slices.Clone(c.rolls), maps.Clone(c.versionsHad)
	return n
}

func copy2[V any](m map[string]map[string]V) map[string]map[string]V {
	out := map[string]map[string]V{}
	for k, v := range m {
		out[k] = maps.Clone(v)
	}
	return out
}

func copyKV(m map[string]map[string]interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	for k, v := range m {
		if out[k] = nil; v != nil {
			out[k] = copyJSON(v).(map[string]interface{})
		}
	}
	return out
}

// copyJSON copies a value of the store, which holds what it read as JSON.
func copyJSON(v interface{}) interface{} {
	switch v := v.(type) {
	case map[string]interface{}:
		out := map[string]interface{}{}
		for k, x := range v {
			out[k] = copyJSON(x)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, x := range v {
			out[i] = copyJSON(x)
		}
		return out
	}
	return v
}

// TestAPreparedWorldIsAWholeCopy: a copy is equal to the world whose runs it
// saves, field by field, and shares nothing with it that a run changes.
func TestAPreparedWorldIsAWholeCopy(t *testing.T) {
	t.Parallel()
	// Without what each world has of its own.
	bare := func(c *ckWorld) (ckWorld, world, ckCloud, leaseFake) {
		k, w, f, l := *c, *c.world, *c.cloud, *c.lf
		w.t, w.cfg, w.repo = nil, config{}, nil
		f.w, l.t = nil, nil
		k.world, k.cloud, k.lf, k.opts, k.termDir = nil, nil, nil, ckSeams{}, ""
		return k, w, f, l
	}
	same := func(a, b *ckWorld) bool {
		ak, aw, af, al := bare(a)
		bk, bw, bf, bl := bare(b)
		return reflect.DeepEqual(ak, bk) && reflect.DeepEqual(aw, bw) && reflect.DeepEqual(af, bf) && reflect.DeepEqual(al, bl)
	}
	for _, step := range []int{7, 9} {
		from := newCkWorld(t)
		commits := len(from.repo.Commits())
		if from.upTo(step); len(from.repo.Commits()) != commits {
			t.Fatalf("step %d: the runs wrote to Git, which a copy does not take over", step)
		}
		c, still := from.copyTo(newCkWorld(t)), from.copyTo(newCkWorld(t))
		if !same(from, c) {
			t.Fatalf("step %d: the copy differs from the world it was made of", step)
		}
		c.settled()
		if !same(from, still) {
			t.Fatalf("step %d: the runs of the copy changed the world it was made of", step)
		}
		if from.settled(); jsonOf(from.status()) != jsonOf(c.status()) || !slices.Equal(from.cloud.log, c.cloud.log) || c.cloud.changes() != fullRun {
			t.Errorf("step %d: the copy went on in another way: calls %s, want %s", step, c.cloud.changes(), from.cloud.changes())
		}
	}
}
