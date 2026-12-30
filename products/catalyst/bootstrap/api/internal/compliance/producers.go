package compliance

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Regions and producers (CMP-150). A Sovereign has one cluster per region,
// and the API holds the cache of each. Every region and every producer has
// one of three answers: a value; not reporting, with the reason; or not
// known, with the reason. A region whose cache the API does not hold, a
// cache that has not listed, a producer that never reported and a stream
// that is not read are never an empty list or a zero.

// SourceConformance is the source of the results of the conformance report
// of the foundation's suite: kept as their own group, never scored.
const SourceConformance Source = "catalyst-conformance"

// ConformanceGroup is the group the conformance results are listed in, and
// ConformanceKind the subject kind of one result (the check it names).
const (
	ConformanceGroup = "Platform conformance"
	ConformanceKind  = "Conformance"
)

// The answers of the findings of a region (R1 to R5, R18).
const (
	RegionDelivered    = "delivered"
	RegionNotDelivered = "not-delivered"
	RegionNotKnown     = "not-known"
)

// The answers of a producer on route R18, and of the conformance results.
const (
	ProducerReporting    = "reporting"
	ProducerStale        = "stale"
	ProducerNotReporting = "not-reporting"
	ProducerNotKnown     = "not-known"
)

// ProducerSilentAfter is how long a ready producer may write no report
// before it is stale (rule 5): its numbers are still shown, with the mark.
const ProducerSilentAfter = 24 * time.Hour

// MachinesSilentAfter is the silence of the producer machines: the machine
// controller writes its reports once a day, at the rematch, so a match that
// ends later than the day before is not silence.
const MachinesSilentAfter = 36 * time.Hour

// silentAfter is how long the producer may write no report before it is
// stale, and the reason it then gives.
func (p producer) silentAfter() (time.Duration, string) {
	if p.name == "machines" {
		return MachinesSilentAfter, ReasonMachinesSilent
	}
	return ProducerSilentAfter, ReasonProducerSilent
}

// The reasons of the answers. A reason that names objects ends with them.
const (
	ReasonRegionNoCache    = "The API holds no cache of this region: its data is not delivered"
	ReasonRegionNotListed  = "The cache of this region has not listed"
	ReasonNoStore          = "The API reads no cache"
	ReasonRuntimeRegion    = "Runtime detections are not delivered from this region"
	ReasonLockNotPublished = "The intent lock publishes no count in the cluster: the API cannot read lock violations"
	ReasonConformanceNever = "No conformance run has reported in this region"
	ReasonProducerNever    = "has never reported in this region"
	ReasonProducerSilent   = "has not reported in 24 hours"
	ReasonMachinesSilent   = "has not reported in 36 hours"
	ReasonProducerAbsent   = "is not installed in this region"
	ReasonProducerNotReady = "is not ready"
	reasonRuntimeNotRead   = "Runtime detections are not read by this API"
)

// SyncReporter is a store that knows which kinds of which clusters its
// informers have listed (k8scache.Factory.Synced): cluster, kind, listed. A
// store without it is taken as listed.
type SyncReporter interface {
	Synced() map[string]map[string]bool
}

