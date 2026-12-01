// backup.go — rule B of the compliance model, backups (CMP-111).
//
// Subject: a StatefulSet, a database cluster of the PostgreSQL operator
// (CloudNativePG Cluster), or a Deployment that mounts a
// PersistentVolumeClaim. Two checks, both on axis resilience:
//
//   - backup-schedule-declared: pass when a backup Schedule (Velero)
//     includes the subject's namespace, or a ScheduledBackup names the
//     database cluster; fail otherwise.
//   - backup-recent: skip (na) when no schedule covers the subject; pass
//     while the deadline of the newest successful run of a covering
//     schedule has not passed and its newest finished run did not fail;
//     fail when there is no success, when the newest finished run failed
//     or when the deadline has passed; error (not judged) when the runs of
//     a covering schedule cannot be read and none passes. The deadline is
//     BackupDeadline: the schedule's first fire time after the last
//     success, plus half the gap between that fire time and the one
//     before it. NextChange is the deadline, and Evidence is the backup run.
//
// Everything is read from the cache: the schedules, their runs and the
// workloads. Nothing polls the backup tool; a new run arrives as an event
// and the age limit is a deadline of the engine.
package evaluators

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The checks of rule B.
const (
	CheckBackupDeclared = "backup-schedule-declared"
	CheckBackupRecent   = "backup-recent"
)

// BackupRecency is the proportion of rule B: a schedule stays recent until
// its next run is due plus BackupRecency-1 of the gap that run closes
// (BackupDeadline).
const BackupRecency = 1.5

// The engines of a backup schedule.
const (
	EngineVelero = "velero"
	EngineCNPG   = "cnpg"
)

// The labels the backup tool and the database operator set on each run
// of a schedule: the schedule's name.
const (
	VeleroScheduleLabel = "velero.io/schedule-name"
	CNPGScheduleLabel   = "cnpg.io/scheduled-backup"
)

// backupSubjectKinds are the registry kinds of the subjects of rule B.
var backupSubjectKinds = []string{"statefulset", "deployment", k8scache.KindCNPGCluster}

// BackupSubjectKind returns the registry kind of an object rule B judges:
// "statefulset", "deployment" for a Deployment that mounts a claim, or
// k8scache.KindCNPGCluster; "" for any other object.
func BackupSubjectKind(o *unstructured.Unstructured) string {
	if o == nil {
		return ""
	}
	switch o.GetKind() {
	case "StatefulSet":
		return "statefulset"
	case "Deployment":
		if mountsClaim(o) {
			return "deployment"
		}
	case "Cluster":
		if strings.HasPrefix(o.GetAPIVersion(), "postgresql.cnpg.io/") {
			return k8scache.KindCNPGCluster
		}
	}
	return ""
}

// mountsClaim reports whether a Deployment's Pod template has a volume of
// a PersistentVolumeClaim.
func mountsClaim(o *unstructured.Unstructured) bool {
	vols, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "volumes")
	for _, v := range vols {
		m, _ := v.(map[string]any)
		claim, _ := m["persistentVolumeClaim"].(map[string]any)
		if name, _ := claim["claimName"].(string); name != "" {
			return true
		}
	}
	return false
}

// BackupSchedule is a schedule of the backup tool or of the database
// operator.
type BackupSchedule struct {
	Engine     string // EngineVelero or EngineCNPG
	Namespace  string
	Name       string
	Expression string // the cron expression of spec.schedule
	Paused     bool   // Velero spec.paused, CloudNativePG spec.suspend
	Ref        ObjectRef

	included, excluded []string          // Velero: the namespaces of spec.template; none included means all
	selectors          []labels.Selector // Velero: labelSelector or orLabelSelectors; none means every object
	cluster            string            // CloudNativePG: spec.cluster.name
}

// Who names the schedule in a message.
func (s BackupSchedule) Who() string {
	return s.Engine + " schedule " + s.Namespace + "/" + s.Name
}

