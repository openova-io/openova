package compliance

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
)

// The measure memory-efficiency (CMP-170): how close the memory a workload
// uses is to the memory it requests, over the last 24 whole hours.
//
// Its inputs, read once for each window:
//
//   - the series: UsageQuery, the mean of each hour of the working set of
//     every container (namespace, pod, container), read through a UsageStore
//     from the metrics store of the API's own region only (adapters.Mimir,
//     route /prometheus/api/v1/query_range of its query frontend). The
//     collector of each region writes to the store of its region alone, so a
//     figure of a region is computed from that region's series; a workload of
//     another region is not measured (ReasonUsageNotDelivered).
//   - the window: the UsagePoints hourly points that end at UsageWindowEnd,
//     the last whole hour at least UsageSettle ago; the point at t is the
//     mean over the hour that ends at t.
//   - the requests: the memory request of each container (spec.containers)
//     of every running Pod of the own cluster that the cluster cache holds
//     when the window is read; the top owner of the Pod is the workload.
//
// A read lands as the table of its window, which stands until the window
// turns. While the next window is read, the table of the one before stands:
// a figure is at most one hour and a read older than the newest whole hour,
// and its Pods and requests are those of the cache at its read. A read that
// failed stands, with its reason, until it is tried again UsageRetry after
// it ended. Nothing runs on a timer: a read starts when a measure of a model
// that holds the axis asks for a table it does not have, one at a time, and
// its landing calls changed, which pushes a change frame of kind usage.
//
// The value of a workload: over every container and every hour of the
// window, num adds min(usage, request) and den adds max(usage, request);
// the value is floor(100 * num / den). Usage below its request and usage
// above it lower the value alike. The value of a scope pools the num and den
// of the workloads it measured.
//
// No data is not a score: a workload of another region, with no running Pod
// in the cache, with a container without a memory request, or with a
// container whose series has fewer than UsagePoints points of the window, and
// every workload while no store is configured, the cache has not listed the
// Pods, the window is being read or the store did not answer, is left out of
// the value with its reason, and counted in NotMeasured. It is never 0 and
// never 100. With none measured the value is nil with the reason.
const MeasureMemoryEfficiency = "memory-efficiency"

// The window and the reads of the measure memory-efficiency.
const (
	UsageStep        = time.Hour
	UsagePoints      = 24
	UsageSettle      = 5 * time.Minute // a point is read once the store has its whole hour
	UsageRetry       = time.Minute     // a read that failed is tried again on demand this long after it ended
	UsageReadTimeout = 30 * time.Second
)

// UsageQuery is the query of the series: the mean over each hour of the
// working set of each container, one series per container.
const UsageQuery = `max by (namespace, pod, container) (avg_over_time(container_memory_working_set_bytes{container!="",container!="POD"}[1h]))`

// The reasons of a workload the measure memory-efficiency leaves out. The
// reason of a store that did not answer, and of a list of the cache that
// failed, adds the error after ": "; that of a partial window is
// "Memory usage covers N of 24 hours", of the class ReasonUsagePartial.
const (
	ReasonUsageNotDelivered = "Memory usage is not delivered from this region"
	ReasonUsageNoStore      = "No metrics store is configured"
	ReasonUsageNotListed    = "The cluster cache has not listed the Pods"
	ReasonUsageReading      = "The memory usage of the last 24 hours is being read"
	ReasonUsageNoAnswer     = "The metrics store did not answer"
	ReasonUsageNoPod        = "No running Pod of the workload is in the cluster cache"
	ReasonUsageNoRequest    = "A container has no memory request"
	ReasonUsageNoSeries     = "No memory usage in the last 24 hours"
	ReasonUsagePartial      = "Memory usage covers fewer than 24 hours"
	ReasonUsageNotHeld      = "The model of this region has no axis of the measure memory-efficiency"
)

// UsageWindowEnd is the end of the window read at now: the last whole hour
// at least UsageSettle before now.
func UsageWindowEnd(now time.Time) time.Time { return now.Add(-UsageSettle).Truncate(UsageStep) }

// UsageSeries is the series of one container: its value in bytes at the
// Unix second of each point it has.
type UsageSeries struct {
	Namespace, Pod, Container string
	Bytes                     map[int64]float64
}

// UsageStore reads the series of a query at every step from start to end,
// both included. adapters.Mimir satisfies it.
type UsageStore interface {
	Range(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]UsageSeries, error)
}

