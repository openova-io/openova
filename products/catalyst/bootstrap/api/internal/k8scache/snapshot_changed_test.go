// snapshot_changed_test.go — SVC-626: the snapshot loop writes a kind only
// when it changed, and the file of an unchanged kind still counts as fresh.
package k8scache

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// countingIndexer counts the reads of the snapshot pass: it lists an Indexer
// exactly once per encode.
type countingIndexer struct {
	cache.Indexer
	lists atomic.Int64
}

func (c *countingIndexer) List() []any {
	c.lists.Add(1)
	return c.Indexer.List()
}

// startedSnapshotFactory starts a factory over one cluster with one pod and
// one secret whose own loop never ticks again within a test, waits until both
// kinds are settled, and wraps their Indexers with counters.
func startedSnapshotFactory(t *testing.T, dir string) (*Factory, *clusterState, map[string]*countingIndexer) {
	t.Helper()
	dyn, core := fakeClients(newPod("default", "a"), newSecret("default", "s", map[string]any{"k": "dg=="}))
	f, err := NewFactory(Config{
		Logger:           quietLogger(),
		Registry:         minimalRegistry(),
		SnapshotDir:      dir,
		SnapshotInterval: time.Hour,
		SnapshotMaxAge:   time.Hour,
		Clusters:         []ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.mu.RLock()
	cs := f.clusters["alpha"]
	f.mu.RUnlock()

	// Settled: both kinds synced, their one ADDED event dispatched, and the
	// loop's eager pass over (it wrote both files).
	eventually(t, "both kinds synced, dispatched and written", func() bool {
		f.mu.RLock()
		synced := cs.synced["pod"] && cs.synced["secret"]
		f.mu.RUnlock()
		cs.lastEventLock.RLock()
		dispatched := len(cs.lastEventAt) == 2
		cs.lastEventLock.RUnlock()
		return synced && dispatched && fileExists(snapshotPath(dir, "alpha", "pod")) &&
			fileExists(snapshotPath(dir, "alpha", "secret"))
	})

	// dispatch marks the kind before it sets lastEventAt, so no mark of the
	// start arrives from here on.
	counters := map[string]*countingIndexer{}
	cs.kindsMu.Lock()
	for name, idx := range cs.indexers {
		c := &countingIndexer{Indexer: idx}
		counters[name] = c
		cs.indexers[name] = c
	}
	cs.kindsMu.Unlock()
	return f, cs, counters
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readSnapshot(t *testing.T, path string) ([]byte, snapshotEnvelope) {
	t.Helper()
	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	var env snapshotEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	return body, env
}

func TestSnapshot_UnchangedKindIsNotEncodedAgain(t *testing.T) {
	dir := t.TempDir()
	f, cs, counters := startedSnapshotFactory(t, dir)
	ctx := context.Background()
	podPath := snapshotPath(dir, "alpha", "pod")

	// Round one writes what the start left marked, round two nothing.
	f.snapshotOnce(ctx)
	before, env := readSnapshot(t, podPath)
	if len(env.Items) != 1 {
		t.Fatalf("round one: want 1 pod in the file, got %d", len(env.Items))
	}
	pods, secrets := counters["pod"].lists.Load(), counters["secret"].lists.Load()
	f.snapshotOnce(ctx)
	if got := counters["pod"].lists.Load() - pods; got != 0 {
		t.Errorf("round two without a change encoded pod %d times, want 0", got)
	}
	if got := counters["secret"].lists.Load() - secrets; got != 0 {
		t.Errorf("round two without a change encoded secret %d times, want 0", got)
	}
	if after, _ := readSnapshot(t, podPath); !bytes.Equal(before, after) {
		t.Errorf("round two without a change rewrote the file")
	}

	// Every kind of change is written by the next round, and only for the
	// kind that changed.
	client := cs.dyn.Resource(podsGVR).Namespace("default")
	changes := []struct {
		name string
		do   func() error
		want int
	}{
		{"create", func() error {
			_, err := client.Create(ctx, newPod("default", "b"), metav1.CreateOptions{})
			return err
		}, 2},
		{"update", func() error {
			p := newPod("default", "b")
			p.SetResourceVersion("101")
			p.SetLabels(map[string]string{"changed": "yes"})
			_, err := client.Update(ctx, p, metav1.UpdateOptions{})
			return err
		}, 2},
		{"delete", func() error {
			return client.Delete(ctx, "b", metav1.DeleteOptions{})
		}, 1},
	}
	for _, c := range changes {
		pods, secrets = counters["pod"].lists.Load(), counters["secret"].lists.Load()
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		eventually(t, c.name+" marks the kind", func() bool {
			_, current := cs.snapshotCurrent.Load("pod")
			return !current
		})
		f.snapshotOnce(ctx)
		if got := counters["pod"].lists.Load() - pods; got != 1 {
			t.Errorf("%s: pod encoded %d times, want 1", c.name, got)
		}
		if got := counters["secret"].lists.Load() - secrets; got != 0 {
			t.Errorf("%s: secret did not change and was encoded %d times", c.name, got)
		}
		body, env := readSnapshot(t, podPath)
		if len(env.Items) != c.want {
			t.Errorf("%s: file holds %d pods, want %d", c.name, len(env.Items), c.want)
		}
		if c.name == "update" && !contains(body, `"changed":"yes"`) {
			t.Errorf("update: the file does not hold the new label")
		}
	}
}

func TestSnapshot_FileOfLongUnchangedKindCountsAsFresh(t *testing.T) {
	dir := t.TempDir()
	f, _, counters := startedSnapshotFactory(t, dir)
	f.snapshotOnce(context.Background())
	path := snapshotPath(dir, "alpha", "pod")

	// The content was written far longer ago than the age limit.
	old := time.Now().Add(-25 * time.Hour)
	_, env := readSnapshot(t, path)
	env.Wrote = old
	if err := writeSnapshotAtomic(path, env); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("age the file: %v", err)
	}

	// The loop's next pass, without a change, keeps it from the cleaner.
	lists := counters["pod"].lists.Load()
	f.snapshotOnce(context.Background())
	f.purgeStaleSnapshots()
	if got := counters["pod"].lists.Load() - lists; got != 0 {
		t.Errorf("the pass encoded the unchanged kind %d times, want 0", got)
	}
	if _, env := readSnapshot(t, path); !env.Wrote.Equal(old) {
		t.Errorf("the pass rewrote the unchanged file")
	}

	// A new process starts from it.
	dyn, core := fakeClients()
	next, err := NewFactory(Config{
		Logger: quietLogger(), Registry: minimalRegistry(), SnapshotDir: dir, SnapshotMaxAge: time.Hour,
		Clusters: []ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(next.Stop)
	cs := next.clusters["alpha"]
	outcome, count, err := next.hydrateOne(cs, "pod", cs.indexers["pod"], path)
	if err != nil || outcome != "hydrated" || count != 1 {
		t.Fatalf("start from the file: outcome %q, %d items, err %v; want hydrated, 1", outcome, count, err)
	}
	if age := time.Since(cs.lastEventAt["pod"]); age > time.Minute {
		t.Errorf("last event of the hydrated kind is %s old, want the file's renewed time", age)
	}
}

func TestSnapshot_LostFileOrFailedWriteIsWrittenAgain(t *testing.T) {
	dir := t.TempDir()
	f, cs, _ := startedSnapshotFactory(t, dir)
	ctx := context.Background()
	f.snapshotOnce(ctx)
	path := snapshotPath(dir, "alpha", "pod")

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	f.snapshotOnce(ctx)
	if _, env := readSnapshot(t, path); len(env.Items) != 1 {
		t.Fatalf("a removed file was not written again")
	}

	// A folder in the place of the temp file makes the write fail.
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cs.markSnapshotChanged("pod")
	f.snapshotOnce(ctx)
	if _, current := cs.snapshotCurrent.Load("pod"); current {
		t.Fatalf("a failed write left the kind unmarked: its change would never be written")
	}
}