// scheduleOf reads a schedule object of the registry kind.
func scheduleOf(kind string, o *unstructured.Unstructured) BackupSchedule {
	s := BackupSchedule{Namespace: o.GetNamespace(), Name: o.GetName(),
		Ref: ObjectRef{APIVersion: o.GetAPIVersion(), Kind: o.GetKind(), Namespace: o.GetNamespace(), Name: o.GetName()}}
	s.Expression, _, _ = unstructured.NestedString(o.Object, "spec", "schedule")
	if kind == k8scache.KindCNPGScheduledBackup {
		s.Engine = EngineCNPG
		s.Paused, _, _ = unstructured.NestedBool(o.Object, "spec", "suspend")
		s.cluster, _, _ = unstructured.NestedString(o.Object, "spec", "cluster", "name")
		return s
	}
	s.Engine = EngineVelero
	s.Paused, _, _ = unstructured.NestedBool(o.Object, "spec", "paused")
	s.included, _, _ = unstructured.NestedStringSlice(o.Object, "spec", "template", "includedNamespaces")
	s.excluded, _, _ = unstructured.NestedStringSlice(o.Object, "spec", "template", "excludedNamespaces")
	if m, ok, _ := unstructured.NestedMap(o.Object, "spec", "template", "labelSelector"); ok {
		s.selectors = append(s.selectors, selectorOf(m))
	}
	ors, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "orLabelSelectors")
	for _, x := range ors {
		m, _ := x.(map[string]any)
		s.selectors = append(s.selectors, selectorOf(m))
	}
	return s
}

// selectorOf reads a label selector; one that does not parse selects nothing.
func selectorOf(m map[string]any) labels.Selector {
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &ls); err != nil {
		return labels.Nothing()
	}
	sel, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return labels.Nothing()
	}
	return sel
}

// Covers reports whether the schedule covers the subject of the registry
// kind: a Velero schedule whose namespaces include the subject's and
// whose selectors (if any) match its labels, or a CloudNativePG scheduled
// backup that names the database cluster.
func (s BackupSchedule) Covers(kind string, o *unstructured.Unstructured) bool {
	if s.Engine == EngineCNPG {
		return kind == k8scache.KindCNPGCluster && o.GetNamespace() == s.Namespace && o.GetName() == s.cluster
	}
	ns := o.GetNamespace()
	if matchAny(s.excluded, ns) || len(s.included) > 0 && !matchAny(s.included, ns) {
		return false
	}
	if len(s.selectors) == 0 {
		return true
	}
	for _, sel := range s.selectors {
		if sel.Matches(labels.Set(o.GetLabels())) {
			return true
		}
	}
	return false
}

// matchAny reports whether a namespace pattern of the list (a name, "*"
// or a glob) matches the namespace.
func matchAny(patterns []string, ns string) bool {
	for _, p := range patterns {
		if ok, err := path.Match(p, ns); err == nil && ok {
			return true
		}
	}
	return false
}

// BackupSchedules returns every schedule the snapshot holds, sorted by
// engine, namespace and name, and the registry kinds it could not list
// (a kind whose definition has not arrived).
func BackupSchedules(snap Snapshot) (out []BackupSchedule, unread []string) {
	for _, kind := range []string{k8scache.KindVeleroSchedule, k8scache.KindCNPGScheduledBackup} {
		objs, err := snap.List(kind, labels.Everything())
		if err != nil {
			unread = append(unread, kind)
			continue
		}
		for _, o := range objs {
			out = append(out, scheduleOf(kind, o))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Engine+"\x00"+a.Namespace+"\x00"+a.Name < b.Engine+"\x00"+b.Namespace+"\x00"+b.Name
	})
	return out, unread
}

// BackupRun is one run of a schedule.
type BackupRun struct {
	Ref       ObjectRef
	Phase     string
	Succeeded bool      // Velero Completed, CloudNativePG completed
	Failed    bool      // Velero Failed, PartiallyFailed or FailedValidation; CloudNativePG failed or walArchivingFailing
	Started   time.Time // when it started, else when it was created
	Finished  time.Time // when it finished; zero while it runs
}

