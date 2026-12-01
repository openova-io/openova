package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// recencyNow is a Wednesday.
var recencyNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func recencyItems(objs ...string) []byte {
	return []byte(`{"items": [` + strings.Join(objs, ",") + `]}`)
}

func recencyAgo(h int) string {
	return recencyNow.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339)
}

// backupKube answers kubectl for one fault: the schedules daily (namespace
// acme, run 10 hours old) and labelled (tier gold, no run) of the backup
// tool, the scheduled backup pg-nightly (cluster pg, run 12 hours old),
// StatefulSets acme/db, shop/cache and shop/vault (tier gold), database
// clusters data/pg and data/pg2. In fault unparsable the schedule broken,
// whose expression does not parse, covers acme before daily.
func backupKube(fault string) kubectlFunc {
	model := `{"spec": {"severityWeights": {"critical": 8, "high": 4}, "mandatoryCap": {"value": 74, "environmentTypes": []}, "groups": [{"id": "run", "weight": 1}],
	  "checks": [{"id": "backup-schedule-declared", "severity": "high"}, {"id": "backup-recent", "severity": "critical", "mandatory": true}]}}`
	daily := `{"metadata": {"namespace": "velero", "name": "daily"}, "spec": {"schedule": "0 2 * * *", "template": {"includedNamespaces": ["acme"]}}}`
	labelled := `{"metadata": {"namespace": "velero", "name": "labelled"}, "spec": {"schedule": "0 3 * * *", "template": {"labelSelector": {"matchLabels": {"tier": "gold"}}}}}`
	run := func(name, schedule, phase, finished string) string {
		return `{"metadata": {"namespace": "velero", "name": "` + name + `", "labels": {"velero.io/schedule-name": "` + schedule + `"}},
		  "status": {"phase": "` + phase + `", "startTimestamp": "` + finished + `", "completionTimestamp": "` + finished + `"}}`
	}
	runs := []string{run("daily-1", "daily", "Completed", recencyAgo(10))}
	switch fault {
	case "stalepass":
		runs = []string{run("daily-1", "daily", "Completed", recencyAgo(40))}
	case "failednewest":
		runs = append(runs, run("daily-2", "daily", "PartiallyFailed", recencyAgo(1)))
	}
	nightly := `{"metadata": {"namespace": "data", "name": "pg-nightly"}, "spec": {"schedule": "0 0 0 * * *", "cluster": {"name": "pg"}}}`
	pgRun := `{"metadata": {"namespace": "data", "name": "pg-nightly-1", "labels": {"cnpg.io/scheduled-backup": "pg-nightly"}},
	  "status": {"phase": "completed", "startedAt": "` + recencyAgo(13) + `", "stoppedAt": "` + recencyAgo(12) + `"}}`
	sts := []string{`{"metadata": {"namespace": "acme", "name": "db"}}`, `{"metadata": {"namespace": "shop", "name": "cache"}}`,
		`{"metadata": {"namespace": "shop", "name": "vault", "labels": {"tier": "gold"}}}`}
	clusters := []string{`{"metadata": {"namespace": "data", "name": "pg"}}`, `{"metadata": {"namespace": "data", "name": "pg2"}}`}
	return func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		switch {
		case args[1] == modelResource && fault == "nocheck":
			return []byte(strings.Replace(model, `, {"id": "backup-recent", "severity": "critical", "mandatory": true}`, "", 1)), nil
		case args[1] == modelResource:
			return []byte(model), nil
		case args[1] == veleroSchedules && fault == "noschedule", args[1] == cnpgSchedules && fault == "noschedule":
			return recencyItems(), nil
		case args[1] == veleroSchedules:
			if fault == "unparsable" {
				return recencyItems(`{"metadata": {"namespace": "velero", "name": "broken"}, "spec": {"schedule": "every night", "template": {"includedNamespaces": ["acme"]}}}`, daily, labelled), nil
			}
			return recencyItems(daily, labelled), nil
		case args[1] == veleroBackups:
			return recencyItems(runs...), nil
		case args[1] == cnpgSchedules:
			return recencyItems(nightly), nil
		case args[1] == cnpgBackups:
			return recencyItems(pgRun), nil
		case args[1] == "statefulsets" && fault == "nosubject", args[1] == cnpgClusters && fault == "nosubject":
			return recencyItems(), nil
		case args[1] == "statefulsets":
			return recencyItems(sts...), nil
		case args[1] == cnpgClusters:
			return recencyItems(clusters...), nil
		}
		return nil, nil
	}
}

