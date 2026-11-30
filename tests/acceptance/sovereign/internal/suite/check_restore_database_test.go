package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// databaseDrillFake answers kubectl for check FND-G17: region-a holds the
// ScheduledBackups, one of them in an Organization's namespace.
type databaseDrillFake struct {
	t                  *testing.T
	now                time.Time
	newestAge          time.Duration // the age of the newest completed backup
	schedules          string        // the ScheduledBackups of region-a
	waitErr            error         // the error of kubectl wait for the drill
	source, restored   string        // what psql answers in the two primaries
	created, deleted   []string
	secret, cluster    kube.Object // the Secret and the Cluster drill created
	scripts            []string    // the standard input of each psql
	sourceHasNoBackups bool
}

const restoreSchedules = `{"items": [
  {"metadata": {"name": "acme-pg-daily", "namespace": "acme"}, "spec": {"cluster": {"name": "acme-pg"}}},
  {"metadata": {"name": "zz-pg-daily", "namespace": "zz-data"}, "spec": {"cluster": {"name": "zz-pg"}}},
  {"metadata": {"name": "shared-pg-daily", "namespace": "shared-data"}, "spec": {"cluster": {"name": "shared-pg"}}}]}`

func (f *databaseDrillFake) backups() string {
	at := func(age time.Duration) string { return f.now.Add(-age).UTC().Format(time.RFC3339) }
	if f.sourceHasNoBackups {
		return `{"items": [{"metadata": {"name": "b-running"}, "spec": {"cluster": {"name": "shared-pg"}}, "status": {"phase": "running", "startedAt": "` + at(time.Hour) + `"}}]}`
	}
	return `{"items": [
  {"metadata": {"name": "b-old"}, "spec": {"cluster": {"name": "shared-pg"}}, "status": {"phase": "completed", "backupId": "OLD", "startedAt": "` + at(f.newestAge+24*time.Hour) + `"}},
  {"metadata": {"name": "b-newest"}, "spec": {"cluster": {"name": "shared-pg"}}, "status": {"phase": "completed", "backupId": "20261130T070000", "startedAt": "` + at(f.newestAge) + `"}},
  {"metadata": {"name": "b-running"}, "spec": {"cluster": {"name": "shared-pg"}}, "status": {"phase": "running", "backupId": "RUNNING", "startedAt": "` + at(time.Minute) + `"}},
  {"metadata": {"name": "b-other"}, "spec": {"cluster": {"name": "other-pg"}}, "status": {"phase": "completed", "backupId": "OTHER", "startedAt": "` + at(time.Minute) + `"}}]}`
}

// restoreSourceCluster is the Cluster shared-pg of bp-postgres with the backup of FND-183.
func (f *databaseDrillFake) restoreSourceCluster() string {
	return `{"metadata": {"name": "shared-pg", "namespace": "shared-data", "creationTimestamp": "` + f.now.Add(-90*24*time.Hour).UTC().Format(time.RFC3339) + `"},
  "spec": {"instances": 2, "imageName": "harbor.openova.io/proxy-ghcr/cloudnative-pg/postgresql:16.4",
    "storage": {"size": "10Gi", "storageClass": "csi-disk"}, "resources": {"requests": {"cpu": "100m", "memory": "512Mi"}},
    "postgresql": {"parameters": {"max_connections": "200"}},
    "bootstrap": {"initdb": {"database": "registry", "owner": "harbor"}},
    "backup": {"retentionPolicy": "30d", "barmanObjectStore": {"destinationPath": "s3://bkt/database/hw-a/shared-data", "serverName": "shared-pg",
      "endpointURL": "https://obs.example.test",
      "s3Credentials": {"accessKeyId": {"name": "object-storage", "key": "s3-access-key"}, "secretAccessKey": {"name": "object-storage", "key": "s3-secret-key"},
        "region": {"name": "object-storage", "key": "s3-region"}}}}},
  "status": {"currentPrimary": "shared-pg-1"}}`
}

var restoreSecretData = map[string]string{"s3-access-key": restoreFixtureKey, "s3-secret-key": restoreFixtureSecret, "s3-region": "me-east-1", "bucket": "bkt"}

