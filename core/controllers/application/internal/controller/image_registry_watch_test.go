package controller

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
)

// TestSetupWithManager_TheRegistrySwitchEnqueuesEveryApplication starts the
// controller SetupWithManager builds and changes the variables document, and
// nothing else: every Application gets a pass. Without the watch on the
// document none does.
func TestSetupWithManager_TheRegistrySwitchEnqueuesEveryApplication(t *testing.T) {
	srv := upstreamwatchtest.Serve(t,
		map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": localRegistry},
		map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry})
	m := watchFixture(t)
	fi := &informertest.FakeInformers{Scheme: newScheme()}
	for _, k := range []schema.GroupVersionKind{applicationGVK, helmReleaseGVK, environmentGVK, organizationGVK, blueprintGVK} {
		inf, err := fi.FakeInformerForKind(context.Background(), k)
		if err != nil {
			t.Fatal(err)
		}
		inf.Synced = true
	}
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: srv.URL()}, ctrl.Options{
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &wiringCache{FakeInformers: fi, reader: m.c}, nil
		},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	r := newReconciler(t, newFakeGitea()) // no Application exists: every pass is one GET
	r.Cfg.OriginImageRegistry = originRegistry
	dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
	if err := (&Runner{R: r}).SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	reqs, err := m.everyApplication(context.Background())
	if err != nil || len(reqs) == 0 {
		t.Fatalf("the fixture has %d Applications, %v", len(reqs), err)
	}
	var every []string
	for _, q := range reqs {
		every = append(every, q.String())
	}
	sort.Strings(every)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	seen := 0
	all := func(when, host string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for len(passes(dyn)) < seen+len(every) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: passes %v within 20s, want %v", when, passes(dyn)[seen:], every)
			}
			time.Sleep(5 * time.Millisecond)
		}
		got := passes(dyn)[seen:]
		sort.Strings(got)
		if strings.Join(got, " ") != strings.Join(every, " ") {
			t.Fatalf("%s: passes %v, want %v", when, got, every)
		}
		seen += len(got)
		if reg, err := r.Registry.ImageRegistry(); err != nil || reg.Host != host {
			t.Fatalf("%s: the registry is %q, %v; want %s", when, reg.Host, err, host)
		}
	}
	all("the document is read", originRegistry)
	srv.Switch()
	all("the document says local", localRegistry)
}