// backupAPI answers the posture, the subject route and R14 for one fault.
func backupAPI(fault string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
		results := map[string][2]string{
			"/subjects/c1/acme/StatefulSet/db":    {"pass", "pass"},
			"/subjects/c1/shop/StatefulSet/cache": {"fail", "na"},
			"/subjects/c1/shop/StatefulSet/vault": {"pass", "fail"},
			"/subjects/c1/data/Cluster/pg":        {"pass", "pass"},
			"/subjects/c1/data/Cluster/pg2":       {"fail", "na"},
		}
		switch fault {
		case "declared":
			results["/subjects/c1/data/Cluster/pg2"] = [2]string{"pass", "na"}
		case "uncoveredna":
			results["/subjects/c1/shop/StatefulSet/cache"] = [2]string{"fail", "fail"}
		case "coveredna":
			results["/subjects/c1/shop/StatefulSet/vault"] = [2]string{"pass", "na"}
		case "noschedule":
			for k := range results {
				results[k] = [2]string{"fail", "na"}
			}
		}
		var body any
		switch res, ok := results[p]; {
		case p == "/posture":
			body = map[string]any{"cluster": "c1"}
		case ok:
			row := func(check, result string) map[string]any {
				return map[string]any{"check": check, "result": result, "reportedResult": result}
			}
			body = map[string]any{"findings": []any{row("probes", "pass"), row(backupDeclared, res[0]), row(backupRecent, res[1])}}
		case p == "/resilience" && r.URL.Query().Get("view") == "schedules":
			// The rows as the API judges them: the last success and the
			// deadline of rule B (daily ran Wednesday 02:00: Thursday's run
			// is due at 02:00, recent until 14:00; pg-nightly ran Wednesday
			// 00:00: recent until Thursday 12:00).
			last := func(name, finished, deadline string) map[string]any {
				return map[string]any{"lastSuccess": map[string]any{"name": name, "finished": finished}, "deadline": deadline}
			}
			rows := map[string]map[string]any{"velero/daily": last("daily-1", recencyAgo(10), "2026-11-26T14:00:00Z"), "velero/labelled": {},
				"data/pg-nightly": last("pg-nightly-1", recencyAgo(12), "2026-11-26T12:00:00Z"), "velero/broken": {}}
			switch fault {
			case "stalepass":
				rows["velero/daily"] = last("daily-1", recencyAgo(40), "2026-11-24T14:00:00Z")
			case "otherrun":
				rows["velero/daily"] = last("daily-0", recencyAgo(10), "2026-11-26T14:00:00Z")
			}
			listed := []any{}
			names := [][2]string{{"velero", "velero/daily"}, {"velero", "velero/labelled"}, {"cnpg", "data/pg-nightly"}}
			switch fault {
			case "noschedule":
				names = nil
			case "unlisted":
				names = [][2]string{names[0], names[2]}
			case "unparsable":
				names = append(names, [2]string{"velero", "velero/broken"})
			}
			for _, n := range names {
				ns, name, _ := strings.Cut(n[1], "/")
				row := map[string]any{"engine": n[0], "namespace": ns, "name": name}
				for k, v := range rows[n[1]] {
					row[k] = v
				}
				listed = append(listed, row)
			}
			body = map[string]any{"items": listed, "summary": map[string]any{"schedules": len(listed)}}
		default:
			w.WriteHeader(http.StatusNotFound)
			body = map[string]any{"error": "scope-not-found"}
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}

func TestBackupRecency(t *testing.T) {
	for fault, want := range map[string]string{
		"":             "",
		"noschedule":   "",
		"nocheck":      "the model of region-a has no check backup-recent",
		"nosubject":    "nothing was measured: region region-a has no StatefulSet and no database cluster",
		"declared":     `Cluster/data/pg2 reports "pass", the schedules give "fail"`,
		"stalepass":    "StatefulSet/acme/db: backup-recent reports pass, but no covering schedule has a successful run before its deadline",
		"failednewest": "StatefulSet/acme/db: backup-recent reports pass, but no covering schedule has a successful run before its deadline",
		"uncoveredna":  `StatefulSet/shop/cache: no schedule covers it, backup-recent reports "fail", want na`,
		"coveredna":    `StatefulSet/shop/vault: covered by velero velero/labelled, backup-recent reports "na", want pass or fail`,
		"unlisted":     "velero velero/labelled, read with kubectl, is not among them",
		"unparsable":   "",
		"otherrun":     "StatefulSet/acme/db: backup-recent reports pass, but no covering schedule has a successful run before its deadline",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			srv := httptest.NewServer(backupAPI(fault))
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(backupRecencyID, StateExpectedFail)}},
				[]Check{backupRecencyCheck{kubectl: backupKube(fault), now: func() time.Time { return recencyNow }}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
		})
	}
}