// Runs returns the runs of the schedule the snapshot holds: the objects
// of the schedule's namespace that carry the label naming it. A failed
// read of the run kind is an error, never an empty list.
func (s BackupSchedule) Runs(snap Snapshot) ([]BackupRun, error) {
	kind, label := k8scache.KindVeleroBackup, VeleroScheduleLabel
	if s.Engine == EngineCNPG {
		kind, label = k8scache.KindCNPGBackup, CNPGScheduleLabel
	}
	objs, err := snap.List(kind, labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("the cache does not hold the kind %s: %w", kind, err)
	}
	var out []BackupRun
	for _, o := range objs {
		if o.GetNamespace() == s.Namespace && o.GetLabels()[label] == s.Name {
			out = append(out, runOf(s.Engine, o))
		}
	}
	return out, nil
}

// Judge reads the runs of the schedule and judges them at now; when they
// cannot be read the result is ResultError (not judged), never fail.
func (s BackupSchedule) Judge(snap Snapshot, now time.Time) BackupState {
	runs, err := s.Runs(snap)
	if err != nil {
		return BackupState{Result: ResultError, Message: fmt.Sprintf("the runs of %s could not be read: %v", s.Who(), err)}
	}
	return s.State(runs, now)
}

// runOf reads a run of the engine.
func runOf(engine string, o *unstructured.Unstructured) BackupRun {
	r := BackupRun{Ref: ObjectRef{APIVersion: o.GetAPIVersion(), Kind: o.GetKind(), Namespace: o.GetNamespace(), Name: o.GetName()}}
	r.Phase, _, _ = unstructured.NestedString(o.Object, "status", "phase")
	started, finished := "startTimestamp", "completionTimestamp"
	switch engine {
	case EngineCNPG:
		started, finished = "startedAt", "stoppedAt"
		r.Succeeded = r.Phase == "completed"
		r.Failed = r.Phase == "failed" || r.Phase == "walArchivingFailing"
	default:
		r.Succeeded = r.Phase == "Completed"
		r.Failed = r.Phase == "Failed" || r.Phase == "PartiallyFailed" || r.Phase == "FailedValidation"
	}
	r.Started = timeAt(o, "status", started)
	if r.Started.IsZero() {
		r.Started = o.GetCreationTimestamp().Time
	}
	r.Finished = timeAt(o, "status", finished)
	return r
}