// Usage is the read of the memory usage of the API's own cluster. It is safe
// for concurrent use.
type Usage struct {
	store    UsageStore // nil: no store is configured
	pods     Lister
	resolver Resolver
	own      func() string        // the cluster whose store is read: the API's own
	synced   func() bool          // whether the cache of the own cluster has listed the Pods and their owners; nil: it has
	changed  func(cluster string) // called after a read landed, outside the lock
	Now      func() time.Time     // nil: time.Now

	mu      sync.Mutex
	last    *usageTable
	reading bool
}

// NewUsage returns the read of the series of store over the Pods of the own
// cluster that pods lists, each attributed to its top owner by resolver.
func NewUsage(store UsageStore, pods Lister, resolver Resolver, own func() string, synced func() bool, changed func(cluster string)) *Usage {
	return &Usage{store: store, pods: pods, resolver: resolver, own: own, synced: synced, changed: changed}
}

// UsageFrom makes u the read of the measure memory-efficiency, and returns rm.
func (rm *ReadModel) UsageFrom(u *Usage) *ReadModel {
	rm.usage = u
	return rm
}

// usageTable is one read: its window, the workloads it found, keyed as
// lookupKey keys them, or the reason it failed.
type usageTable struct {
	end       time.Time
	cluster   string
	read      time.Time // when the read ended
	err       string    // why it failed: the reason and the error; "" when it read
	workloads map[SubjectKey]*workloadUsage
}

// workloadUsage is the sums of one workload over its containers and the
// hours of the window.
type workloadUsage struct {
	num, den  float64
	cover     int  // the fewest points of the window of a container with a request
	noRequest bool // a container has no memory request
}

// why is the class and the text of the reason the workload is left out; ""
// when it is measured.
func (w *workloadUsage) why() (class, text string) {
	switch {
	case w.noRequest:
		return ReasonUsageNoRequest, ReasonUsageNoRequest
	case w.cover == 0:
		return ReasonUsageNoSeries, ReasonUsageNoSeries
	case w.cover < UsagePoints:
		return ReasonUsagePartial, fmt.Sprintf("Memory usage covers %d of %d hours", w.cover, UsagePoints)
	}
	return "", ""
}

func (u *Usage) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Usage) ownCluster() string {
	if u.own == nil {
		return ""
	}
	return u.own()
}

// table is the table of the window at now, or nil and why there is none:
// no store, the cache has not listed the Pods, or the window is being read.
// It starts the read of a window it has no table of, and again that of a
// failed one UsageRetry after it ended; the failed one stands meanwhile, and
// the table of the window before while a new window is read.
func (u *Usage) table() (*usageTable, string) {
	switch {
	case u.store == nil:
		return nil, ReasonUsageNoStore
	case u.pods == nil || u.resolver == nil || u.synced != nil && !u.synced():
		return nil, ReasonUsageNotListed
	}
	now := u.now()
	end := UsageWindowEnd(now)
	u.mu.Lock()
	defer u.mu.Unlock()
	t := u.last
	current := t != nil && t.end.Equal(end)
	if current && (t.err == "" || now.Sub(t.read) < UsageRetry) {
		return t, ""
	}
	if !u.reading {
		u.reading = true
		go u.read(end)
	}
	if current || t != nil && t.err == "" && t.end.Equal(end.Add(-UsageStep)) {
		return t, ""
	}
	return nil, ReasonUsageReading
}

// read reads the window that ends at end and lands its table.
func (u *Usage) read(end time.Time) {
	t := u.build(end)
	u.mu.Lock()
	u.last, u.reading = t, false
	u.mu.Unlock()
	if u.changed != nil {
		u.changed(t.cluster)
	}
}

