package main

import (
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
)

// newCloudWatch builds the view of what the Sovereign found at its clouds and
// makes it the source of the series on /metrics.
func newCloudWatch(log *slog.Logger) *cloudwatch.View {
	v := cloudwatch.New(log, jobauth.InCluster)
	if err := v.Measure(prometheus.DefaultRegisterer); err != nil {
		log.Error("the watch of the clouds is not measured", "err", err.Error())
	}
	return v
}
