package evaluators

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// backupNow is a Wednesday.
var backupNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// at is an instant of November or December 2026, UTC.
func at(month time.Month, day, hour, minute int) time.Time {
	return time.Date(2026, month, day, hour, minute, 0, 0, time.UTC)
}

// TestBackupDeadline: the deadline is the first fire time after the last
// success plus half the gap between that fire time and the one before it,
// for schedules that fire evenly and unevenly; one second before it the
// schedule is recent, at it no longer.
func TestBackupDeadline(t *testing.T) {
	nov, dec := time.November, time.December
	for _, c := range []struct {
		name, expr  string
		withSeconds bool
		last, want  time.Time
		gap         time.Duration
	}{
		{"daily", "0 2 * * *", false, at(nov, 25, 2, 10), at(nov, 26, 14, 0), 24 * time.Hour},
		{"weekdays, a Friday run: Monday's run closes the weekend", "0 2 * * 1-5", false, at(nov, 27, 2, 10), at(dec, 1, 14, 0), 72 * time.Hour},
		{"weekdays, a Thursday run: Friday's run is due", "0 2 * * mon-fri", false, at(nov, 26, 2, 10), at(nov, 27, 14, 0), 24 * time.Hour},
		{"hourly", "0 * * * *", false, at(nov, 25, 10, 5), at(nov, 25, 11, 30), time.Hour},
		{"monthly", "0 2 1 * *", false, at(nov, 1, 2, 20), at(dec, 16, 2, 0), 30 * 24 * time.Hour},
		{"monthly, February", "0 2 1 * *", false, time.Date(2027, 2, 1, 2, 20, 0, 0, time.UTC), time.Date(2027, 3, 15, 2, 0, 0, 0, time.UTC), 28 * 24 * time.Hour},
		{"twice a day", "0 2,14 * * *", false, at(nov, 25, 14, 10), at(nov, 26, 8, 0), 12 * time.Hour},
		{"twice a day, the long gap", "0 2,8 * * *", false, at(nov, 25, 8, 10), at(nov, 26, 11, 0), 18 * time.Hour},
		{"twice a day, the short gap", "0 2,8 * * *", false, at(nov, 25, 2, 10), at(nov, 25, 11, 0), 6 * time.Hour},
		{"every 15 minutes", "*/15 * * * *", false, at(nov, 25, 12, 3), at(nov, 25, 12, 22).Add(30 * time.Second), 15 * time.Minute},
		{"day 1 or Sunday", "0 3 1 * 0", false, at(nov, 29, 3, 10), at(dec, 2, 3, 0), 48 * time.Hour},
		{"a time zone prefix", "CRON_TZ=UTC 30 1 * * *", false, at(nov, 25, 1, 40), at(nov, 26, 13, 30), 24 * time.Hour},
		{"a descriptor", "@daily", false, at(nov, 25, 0, 30), at(nov, 26, 12, 0), 24 * time.Hour},
		{"a constant delay", "@every 6h", false, at(nov, 25, 12, 0), at(nov, 25, 21, 0), 6 * time.Hour},
		{"seconds first, a run at the fire time", "0 0 0 * * *", true, at(nov, 25, 0, 0), at(nov, 26, 12, 0), 24 * time.Hour},
		{"five fields with seconds: hourly", "0 0 * * *", true, at(nov, 25, 10, 5), at(nov, 25, 11, 30), time.Hour},
		{"a month list", "0 0 0 1 jan,jul *", true, time.Date(2027, 1, 1, 0, 10, 0, 0, time.UTC), time.Date(2027, 9, 29, 12, 0, 0, 0, time.UTC), 181 * 24 * time.Hour},
	} {
		got, gap, err := BackupDeadline(c.expr, c.withSeconds, c.last)
		if err != nil || !got.Equal(c.want) || gap != c.gap {
			t.Errorf("%s: BackupDeadline(%q, %v, %s) = %s, %v, %v; want %s, %v", c.name, c.expr, c.withSeconds, c.last, got, gap, err, c.want, c.gap)
			continue
		}
		s := BackupSchedule{Engine: EngineVelero, Namespace: "velero", Name: "s", Expression: c.expr}
		if c.withSeconds {
			s.Engine = EngineCNPG
		}
		runs := []BackupRun{{Ref: ObjectRef{Name: "s-1"}, Succeeded: true, Started: c.last.Add(-time.Minute), Finished: c.last}}
		before, edge := s.State(runs, c.want.Add(-time.Second)), s.State(runs, c.want)
		if before.Result != ResultPass || !before.Deadline.Equal(c.want) || edge.Result != ResultFail {
			t.Errorf("%s: one second before the deadline %q (%s), at it %q (%s); want pass, then fail", c.name, before.Result, before.Message, edge.Result, edge.Message)
		}
	}
	for _, c := range []struct {
		expr        string
		withSeconds bool
	}{
		{"61 * * * *", false}, {"* * * *", false}, {"0 0 0 * * *", false}, {"0 0 30 2 *", false}, {"@every 0s", false},
		{"0 2 * * 7", false}, {"0 */0 * * *", false}, {"5-1 * * * *", false}, {"TZ=Nowhere/Else 0 2 * * *", false}, {"* * * *", true}, {"", true},
	} {
		if got, _, err := BackupDeadline(c.expr, c.withSeconds, backupNow); err == nil {
			t.Errorf("BackupDeadline(%q, %v) = %v, want an error", c.expr, c.withSeconds, got)
		}
	}
}