// TestRecentRun: a run makes its schedule recent only when R14 names it
// with the same finish time, the newest finished run did not fail, and the
// instant is not past R14's deadline plus the grace; a row with no
// deadline (an expression the API cannot read) gives no run, not an error.
func TestRecentRun(t *testing.T) {
	t0 := recencyNow.Add(-10 * time.Hour)
	deadline := recencyNow.Add(26 * time.Hour)
	ok := backupRunOf{name: "d-1", succeeded: true, started: t0.Add(-5 * time.Minute), finished: t0}
	row := func(name string, finished time.Time, deadline string) *resilienceSchedule {
		r := &resilienceSchedule{Deadline: deadline}
		r.LastSuccess = &struct {
			Name     string `json:"name"`
			Finished string `json:"finished"`
		}{name, finished.Format(time.RFC3339)}
		return r
	}
	good := row("d-1", t0, deadline.Format(time.RFC3339))
	for name, c := range map[string]struct {
		runs []backupRunOf
		row  *resilienceSchedule
		at   time.Time
		want string
	}{
		"before the deadline":            {[]backupRunOf{ok}, good, recencyNow, "d-1"},
		"within the grace":               {[]backupRunOf{ok}, good, deadline.Add(time.Minute), "d-1"},
		"past the grace":                 {[]backupRunOf{ok}, good, deadline.Add(3 * time.Minute), ""},
		"no row on the route":            {[]backupRunOf{ok}, nil, recencyNow, ""},
		"no deadline on the route":       {[]backupRunOf{ok}, row("d-1", t0, ""), recencyNow, ""},
		"the route names another run":    {[]backupRunOf{ok}, row("d-0", t0, deadline.Format(time.RFC3339)), recencyNow, ""},
		"the route gives another finish": {[]backupRunOf{ok}, row("d-1", t0.Add(time.Minute), deadline.Format(time.RFC3339)), recencyNow, ""},
		"the newest finished run failed": {[]backupRunOf{ok, {name: "d-2", failed: true, started: t0.Add(time.Hour)}}, good, recencyNow, ""},
		"no successful run":              {[]backupRunOf{{name: "d-2", failed: true, started: t0}}, good, recencyNow, ""},
	} {
		if got := (backupSchedule{runs: c.runs}).recentRun(c.row, c.at); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
