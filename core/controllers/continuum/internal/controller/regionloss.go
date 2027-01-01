package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// conditionCovered says of one database whether the loss of its writer's region
// would be survived: True, False, or Unknown where nothing readable says so.
const conditionCovered = "RegionLossCovered"

// coverMetric is what the alert on a missing cover reads. The region the writer
// is in reports it, so that one state is one alert. A database nothing can be
// said of has no series. The labels are not called namespace and name: the
// collector puts those of the scraped pod there.
var coverMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "continuum_region_loss_uncovered",
	Help: "1 while a write confirmed by the database's writer may be in one region only, 0 while every one waits for the peer region.",
}, []string{"database_namespace", "database"})

func init() { metrics.Registry.MustRegister(coverMetric) }

// coveredCondition is the member's RegionLossCovered without its time (nil = it
// has no database in two regions). A tick that judged nothing keeps a False
// with its reason; it does not keep a True, which nobody has looked at.
func coveredCondition(pm member, st groupStatus, before map[string]interface{}) map[string]interface{} {
	if !pm.m.Stateful || len(pm.m.Regions) < 2 {
		return nil
	}
	loss, ok := st.regionLoss[pm.m.Key()]
	if !ok {
		if before != nil && before["status"] == "False" {
			return map[string]interface{}{"type": conditionCovered, "status": "False", "reason": before["reason"], "message": before["message"]}
		}
		loss = transition.RegionLoss{Covered: transition.Unknown, Why: "not judged: " + st.message}
	}
	status, reason := "Unknown", "NotKnown"
	switch loss.Covered {
	case transition.True:
		status, reason = "True", "WritesWaitForPeer"
	case transition.False:
		status, reason = "False", "WritesDoNotWaitForPeer"
	}
	return map[string]interface{}{"type": conditionCovered, "status": status, "reason": reason, "message": loss.Why}
}

// noteCover sets the member's series from its condition. primary is the region
// the status named before; it stands while this tick names none.
func (c *Controller) noteCover(pm member, st groupStatus, covered map[string]interface{}, primary interface{}) {
	if st.committed != "" {
		primary = st.committed
	}
	key := types.NamespacedName{Namespace: pm.m.Namespace, Name: pm.m.App}
	c.mu.Lock()
	defer c.mu.Unlock()
	if covered == nil || covered["status"] == "Unknown" || primary != nil && primary != "" && primary != c.Region {
		coverMetric.DeleteLabelValues(key.Namespace, key.Name)
		delete(c.cover, key)
		return
	}
	value := 0.0
	if covered["status"] == "False" {
		value = 1
	}
	coverMetric.WithLabelValues(key.Namespace, key.Name).Set(value)
	if c.cover == nil {
		c.cover = map[types.NamespacedName]bool{}
	}
	c.cover[key] = true
}

// forgetCover drops the series of every Continuum that is no longer there: an
// alert about a removed database would never end.
func (c *Controller) forgetCover(items []unstructured.Unstructured) {
	present := map[types.NamespacedName]bool{}
	for i := range items {
		m := parseMember(&items[i], c.Regions).m
		present[types.NamespacedName{Namespace: m.Namespace, Name: m.App}] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.cover {
		if !present[key] {
			coverMetric.DeleteLabelValues(key.Namespace, key.Name)
			delete(c.cover, key)
		}
	}
}