func obj(apiVersion, kind, ns, name string, labels map[string]any, spec, status map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"namespace": ns, "name": name}
	if labels != nil {
		meta["labels"] = labels
	}
	o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	if spec != nil {
		o["spec"] = spec
	}
	if status != nil {
		o["status"] = status
	}
	return &unstructured.Unstructured{Object: o}
}

func statefulSet(ns, name string, labels map[string]any) *unstructured.Unstructured {
	return obj("apps/v1", "StatefulSet", ns, name, labels, map[string]any{}, nil)
}

func deployment(ns, name string, claim bool) *unstructured.Unstructured {
	vols := []any{map[string]any{"name": "tmp", "emptyDir": map[string]any{}}}
	if claim {
		vols = append(vols, map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": name + "-data"}})
	}
	return obj("apps/v1", "Deployment", ns, name, nil, map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": vols}}}, nil)
}

func veleroSchedule(name, expr string, template map[string]any) *unstructured.Unstructured {
	return obj("velero.io/v1", "Schedule", "velero", name, nil, map[string]any{"schedule": expr, "template": template}, nil)
}

func veleroBackup(name, schedule, phase string, finished time.Time) *unstructured.Unstructured {
	status := map[string]any{"phase": phase, "startTimestamp": finished.Add(-10 * time.Minute).Format(time.RFC3339)}
	if phase != "InProgress" {
		status["completionTimestamp"] = finished.Format(time.RFC3339)
	}
	return obj("velero.io/v1", "Backup", "velero", name, map[string]any{VeleroScheduleLabel: schedule}, map[string]any{}, status)
}

func rowsBy(rows []SyntheticReport) map[string]SyntheticReport {
	out := map[string]SyntheticReport{}
	for _, r := range rows {
		out[r.Policy] = r
	}
	return out
}

func TestBackupSubjectKind(t *testing.T) {
	pg := obj("postgresql.cnpg.io/v1", "Cluster", "data", "pg", nil, map[string]any{}, nil)
	other := obj("example.io/v1", "Cluster", "data", "x", nil, map[string]any{}, nil)
	for name, c := range map[string]struct {
		o    *unstructured.Unstructured
		want string
	}{
		"a StatefulSet":              {statefulSet("acme", "db", nil), "statefulset"},
		"a Deployment with a claim":  {deployment("acme", "files", true), "deployment"},
		"a Deployment with no claim": {deployment("acme", "web", false), ""},
		"a database cluster":         {pg, "cnpgcluster"},
		"a Cluster of another group": {other, ""},
		"a DaemonSet":                {obj("apps/v1", "DaemonSet", "acme", "d", nil, map[string]any{}, nil), ""},
		"nothing":                    {nil, ""},
	} {
		if got := BackupSubjectKind(c.o); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestRuleB(t *testing.T) {
	db := statefulSet("acme", "db", map[string]any{"app": "db"})
	files := deployment("acme", "files", true)
	web := deployment("acme", "web", false)
	daily := veleroSchedule("daily", "0 2 * * *", map[string]any{"includedNamespaces": []any{"acme"}})
	ago := func(h int) time.Time { return backupNow.Add(-time.Duration(h) * time.Hour) }
	cfg := Config{Logger: quietLogger(), Now: func() time.Time { return backupNow }}
	b := NewBackupEvaluator(cfg)
	for name, c := range map[string]struct {
		schedules, runs   []*unstructured.Unstructured
		target            *unstructured.Unstructured
		declared, recent  Result
		evidence, message string
		nextChange        time.Time
	}{
		"a run at 02:00 today: pass until the next fire time plus 12 hours": {
			[]*unstructured.Unstructured{daily}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(10))},
			db, ResultPass, ResultPass, "daily-1", "recent until 2026-11-26T14:00:00Z", ago(10).Add(36 * time.Hour)},
		"the last success 40 hours ago: the run of Tuesday was due and its deadline passed": {
			[]*unstructured.Unstructured{daily}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(40))},
			db, ResultPass, ResultFail, "daily-1", "no run succeeded by 2026-11-24T14:00:00Z", time.Time{}},
		"the newest finished run failed, an older one is recent": {
			[]*unstructured.Unstructured{daily}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(20)), veleroBackup("daily-2", "daily", "PartiallyFailed", ago(2))},
			files, ResultPass, ResultFail, "daily-2", "ended PartiallyFailed", time.Time{}},
		"a run in progress is not the newest finished run": {
			[]*unstructured.Unstructured{daily}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(20)), veleroBackup("daily-2", "daily", "InProgress", ago(1))},
			files, ResultPass, ResultPass, "daily-1", "recent until", backupNow.Add(2 * time.Hour)},
		"a run of another schedule does not count": {
			[]*unstructured.Unstructured{daily}, []*unstructured.Unstructured{veleroBackup("weekly-1", "weekly", "Completed", ago(1))},
			db, ResultPass, ResultFail, "daily", "has no successful run", time.Time{}},
		"no schedule: declared fails, recent does not apply": {
			nil, nil, db, ResultFail, ResultSkip, "", "no backup schedule includes the namespace acme", time.Time{}},
		"a schedule of all namespaces covers": {
			[]*unstructured.Unstructured{veleroSchedule("daily", "0 2 * * *", map[string]any{"includedNamespaces": []any{"*"}})}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(1))},
			db, ResultPass, ResultPass, "daily-1", "recent until", backupNow.Add(26 * time.Hour)},
		"an excluded namespace is not covered": {
			[]*unstructured.Unstructured{veleroSchedule("daily", "0 2 * * *", map[string]any{"excludedNamespaces": []any{"acme"}})}, nil,
			db, ResultFail, ResultSkip, "", "no backup schedule", time.Time{}},
		"a label selector the subject does not match": {
			[]*unstructured.Unstructured{veleroSchedule("daily", "0 2 * * *", map[string]any{"labelSelector": map[string]any{"matchLabels": map[string]any{"app": "other"}}})}, nil,
			db, ResultFail, ResultSkip, "", "no backup schedule", time.Time{}},
		"a label selector the subject matches": {
			[]*unstructured.Unstructured{veleroSchedule("daily", "0 2 * * *", map[string]any{"labelSelector": map[string]any{"matchLabels": map[string]any{"app": "db"}}})}, nil,
			db, ResultPass, ResultFail, "daily", "has no successful run", time.Time{}},
		"an expression that does not parse": {
			[]*unstructured.Unstructured{veleroSchedule("daily", "every night", map[string]any{})}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(1))},
			db, ResultPass, ResultFail, "daily-1", "the expression", time.Time{}},
		"of two covering schedules the one that passes decides": {
			[]*unstructured.Unstructured{daily, veleroSchedule("hourly", "0 * * * *", map[string]any{})}, []*unstructured.Unstructured{veleroBackup("daily-1", "daily", "Completed", ago(3))},
			db, ResultPass, ResultPass, "daily-1", "recent until", backupNow.Add(26 * time.Hour)},
	} {
		snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
			"statefulset": {db}, "deployment": {files, web}, "veleroschedule": c.schedules, "velerobackup": c.runs,
			"cnpgscheduledbackup": nil, "cnpgbackup": nil, "cnpgcluster": nil}}
		rows := b.Evaluate(context.Background(), snap, c.target)
		got := rowsBy(rows)
		d, r := got[CheckBackupDeclared], got[CheckBackupRecent]
		if len(rows) != 2 || d.Result != c.declared || r.Result != c.recent {
			t.Errorf("%s: %d rows, declared %q, recent %q; want 2 rows, %q and %q (%s / %s)", name, len(rows), d.Result, r.Result, c.declared, c.recent, d.Message, r.Message)
			continue
		}
		if msg := d.Message + " | " + r.Message; !strings.Contains(msg, c.message) {
			t.Errorf("%s: messages %q, want %q in them", name, msg, c.message)
		}
		switch {
		case c.evidence == "" && r.Evidence != nil:
			t.Errorf("%s: evidence %+v, want none", name, r.Evidence)
		case c.evidence != "" && (r.Evidence == nil || r.Evidence.Name != c.evidence):
			t.Errorf("%s: evidence %+v, want %s", name, r.Evidence, c.evidence)
		}
		if !r.NextChange.Time.Equal(c.nextChange) {
			t.Errorf("%s: NextChange %v, want %v", name, r.NextChange.Time, c.nextChange)
		}
		if d.Resource.Kind != c.target.GetKind() || d.Resource.Name != c.target.GetName() || r.Namespace != "acme" {
			t.Errorf("%s: the rows judge %s/%s in %q, want %s/%s in acme", name, d.Resource.Kind, d.Resource.Name, r.Namespace, c.target.GetKind(), c.target.GetName())
		}
	}
}

