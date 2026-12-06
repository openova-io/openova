package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// breakGlassHost is the part of the handler that newBreakGlassPosture wires.
type breakGlassHost interface {
	CompliancePosture() compliance.Deps
	K8sCache() *k8scache.Factory
}

// newBreakGlassPosture returns the posture routes of h with the break-glass
// uses of the console on route R18 (CMP-152): the intents of the audit events
// on the NATS at CATALYST_NATS_URL, where the audit bus writes them, each
// counted under the cluster it names, read until ctx ends. A change of a
// count sends change frames of kind break-glass to the stream of the routes
// (R19). Without a NATS the routes are h's own, and R18 answers that this API
// reads no break-glass use. getenv is os.Getenv in production.
func newBreakGlassPosture(ctx context.Context, log *slog.Logger, h breakGlassHost, getenv func(string) string) compliance.Deps {
	d := h.CompliancePosture()
	url := strings.TrimSpace(getenv("CATALYST_NATS_URL"))
	if url == "" {
		return d
	}
	var stream atomic.Pointer[compliance.Stream]
	bg := adapters.NewBreakGlass(breakGlassFrames(&stream, h))
	go bg.Run(ctx, url, log.Warn)
	return withBreakGlass(d, bg, &stream)
}

// withBreakGlass returns d whose target carries the break-glass uses of src
// and keeps its stream in stream: a frame has a reader only after a request
// read the target, so the frames of the uses go to the stream of the routes.
func withBreakGlass(d compliance.Deps, src compliance.BreakGlassSource, stream *atomic.Pointer[compliance.Stream]) compliance.Deps {
	target := d.Target
	d.Target = func(r *http.Request) (compliance.Target, bool) {
		t, ok := target(r)
		if ok {
			stream.Store(t.Stream)
			t.BreakGlass = src
		}
		return t, ok
	}
	return d
}

// breakGlassFrames is told the clusters whose count of break-glass uses
// changed, nil when every answer changed, and sends their frames to the
// stream: for nil, one in each cluster the informer cache of h holds.
func breakGlassFrames(stream *atomic.Pointer[compliance.Stream], h breakGlassHost) func(clusters []string) {
	return func(clusters []string) {
		if clusters == nil {
			if f := h.K8sCache(); f != nil {
				clusters = f.Clusters()
			}
		}
		compliance.BreakGlassChanged(stream.Load(), clusters)
	}
}
