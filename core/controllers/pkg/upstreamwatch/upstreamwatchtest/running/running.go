// Package running starts, for tests, the watch of the variables document the
// way a controller does. Starting it a second time on the same server is a
// restart of the controller.
package running

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
)

// Start answers the Source of writer over srv, not yet synced. run starts its
// informer, stop ends it.
func Start(t testing.TB, srv *upstreamwatchtest.Server, writer, configured string) (src upstreamwatch.Source, run, stop func()) {
	t.Helper()
	mgr, err := ctrl.NewManager(&rest.Config{Host: srv.URL()}, ctrl.Options{
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return &informertest.FakeInformers{}, nil },
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	none := func(context.Context) ([]reconcile.Request, error) { return nil, nil }
	src, _, err = upstreamwatch.Watch(mgr, writer, configured, none, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	started := false
	run = func() {
		started = true
		go func() { done <- mgr.Start(ctx) }()
	}
	stop = func() {
		cancel()
		if !started {
			return
		}
		started = false
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	}
	t.Cleanup(stop)
	return src, run, stop
}

// Until waits until src answers as ok wants it.
func Until(t testing.TB, src upstreamwatch.Source, what string, ok func(host string, err error) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		reg, err := src.ImageRegistry()
		if ok(reg.Host, err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 20s, the last answer is %q, %v", what, reg.Host, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