func TestRuleBDatabaseClusterAndOtherObjects(t *testing.T) {
	pg := obj("postgresql.cnpg.io/v1", "Cluster", "data", "pg", nil, map[string]any{}, nil)
	sched := obj("postgresql.cnpg.io/v1", "ScheduledBackup", "data", "pg-nightly", nil, map[string]any{"schedule": "0 0 0 * * *", "cluster": map[string]any{"name": "pg"}}, nil)
	run := obj("postgresql.cnpg.io/v1", "Backup", "data", "pg-nightly-1", map[string]any{CNPGScheduleLabel: "pg-nightly"}, map[string]any{"cluster": map[string]any{"name": "pg"}},
		map[string]any{"phase": "completed", "startedAt": backupNow.Add(-13 * time.Hour).Format(time.RFC3339), "stoppedAt": backupNow.Add(-12 * time.Hour).Format(time.RFC3339)})
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"statefulset": {}, "deployment": {}, "cnpgcluster": {pg}, "veleroschedule": {}, "velerobackup": {}, "cnpgscheduledbackup": {sched}, "cnpgbackup": {run}}}
	b := NewBackupEvaluator(Config{Logger: quietLogger(), Now: func() time.Time { return backupNow }})
	got := rowsBy(b.Evaluate(context.Background(), snap, pg))
	if d, r := got[CheckBackupDeclared], got[CheckBackupRecent]; d.Result != ResultPass || r.Result != ResultPass || r.Evidence == nil || r.Evidence.Name != "pg-nightly-1" ||
		!r.NextChange.Time.Equal(backupNow.Add(-12*time.Hour).Add(36*time.Hour)) {
		t.Fatalf("the database cluster: declared %+v, recent %+v; want pass and pass from run pg-nightly-1, next change 36 hours after it", d, r)
	}
	// The scheduled backup names another cluster: not covered.
	other := obj("postgresql.cnpg.io/v1", "Cluster", "data", "pg2", nil, map[string]any{}, nil)
	if got := rowsBy(b.Evaluate(context.Background(), snap, other)); got[CheckBackupDeclared].Result != ResultFail ||
		!strings.Contains(got[CheckBackupDeclared].Message, "no scheduled backup names the database cluster") {
		t.Fatalf("another database cluster: %+v, want fail naming the scheduled backup", got[CheckBackupDeclared])
	}
	// A Deployment that mounts no claim: two skip rows. A DaemonSet: none.
	if got := b.Evaluate(context.Background(), snap, deployment("acme", "web", false)); len(got) != 2 || got[0].Result != ResultSkip || got[1].Result != ResultSkip {
		t.Fatalf("a Deployment with no claim: %+v, want two skip rows", got)
	}
	if got := b.Evaluate(context.Background(), snap, obj("apps/v1", "DaemonSet", "acme", "d", nil, map[string]any{}, nil)); len(got) != 0 {
		t.Fatalf("a DaemonSet: %+v, want no row", got)
	}
}