// timeAt reads an RFC 3339 time; zero when absent or not a time.
func timeAt(o *unstructured.Unstructured, fields ...string) time.Time {
	s, _, _ := unstructured.NestedString(o.Object, fields...)
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// BackupState is the verdict of backup-recent for one schedule at an instant.
type BackupState struct {
	Result      Result // ResultPass, ResultFail, or ResultError when the runs cannot be read
	Message     string
	Interval    time.Duration // the gap of BackupDeadline (after the last success, else after now); zero when the expression does not parse
	LastSuccess *BackupRun    // the successful run that finished last
	Newest      *BackupRun    // the finished run that started last
	Deadline    time.Time     // BackupDeadline of LastSuccess.Finished; zero without a success
}

// State judges the runs of the schedule at now.
func (s BackupSchedule) State(runs []BackupRun, now time.Time) BackupState {
	var st BackupState
	for i := range runs {
		r := &runs[i]
		if !r.Succeeded && !r.Failed {
			continue
		}
		if st.Newest == nil || r.Started.After(st.Newest.Started) {
			st.Newest = r
		}
		if r.Succeeded && (st.LastSuccess == nil || r.Finished.After(st.LastSuccess.Finished)) {
			st.LastSuccess = r
		}
	}
	from := now
	if st.LastSuccess != nil {
		from = st.LastSuccess.Finished
	}
	deadline, gap, err := BackupDeadline(s.Expression, s.Engine == EngineCNPG, from)
	if err == nil {
		st.Interval = gap
		if st.LastSuccess != nil {
			st.Deadline = deadline
		}
	}
	st.Result = ResultFail
	switch {
	case err != nil:
		st.Message = fmt.Sprintf("%s: the expression %q: %v", s.Who(), s.Expression, err)
	case st.Newest != nil && st.Newest.Failed:
		st.Message = fmt.Sprintf("the newest run %s of %s ended %s", st.Newest.Ref.Name, s.Who(), st.Newest.Phase)
	case st.LastSuccess == nil:
		st.Message = s.Who() + " has no successful run"
	case !st.Deadline.After(now):
		st.Message = fmt.Sprintf("the last successful run %s of %s finished at %s; no run succeeded by %s (the next fire time plus %v of the gap of %s before it)",
			st.LastSuccess.Ref.Name, s.Who(), st.LastSuccess.Finished.UTC().Format(time.RFC3339), st.Deadline.UTC().Format(time.RFC3339), BackupRecency-1, gap)
	default:
		st.Result = ResultPass
		st.Message = fmt.Sprintf("the last successful run %s of %s finished at %s; recent until %s (the next fire time plus %v of the gap of %s before it)",
			st.LastSuccess.Ref.Name, s.Who(), st.LastSuccess.Finished.UTC().Format(time.RFC3339), st.Deadline.UTC().Format(time.RFC3339), BackupRecency-1, gap)
	}
	return st
}

// BackupEvaluator implements rule B.
type BackupEvaluator struct {
	now func() time.Time
}

// NewBackupEvaluator returns the evaluator of rule B; it reads the time
// from cfg.Now.
func NewBackupEvaluator(cfg Config) *BackupEvaluator {
	cfg.defaults()
	return &BackupEvaluator{now: cfg.Now}
}

// Name is the evaluator's name in logs; its rows carry the check ids.
func (*BackupEvaluator) Name() string { return "backup" }

// Kinds are the subject kinds and the schedule and run kinds of both engines.
func (*BackupEvaluator) Kinds() []string {
	return append(append([]string{}, backupSubjectKinds...),
		k8scache.KindVeleroSchedule, k8scache.KindVeleroBackup, k8scache.KindCNPGScheduledBackup, k8scache.KindCNPGBackup)
}

// Affected: an event of a subject kind affects the object itself; an
// event of a run affects the subjects its schedule covers. An event of a
// schedule (also a deleted one) affects every subject the schedule covers
// now or may have covered before: the event carries only its new
// version, so a subject that a changed schedule stopped covering cannot
// be read from it (mayCover).
func (*BackupEvaluator) Affected(snap Snapshot, ev Event) []SubjectKey {
	o := ev.Object
	if o == nil {
		return nil
	}
	switch ev.Kind {
	case "statefulset", "deployment", k8scache.KindCNPGCluster:
		return []SubjectKey{keyOf(ev.Kind, o)}
	case k8scache.KindVeleroSchedule, k8scache.KindCNPGScheduledBackup:
		return mayCover(snap, scheduleOf(ev.Kind, o))
	case k8scache.KindVeleroBackup, k8scache.KindCNPGBackup:
		engine, label := EngineVelero, VeleroScheduleLabel
		if ev.Kind == k8scache.KindCNPGBackup {
			engine, label = EngineCNPG, CNPGScheduleLabel
		}
		name := o.GetLabels()[label]
		schedules, _ := BackupSchedules(snap)
		for _, s := range schedules {
			if s.Engine == engine && s.Namespace == o.GetNamespace() && s.Name == name && name != "" {
				return coveredBy(snap, s)
			}
		}
	}
	return nil
}

// coveredBy returns the subjects of rule B in the snapshot that the
// schedule covers.
func coveredBy(snap Snapshot, s BackupSchedule) []SubjectKey {
	return subjectsWhere(snap, s.Covers)
}

// mayCover returns the subjects of rule B in the snapshot that any version
// of the schedule can cover: every subject for a schedule of the backup
// tool (its namespaces and selectors may have changed), every database
// cluster of the schedule's namespace for one of the database operator
// (the cluster it names may have changed).
func mayCover(snap Snapshot, s BackupSchedule) []SubjectKey {
	return subjectsWhere(snap, func(kind string, o *unstructured.Unstructured) bool {
		return s.Engine != EngineCNPG || kind == k8scache.KindCNPGCluster && o.GetNamespace() == s.Namespace
	})
}

// subjectsWhere returns the subjects of rule B in the snapshot that keep accepts.
func subjectsWhere(snap Snapshot, keep func(kind string, o *unstructured.Unstructured) bool) []SubjectKey {
	var out []SubjectKey
	for _, kind := range backupSubjectKinds {
		objs, err := snap.List(kind, labels.Everything())
		if err != nil {
			continue
		}
		for _, o := range objs {
			if BackupSubjectKind(o) == kind && keep(kind, o) {
				out = append(out, keyOf(kind, o))
			}
		}
	}
	return out
}

// Evaluate returns the two rows of rule B for a subject, two skip rows
// for a Deployment that mounts no claim, and nothing for another object.
func (b *BackupEvaluator) Evaluate(_ context.Context, snap Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	if target == nil {
		return nil
	}
	kind := BackupSubjectKind(target)
	if kind == "" {
		if target.GetKind() != "Deployment" {
			return nil
		}
		msg := "the Deployment mounts no persistent volume claim"
		return []SyntheticReport{b.row(CheckBackupDeclared, ResultSkip, target, msg), b.row(CheckBackupRecent, ResultSkip, target, msg)}
	}
	schedules, _ := BackupSchedules(snap)
	var covering []BackupSchedule
	var names []string
	for _, s := range schedules {
		if s.Covers(kind, target) {
			covering = append(covering, s)
			names = append(names, s.Who())
		}
	}
	if len(covering) == 0 {
		msg := "no backup schedule includes the namespace " + target.GetNamespace()
		if kind == k8scache.KindCNPGCluster {
			msg += " and no scheduled backup names the database cluster"
		}
		return []SyntheticReport{b.row(CheckBackupDeclared, ResultFail, target, msg),
			b.row(CheckBackupRecent, ResultSkip, target, "no backup schedule covers the "+target.GetKind())}
	}
	declared := b.row(CheckBackupDeclared, ResultPass, target, "covered by "+strings.Join(names, ", "))
	declared.Properties = map[string]string{"schedules": strings.Join(names, ",")}

	// One passing schedule is enough; a schedule whose runs cannot be read
	// leaves the verdict not judged unless another passes.
	now := b.now()
	var best, failed, unread *BackupState
	var bestOf, failedOf, unreadOf BackupSchedule
	for _, s := range covering {
		st := s.Judge(snap, now)
		switch {
		case st.Result == ResultPass && (best == nil || st.Deadline.After(best.Deadline)):
			best, bestOf = &st, s
		case st.Result == ResultError && unread == nil:
			unread, unreadOf = &st, s
		case st.Result == ResultFail && failed == nil:
			failed, failedOf = &st, s
		}
	}
	recent := b.row(CheckBackupRecent, ResultFail, target, "")
	st, of := failed, failedOf
	switch {
	case best != nil:
		st, of = best, bestOf
		recent.Result = ResultPass
		recent.NextChange = metav1.NewTime(best.Deadline)
	case unread != nil:
		st, of = unread, unreadOf
		recent.Result = ResultError
	}
	recent.Message = st.Message
	recent.Properties = map[string]string{"schedule": of.Who(), "interval": st.Interval.String()}
	switch {
	case st.LastSuccess != nil && (best != nil || st.Newest == nil || !st.Newest.Failed):
		ref := st.LastSuccess.Ref
		recent.Evidence = &ref
		recent.Properties["lastSuccess"] = st.LastSuccess.Finished.UTC().Format(time.RFC3339)
		if !st.Deadline.IsZero() {
			recent.Properties["deadline"] = st.Deadline.UTC().Format(time.RFC3339)
		}
	case st.Newest != nil:
		ref := st.Newest.Ref
		recent.Evidence = &ref
	default:
		ref := of.Ref
		recent.Evidence = &ref
	}
	return []SyntheticReport{declared, recent}
}

func (b *BackupEvaluator) row(check string, result Result, target *unstructured.Unstructured, msg string) SyntheticReport {
	return SyntheticReport{Policy: check, Rule: check, Result: result, Resource: resourceFor(target),
		Namespace: target.GetNamespace(), Message: msg, Time: reportTime(b.now)}
}

// ── cron ───────────────────────────────────────────────────────────

// BackupDeadline is the one deadline of backup-recent (rule B): a schedule
// whose last successful run finished at last stays recent until
//
//	next + (BackupRecency-1) × (next − prev)
//
// where next is the first fire time of the expression after last and prev
// the fire time before next; it also returns the gap next − prev. With
// @every <d>, next is last + d and the gap d. The engine (Evaluate), route
// R14 and, through R14, gate check CMP-G17 all take the deadline from
// here. A Velero schedule has five fields (minute, hour, day of month,
// month, day of week); a CloudNativePG one, withSeconds, has six (seconds
// first), or five with the day of week left out. Both accept the
// descriptors @yearly, @annually, @monthly, @weekly, @daily, @midnight,
// @hourly and @every <duration>, and a leading CRON_TZ=<zone> or
// TZ=<zone>; the time zone is UTC otherwise. Ranges, steps, lists and the
// names of months and days are read as the cron library both engines use
// reads them.
func BackupDeadline(expr string, withSeconds bool, last time.Time) (time.Time, time.Duration, error) {
	c, err := parseCron(expr, withSeconds)
	if err != nil {
		return time.Time{}, 0, err
	}
	next, gap := last.Add(c.every), c.every
	if c.every == 0 {
		next = c.next(last)
		if next.IsZero() {
			return time.Time{}, 0, errors.New("it never fires within five years")
		}
		prev := c.prev(next)
		if prev.IsZero() {
			return time.Time{}, 0, errors.New("it does not fire twice within five years")
		}
		gap = next.Sub(prev)
	}
	return next.Add(time.Duration((BackupRecency - 1) * float64(gap))), gap, nil
}

type cronSpec struct {
	every                                 time.Duration
	second, minute, hour, dom, month, dow uint64
	loc                                   *time.Location
}

// starBit marks a day field written * or ?: the other day field alone decides.
const starBit = 1 << 63

var cronDescriptors = map[string]string{
	"@yearly": "0 0 0 1 1 *", "@annually": "0 0 0 1 1 *", "@monthly": "0 0 0 1 * *",
	"@weekly": "0 0 0 * * 0", "@daily": "0 0 0 * * *", "@midnight": "0 0 0 * * *", "@hourly": "0 0 * * * *",
}

var (
	monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
	dayNames   = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}
)

