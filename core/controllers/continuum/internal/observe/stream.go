package observe

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// Whether the peer region's Cluster follows the writer is known to one party
// only: the present primary (pg_stat_replication). No CNPG status carries it;
// the replica's Ready says that its instance runs, not that it receives WAL.
// The primary's instance manager already publishes the view on its metrics
// endpoint (CNPG's default queries), which the collector scrapes too. It is
// read there: no database credential, no right in the Kubernetes API.
const (
	// metricsPort is CNPG's own metrics port of every instance.
	metricsPort = "9187"
	// standbyReadTimeout bounds one read. A peer waits 5 s for a whole
	// /v1/observations answer.
	standbyReadTimeout = 2 * time.Second
	// maxMetricsBytes bounds what is read of one answer.
	maxMetricsBytes = 4 << 20

	metricInRecovery = "cnpg_pg_replication_in_recovery"
	metricReplicas   = "cnpg_pg_replication_streaming_replicas"
	// How far behind the writer's WAL end each position of a connection is.
	// The exporter gives them from one row, without the connection's state.
	// flush is NULL (NaN) until the standby has reported a position; the query
	// turns a NULL of replay into 0.
	metricSentDiff   = "cnpg_pg_stat_replication_sent_diff_bytes"
	metricFlushDiff  = "cnpg_pg_stat_replication_flush_diff_bytes"
	metricReplayDiff = "cnpg_pg_stat_replication_replay_diff_bytes"
)

// MetricsReader returns the metrics text of the instance at ip.
type MetricsReader func(ctx context.Context, ip string) (io.ReadCloser, error)

// metricsClient holds no connection open and uses no proxy: the address is a
// Pod of this cluster.
var metricsClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

func httpMetrics(ctx context.Context, ip string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, metricsPort)+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	resp, err := metricsClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// startStandbyRead begins the reading of the peer's connection when c is the
// writer and names a peer. The result is complete once reads is done.
func (o *Observer) startStandbyRead(ctx context.Context, c *unstructured.Unstructured, primary bool, reads *sync.WaitGroup) *transition.StandbyStream {
	peer, _, _ := unstructured.NestedString(c.Object, "spec", "replica", "source")
	if !primary || peer == "" || c.GetAnnotations()[AnnotationPeerStandbyRule] != "true" {
		return nil
	}
	pinned, locals := standbysOf(c)
	s := &transition.StandbyStream{Peer: peer, Pinned: pinned}
	ip := primaryIP(c)
	if ip == "" {
		s.Detail = "the Cluster reports no running primary"
		return s
	}
	read := o.Metrics
	if read == nil {
		read = httpMetrics
	}
	reads.Add(1)
	go func() {
		defer reads.Done()
		ctx, cancel := context.WithTimeout(ctx, standbyReadTimeout)
		defer cancel()
		body, err := read(ctx, ip)
		if err != nil {
			s.Detail = "read the primary's metrics: " + err.Error()
			return
		}
		defer func() { _ = body.Close() }()
		readStream(io.LimitReader(body, maxMetricsBytes), locals, s)
	}()
	return s
}