func TestRuleBAffected(t *testing.T) {
	db := statefulSet("acme", "db", nil)
	files := deployment("acme", "files", true)
	web := deployment("acme", "web", false)
	elsewhere := statefulSet("shop", "cache", nil)
	pg := obj("postgresql.cnpg.io/v1", "Cluster", "acme", "pg", nil, map[string]any{}, nil)
	shopPG := obj("postgresql.cnpg.io/v1", "Cluster", "shop", "pg", nil, map[string]any{}, nil)
	shopPG2 := obj("postgresql.cnpg.io/v1", "Cluster", "shop", "pg2", nil, map[string]any{}, nil)
	// daily was changed from [acme, shop] to [acme], and shop/pg-nightly
	// from the cluster pg2 to pg: an event holds only the new version.
	daily := veleroSchedule("daily", "0 2 * * *", map[string]any{"includedNamespaces": []any{"acme"}})
	sched := obj("postgresql.cnpg.io/v1", "ScheduledBackup", "shop", "pg-nightly", nil, map[string]any{"schedule": "0 0 0 * * *", "cluster": map[string]any{"name": "pg"}}, nil)
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"statefulset": {db, elsewhere}, "deployment": {files, web}, "cnpgcluster": {pg, shopPG, shopPG2}, "veleroschedule": {daily}, "velerobackup": {}, "cnpgscheduledbackup": {sched}, "cnpgbackup": {}}}
	b := NewBackupEvaluator(Config{Logger: quietLogger()})
	key := func(kind, ns, name string) SubjectKey { return SubjectKey{Kind: kind, Namespace: ns, Name: name} }
	covered := []SubjectKey{key("statefulset", "acme", "db"), key("deployment", "acme", "files"), key("cnpgcluster", "acme", "pg")}
	every := []SubjectKey{key("statefulset", "acme", "db"), key("statefulset", "shop", "cache"), key("deployment", "acme", "files"),
		key("cnpgcluster", "acme", "pg"), key("cnpgcluster", "shop", "pg"), key("cnpgcluster", "shop", "pg2")}
	for name, c := range map[string]struct {
		ev   Event
		want []SubjectKey
	}{
		"a StatefulSet: itself": {Event{Kind: "statefulset", Object: elsewhere}, []SubjectKey{key("statefulset", "shop", "cache")}},
		"a schedule narrowed to acme: every subject, shop/cache too": {Event{Kind: "veleroschedule", Object: daily}, every},
		"a deleted schedule: every subject it may have covered":      {Event{Kind: "veleroschedule", Object: daily, Deleted: true}, every},
		"a run: the subjects of its schedule":                        {Event{Kind: "velerobackup", Object: veleroBackup("daily-1", "daily", "Completed", backupNow)}, covered},
		"a run of a schedule the cache does not hold":                {Event{Kind: "velerobackup", Object: veleroBackup("x-1", "x", "Completed", backupNow)}, nil},
		"a scheduled backup moved to pg: the clusters of its namespace": {Event{Kind: "cnpgscheduledbackup", Object: sched},
			[]SubjectKey{key("cnpgcluster", "shop", "pg"), key("cnpgcluster", "shop", "pg2")}},
		"a database backup: its schedule's cluster": {Event{Kind: "cnpgbackup", Object: obj("postgresql.cnpg.io/v1", "Backup", "shop", "pg-nightly-1",
			map[string]any{CNPGScheduleLabel: "pg-nightly"}, map[string]any{}, nil)}, []SubjectKey{key("cnpgcluster", "shop", "pg")}},
	} {
		got := b.Affected(snap, c.ev)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: %v, want %v", name, got, c.want)
				break
			}
		}
	}
	// The subjects the changed schedules no longer cover, judged again: no pass is left behind.
	for _, o := range []*unstructured.Unstructured{elsewhere, shopPG2} {
		if got := rowsBy(b.Evaluate(context.Background(), snap, o)); got[CheckBackupDeclared].Result != ResultFail || got[CheckBackupRecent].Result != ResultSkip {
			t.Errorf("%s/%s after its schedule changed: %+v", o.GetNamespace(), o.GetName(), got)
		}
	}
}

