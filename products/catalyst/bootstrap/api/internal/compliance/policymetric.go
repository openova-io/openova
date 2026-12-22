package compliance

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// policyModeDesc is catalyst_compliance_policy_mode: 1 for the mode each
// policy object of a cluster's engine carries now, in the words of the
// policies route (enforcing, permissive). The label sovereign is the cluster
// id, as on catalyst_compliance_violations_total: the alert on an enforcing
// policy joins the two on policy and sovereign.
var policyModeDesc = prometheus.NewDesc("catalyst_compliance_policy_mode",
	"1 for the mode (enforcing or permissive) the engine's policy object carries, per (policy, sovereign).",
	[]string{"policy", "sovereign", "mode"}, nil)

// policyModeSource gives the clusters and, per cluster, the mode of each
// policy by name (ModeEnforce or ModeAudit).
type policyModeSource struct {
	clusters func() []string
	modes    func(cluster string) map[string]string
}

// policyModeCollector reads its source at every scrape and keeps no value, so
// a policy that flipped has no series of its old mode and a deleted one none.
type policyModeCollector struct {
	source atomic.Pointer[policyModeSource]
}

// policyModeMetric is the collector of the default registry, which the
// metrics endpoint serves. Without a source it exports nothing.
var policyModeMetric = func() *policyModeCollector {
	c := &policyModeCollector{}
	prometheus.MustRegister(c)
	return c
}()

// ExportPolicyModes makes the metric read the given clusters and modes; a
// later call replaces the source.
func ExportPolicyModes(clusters func() []string, modes func(cluster string) map[string]string) {
	policyModeMetric.source.Store(&policyModeSource{clusters: clusters, modes: modes})
}

// Describe implements prometheus.Collector.
func (c *policyModeCollector) Describe(ch chan<- *prometheus.Desc) { ch <- policyModeDesc }

// Collect implements prometheus.Collector.
func (c *policyModeCollector) Collect(ch chan<- prometheus.Metric) {
	src := c.source.Load()
	if src == nil {
		return
	}
	for _, cluster := range src.clusters() {
		for policy, mode := range src.modes(cluster) {
			shown := "permissive"
			if mode == ModeEnforce {
				shown = "enforcing"
			}
			ch <- prometheus.MustNewConstMetric(policyModeDesc, prometheus.GaugeValue, 1, policy, cluster, shown)
		}
	}
}
