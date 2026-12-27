package observe

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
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
	// metricFlushDiff is NULL (NaN) until the standby has reported a flushed
	// position. replay_diff_bytes would not do: the query turns its NULL
	// into 0, which reads as "caught up".
	metricFlushDiff = "cnpg_pg_stat_replication_flush_diff_bytes"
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
	if !primary || peer == "" {
		return nil
	}
	s := &transition.StandbyStream{Peer: peer}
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
		readStream(io.LimitReader(body, maxMetricsBytes), s)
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

// readStream fills s from one metrics answer. "The peer has no connection" is
// said only of an answer that proves it: the instance is a primary, and it
// lists as many connections as it counts (a failed query lists none).
func readStream(body io.Reader, s *transition.StandbyStream) {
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
	best := math.NaN()
	for _, m := range rows {
		if label(m, "application_name") != s.Peer {
			continue
		}
		if v := value(m); !math.IsNaN(v) && !math.IsInf(v, 0) && !(v >= best) {
			best = v
		}
	}
	if !math.IsNaN(best) {
		s.Streams, s.LagBytes = transition.True, int64(math.Max(best, 0))
		return
	}
	if n, ok := single(fams[metricReplicas]); !ok || float64(len(rows)) < n {
		s.Detail = "the primary does not list its connections"
		return
	}
	s.Streams = transition.False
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