// build reads the table of the window that ends at end.
func (u *Usage) build(end time.Time) *usageTable {
	own := u.ownCluster()
	t := &usageTable{end: end, cluster: own, workloads: map[SubjectKey]*workloadUsage{}}
	pods, _, err := u.pods.List(own, "pod", labels.Everything())
	if err != nil {
		t.err, t.read = ReasonUsageNotListed+": "+err.Error(), u.now()
		return t
	}
	ctx, cancel := context.WithTimeout(context.Background(), UsageReadTimeout)
	defer cancel()
	start := end.Add(-(UsagePoints - 1) * UsageStep)
	series, err := u.store.Range(ctx, UsageQuery, start, end, UsageStep)
	t.read = u.now()
	if err != nil {
		t.err = ReasonUsageNoAnswer + ": " + err.Error()
		return t
	}
	byContainer := map[[3]string]map[int64]float64{}
	for _, s := range series {
		byContainer[[3]string{s.Namespace, s.Pod, s.Container}] = s.Bytes
	}
	for _, obj := range pods {
		var pod corev1.Pod
		if runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &pod) != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		k := u.resolver.TopOwner(own, pod.Namespace, "Pod", pod.Name)
		key := lookupKey(k.Cluster, k.Namespace, k.Kind, k.Name)
		w := t.workloads[key]
		if w == nil {
			w = &workloadUsage{cover: UsagePoints}
			t.workloads[key] = w
		}
		for _, c := range pod.Spec.Containers {
			req, ok := c.Resources.Requests[corev1.ResourceMemory]
			if !ok || req.Sign() <= 0 {
				w.noRequest = true
				continue
			}
			r, n := float64(req.Value()), 0
			points := byContainer[[3]string{pod.Namespace, pod.Name, c.Name}]
			for i := range UsagePoints {
				v, ok := points[start.Add(time.Duration(i)*UsageStep).Unix()]
				if !ok {
					continue
				}
				n++
				w.num += min(v, r)
				w.den += max(v, r)
			}
			w.cover = min(w.cover, n)
		}
	}
	return t
}

// usageView is the usage for one view of the read model: the own cluster
// and the table of the window, or why there is none.
type usageView struct {
	own    string
	table  *usageTable
	reason string
}

// of is the usage of a view judged by the model m: a table only when m
// holds an axis of the measure, so a model without one starts no read.
func (u *Usage) of(m *Model) usageView {
	if u == nil {
		return usageView{reason: ReasonUsageNoStore}
	}
	uv := usageView{own: u.ownCluster()}
	if m == nil || !slices.ContainsFunc(m.Axes, func(a Axis) bool { return a.Type == AxisTypeMeasure && a.Measure == MeasureMemoryEfficiency }) {
		uv.reason = ReasonUsageNotHeld
		return uv
	}
	if uv.table, uv.reason = u.table(); uv.table != nil && uv.table.err != "" {
		uv.reason = uv.table.err
	}
	return uv
}

// workload is the usage of the workload k, or nil with the class and the
// text of the reason it is left out.
func (uv usageView) workload(k SubjectKey) (w *workloadUsage, class, text string) {
	switch {
	case uv.own != "" && k.Cluster != uv.own:
		return nil, ReasonUsageNotDelivered, ReasonUsageNotDelivered
	case uv.reason != "":
		class, _, _ = strings.Cut(uv.reason, ": ")
		return nil, class, uv.reason
	}
	if w = uv.table.workloads[lookupKey(k.Cluster, k.Namespace, k.Kind, k.Name)]; w == nil {
		return nil, ReasonUsageNoPod, ReasonUsageNoPod
	}
	if class, text = w.why(); class != "" {
		return nil, class, text
	}
	return w, "", ""
}

// efficiency is the measure memory-efficiency over the workloads of the
// subjects: the pooled value of those measured, and those left out counted
// with their reasons. The reason is that of every workload left out when no
// workload was measured and all have the same; else, when one was left out,
// how many were for each reason. With no workload, it is "": the naText.
func (uv usageView) efficiency(subjects []Subject) MeasureValue {
	var mv MeasureValue
	var num, den float64
	classes, texts := map[string]int{}, map[string]bool{}
	for _, s := range subjects {
		if !scannedKinds[s.Key.Kind] {
			continue
		}
		w, class, text := uv.workload(s.Key)
		if w == nil {
			mv.NotMeasured++
			classes[class]++
			texts[text] = true
			continue
		}
		mv.Subjects++
		num += w.num
		den += w.den
	}
	if mv.Subjects > 0 {
		v := int(math.Floor(100 * num / den))
		mv.Value = &v
	}
	switch {
	case mv.NotMeasured == 0:
	case mv.Subjects == 0 && len(texts) == 1:
		for t := range texts {
			mv.Reason = t
		}
	default:
		mv.Reason = leftOut(mv.NotMeasured, classes)
	}
	return mv
}

// leftOut says how many workloads were left out, and for each reason how
// many, the most first.
func leftOut(n int, classes map[string]int) string {
	names := make([]string, 0, len(classes))
	for c := range classes {
		names = append(names, c)
	}
	sort.Slice(names, func(i, j int) bool {
		if classes[names[i]] != classes[names[j]] {
			return classes[names[i]] > classes[names[j]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, len(names))
	for i, c := range names {
		parts[i] = fmt.Sprintf("%s (%d)", c, classes[c])
	}
	verb := "workloads are"
	if n == 1 {
		verb = "workload is"
	}
	return fmt.Sprintf("%d %s left out: %s", n, verb, strings.Join(parts, "; "))
}