func parseCron(expr string, withSeconds bool) (*cronSpec, error) {
	s := strings.TrimSpace(expr)
	c := &cronSpec{loc: time.UTC}
	if strings.HasPrefix(s, "CRON_TZ=") || strings.HasPrefix(s, "TZ=") {
		zone, rest, _ := strings.Cut(s[strings.Index(s, "=")+1:], " ")
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return nil, fmt.Errorf("the time zone %q: %w", zone, err)
		}
		c.loc, s = loc, strings.TrimSpace(rest)
	}
	if d, ok := strings.CutPrefix(s, "@every "); ok {
		every, err := time.ParseDuration(strings.TrimSpace(d))
		if err != nil || every < time.Second {
			return nil, fmt.Errorf("@every needs a duration of a second or more, not %q", d)
		}
		c.every = every
		return c, nil
	}
	if d, ok := cronDescriptors[s]; ok {
		s, withSeconds = d, true
	}
	f := strings.Fields(s)
	want := 5
	if withSeconds {
		want = 6
		if len(f) == 5 {
			f = append(f, "*") // the database operator's cron library makes the day of week optional
		}
	}
	if len(f) != want {
		return nil, fmt.Errorf("%d fields, want %d", len(f), want)
	}
	if !withSeconds {
		f = append([]string{"0"}, f...)
	}
	var err error
	for i, x := range []struct {
		bits   *uint64
		lo, hi int
		names  map[string]int
	}{{&c.second, 0, 59, nil}, {&c.minute, 0, 59, nil}, {&c.hour, 0, 23, nil}, {&c.dom, 1, 31, nil}, {&c.month, 1, 12, monthNames}, {&c.dow, 0, 6, dayNames}} {
		if *x.bits, err = cronField(f[i], x.lo, x.hi, x.names); err != nil {
			return nil, fmt.Errorf("the field %q: %w", f[i], err)
		}
	}
	return c, nil
}

