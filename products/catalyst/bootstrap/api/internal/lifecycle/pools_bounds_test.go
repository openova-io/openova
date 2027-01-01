package lifecycle

// Node pools with bounds (CLD-205, ADR-0068): the commit writes the bounds and
// the keys that run the region's autoscaler, together and in one commit.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
)

func pbCall(t *testing.T, w *fake.Writer, method, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	return plServe(t, w, plAws, kkOwner, method, "/api/v1/sovereign/pools/alpha/"+name, body)
}

// pbAccept is pbCall for a request that must land; it returns the paths the
// answer names.
func pbAccept(t *testing.T, w *fake.Writer, method, name, body string) []string {
	t.Helper()
	rec := pbCall(t, w, method, name, body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("%s %s %s: status %d, body %s", method, name, body, rec.Code, rec.Body)
	}
	var out struct{ Paths []string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Paths
}

// pbKeys are the two switches as the region's variables document holds them.
func pbKeys(t *testing.T, w *fake.Writer) [2]string {
	t.Helper()
	data, _ := kkData(t, w, "alpha")
	return [2]string{data["REGION_NODE_AUTOSCALER"], data["REGION_CLOUD_CONTROLLERS"]}
}

const pbControllers = "cloud-node,route,cloud-node-lifecycle"

func TestPoolWithBoundsAndItsAutoscalerAreOneCommit(t *testing.T) {
	w := plWriter(t)
	both := []string{plPath("alpha", "burst"), kkPath("alpha")}
	if got := pbAccept(t, w, http.MethodPut, "burst", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":4}`); !reflect.DeepEqual(got, both) {
		t.Fatalf("the answer names %v, want %v", got, both)
	}
	commits := w.Commits()
	if len(commits) != 1 || len(commits[0].Paths) != 2 || !strings.HasPrefix(commits[0].Message, "pools: add alpha/burst with 1, bounds 1 to 4\n") {
		t.Fatalf("commits %+v, want one with the pool and the variables document", commits)
	}
	spec := plRead(t, w, plPath("alpha", "burst"))["spec"].(map[string]interface{})
	if spec["replicas"] != float64(1) || spec["minReplicas"] != float64(1) || spec["maxReplicas"] != float64(4) {
		t.Fatalf("spec %v", spec)
	}
	if got := pbKeys(t, w); got != [2]string{"true", pbControllers} {
		t.Fatalf("the region's switches are %q", got)
	}
	if data, _ := kkData(t, w, "beta"); data["REGION_NODE_AUTOSCALER"] != "" {
		t.Fatal("the switch was written into another region")
	}

	// New bounds: the switches stand already, so the pool's file alone changes.
	if got := pbAccept(t, w, http.MethodPut, "burst", `{"replicas":2,"minReplicas":2,"maxReplicas":6}`); !reflect.DeepEqual(got, both[:1]) {
		t.Fatalf("the answer names %v, want the pool alone", got)
	}
	spec = plRead(t, w, plPath("alpha", "burst"))["spec"].(map[string]interface{})
	if spec["replicas"] != float64(2) || spec["minReplicas"] != float64(2) || spec["maxReplicas"] != float64(6) || spec["flavor"] != "m7i.xlarge" {
		t.Fatalf("spec %v", spec)
	}
	// The same bounds again make no commit.
	pbAccept(t, w, http.MethodPut, "burst", `{"replicas":2,"minReplicas":2,"maxReplicas":6}`)
	if n := len(w.Commits()); n != 2 {
		t.Fatalf("%d commits, want 2", n)
	}
}

// A pool without bounds is what it was: its file holds no bound and the
// region's variables document is not touched.
func TestPoolWithoutBoundsLeavesTheAutoscalerAlone(t *testing.T) {
	w := plWriter(t)
	before := kkRaw(t, w, "alpha")
	pbAccept(t, w, http.MethodPut, "fixed", `{"replicas":0,"flavor":"m7i.xlarge"}`)
	spec := plRead(t, w, plPath("alpha", "fixed"))["spec"].(map[string]interface{})
	for _, key := range []string{"minReplicas", "maxReplicas"} {
		if v, there := spec[key]; there {
			t.Errorf("the file of a pool without bounds holds %s: %v", key, v)
		}
	}
	pbAccept(t, w, http.MethodDelete, "fixed", "")
	if kkRaw(t, w, "alpha") != before {
		t.Error("a pool without bounds changed the region's variables document")
	}
}

func TestPoolBoundsRefusals(t *testing.T) {
	seed := func(t *testing.T) *fake.Writer {
		w := plWriter(t)
		pbAccept(t, w, http.MethodPut, "burst", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":2}`)
		pbAccept(t, w, http.MethodPut, "fixed", `{"replicas":1,"flavor":"m7i.xlarge"}`)
		return w
	}
	for _, c := range []struct {
		name, pool, body string
		status           int
		code, field      string
	}{
		{"the smallest size alone", "new", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1}`, 400, "bad-bounds", "maxReplicas"},
		{"the largest size alone", "new", `{"replicas":1,"flavor":"m7i.xlarge","maxReplicas":2}`, 400, "bad-bounds", "maxReplicas"},
		{"smallest above largest", "new", `{"replicas":2,"flavor":"m7i.xlarge","minReplicas":3,"maxReplicas":2}`, 400, "bad-bounds", "maxReplicas"},
		{"a negative smallest size", "new", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":-1,"maxReplicas":2}`, 400, "bad-bounds", "maxReplicas"},
		{"largest above the pack's limit", "new", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":101}`, 400, "bad-bounds", "maxReplicas"},
		{"start above the largest size", "new", `{"replicas":3,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":2}`, 400, "bad-replicas", "replicas"},
		{"start below the smallest size", "burst", `{"replicas":0,"minReplicas":1,"maxReplicas":2}`, 400, "bad-replicas", "replicas"},
		{"a count for a pool with bounds", "burst", `{"replicas":2}`, 409, "fixed-at-creation", "maxReplicas"},
		{"bounds for a pool with a fixed count", "fixed", `{"replicas":1,"minReplicas":1,"maxReplicas":2}`, 409, "fixed-at-creation", "maxReplicas"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := seed(t)
			before := len(w.Commits())
			rec := pbCall(t, w, http.MethodPut, c.pool, c.body)
			if code, field := plError(t, rec); rec.Code != c.status || code != c.code || field != c.field {
				t.Fatalf("status %d, body %s; want %d %s field %q", rec.Code, rec.Body, c.status, c.code, c.field)
			}
			if n := len(w.Commits()); n != before {
				t.Fatal("a refused request made a commit")
			}
		})
	}
	t.Run("a pack without an autoscaler", func(t *testing.T) {
		w := plWriter(t)
		rec := plPut(t, w, "alpha", "gpu", `{"replicas":1,"flavor":"m7n.xlarge.8","minReplicas":1,"maxReplicas":2}`)
		if code, _ := plError(t, rec); rec.Code != http.StatusBadRequest || code != "no-pool-bounds" {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body)
		}
	})
	t.Run("a region without its variables document", func(t *testing.T) {
		w := fake.New()
		t.Cleanup(w.Close)
		w.Put(FleetRepo, plPath("alpha", "fixed"), plPool("fixed", 1))
		rec := pbCall(t, w, http.MethodPut, "burst", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":2}`)
		if code, _ := plError(t, rec); rec.Code != http.StatusConflict || code != "region-not-seeded" || len(w.Commits()) != 0 {
			t.Fatalf("status %d, body %s, %d commits", rec.Code, rec.Body, len(w.Commits()))
		}
	})
}

// The autoscaler stops with the last pool that has bounds, in the commit that
// removes it, and no earlier: its right to read the groups goes with that pool.
func TestPoolRemovalStopsTheAutoscalerWithTheLastBounds(t *testing.T) {
	w := plWriter(t)
	for _, name := range []string{"one", "two"} {
		pbAccept(t, w, http.MethodPut, name, `{"replicas":0,"flavor":"m7i.xlarge","minReplicas":0,"maxReplicas":3}`)
	}
	rec := pbCall(t, w, http.MethodDelete, "one", "")
	if code, field := plError(t, rec); rec.Code != http.StatusConflict || code != "pool-not-empty" || field != "maxReplicas" {
		t.Fatalf("a pool that may still hold 3 nodes: status %d, body %s", rec.Code, rec.Body)
	}
	for _, name := range []string{"one", "two"} {
		pbAccept(t, w, http.MethodPut, name, `{"replicas":0,"minReplicas":0,"maxReplicas":0}`)
	}
	// The first removal leaves the switches and still writes their document, so
	// that a second removal at the same time cannot land on what it read.
	if got := pbAccept(t, w, http.MethodDelete, "one", ""); !reflect.DeepEqual(got, []string{plPath("alpha", "one"), kkPath("alpha")}) {
		t.Fatalf("the first removal changed %v", got)
	}
	if got := pbKeys(t, w); got[0] != "true" {
		t.Fatalf("the autoscaler is %q while a pool with bounds is left", got[0])
	}
	if got := pbAccept(t, w, http.MethodDelete, "two", ""); !reflect.DeepEqual(got, []string{plPath("alpha", "two"), kkPath("alpha")}) {
		t.Fatalf("the last removal changed %v", got)
	}
	if got := pbKeys(t, w); got != [2]string{"false", pbControllers} {
		t.Fatalf("the region's switches after the last removal are %q", got)
	}
}

func TestPoolListShowsTheBounds(t *testing.T) {
	w := plWriter(t)
	pbAccept(t, w, http.MethodPut, "burst", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":0,"maxReplicas":2}`)
	pbAccept(t, w, http.MethodPut, "fixed", `{"replicas":1,"flavor":"m7i.xlarge"}`)
	w.Put(FleetRepo, plPath("alpha", "half"), []byte(strings.Replace(string(plPool("half", 1)), "  labels: {}", "  minReplicas: 1\n  labels: {}", 1)))
	for _, c := range []struct {
		pc   plCase
		want bool
	}{{plAws, true}, {plHuawei, false}} {
		rec := plServe(t, w, c.pc, kkOwner, http.MethodGet, "/api/v1/sovereign/pools", "")
		var body struct {
			Bounds *bool
			Pools  []map[string]any
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Bounds == nil || *body.Bounds != c.want {
			t.Errorf("pack %s: bounds %v, want %v", c.pc.pack, body.Bounds, c.want)
		}
		if len(body.Pools) != 3 || body.Pools[0]["minReplicas"] != float64(0) || body.Pools[0]["maxReplicas"] != float64(2) {
			t.Fatalf("pools %v", body.Pools)
		}
		if _, there := body.Pools[1]["maxReplicas"]; there {
			t.Errorf("a pool without bounds is listed with one: %v", body.Pools[1])
		}
		if body.Pools[2]["error"] == nil {
			t.Errorf("a file with one bound is listed as a pool: %v", body.Pools[2])
		}
	}
}

// While nothing makes and renews the join token that ends, no pool gets bounds
// and none gets new ones; the list says so in the same sentence. A pool with a
// fixed count is not concerned, and one that has bounds can be emptied and
// removed.
func TestPoolBoundsNeedAJoinTokenThatEnds(t *testing.T) {
	stopped := metav1.NewTime(time.Now().Add(-jointoken.RecordFresh - time.Minute))
	for name, c := range map[string]struct {
		maker  plCase
		reason string
	}{
		"nothing makes it":     {plCase{noMaker: true}, "this installation does not make one"},
		"its maker stopped":    {plCase{joinTokens: &jointoken.Record{SeenAt: stopped}}, "last reported at " + stopped.UTC().Format(time.RFC3339)},
		"its renewals fail":    {plCase{joinTokens: &jointoken.Record{SeenAt: metav1.Now(), Problem: "the API server answered 403"}}, "the API server answered 403"},
		"its record is no one": {plCase{joinTokens: &jointoken.Record{}}, "it is not renewed"},
	} {
		t.Run(name, func(t *testing.T) {
			without := plAws
			without.noMaker, without.joinTokens = c.maker.noMaker, c.maker.joinTokens
			poolBoundsRefused(t, without, c.reason)
		})
	}
}

func TestPoolListShowsTheEndOfTheJoinToken(t *testing.T) {
	c := plAws
	end := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	c.joinTokens = &jointoken.Record{SeenAt: metav1.Now(), Tokens: []jointoken.RecordToken{{ID: "aaaaaa"}, {ID: "bbbbbb", ExpiresAt: end}}}
	rec := plServe(t, plWriter(t), c, kkOwner, http.MethodGet, "/api/v1/sovereign/pools", "")
	var list struct {
		Bounds           bool
		JoinTokenExpires time.Time
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !list.Bounds || !list.JoinTokenExpires.Equal(end.Time) {
		t.Errorf("the list is %s", rec.Body)
	}
}

func poolBoundsRefused(t *testing.T, without plCase, reason string) {
	t.Helper()
	const url = "/api/v1/sovereign/pools"
	w := plWriter(t)
	pbAccept(t, w, http.MethodPut, "burst", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":2}`)
	put := func(name, body string) *httptest.ResponseRecorder {
		return plServe(t, w, without, kkOwner, http.MethodPut, url+"/alpha/"+name, body)
	}

	var list struct {
		Bounds        *bool
		BoundsRefused string
	}
	if err := json.Unmarshal(plServe(t, w, without, kkOwner, http.MethodGet, url, "").Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Bounds == nil || *list.Bounds || !strings.Contains(list.BoundsRefused, "a token that ends") || !strings.Contains(list.BoundsRefused, reason) {
		t.Fatalf("the list offers bounds: %+v", list)
	}

	before := len(w.Commits())
	for _, c := range []struct{ pool, body string }{
		{"more", `{"replicas":1,"flavor":"m7i.xlarge","minReplicas":1,"maxReplicas":4}`},
		{"more", `{"replicas":0,"flavor":"m7i.xlarge","minReplicas":0,"maxReplicas":0}`},
		{"burst", `{"replicas":1,"minReplicas":1,"maxReplicas":4}`},
	} {
		rec := put(c.pool, c.body)
		var body struct{ Error, Field, Detail string }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest || body.Error != "no-pool-bounds" || body.Field != "maxReplicas" || body.Detail != list.BoundsRefused {
			t.Errorf("%s %s: status %d, body %s", c.pool, c.body, rec.Code, rec.Body)
		}
	}
	if n := len(w.Commits()); n != before {
		t.Fatalf("%d commits of refused requests", n-before)
	}

	for _, c := range []struct{ pool, body string }{
		{"fixed", `{"replicas":2,"flavor":"m7i.xlarge"}`},
		{"burst", `{"replicas":0,"minReplicas":0,"maxReplicas":0}`},
	} {
		if rec := put(c.pool, c.body); rec.Code != http.StatusAccepted {
			t.Errorf("%s %s: status %d, body %s", c.pool, c.body, rec.Code, rec.Body)
		}
	}
	if rec := plServe(t, w, without, kkOwner, http.MethodDelete, url+"/alpha/burst", ""); rec.Code != http.StatusAccepted {
		t.Errorf("the emptied pool: status %d, body %s", rec.Code, rec.Body)
	}
}

func pbNode(name, pool, providerID string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{ProviderID: providerID}}
	if pool != "" {
		n.Labels = map[string]string{"plat/pool": pool}
	}
	return n
}

const (
	pbAdd   = `{"replicas":0,"flavor":"m7i.xlarge","minReplicas":0,"maxReplicas":3}`
	pbEmpty = `{"replicas":0,"flavor":"m7i.xlarge","minReplicas":0,"maxReplicas":0}`
	pbFixed = `{"replicas":0,"flavor":"m7i.xlarge"}`
)

// The first pool with bounds lets the cloud's node program delete the node of a
// machine that is gone, so it waits until every node names its machine.
func TestPoolWithBoundsWaitsUntilEveryNodeNamesItsMachine(t *testing.T) {
	const target = "/api/v1/sovereign/pools/alpha/"
	w := plWriter(t)
	c := plAws
	c.nodes = []*corev1.Node{pbNode("cp", "", "aws:///eu-west-1a/i-1"), pbNode("late", "", "")}
	rec := plServe(t, w, c, kkOwner, http.MethodPut, target+"burst", pbAdd)
	if code, _ := plError(t, rec); rec.Code != http.StatusConflict || code != "node-without-machine" || !strings.Contains(rec.Body.String(), "yet: late;") {
		t.Fatalf("a node without its machine: status %d, body %s", rec.Code, rec.Body)
	}
	c.noNodes = true
	rec = plServe(t, w, c, kkOwner, http.MethodPut, target+"burst", pbAdd)
	if code, _ := plError(t, rec); rec.Code != http.StatusServiceUnavailable || code != "cluster-unreachable" {
		t.Fatalf("nodes that cannot be read: status %d, body %s", rec.Code, rec.Body)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits of refused requests", n)
	}
	// A pool of a fixed count switches nothing and asks no node.
	if rec := plServe(t, w, c, kkOwner, http.MethodPut, target+"fixed", `{"replicas":0,"flavor":"m7i.xlarge"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("a fixed pool: status %d, body %s", rec.Code, rec.Body)
	}
	c.noNodes, c.nodes = false, c.nodes[:1]
	if rec := plServe(t, w, c, kkOwner, http.MethodPut, target+"burst", pbAdd); rec.Code != http.StatusAccepted {
		t.Fatalf("every node names its machine: status %d, body %s", rec.Code, rec.Body)
	}
	// The switch stands: a machine that joins just now holds no later pool up.
	c.nodes = append(c.nodes, pbNode("late", "burst", ""))
	if rec := plServe(t, w, c, kkOwner, http.MethodPut, target+"second", pbAdd); rec.Code != http.StatusAccepted {
		t.Fatalf("the second pool: status %d, body %s", rec.Code, rec.Body)
	}
}

// A pool with bounds is removed only when its nodes are gone: the removal ends
// the machines that are left without a drain. A pool of a fixed count has none at
// count 0. The nodes of its ended machines may stay for good, so it is not asked.
func TestPoolWithBoundsIsRemovedOnlyWithoutNodes(t *testing.T) {
	burst, other := pbNode("burst-1", "burst", "aws:///eu-west-1a/i-2"), pbNode("other-1", "other", "aws:///eu-west-1a/i-3")
	for _, c := range []struct {
		name, body string
		nodes      []*corev1.Node
		noNodes    bool
		want       int
		code       string
	}{
		{"bounds, a node is left", pbEmpty, []*corev1.Node{burst, other}, false, http.StatusConflict, "pool-not-empty"},
		{"bounds, unreadable nodes", pbEmpty, nil, true, http.StatusServiceUnavailable, "cluster-unreachable"},
		{"bounds, another pool's node", pbEmpty, []*corev1.Node{other}, false, http.StatusAccepted, ""},
		{"fixed, a node is left over", pbFixed, []*corev1.Node{burst, other}, false, http.StatusAccepted, ""},
		{"fixed, unreadable nodes", pbFixed, nil, true, http.StatusAccepted, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := plWriter(t)
			pbAccept(t, w, http.MethodPut, "burst", c.body)
			before := len(w.Commits())
			own := plAws
			own.nodes, own.noNodes = c.nodes, c.noNodes
			rec := plServe(t, w, own, kkOwner, http.MethodDelete, "/api/v1/sovereign/pools/alpha/burst", "")
			if rec.Code != c.want {
				t.Fatalf("status %d, want %d, body %s", rec.Code, c.want, rec.Body)
			}
			if c.code == "" {
				return
			}
			if code, _ := plError(t, rec); code != c.code {
				t.Errorf("refused as %q, want %q", code, c.code)
			}
			if c.code == "pool-not-empty" && !strings.Contains(rec.Body.String(), "the nodes burst-1;") {
				t.Errorf("the answer names no node, or another pool's: %s", rec.Body)
			}
			if n := len(w.Commits()); n != before {
				t.Errorf("%d commits of a refused removal", n-before)
			}
		})
	}
}

// A pool with bounds in a secondary region never composed: this cluster has no
// node of it and runs no autoscaler for it. Its removal asks for no node and
// writes the one file.
func TestPoolWithBoundsOfASecondaryRegionIsRemovedAsItIs(t *testing.T) {
	w := plWriter(t)
	w.Put(FleetRepo, plPath("beta", "stray"), append(plPool("stray", 0), "  minReplicas: 0\n  maxReplicas: 3\n"...))
	c := plAws
	c.noNodes = true
	rec := plServe(t, w, c, kkOwner, http.MethodDelete, "/api/v1/sovereign/pools/beta/stray", "")
	if rec.Code != http.StatusAccepted || strings.Contains(rec.Body.String(), kkPath("beta")) {
		t.Fatalf("status %d, body %s; want the pool's file alone", rec.Code, rec.Body)
	}
}

// meanwhile runs another request between what a request read and its commit.
type meanwhile struct {
	*fake.Writer
	other func()
}

func (m *meanwhile) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if other := m.other; other != nil {
		m.other = nil
		other()
	}
	return m.Writer.Commit(ctx, c)
}

// Two requests at the same time: the one that commits second read a state that
// is gone and is refused, so the autoscaler runs exactly while a pool with
// bounds is there.
func TestPoolsAddedAndRemovedAtTheSameTimeLeaveTheRightSwitch(t *testing.T) {
	for _, c := range []struct {
		name                       string
		pools                      []string
		method, pool, body         string // the request that is overtaken
		otherMethod, other, otherB string // the one that overtakes it
		want                       string // the switch after both
		repeat                     string // the switch after the first one is sent again
	}{
		{"the last removed while another is added", []string{"one"}, http.MethodDelete, "one", "", http.MethodPut, "two", pbAdd, "true", "true"},
		{"another added while the last is removed", []string{"one"}, http.MethodPut, "two", pbAdd, http.MethodDelete, "one", "", "false", "true"},
		{"the last two removed", []string{"one", "two"}, http.MethodDelete, "one", "", http.MethodDelete, "two", "", "true", "false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := plWriter(t)
			for _, name := range c.pools {
				pbAccept(t, w, http.MethodPut, name, pbEmpty)
			}
			m := &meanwhile{Writer: w, other: func() { pbAccept(t, w, c.otherMethod, c.other, c.otherB) }}
			target := "/api/v1/sovereign/pools/alpha/" + c.pool
			if rec := plServe(t, m, plAws, kkOwner, c.method, target, c.body); rec.Code != http.StatusConflict {
				t.Fatalf("the overtaken request: status %d, body %s", rec.Code, rec.Body)
			}
			if got := pbKeys(t, w); got[0] != c.want {
				t.Fatalf("the autoscaler is %q, want %q", got[0], c.want)
			}
			pbAccept(t, w, c.method, c.pool, c.body)
			if got := pbKeys(t, w); got[0] != c.repeat {
				t.Fatalf("sent again, the autoscaler is %q, want %q", got[0], c.repeat)
			}
		})
	}
}
