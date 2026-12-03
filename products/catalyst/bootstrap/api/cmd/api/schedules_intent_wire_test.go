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

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

func liveCronJob(name string, console bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "batch/v1", "kind": "CronJob",
		"spec": map[string]interface{}{"schedule": "0 12 * * *"}}}
	u.SetNamespace("openbao")
	u.SetName(name)
	if console {
		u.SetLabels(map[string]string{intent.ScheduleOriginLabel: intent.ScheduleOriginConsole})
	}
	return u
}

// The schedule routes answer 503 until the informer of CronJobs has synced;
// then the first request adopts the console's CronJobs in one commit, and no
// later request or start commits again.
func TestScheduleIntentAdoptsTheConsoleCronJobsOnceThenServes(t *testing.T) {
	w := fake.New()
	t.Cleanup(w.Close)
	d := intent.Deps{Git: w, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: time.Second}
	synced := &atomic.Bool{}
	s := &scheduleIntent{
		deps: func() (intent.Deps, error) { return d, nil },
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			if clusterID != "c1" || kind != "cronjob" {
				return nil, errors.New("listed " + clusterID + "/" + kind)
			}
			return []*unstructured.Unstructured{liveCronJob("snap-noon", true), liveCronJob("openbao-snapshot-save", false)}, nil
		},
		synced: func(clusterID, kind string) bool { return clusterID == "c1" && kind == "cronjob" && synced.Load() },
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()
	if _, err := s.get(ctx); !errors.Is(err, intent.ErrNotReady) || len(w.Commits()) != 0 {
		t.Fatalf("before the sync: err = %v, %d commits; want ErrNotReady and none", err, len(w.Commits()))
	}
	synced.Store(true)
	for i := 0; i < 2; i++ {
		if got, err := s.get(ctx); err != nil || got.ClusterID != "c1" {
			t.Fatalf("get %d = %+v, %v", i, got, err)
		}
	}
	s.start(ctx)
	commits := w.Commits()
	want := []string{"clusters/t1.omani.works/intent/schedules/openbao/snap-noon.yaml"}
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt existing schedules") || !reflect.DeepEqual(commits[0].Paths, want) {
		t.Fatalf("commits = %+v; want one adoption of %v", commits, want)
	}
}

func TestScheduleIntentPassesOnTheErrorOfTheDependencies(t *testing.T) {
	boom := errors.New("intent: CATALYST_GITEA_TOKEN is empty")
	s := &scheduleIntent{deps: func() (intent.Deps, error) { return intent.Deps{}, boom }}
	if _, err := s.get(context.Background()); !errors.Is(err, boom) || errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("err = %v; want the dependencies' own error", err)
	}
}