// primaryIP is the address of the instance the operator names as the present
// primary and reports as a running one.
func primaryIP(c *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(c.Object, "status", "currentPrimary")
	reported, _, _ := unstructured.NestedMap(c.Object, "status", "instancesReportedState")
	inst, _ := reported[name].(map[string]interface{})
	ip, _ := inst["ip"].(string)
	if inst["isPrimary"] != true || net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// standbysOf says whether the Cluster names a standby from elsewhere (the peer),
// and which standbys of its own a write may wait for as well: those count when
// more must confirm than are named from elsewhere.
func standbysOf(c *unstructured.Unstructured) (pinned bool, locals []string) {
	number, _, _ := unstructured.NestedInt64(c.Object, "spec", "postgresql", "synchronous", "number")
	named, _, _ := unstructured.NestedStringSlice(c.Object, "spec", "postgresql", "synchronous", "standbyNamesPre")
	pinned = len(named) > 0
	if number <= int64(len(named)) {
		return pinned, nil
	}
	primary, _, _ := unstructured.NestedString(c.Object, "status", "currentPrimary")
	instances, _, _ := unstructured.NestedStringSlice(c.Object, "status", "instanceNames")
	return pinned, slices.DeleteFunc(instances, func(n string) bool { return n == primary })
}

// connection is one row of pg_stat_replication, in bytes behind the writer.
type connection struct{ sent, flush, replay float64 }

// follows reports that the standby has a flushed position in the writer's own
// history. A standby cannot have flushed what it was not sent. One that has
// went its own way before it connected (an old writer that came back): it
// keeps a lasting connection in state "startup", sent up to the point where
// the histories part, and its flushed position never becomes the writer's.
func (c connection) follows() bool { return c.flush >= c.sent }

// readStream fills s from one metrics answer. locals are the standbys of the
// writer's own Cluster a write may wait for. "The peer does not follow" is said only of
// an answer that proves it: the instance is a primary, and it lists as many
// connections as it counts (a failed query lists none).
func readStream(body io.Reader, locals []string, s *transition.StandbyStream) {
	var parser expfmt.TextParser
	fams, err := parser.TextToMetricFamilies(body)
	if err != nil {
		s.Detail = "parse the primary's metrics: " + err.Error()
		return
	}
	recovery, ok := single(fams[metricInRecovery])
	if !ok || recovery != 0 {
		s.Detail = "the instance does not report itself as a primary"
		return
	}
	rows := fams[metricFlushDiff].GetMetric()
	if n, ok := single(fams[metricReplicas]); !ok || float64(len(rows)) < n {
		s.Detail = "the primary does not list its connections"
		return
	}
	sent, replay := byLabels(fams[metricSentDiff]), byLabels(fams[metricReplayDiff])
	var best *connection
	missing, ahead := slices.Clone(locals), 0.0
	for _, m := range rows {
		app := label(m, "application_name")
		if app != s.Peer && !slices.Contains(locals, app) {
			continue
		}
		c := connection{flush: value(m)}
		if math.IsNaN(c.flush) {
			continue // it has not reported a position yet
		}
		var hasSent, hasReplay bool
		c.sent, hasSent = sent[labels(m)]
		c.replay, hasReplay = replay[labels(m)]
		if !hasSent || !hasReplay || math.IsNaN(c.sent) || math.IsNaN(c.replay) {
			s.Detail = "the primary lists a connection without all of its positions"
			return
		}
		switch {
		case !c.follows():
			if app == s.Peer {
				ahead = max(ahead, c.sent-c.flush)
			}
		case app != s.Peer:
			if c.flush <= transition.CaughtUpLagBytes {
				missing = slices.DeleteFunc(missing, func(n string) bool { return n == app })
			}
		case best == nil || c.flush < best.flush:
			best = &c
		}
	}
	if !s.Pinned && len(missing) < len(locals) {
		missing = nil // any one of them is enough
	}
	s.Streams, s.LocalMissing, s.AheadBytes = transition.False, missing, int64(ahead)
	if best != nil {
		s.AheadBytes = 0
		s.Streams, s.LagBytes = transition.True, int64(best.flush)
		s.ApplyLagBytes = int64(math.Max(best.replay, best.flush))
	}
}

// byLabels is every sample of f by its labels.
func byLabels(f *dto.MetricFamily) map[string]float64 {
	out := map[string]float64{}
	for _, m := range f.GetMetric() {
		out[labels(m)] = value(m)
	}
	return out
}

// labels identifies the row a sample is from.
func labels(m *dto.Metric) string {
	var ls []string
	for _, l := range m.GetLabel() {
		ls = append(ls, l.GetName()+"="+strconv.Quote(l.GetValue()))
	}
	slices.Sort(ls)
	return strings.Join(ls, ",")
}

func single(f *dto.MetricFamily) (float64, bool) {
	if len(f.GetMetric()) != 1 {
		return 0, false
	}
	return value(f.GetMetric()[0]), true
}

// value reads a sample whichever simple type the exporter declares.
func value(m *dto.Metric) float64 {
	switch {
	case m.Gauge != nil:
		return m.Gauge.GetValue()
	case m.Untyped != nil:
		return m.Untyped.GetValue()
	case m.Counter != nil:
		return m.Counter.GetValue()
	}
	return math.NaN()
}

func label(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}