// RegionAnswer is the answer of the findings of one region.
type RegionAnswer struct {
	Cluster string `json:"cluster"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
}

// sync returns the listed kinds of the cluster's cache (nil when the store
// does not report them) and whether the store holds the cluster at all.
func (rm *ReadModel) sync(cluster string) (map[string]bool, bool) {
	sr, ok := rm.store.(SyncReporter)
	if !ok {
		return nil, true
	}
	kinds, held := sr.Synced()[cluster]
	return kinds, held
}

// notListed returns the kinds that the cache of the cluster has not listed,
// sorted; none when the store does not report them.
func notListed(sync map[string]bool, kinds ...string) []string {
	if sync == nil {
		return nil
	}
	var out []string
	for _, k := range kinds {
		if !sync[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Region returns the answer of the findings of the cluster: not delivered
// when the API holds no cache of it; not known while its cache has not
// listed the model and the reports, or every kind of an adapter it watches,
// or while it has no model; else delivered.
func (rm *ReadModel) Region(cluster string) RegionAnswer {
	a := RegionAnswer{Cluster: cluster, State: RegionDelivered}
	sync, held := rm.sync(cluster)
	if !held {
		a.State, a.Reason = RegionNotDelivered, ReasonRegionNoCache
		return a
	}
	kinds := []string{k8scache.KindComplianceModel, "policyreport", "clusterpolicyreport"}
	for k := range rm.adapters {
		if _, watched := sync[k]; watched && !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	if missing := notListed(sync, kinds...); len(missing) > 0 {
		a.State, a.Reason = RegionNotKnown, ReasonRegionNotListed+": "+strings.Join(missing, ", ")
		return a
	}
	if rm.modelOf(cluster) == nil {
		a.State, a.Reason = RegionNotKnown, ReasonModelNotLoaded
	}
	return a
}

// producer is one producer of the findings of a region: its workload, found
// by the label app.kubernetes.io/name or else by its name, and the cache
// kinds of its reports, of which only those the selector keeps are its own
// (nil: every object).
type producer struct {
	name, title string
	kind, label string   // label: the value of app.kubernetes.io/name; "" when the workload is found by its name
	workload    string   // the name of the workload, for a producer whose label is shared with workloads that write none of its reports
	reports     []string // none for the sensor, whose last report is its newest event (rule R)
	selector    labels.Selector
}

// MachineReportWriter is the name of the workload of the machine controller
// that writes the reports of the Machines (the Deployment of its operations
// controllers). Its inventory Deployment carries the same app.kubernetes.io/name
// label (only app.kubernetes.io/component differs: inventory, not operations)
// and writes no report, so the producer is found by this name: facts lists
// every Deployment of the region and keeps the one of this name.
const MachineReportWriter = "machine-controller-operations"

// Producers are the five producers of every region, in the order route R18 lists them.
var Producers = []producer{
	{"engine", "The policy engine", "deployment", "kyverno-admission-controller", "", []string{"policyreport", "clusterpolicyreport"}, engineReports},
	{"scanner", "The scanner", "deployment", "trivy-operator", "", []string{k8scache.KindVulnerabilityReport, "configauditreport", k8scache.KindExposedSecretReport}, nil},
	{"sensor", "The runtime sensor", "daemonset", "falco", "", nil, nil},
	{"backup", "The backup tool", "deployment", "velero", "", []string{k8scache.KindVeleroBackup}, nil},
	{"machines", "The machine controller", "deployment", "", MachineReportWriter, []string{"policyreport"}, machineReports},
}

// ProducerRow is one producer of one region on route R18.
type ProducerRow struct {
	Producer   string     `json:"producer"`
	State      string     `json:"state"`
	Ready      *bool      `json:"ready"`      // null: the workload is not read or not installed
	Version    string     `json:"version"`    // the image version of the workload's first container (imageTag); "" when not read
	LastReport *time.Time `json:"lastReport"` // null: never reported, or not known
	Reason     string     `json:"reason"`     // why the state is not reporting; "" when it is
}

// producerFacts is what the answer of a producer is decided from.
type producerFacts struct {
	noCache    string                       // why the cache of the region is not read; "" when it is
	workloads  []*unstructured.Unstructured // nil with listed false: not read
	listed     bool                         // the cache has listed the workload kind
	unknown    string                       // why the last report is not known; "" when it is
	lastReport time.Time                    // zero: never reported
}

// answer is the row of the producer: not known without the cache or the
// workload kind; not reporting when the workload is not installed or not
// ready; not known while the last report is not known; not reporting when
// it never reported; stale when its last report is silentAfter old.
func (p producer) answer(f producerFacts, now time.Time) ProducerRow {
	row := ProducerRow{Producer: p.name}
	silence, silent := p.silentAfter()
	if !f.lastReport.IsZero() && f.unknown == "" {
		last := f.lastReport.UTC()
		row.LastReport = &last
	}
	ready, have, want := true, 0, 0
	for i, w := range f.workloads {
		if i == 0 {
			row.Version = imageTag(w)
		}
		ok, h, n := workloadReady(w)
		ready, have, want = ready && ok, have+h, want+n
	}
	if f.listed && len(f.workloads) > 0 {
		row.Ready = &ready
	}
	switch {
	case f.noCache != "":
		row.State, row.Reason = ProducerNotKnown, f.noCache
	case !f.listed:
		row.State, row.Reason = ProducerNotKnown, ReasonRegionNotListed+": "+p.kind
	case len(f.workloads) == 0:
		row.State, row.Reason = ProducerNotReporting, p.title+" "+ReasonProducerAbsent
	case !ready:
		row.State, row.Reason = ProducerNotReporting, p.title+" "+ReasonProducerNotReady+": "+strconv.Itoa(have)+" of "+strconv.Itoa(want)+" ready"
	case f.unknown != "":
		row.State, row.Reason = ProducerNotKnown, f.unknown
	case f.lastReport.IsZero():
		row.State, row.Reason = ProducerNotReporting, p.title+" "+ReasonProducerNever
	case now.Sub(f.lastReport) >= silence:
		row.State, row.Reason = ProducerStale, p.title+" "+silent
	default:
		row.State = ProducerReporting
	}
	return row
}

// imageTag is the version of the image of the workload's first container:
// its tag; "pinned by digest <first 12 of the digest>" for a digest only;
// "latest", the tag the runtime pulls, for neither; "" for no image.
func imageTag(w *unstructured.Unstructured) string {
	cs, _, _ := unstructured.NestedSlice(w.Object, "spec", "template", "spec", "containers")
	if len(cs) == 0 {
		return ""
	}
	c, _ := cs[0].(map[string]any)
	image, _ := c["image"].(string)
	image, digest, pinned := strings.Cut(image, "@")
	switch i := strings.LastIndex(image, ":"); {
	case i > strings.LastIndex(image, "/"):
		return image[i+1:]
	case pinned:
		if _, hex, ok := strings.Cut(digest, ":"); ok {
			digest = hex
		}
		return "pinned by digest " + digest[:min(12, len(digest))]
	case image != "":
		return "latest"
	}
	return ""
}

// workloadReady is whether every replica a Deployment wants, or every Pod a
// DaemonSet schedules, is ready, and how many are ready of how many wanted.
func workloadReady(w *unstructured.Unstructured) (bool, int, int) {
	n := func(path ...string) int {
		v, _, _ := unstructured.NestedInt64(w.Object, path...)
		return int(v)
	}
	have, want := n("status", "readyReplicas"), 1
	if r, found, _ := unstructured.NestedInt64(w.Object, "spec", "replicas"); found {
		want = int(r)
	}
	if w.GetKind() == "DaemonSet" {
		have, want = n("status", "numberReady"), n("status", "desiredNumberScheduled")
	}
	return want > 0 && have >= want, have, want
}

// reportTime is when a producer last wrote the report: the newest result
// time of an engine report, the update time of a scanner report, the end or
// start of a backup; its creation when the object holds none of them.
func reportTime(o *unstructured.Unstructured) time.Time {
	var t time.Time
	results, _, _ := unstructured.NestedSlice(o.Object, "results")
	for _, r := range results {
		m, _ := r.(map[string]any)
		if s, ok, _ := unstructured.NestedInt64(m, "timestamp", "seconds"); ok && time.Unix(s, 0).After(t) {
			t = time.Unix(s, 0)
		}
	}
	for _, path := range [][]string{{"report", "updateTimestamp"}, {"status", "completionTimestamp"}, {"status", "startTimestamp"}} {
		s, _, _ := unstructured.NestedString(o.Object, path...)
		if v, err := time.Parse(time.RFC3339, s); err == nil && v.After(t) {
			t = v
		}
	}
	if t.IsZero() {
		t = o.GetCreationTimestamp().Time
	}
	return t
}

// engineReports keeps the reports the engine wrote: those labelled as managed by it.
var engineReports = labels.SelectorFromSet(labels.Set{"app.kubernetes.io/managed-by": "kyverno"})

// MachineReportLabel is the label the machine controller puts on each of its
// reports, valued with the kind of run; machineReports keeps those reports.
const MachineReportLabel = "machines.openova.io/report"

var machineReports = func() labels.Selector {
	r, err := labels.NewRequirement(MachineReportLabel, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return labels.NewSelector().Add(*r)
}()

// facts reads the facts of the producer in the cluster from the cache.
func (rm *ReadModel) facts(p producer, cluster string, sync map[string]bool, held bool) producerFacts {
	var f producerFacts
	switch {
	case rm.store == nil:
		f.noCache = ReasonNoStore
	case !held:
		f.noCache = ReasonRegionNoCache
	}
	if f.noCache != "" {
		return f
	}
	sel := labels.Everything()
	if p.label != "" {
		sel = labels.SelectorFromSet(labels.Set{"app.kubernetes.io/name": p.label})
	}
	ws, _, err := rm.store.List(cluster, p.kind, sel)
	f.listed = err == nil && len(notListed(sync, p.kind)) == 0
	if f.listed {
		if p.workload != "" { // a copy: the list may be the cache's own
			ws = slices.DeleteFunc(slices.Clone(ws), func(w *unstructured.Unstructured) bool { return w.GetName() != p.workload })
		}
		sort.Slice(ws, func(i, j int) bool {
			return ws[i].GetNamespace()+"/"+ws[i].GetName() < ws[j].GetNamespace()+"/"+ws[j].GetName()
		})
		f.workloads = ws
	}
	if p.reports == nil { // the sensor (rule R): its newest event, delivered from one region only
		switch {
		case rm.runtime == nil:
			f.unknown = reasonRuntimeNotRead
		case rm.runtime.Cluster() != cluster:
			f.unknown = ReasonRuntimeRegion
		case rm.runtime.Unknown() != "":
			f.unknown = ReasonRuntimeNotKnown + ": " + rm.runtime.Unknown()
		default:
			f.lastReport = rm.runtime.LastEvent()
		}
		return f
	}
	if missing := notListed(sync, p.reports...); len(missing) > 0 {
		f.unknown = ReasonRegionNotListed + ": " + strings.Join(missing, ", ")
		return f
	}
	for _, kind := range p.reports {
		objs, _, err := rm.store.List(cluster, kind, p.selector)
		if err != nil {
			f.unknown = ReasonRegionNotListed + ": " + kind
			return f
		}
		for _, o := range objs {
			if t := reportTime(o); t.After(f.lastReport) {
				f.lastReport = t
			}
		}
	}
	return f
}

// conformanceRow is one result of the conformance report on route R18.
type conformanceRow struct {
	Check      string     `json:"check"`
	Result     Result     `json:"result"`
	Severity   string     `json:"severity"`
	Message    string     `json:"message"`
	Report     string     `json:"report"`
	ObservedAt *time.Time `json:"observedAt"` // the result's time, else its report's creation; null when neither is known
}

// conformanceAnswer is the group "Platform conformance" of a region: the
// results of its newest run, counted, or not reporting, or not known.
type conformanceAnswer struct {
	Group   string           `json:"group"`
	State   string           `json:"state"`
	Reason  string           `json:"reason"`
	Counts  *countsRow       `json:"counts"`  // null unless reporting
	Results []conformanceRow `json:"results"` // null unless reporting
}

// conformanceReports keeps the reports the conformance suite wrote: those
// labelled as managed by it.
var conformanceReports = labels.SelectorFromSet(labels.Set{"app.kubernetes.io/managed-by": string(SourceConformance)})

// newestRun is the report of the suite's newest run, written last by its
// newest result time, else its creation (reportTime: a report applied again
// under its name keeps its creation), on a tie the greater name. Older runs
// are not read, whatever their names: they never add up with the newest.
func newestRun(objs []*unstructured.Unstructured) *unstructured.Unstructured {
	var best *unstructured.Unstructured
	var at time.Time
	for _, o := range objs {
		if t := reportTime(o); best == nil || t.After(at) || t.Equal(at) && o.GetName() > best.GetName() {
			best, at = o, t
		}
	}
	return best
}

// conformance reads the results of the newest run (newestRun) through the
// adapter of the report kind, never scored, one per check (its newest, then
// the worse); a result with no time is dated by its report's creation.
func (rm *ReadModel) conformance(cluster string, sync map[string]bool, held bool) conformanceAnswer {
	a := conformanceAnswer{Group: ConformanceGroup}
	const kind = "clusterpolicyreport"
	adapter := rm.adapters[kind]
	var objs []*unstructured.Unstructured
	var err error
	switch {
	case rm.store == nil || adapter == nil:
		a.State, a.Reason = ProducerNotKnown, ReasonNoStore
	case !held:
		a.State, a.Reason = ProducerNotKnown, ReasonRegionNoCache
	case len(notListed(sync, kind)) > 0:
		a.State, a.Reason = ProducerNotKnown, ReasonRegionNotListed+": "+kind
	default:
		if objs, _, err = rm.store.List(cluster, kind, conformanceReports); err != nil {
			a.State, a.Reason = ProducerNotKnown, ReasonRegionNotListed+": "+kind
		}
	}
	if a.State != "" {
		return a
	}
	byCheck, times := map[string]int{}, []time.Time{} // each check's result and its time, zero when not known
	if run := newestRun(objs); run != nil {
		ev := k8scache.Event{Cluster: cluster, Kind: kind, Type: k8scache.EventModified, Object: run, At: run.GetCreationTimestamp().Time}
		for _, f := range adapter.Apply(ev, rm.resolver) {
			if f.Source != SourceConformance {
				continue
			}
			row, at := conformanceRow{Check: f.Check, Result: f.Result, Severity: f.Properties["severity"], Message: f.Message, Report: f.Evidence.Name}, f.ObservedAt.UTC()
			if !at.IsZero() {
				row.ObservedAt = &at
			}
			if i, seen := byCheck[f.Check]; !seen {
				byCheck[f.Check], a.Results, times = len(a.Results), append(a.Results, row), append(times, at)
			} else if at.After(times[i]) || at.Equal(times[i]) && resultRank[f.Result] < resultRank[a.Results[i].Result] {
				a.Results[i], times[i] = row, at
			}
		}
	}
	if len(a.Results) == 0 {
		a.State, a.Reason, a.Results = ProducerNotReporting, ReasonConformanceNever, nil
		return a
	}
	var n Counts
	for _, r := range a.Results {
		n.add(r.Result)
	}
	sort.SliceStable(a.Results, func(i, j int) bool {
		x, y := a.Results[i], a.Results[j]
		return resultRank[x.Result] < resultRank[y.Result] || resultRank[x.Result] == resultRank[y.Result] && x.Check < y.Check
	})
	c := countsRow(n)
	a.State, a.Counts = ProducerReporting, &c
	return a
}

// exemptionRow is one platform exemption of a region's model.
type exemptionRow struct {
	Namespace string   `json:"namespace"`
	Checks    []string `json:"checks"`
	Reason    string   `json:"reason"`
	Owner     string   `json:"owner"`
}

// clusterRow is one region of route R18.
type clusterRow struct {
	RegionAnswer
	Producers      []ProducerRow     `json:"producers"`
	LockViolations *int              `json:"lockViolations"` // null: not known
	LockReason     string            `json:"lockReason"`
	Conformance    conformanceAnswer `json:"conformance"`
	Exemptions     []exemptionRow    `json:"exemptions"` // null unless the region is delivered
	BreakGlass     BreakGlassAnswer  `json:"breakGlass"` // the uses of the console's break-glass write (CMP-152)
	Access         AccessAnswer      `json:"access"`     // the access signals, shown and never scored (CMP-155)
	Secrets        SecretsAnswer     `json:"secrets"`    // the secrets signals, shown and never scored (CMP-154)
}

// clusterRows is route R18 for the regions, and the instant, per region, at
// which the first producer reporting now turns stale (zero: none reports).
func (rm *ReadModel) clusterRows(regions []string, now time.Time) ([]clusterRow, map[string]time.Time) {
	out, wakes := []clusterRow{}, map[string]time.Time{}
	for _, c := range regions {
		sync, held := rm.sync(c)
		wakes[c] = time.Time{}
		row := clusterRow{RegionAnswer: rm.Region(c), LockReason: ReasonLockNotPublished, Conformance: rm.conformance(c, sync, held), Access: rm.access(c, sync, held, now), Secrets: rm.secrets(c, sync, held, now)}
		for _, p := range Producers {
			pr := p.answer(rm.facts(p, c, sync, held), now)
			row.Producers = append(row.Producers, pr)
			silence, _ := p.silentAfter()
			if at := pr.LastReport; pr.State == ProducerReporting && (wakes[c].IsZero() || at.Add(silence).Before(wakes[c])) {
				wakes[c] = at.Add(silence)
			}
		}
		if m := rm.modelOf(c); m != nil && row.State == RegionDelivered {
			row.Exemptions = []exemptionRow{}
			for _, e := range m.Exemptions {
				row.Exemptions = append(row.Exemptions, exemptionRow{Namespace: e.Namespace, Checks: append([]string{}, e.Checks...), Reason: e.Reason, Owner: e.Owner})
			}
		}
		out = append(out, row)
	}
	return out, wakes
}

// R18 GET /clusters: every region of the Sovereign with the answer of its
// findings, its five producers, the lock violations (not known: no count is
// published in the cluster), the group "Platform conformance" and the
// exemptions of its model, its access signals (CMP-155), its secrets signals
// (CMP-154), and the break-glass uses of each region, with those whose region
// is not known beside them (CMP-152). It sets the stream to send a frame of
// kind producer when a producer that reports now turns stale, and drops the
// instant of a region where none reports.
func (d Deps) clusters(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	now := t.Model.now()
	rows, wakes := t.Model.clusterRows(t.regions(), now)
	for c, at := range wakes {
		t.Stream.Wake(c, at, now)
	}
	uses, total := breakGlassOf(t.BreakGlass)
	for i := range rows {
		rows[i].BreakGlass = uses(rows[i].Cluster)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "breakGlass": total})
}
