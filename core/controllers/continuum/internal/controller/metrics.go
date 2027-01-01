package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// The commits a group makes in Git are counted in its lease file, so every
// region and a restarted controller report the same number. Databases that move
// together share one lease file and so one number.
var (
	leaseCommits = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "continuum_lease_commits_today",
		Help: "Git commits of the lease of this database's group on the present day (UTC), with the region-file commits they fence.",
	}, []string{"group", "application"})
	leaseRenewals = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "continuum_lease_renewals_today",
		Help: "Those of continuum_lease_commits_today that changed no step of a transition.",
	}, []string{"group", "application"})
	leaseCommitsBound = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "continuum_lease_commits_bound",
		Help: "What continuum_lease_commits_today is meant to stay under; no write is held back at it.",
	})
)

func init() {
	metrics.Registry.MustRegister(leaseCommits, leaseRenewals, leaseCommitsBound)
	leaseCommitsBound.Set(transition.CommitsPerDay)
}

// reportCommits sets the numbers of every database of the group; a database
// that left another group leaves no number of it behind.
func reportCommits(g transition.Group, l transition.LeaseFile, now time.Time) {
	n := l.CommitsOn(now)
	for _, m := range g.Members {
		if !m.Stateful {
			continue
		}
		app := prometheus.Labels{"application": m.Key()}
		leaseCommits.DeletePartialMatch(app)
		leaseRenewals.DeletePartialMatch(app)
		leaseCommits.WithLabelValues(g.ID, m.Key()).Set(float64(n.Count))
		leaseRenewals.WithLabelValues(g.ID, m.Key()).Set(float64(n.Renewals))
	}
}