// cronField reads one field: a list of *, ?, a value or a range, each with
// an optional step; "a/s" runs from a to the field's maximum.
func cronField(field string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		rng, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("the step %q", stepText)
			}
			step = n
		}
		var a, b int
		var extra uint64
		switch rng {
		case "*", "?":
			a, b = lo, hi
			if step == 1 {
				extra = starBit
			}
		default:
			first, last, isRange := strings.Cut(rng, "-")
			var err error
			if a, err = cronValue(first, names); err != nil {
				return 0, err
			}
			b = a
			switch {
			case isRange:
				if b, err = cronValue(last, names); err != nil {
					return 0, err
				}
			case hasStep:
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= uint64(1) << v
		}
		bits |= extra
	}
	return bits, nil
}

func cronValue(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("the value %q", s)
	}
	return v, nil
}

// dayMatches applies the rule of the cron library: when either day field
// is * or ?, both must match; otherwise either may.
func (c *cronSpec) dayMatches(t time.Time) bool {
	domMatch := c.dom&(uint64(1)<<t.Day()) > 0
	dowMatch := c.dow&(uint64(1)<<t.Weekday()) > 0
	if c.dom&starBit > 0 || c.dow&starBit > 0 {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

// next returns the first fire time after t, zero when there is none
// within five years.
func (c *cronSpec) next(t time.Time) time.Time {
	t = t.In(c.loc).Truncate(time.Second).Add(time.Second)
	limit := t.Year() + 5
	for t.Year() <= limit {
		switch {
		case c.month&(uint64(1)<<t.Month()) == 0:
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, c.loc)
		case !c.dayMatches(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, c.loc)
		case c.hour&(uint64(1)<<t.Hour()) == 0:
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, c.loc)
		case c.minute&(uint64(1)<<t.Minute()) == 0:
			t = t.Truncate(time.Minute).Add(time.Minute)
		case c.second&(uint64(1)<<t.Second()) == 0:
			t = t.Add(time.Second)
		default:
			return t
		}
	}
	return time.Time{}
}

// prev returns the last fire time before t, zero when there is none
// within five years. Each step moves strictly back, also across a change
// of the clock.
func (c *cronSpec) prev(t time.Time) time.Time {
	t = t.In(c.loc).Add(-time.Nanosecond).Truncate(time.Second)
	limit := t.Year() - 5
	for t.Year() >= limit {
		var to time.Time
		switch {
		case c.month&(uint64(1)<<t.Month()) == 0:
			to = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, c.loc)
		case !c.dayMatches(t):
			to = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, c.loc)
		case c.hour&(uint64(1)<<t.Hour()) == 0:
			to = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, c.loc)
		case c.minute&(uint64(1)<<t.Minute()) == 0:
			to = t.Truncate(time.Minute)
		case c.second&(uint64(1)<<t.Second()) == 0:
			to = t
		default:
			return t
		}
		if to = to.Add(-time.Second); !to.Before(t) {
			to = t.Add(-time.Second)
		}
		t = to
	}
	return time.Time{}
}