// TestRuleBUnevenSchedules: through the engine's evaluator, a weekday
// schedule stays recent over the weekend after its Friday run, and a missed
// Friday run fails from Friday's deadline; the deadline the Thursday run
// sets is Friday's, not Monday's.
func TestRuleBUnevenSchedules(t *testing.T) {
	nov, dec := time.November, time.December
	db := statefulSet("acme", "db", nil)
	weekdays := veleroSchedule("weekdays", "0 2 * * 1-5", map[string]any{"includedNamespaces": []any{"acme"}})
	for _, c := range []struct {
		name     string
		finished time.Time // the last successful run
		now      time.Time
		want     Result
		next     time.Time
	}{
		{"Saturday after the Friday run", at(nov, 27, 2, 10), at(nov, 28, 12, 0), ResultPass, at(dec, 1, 14, 0)},
		{"Sunday after the Friday run", at(nov, 27, 2, 10), at(nov, 29, 23, 0), ResultPass, at(dec, 1, 14, 0)},
		{"Thursday after its run: the deadline is Friday's", at(nov, 26, 2, 10), at(nov, 26, 3, 0), ResultPass, at(nov, 27, 14, 0)},
		{"Friday, a second before the deadline", at(nov, 26, 2, 10), at(nov, 27, 13, 59).Add(59 * time.Second), ResultPass, at(nov, 27, 14, 0)},
		{"Friday at the deadline, the Friday run missed", at(nov, 26, 2, 10), at(nov, 27, 14, 0), ResultFail, time.Time{}},
		{"Friday afternoon, the Friday run missed", at(nov, 26, 2, 10), at(nov, 27, 14, 5), ResultFail, time.Time{}},
	} {
		snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
			"statefulset": {db}, "deployment": {}, "cnpgcluster": {}, "veleroschedule": {weekdays},
			"velerobackup": {veleroBackup("weekdays-1", "weekdays", "Completed", c.finished)}, "cnpgscheduledbackup": {}, "cnpgbackup": {}}}
		now := c.now
		b := NewBackupEvaluator(Config{Logger: quietLogger(), Now: func() time.Time { return now }})
		r := rowsBy(b.Evaluate(context.Background(), snap, db))[CheckBackupRecent]
		if r.Result != c.want || !r.NextChange.Time.Equal(c.next) {
			t.Errorf("%s: %q with next change %v (%s); want %q with next change %v", c.name, r.Result, r.NextChange.Time, r.Message, c.want, c.next)
		}
	}
}

