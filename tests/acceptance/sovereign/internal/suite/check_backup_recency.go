package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G17, the backup checks equal their recomputation (CMP-111, rule
// B). Read-only, in the first region, the region the API runs in:
//
//  1. The model default names the two checks of rule B,
//     backup-schedule-declared and backup-recent.
//  2. The schedules of the backup tool (schedules.velero.io) and of the
//     database operator (scheduledbackups.postgresql.cnpg.io), their runs,
//     the StatefulSets and the database clusters are read with kubectl. With
//     no schedule at all the step records "no schedule declared" and goes on:
//     every subject must then read fail and na, as the screen says.
//  3. For every StatefulSet and database cluster, the reported result of
//     backup-schedule-declared on the subject route equals the recomputation:
//     pass when a Velero schedule includes the subject's namespace (and its
//     label selectors, if any, match the subject's labels) or a scheduled
//     backup names the database cluster, fail otherwise.
//  4. backup-recent is na exactly for the subjects no schedule covers, and
//     no subject has it pass unless a covering schedule has a recent run:
//     its last successful run, read with kubectl, is the one the resilience
//     route (R14) names with the same finish time, its newest finished run
//     did not fail, and the deadline R14 gives had not passed when the
//     subject was read (two minutes of grace: the API's deadline timer and
//     its event need that long). The deadline comes from R14 because the
//     API computes it with the one function of rule B (the first fire time
//     after the last success, plus half the gap between that fire time and
//     the one before it); this module is standard library only and cannot
//     import it, so the check and the API cannot disagree on it. A covering
//     schedule with no deadline on R14 (no success, an expression the API
//     cannot read, runs it cannot read) is skipped, not an error.
//  5. The resilience route (R14) lists every schedule read in step 2.
const backupRecencyID = "CMP-G17"

const (
	veleroSchedules = "schedules.velero.io"
	veleroBackups   = "backups.velero.io"
	cnpgSchedules   = "scheduledbackups.postgresql.cnpg.io"
	cnpgBackups     = "backups.postgresql.cnpg.io"
	cnpgClusters    = "clusters.postgresql.cnpg.io"
	backupDeclared  = "backup-schedule-declared"
	backupRecent    = "backup-recent"
	backupGrace     = 2 * time.Minute
)

type backupRecencyCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() {
	RegisterCheck(backupRecencyCheck{kubectl: kube.Region.Run, now: time.Now})
}

func (backupRecencyCheck) ID() string { return backupRecencyID }

// backupSchedule is one schedule with its runs, as kubectl reads them.
type backupSchedule struct {
	engine, namespace, name, expression string
	included, excluded                  []string
	selectors                           []kube.Object // Velero labelSelector, orLabelSelectors
	cluster                             string        // the database operator: spec.cluster.name
	runs                                []backupRunOf
}

type backupRunOf struct {
	name              string
	succeeded, failed bool
	started, finished time.Time
}

func (s backupSchedule) id() string { return s.engine + " " + s.namespace + "/" + s.name }

// backupSubject is a StatefulSet or a database cluster.
type backupSubject struct {
	kind, namespace, name string
	labels                map[string]string
}

// covers recomputes whether the schedule covers the subject.
func (s backupSchedule) covers(x backupSubject) bool {
	if s.engine == "cnpg" {
		return x.kind == "Cluster" && x.namespace == s.namespace && x.name == s.cluster
	}
	match := func(patterns []string) bool {
		for _, p := range patterns {
			if ok, _ := path.Match(p, x.namespace); ok {
				return true
			}
		}
		return false
	}
	if match(s.excluded) || len(s.included) > 0 && !match(s.included) {
		return false
	}
	if len(s.selectors) == 0 {
		return true
	}
	for _, sel := range s.selectors {
		if selects(sel, x.labels) {
			return true
		}
	}
	return false
}

// selects applies a label selector: matchLabels and matchExpressions.
func selects(sel kube.Object, labels map[string]string) bool {
	if m, ok := sel.Get("matchLabels").(map[string]any); ok {
		for k, v := range m {
			if s, _ := v.(string); labels[k] != s {
				return false
			}
		}
	}
	for _, e := range sel.Objects("matchExpressions") {
		v, has := labels[e.Str("key")]
		in := false
		vals, _ := e.Get("values").([]any)
		for _, x := range vals {
			in = in || x == v
		}
		switch e.Str("operator") {
		case "In":
			if !has || !in {
				return false
			}
		case "NotIn":
			if has && in {
				return false
			}
		case "Exists":
			if !has {
				return false
			}
		case "DoesNotExist":
			if has {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// list reads every object of a resource in the region.
func (c backupRecencyCheck) list(ctx context.Context, r kube.Region, resource string) ([]kube.Object, error) {
	out, err := c.kubectl(r, ctx, nil, "get", resource, "-A", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("%s: kubectl get %s: %w", r.ID, resource, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("%s: kubectl get %s: %w", r.ID, resource, err)
	}
	return o.Objects("items"), nil
}

func strs(o kube.Object, path ...string) []string {
	var out []string
	list, _ := o.Get(path...).([]any)
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func timeOf(o kube.Object, path ...string) time.Time {
	t, _ := time.Parse(time.RFC3339, o.Str(path...))
	return t
}

// readBackups reads the schedules with their runs, and the subjects.
func (c backupRecencyCheck) readBackups(ctx context.Context, r kube.Region) ([]backupSchedule, []backupSubject, error) {
	read := map[string][]kube.Object{}
	for _, res := range []string{veleroSchedules, veleroBackups, cnpgSchedules, cnpgBackups, "statefulsets", cnpgClusters} {
		items, err := c.list(ctx, r, res)
		if err != nil {
			return nil, nil, err
		}
		read[res] = items
	}
	var schedules []backupSchedule
	for _, o := range read[veleroSchedules] {
		s := backupSchedule{engine: "velero", namespace: o.Namespace(), name: o.Name(), expression: o.Str("spec", "schedule"),
			included: strs(o, "spec", "template", "includedNamespaces"), excluded: strs(o, "spec", "template", "excludedNamespaces")}
		if sel, ok := o.Get("spec", "template", "labelSelector").(map[string]any); ok {
			s.selectors = append(s.selectors, kube.Object(sel))
		}
		s.selectors = append(s.selectors, o.Objects("spec", "template", "orLabelSelectors")...)
		for _, b := range read[veleroBackups] {
			if b.Namespace() == s.namespace && b.Str("metadata", "labels", "velero.io/schedule-name") == s.name {
				phase := b.Str("status", "phase")
				s.runs = append(s.runs, backupRunOf{name: b.Name(), succeeded: phase == "Completed",
					failed:  phase == "Failed" || phase == "PartiallyFailed" || phase == "FailedValidation",
					started: timeOf(b, "status", "startTimestamp"), finished: timeOf(b, "status", "completionTimestamp")})
			}
		}
		schedules = append(schedules, s)
	}
	for _, o := range read[cnpgSchedules] {
		s := backupSchedule{engine: "cnpg", namespace: o.Namespace(), name: o.Name(), expression: o.Str("spec", "schedule"), cluster: o.Str("spec", "cluster", "name")}
		for _, b := range read[cnpgBackups] {
			if b.Namespace() == s.namespace && b.Str("metadata", "labels", "cnpg.io/scheduled-backup") == s.name {
				phase := b.Str("status", "phase")
				s.runs = append(s.runs, backupRunOf{name: b.Name(), succeeded: phase == "completed", failed: phase == "failed" || phase == "walArchivingFailing",
					started: timeOf(b, "status", "startedAt"), finished: timeOf(b, "status", "stoppedAt")})
			}
		}
		schedules = append(schedules, s)
	}
	var subjects []backupSubject
	for kind, res := range map[string]string{"StatefulSet": "statefulsets", "Cluster": cnpgClusters} {
		for _, o := range read[res] {
			labels := map[string]string{}
			if m, ok := o.Get("metadata", "labels").(map[string]any); ok {
				for k, v := range m {
					labels[k], _ = v.(string)
				}
			}
			subjects = append(subjects, backupSubject{kind: kind, namespace: o.Namespace(), name: o.Name(), labels: labels})
		}
	}
	sort.Slice(subjects, func(i, j int) bool {
		return subjects[i].kind+"/"+subjects[i].namespace+"/"+subjects[i].name < subjects[j].kind+"/"+subjects[j].namespace+"/"+subjects[j].name
	})
	return schedules, subjects, nil
}

// resilienceSchedule is a row of the view schedules of route R14; its
// deadline is the API's BackupDeadline of the last success (rule B).
type resilienceSchedule struct {
	Engine      string `json:"engine"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Deadline    string `json:"deadline"`
	LastSuccess *struct {
		Name     string `json:"name"`
		Finished string `json:"finished"`
	} `json:"lastSuccess"`
}

// readSchedules reads the view schedules of R14: its rows by engine,
// namespace and name, the number of rows and the summary's count.
func readSchedules(ctx context.Context, c *api.Client, base string) (map[string]*resilienceSchedule, int, int, error) {
	var page struct {
		Items   []resilienceSchedule `json:"items"`
		Summary struct {
			Schedules int `json:"schedules"`
		} `json:"summary"`
	}
	if _, err := c.Get(ctx, base+"/resilience?view=schedules", &page); err != nil {
		return nil, 0, 0, err
	}
	rows := map[string]*resilienceSchedule{}
	for i := range page.Items {
		it := &page.Items[i]
		rows[it.Engine+" "+it.Namespace+"/"+it.Name] = it
	}
	return rows, len(page.Items), page.Summary.Schedules, nil
}

// recentRun returns the run that makes the schedule recent at the instant
// at, "" when none: its last successful run is the one R14 names with the
// same finish time, its newest finished run did not fail, and at is not
// past R14's deadline plus the grace. A row with no deadline gives "".
func (s backupSchedule) recentRun(row *resilienceSchedule, at time.Time) string {
	var newest, success *backupRunOf
	for i := range s.runs {
		r := &s.runs[i]
		if (r.succeeded || r.failed) && (newest == nil || r.started.After(newest.started)) {
			newest = r
		}
		if r.succeeded && (success == nil || r.finished.After(success.finished)) {
			success = r
		}
	}
	if success == nil || newest.failed || row == nil || row.LastSuccess == nil || row.LastSuccess.Name != success.name {
		return ""
	}
	finished, err := time.Parse(time.RFC3339, row.LastSuccess.Finished)
	if err != nil || !finished.Equal(success.finished) {
		return ""
	}
	deadline, err := time.Parse(time.RFC3339, row.Deadline)
	if err != nil || at.After(deadline.Add(backupGrace)) {
		return ""
	}
	return success.name
}

// backupFindings reads the reported results of the two checks on the subject route.
func backupFindings(ctx context.Context, c *api.Client, base, cluster string, x backupSubject) (map[string]string, error) {
	var body struct {
		Findings []struct {
			Check          string `json:"check"`
			ReportedResult string `json:"reportedResult"`
		} `json:"findings"`
	}
	p := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(x.namespace) + "/" + x.kind + "/" + url.PathEscape(x.name)
	res, err := c.Get(ctx, p, &body)
	if res != nil && res.Status == http.StatusNotFound {
		return nil, fmt.Errorf("GET %s: 404, the subject has no finding", p)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range body.Findings {
		if f.Check == backupDeclared || f.Check == backupRecent {
			out[f.Check] = f.ReportedResult
		}
	}
	return out, nil
}

func (c backupRecencyCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	var schedules []backupSchedule
	var subjects []backupSubject
	var cluster string

	if !checkStep(rec, backupRecencyID, 1, "the model "+modelObject+" of region "+region.ID+" names the two checks of rule B", func(ev Evidence) error {
		m, err := (compliancePostureCheck{kubectl: c.kubectl}).readPostureModel(ctx, region)
		if err != nil {
			return err
		}
		for _, id := range []string{backupDeclared, backupRecent} {
			if _, ok := m.checks[id]; !ok {
				return fmt.Errorf("the model of %s has no check %s", region.ID, id)
			}
		}
		ev["checks"] = len(m.checks)
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, backupRecencyID, 2, "the schedules, their runs, the StatefulSets and the database clusters of region "+region.ID+" are read (kubectl get)", func(ev Evidence) error {
		if schedules, subjects, err = c.readBackups(ctx, region); err != nil {
			return err
		}
		ev["schedules"], ev["subjects"] = len(schedules), len(subjects)
		if len(schedules) == 0 {
			ev["note"] = "no schedule declared"
		}
		if len(subjects) == 0 {
			return fmt.Errorf("nothing was measured: region %s has no StatefulSet and no database cluster", region.ID)
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		return nil
	}) {
		return nil
	}
	reported := map[string]map[string]string{}
	at := map[string]time.Time{}
	if !checkStep(rec, backupRecencyID, 3, "for every StatefulSet and database cluster, backup-schedule-declared on the subject route equals the recomputation from the schedules", func(ev Evidence) error {
		var bad []string
		declared := 0
		for _, x := range subjects {
			key := x.kind + "/" + x.namespace + "/" + x.name
			got, err := backupFindings(ctx, cc.API, base, cluster, x)
			if err != nil {
				return err
			}
			reported[key], at[key] = got, c.now()
			want := "fail"
			for _, s := range schedules {
				if s.covers(x) {
					want = "pass"
				}
			}
			if want == "pass" {
				declared++
			}
			if got[backupDeclared] != want {
				bad = append(bad, fmt.Sprintf("%s reports %q, the schedules give %q", key, got[backupDeclared], want))
			}
		}
		ev["subjects"], ev["declared"] = len(subjects), declared
		if len(bad) > 0 {
			return fmt.Errorf("backup-schedule-declared differs from the recomputation for %d of %d subjects: %s", len(bad), len(subjects), strings.Join(bad, "; "))
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, backupRecencyID, 4, "backup-recent is na exactly where no schedule covers, and never pass without a successful run before its deadline on the resilience route", func(ev Evidence) error {
		rows, _, _, err := readSchedules(ctx, cc.API, base)
		if err != nil {
			return err
		}
		var bad []string
		passes := 0
		for _, x := range subjects {
			key := x.kind + "/" + x.namespace + "/" + x.name
			got := reported[key][backupRecent]
			var covering []backupSchedule
			for _, s := range schedules {
				if s.covers(x) {
					covering = append(covering, s)
				}
			}
			switch {
			case len(covering) == 0 && got != "na":
				bad = append(bad, fmt.Sprintf("%s: no schedule covers it, backup-recent reports %q, want na", key, got))
			case len(covering) > 0 && got != "pass" && got != "fail":
				bad = append(bad, fmt.Sprintf("%s: covered by %s, backup-recent reports %q, want pass or fail", key, covering[0].id(), got))
			case got == "pass":
				passes++
				run := ""
				for _, s := range covering {
					if run = s.recentRun(rows[s.id()], at[key]); run != "" {
						break
					}
				}
				if run == "" {
					bad = append(bad, fmt.Sprintf("%s: backup-recent reports pass, but no covering schedule has a successful run before its deadline", key))
				}
			}
		}
		ev["passes"] = passes
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, "; "))
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, backupRecencyID, 5, "the resilience route lists every schedule (GET .../compliance/resilience?view=schedules)", func(ev Evidence) error {
		rows, listed, counted, err := readSchedules(ctx, cc.API, base)
		if err != nil {
			return err
		}
		ev["listed"], ev["read"] = listed, len(schedules)
		for _, s := range schedules {
			if rows[s.id()] == nil {
				return fmt.Errorf("the route lists %d schedules; %s, read with kubectl, is not among them", listed, s.id())
			}
		}
		if listed != len(schedules) || counted != len(schedules) {
			return fmt.Errorf("the route lists %d schedules and its summary counts %d; kubectl reads %d", listed, counted, len(schedules))
		}
		return nil
	})
	return nil
}
