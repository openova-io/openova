package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const sidebarFile = "clusters/t1.omani.works/intent/settings/console-sidebar.yaml"

// liveSidebarConfigMap is the console sidebar ConfigMap as a sovereign-admin
// saved it in the cluster before its route committed to Git.
func liveSidebarConfigMap(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap",
		"data": map[string]interface{}{"overrides.json": `{"entries":[{"id":"bp-agenity","enabled":false}]}`}}}
	u.SetNamespace("catalyst-system")
	u.SetName(name)
	u.SetResourceVersion("42")
	return u
}

// adoptionRig is a settingAdoption of the console sidebar over the fake Git
// w on cluster c1, whose informer of ConfigMaps has synced once synced holds,
// and whose read of the live ConfigMap is get; gets counts the reads.
func adoptionRig(t *testing.T, synced *atomic.Bool, get func(n int32) (*unstructured.Unstructured, error)) (*settingAdoption, *fake.Writer, *atomic.Int32) {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	d := intent.Deps{Git: w, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: time.Second}
	gets := &atomic.Int32{}
	a := &settingAdoption{
		setting: intent.ConsoleSidebar,
		deps:    func() (intent.Deps, error) { return d, nil },
		synced:  func(clusterID, kind string) bool { return clusterID == "c1" && kind == "configmap" && synced.Load() },
		get: func(_ context.Context, clusterID string) (*unstructured.Unstructured, error) {
			if clusterID != "c1" {
				return nil, errors.New("read cluster " + clusterID)
			}
			if !synced.Load() {
				t.Errorf("the live setting was read before the informer synced")
			}
			return get(gets.Add(1))
		},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return a, w, gets
}

func syncedNow() *atomic.Bool {
	b := &atomic.Bool{}
	b.Store(true)
	return b
}

// The live sidebar is committed as its file once, after the informer synced;
// a second run leaves the file alone.
func TestSettingAdoptionCommitsTheLiveSidebarOnce(t *testing.T) {
	synced := &atomic.Bool{}
	a, w, gets := adoptionRig(t, synced, func(int32) (*unstructured.Unstructured, error) {
		return liveSidebarConfigMap("console-ui-sidebar"), nil
	})
	time.AfterFunc(150*time.Millisecond, func() { synced.Store(true) })
	if err := a.run(context.Background(), time.Millisecond, 2*time.Millisecond); err != nil {
		t.Fatalf("run = %v", err)
	}
	commits := w.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt the existing setting console-sidebar.yaml") || !reflect.DeepEqual(commits[0].Paths, []string{sidebarFile}) {
		t.Fatalf("commits = %+v; want one adoption of %s", commits, sidebarFile)
	}
	b, _, err := w.Read(context.Background(), gitwrite.FleetIntent("t1.omani.works"), intent.OfferRepo, sidebarFile)
	if err != nil {
		t.Fatal(err)
	}
	var file unstructured.Unstructured
	if err := yaml.Unmarshal(b, &file.Object); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(file.Object, "data", "overrides.json"); got != `{"entries":[{"id":"bp-agenity","enabled":false}]}` {
		t.Fatalf("the committed overrides = %q", got)
	}
	if err := a.run(context.Background(), time.Millisecond, 2*time.Millisecond); err != nil || len(w.Commits()) != 1 || gets.Load() != 2 {
		t.Fatalf("second run = %v, %d commits, %d reads; want nil, still one commit", err, len(w.Commits()), gets.Load())
	}
}

// No live sidebar: nothing to adopt, nothing committed.
func TestSettingAdoptionWithoutALiveSidebarCommitsNothing(t *testing.T) {
	a, w, _ := adoptionRig(t, syncedNow(), func(int32) (*unstructured.Unstructured, error) { return nil, nil })
	if err := a.run(context.Background(), time.Millisecond, 2*time.Millisecond); err != nil || len(w.Commits()) != 0 {
		t.Fatalf("run = %v, %d commits; want nil and none", err, len(w.Commits()))
	}
}

// A read that fails is tried again, the wait doubling; the try that reads
// the live sidebar commits it.
func TestSettingAdoptionTriesAFailedReadAgain(t *testing.T) {
	a, w, gets := adoptionRig(t, syncedNow(), func(n int32) (*unstructured.Unstructured, error) {
		if n < 3 {
			return nil, errors.New("the API server is unreachable")
		}
		return liveSidebarConfigMap("console-ui-sidebar"), nil
	})
	if err := a.run(context.Background(), time.Millisecond, 2*time.Millisecond); err != nil || gets.Load() != 3 || len(w.Commits()) != 1 {
		t.Fatalf("run = %v after %d reads, %d commits; want nil after 3 reads and one commit", err, gets.Load(), len(w.Commits()))
	}
}

// A live object that is not the setting's ConfigMap is refused at once: no
// later try can change it.
func TestSettingAdoptionStopsOnARefusal(t *testing.T) {
	a, w, gets := adoptionRig(t, syncedNow(), func(int32) (*unstructured.Unstructured, error) {
		return liveSidebarConfigMap("another-configmap"), nil
	})
	if err := a.run(context.Background(), time.Millisecond, 2*time.Millisecond); !errors.Is(err, intent.ErrInvalid) || gets.Load() != 1 || len(w.Commits()) != 0 {
		t.Fatalf("run = %v after %d reads, %d commits; want ErrInvalid after one read and none", err, gets.Load(), len(w.Commits()))
	}
}

// The end of the context ends the tries, and the wait for the sync.
func TestSettingAdoptionEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, w, _ := adoptionRig(t, syncedNow(), func(n int32) (*unstructured.Unstructured, error) {
		if n == 2 {
			cancel()
		}
		return nil, errors.New("the API server is unreachable")
	})
	if err := a.run(ctx, time.Millisecond, 2*time.Millisecond); !errors.Is(err, context.Canceled) || len(w.Commits()) != 0 {
		t.Fatalf("run = %v, %d commits; want context.Canceled and none", err, len(w.Commits()))
	}

	unsynced, w2, gets := adoptionRig(t, &atomic.Bool{}, func(int32) (*unstructured.Unstructured, error) {
		return liveSidebarConfigMap("console-ui-sidebar"), nil
	})
	tctx, tcancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer tcancel()
	if err := unsynced.run(tctx, time.Millisecond, 2*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || gets.Load() != 0 || len(w2.Commits()) != 0 {
		t.Fatalf("run before the sync = %v, %d reads, %d commits; want DeadlineExceeded, none, none", err, gets.Load(), len(w2.Commits()))
	}
}