// TestRuleBRunsNotRead: when the run kind is not held, backup-recent is
// not judged (error, the read model's not-measured) with a message that
// says the runs could not be read, never fail; another covering schedule
// that passes still decides.
func TestRuleBRunsNotRead(t *testing.T) {
	db := statefulSet("acme", "db", nil)
	daily := veleroSchedule("daily", "0 2 * * *", map[string]any{"includedNamespaces": []any{"acme"}})
	pg := obj("postgresql.cnpg.io/v1", "Cluster", "acme", "db", nil, map[string]any{}, nil)
	b := NewBackupEvaluator(Config{Logger: quietLogger(), Now: func() time.Time { return backupNow }})
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"statefulset": {db}, "deployment": {}, "cnpgcluster": {pg}, "veleroschedule": {daily}, "cnpgscheduledbackup": {}, "cnpgbackup": {}}}
	got := rowsBy(b.Evaluate(context.Background(), snap, db))
	d, r := got[CheckBackupDeclared], got[CheckBackupRecent]
	if d.Result != ResultPass || r.Result != ResultError || !strings.Contains(r.Message, "the runs of velero schedule velero/daily could not be read") ||
		!strings.Contains(r.Message, "velerobackup") || r.Evidence == nil || r.Evidence.Name != "daily" {
		t.Fatalf("runs not held: declared %q, recent %q (%s), evidence %+v; want pass, error naming the schedule and the kind, the schedule as evidence", d.Result, r.Result, r.Message, r.Evidence)
	}
	if _, err := (BackupSchedule{Engine: EngineVelero, Namespace: "velero", Name: "daily"}).Runs(snap); err == nil {
		t.Fatal("Runs of a kind the cache does not hold: no error")
	}
	// A database schedule of the cluster with a recent run passes, whatever the unread Velero runs.
	sched := obj("postgresql.cnpg.io/v1", "ScheduledBackup", "acme", "db-nightly", nil, map[string]any{"schedule": "0 0 0 * * *", "cluster": map[string]any{"name": "db"}}, nil)
	snap.by["cnpgscheduledbackup"] = []*unstructured.Unstructured{sched}
	snap.by["cnpgbackup"] = []*unstructured.Unstructured{obj("postgresql.cnpg.io/v1", "Backup", "acme", "db-nightly-1", map[string]any{CNPGScheduleLabel: "db-nightly"}, map[string]any{},
		map[string]any{"phase": "completed", "stoppedAt": backupNow.Add(-time.Hour).Format(time.RFC3339)})}
	snap.by["veleroschedule"] = []*unstructured.Unstructured{veleroSchedule("all", "0 2 * * *", map[string]any{})}
	if r := rowsBy(b.Evaluate(context.Background(), snap, pg))[CheckBackupRecent]; r.Result != ResultPass || r.Evidence == nil || r.Evidence.Name != "db-nightly-1" {
		t.Fatalf("a passing database schedule beside unread Velero runs: %q (%s); want pass from db-nightly-1", r.Result, r.Message)
	}
}