func restoreSecretJSON() string {
	data := map[string]string{}
	for k, v := range restoreSecretData {
		data[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": "object-storage"}, "data": data})
	return string(b)
}

func (f *databaseDrillFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "get namespaces -l openova.io/organization -o jsonpath={.items[*].metadata.name}":
		return []byte("acme"), nil
	case line == "get scheduledbackups.postgresql.cnpg.io -A -l catalyst.openova.io/role=backup-schedule -o json":
		if r.ID == "region-a" {
			return []byte(f.schedules), nil
		}
		return []byte(`{"items": []}`), nil
	case r.ID != "region-a":
		return nil, errors.New("unexpected kubectl in " + r.ID + ": " + line)
	case line == "-n shared-data get backups.postgresql.cnpg.io -l cnpg.io/scheduled-backup=shared-pg-daily -o json":
		return []byte(f.backups()), nil
	case line == "-n shared-data get clusters.postgresql.cnpg.io shared-pg -o json":
		return []byte(f.restoreSourceCluster()), nil
	case line == "-n shared-data get secret object-storage -o json":
		return []byte(restoreSecretJSON()), nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		f.created = append(f.created, args[2])
		return nil, nil
	case len(args) > 2 && args[0] == "delete" && args[1] == "namespace":
		f.deleted = append(f.deleted, args[2])
		return nil, nil
	case len(args) < 3 || args[0] != "-n":
		return nil, errors.New("unexpected kubectl " + line)
	}
	ns, rest := args[1], strings.Join(args[2:], " ")
	switch {
	case rest == "create -f -":
		var o kube.Object
		body, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(body, &o); err != nil || o.Namespace() != ns {
			f.t.Fatalf("create -f - got an object outside its namespace %s: %s", ns, body)
		}
		switch o.Str("kind") {
		case "Secret":
			f.secret = o
		case "Cluster":
			f.cluster = o
		}
		return nil, nil
	case rest == "wait clusters.postgresql.cnpg.io/drill --for=condition=Ready --timeout=20m0s":
		return nil, f.waitErr
	case rest == "get clusters.postgresql.cnpg.io drill -o json":
		return []byte(`{"status": {"phase": "Cluster in healthy state", "currentPrimary": "drill-1"}}`), nil
	case rest == "exec -i shared-pg-1 -c postgres -- psql -X -q -tA -v ON_ERROR_STOP=1 -d postgres" && ns == "shared-data",
		rest == "exec -i drill-1 -c postgres -- psql -X -q -tA -v ON_ERROR_STOP=1 -d postgres" && ns != "shared-data":
		script, _ := io.ReadAll(stdin)
		f.scripts = append(f.scripts, string(script))
		if ns == "shared-data" {
			return []byte(f.source + "\n"), nil
		}
		return []byte(f.restored + "\n"), nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

const restoreRow = "7312345678901234567 16384 registry harbor"

func newDatabaseDrill(t *testing.T, newestAge time.Duration) *databaseDrillFake {
	return &databaseDrillFake{t: t, now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), newestAge: newestAge,
		schedules: restoreSchedules, source: restoreRow, restored: restoreRow}
}

func (f *databaseDrillFake) run(t *testing.T) *runner {
	c := restoreDatabaseCheck{kubectl: f.kubectl, now: func() time.Time { return f.now }, wait: restoreWaits{ready: 20 * time.Minute, gone: time.Minute}}
	return runCheck(t, "restore-database", c, &CheckContext{})
}

func TestRestoreDatabaseCheck_RestoresTheNewestBackupAndReadsTheBootstrapRow(t *testing.T) {
	f := newDatabaseDrill(t, 5*time.Hour)
	r := f.run(t)
	if failed := failedSteps(r); r.run.Checks[0].Status != Pass || len(failed) != 0 || len(r.run.Steps) != 4 {
		t.Fatalf("want PASS in 4 steps, got %+v, %d steps and failed steps %q", r.run.Checks[0], len(r.run.Steps), failed)
	}
	if ev := r.run.Steps[0].Evidence; ev["cluster"] != "shared-pg" || ev["namespace"] != "shared-data" || ev["backup_id"] != "20261130T070000" || ev["age_minutes"] != 300 {
		t.Errorf("evidence %v: want the newest completed backup of shared-pg, the first platform ScheduledBackup, 300 minutes old", ev)
	}
	for k, want := range map[string]string{"accessKeyId": restoreFixtureKey, "secretAccessKey": restoreFixtureSecret, "region": "me-east-1"} {
		if got, _ := base64.StdEncoding.DecodeString(f.secret.Str("data", k)); string(got) != want {
			t.Errorf("the copied Secret holds %q under %s, want the source's %q", got, k, want)
		}
	}
	if f.secret.Name() != restoreBucketSecret || len(f.secret.Get("data").(map[string]any)) != 3 {
		t.Errorf("the copied Secret %v is not %s with the three keys of s3Credentials only", f.secret, restoreBucketSecret)
	}
	spec := kube.Object(f.cluster.Get("spec").(map[string]any))
	origin := spec.Objects("externalClusters")
	if f.cluster.Name() != "drill" || spec.Int("instances") != 1 || spec.Get("backup") != nil ||
		spec.Str("bootstrap", "recovery", "source") != "origin" || spec.Str("bootstrap", "recovery", "recoveryTarget", "backupID") != "20261130T070000" ||
		len(origin) != 1 || origin[0].Str("name") != "origin" ||
		origin[0].Str("barmanObjectStore", "destinationPath") != "s3://bkt/database/hw-a/shared-data" ||
		origin[0].Str("barmanObjectStore", "serverName") != "shared-pg" || origin[0].Str("barmanObjectStore", "endpointURL") != "https://obs.example.test" ||
		origin[0].Str("barmanObjectStore", "s3Credentials", "secretAccessKey", "name") != restoreBucketSecret ||
		spec.Str("imageName") != "harbor.openova.io/proxy-ghcr/cloudnative-pg/postgresql:16.4" || spec.Str("storage", "size") != "10Gi" ||
		spec.Str("postgresql", "parameters", "max_connections") != "200" {
		t.Errorf("the Cluster drill does not recover backup 20261130T070000 of the source's object store with its image, storage and parameters, or names a backup of its own: %v", f.cluster)
	}
	if len(f.scripts) != 2 || f.scripts[0] != f.scripts[1] || !strings.HasPrefix(f.scripts[0], "BEGIN READ ONLY;\nSELECT ") ||
		!strings.Contains(f.scripts[0], "WHERE d.datname = 'registry';\nROLLBACK;") {
		t.Errorf("psql ran %q, want one SELECT of the row of the bootstrap database registry, the same in both primaries, read only", f.scripts)
	}
	if ev := r.run.Steps[2].Evidence; ev["restored"] != restoreRow || ev["database"] != "registry" {
		t.Errorf("evidence %v does not hold the restored row", ev)
	}
	if len(f.created) != 1 || fmt.Sprint(f.deleted) != fmt.Sprint(f.created) || !strings.HasPrefix(f.created[0], "fnd-g17-") {
		t.Errorf("namespaces created %q, deleted %q: want one fnd-g17-<run>, deleted", f.created, f.deleted)
	}
}

func TestRestoreDatabaseCheck_Fails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		age     time.Duration
		change  func(f *databaseDrillFake)
		want    string
		created int
	}{
		{"a newest completed backup 48 hours old or more", 49 * time.Hour, nil, "started 49h0m0s ago, 48 hours or more", 0},
		{"no completed backup", 5 * time.Hour, func(f *databaseDrillFake) { f.sourceHasNoBackups = true }, "has no completed Backup: nothing was measured", 0},
		{"no ScheduledBackup outside an Organization", 5 * time.Hour,
			func(f *databaseDrillFake) {
				f.schedules = `{"items": [{"metadata": {"name": "acme-pg-daily", "namespace": "acme"}, "spec": {"cluster": {"name": "acme-pg"}}}]}`
			}, "no database is backed up, nothing was measured", 0},
		{"a scratch cluster that is not Ready", 5 * time.Hour,
			func(f *databaseDrillFake) { f.waitErr = errors.New("timed out waiting for the condition") }, `is not Ready (phase "Cluster in healthy state"`, 1},
		{"a restore of another database cluster", 5 * time.Hour,
			func(f *databaseDrillFake) { f.restored = "7399999999999999999 16384 registry harbor" }, "the scratch cluster answers \"7399999999999999999 16384 registry harbor\"", 1},
		{"a source without the bootstrap row", 5 * time.Hour, func(f *databaseDrillFake) { f.source = "" }, "holds no row of database registry in pg_database", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDatabaseDrill(t, tc.age)
			if tc.change != nil {
				tc.change(f)
			}
			r := f.run(t)
			failed := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(failed) != 1 || !strings.Contains(failed[0], tc.want) {
				t.Fatalf("want FAIL with %q, got %+v and failed steps %q", tc.want, r.run.Checks[0], failed)
			}
			if len(f.created) != tc.created || fmt.Sprint(f.deleted) != fmt.Sprint(f.created) {
				t.Errorf("namespaces created %q, deleted %q: want %d, each deleted", f.created, f.deleted, tc.created)
			}
		})
	}
	if _, ok := registry[restoreDatabaseID]; !ok || restoreDatabaseID != "FND-G17" {
		t.Errorf("check %s is not registered", restoreDatabaseID)
	}
}
