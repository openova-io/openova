package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check FND-G17, the database restore drill of decision record 0036 (B1
// database row, B3 and B4). Every database cluster that platform/postgres/chart
// renders with backup.objectStore.bucket set has a ScheduledBackup labelled
// catalyst.openova.io/role=backup-schedule (FND-183): a daily base backup and
// the continuous archive of the write-ahead log, under the destinationPath of
// the Cluster's spec.backup.barmanObjectStore. The check drills one cluster:
// the first ScheduledBackup by namespace and name in a platform namespace of
// the first region (primary first) that has one. It records:
//
//  1. the newest Backup of that ScheduledBackup (label cnpg.io/scheduled-backup)
//     in phase completed. The step fails when there is none, when it started
//     48 hours ago or more (twice the interval of B1), or when the Cluster was
//     created after it started;
//  2. a namespace fnd-g17-<run> with a copy of the keys that the Cluster's
//     s3Credentials name, and a Cluster drill of one instance that recovers
//     that backup (recoveryTarget.backupID) with its archived write-ahead log
//     from the Cluster's own destinationPath, serverName and endpointURL, with
//     the Cluster's image, storage, resources and parameters. The drill names
//     no backup of its own, so it writes nothing to the bucket. The step fails
//     when the Cluster drill is not Ready within 20 minutes;
//  3. one read in the source's primary and one in the drill's primary, as the
//     postgres superuser in a READ ONLY transaction: the system identifier of
//     the database cluster and the row of pg_database of the Cluster's
//     bootstrap database (oid, name, owner). initdb writes that row before the
//     first instance starts, so before any backup of the Cluster starts: it is
//     a row that existed before the backup started. The step fails when the
//     source holds no such row or the drill answers otherwise than the source.
//     An equal system identifier shows that the drill is a copy of this source
//     and not a new database cluster;
//  4. the deletion of the namespace, waited for.
const restoreDatabaseID = "FND-G17"

const (
	restoreDatabaseMaxAge = 48 * time.Hour // twice the daily interval of B1
	restoreDatabaseName   = "drill"
	restoreBucketSecret   = "drill-bucket"
	restoreScheduleLabel  = "catalyst.openova.io/role=backup-schedule"
)

// restoreIdentifier is a database name the check may put into its SELECT.
var restoreIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type restoreDatabaseCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    restoreWaits
}

func init() {
	RegisterCheck(restoreDatabaseCheck{kubectl: kube.Region.Run, now: time.Now,
		wait: restoreWaits{ready: 20 * time.Minute, gone: 10 * time.Minute}})
}

func (restoreDatabaseCheck) ID() string { return restoreDatabaseID }

// restoreDBSource is the backup that the drill restores and its Cluster.
type restoreDBSource struct {
	region             kube.Region
	ns, name, backupID string
	cluster            kube.Object
}

func (c restoreDatabaseCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	var src restoreDBSource
	if !checkStep(rec, restoreDatabaseID, 1, "the newest completed scheduled backup of a platform database cluster is younger than 48 hours",
		func(ev Evidence) error {
			var err error
			src, err = c.pick(ctx, cc.Regions, ev)
			return err
		}) {
		return nil
	}
	ns, created := restoreNamespace("fnd-g17"), false
	var drill kube.Object
	restored := checkStep(rec, restoreDatabaseID, 2, "the backup restores with its archived write-ahead log into a scratch cluster in namespace "+ns,
		func(ev Evidence) error {
			var err error
			drill, err = c.restore(ctx, src, ns, &created, ev)
			return err
		})
	if restored {
		checkStep(rec, restoreDatabaseID, 3, "the scratch cluster holds the row of the bootstrap database that the source wrote before the backup started",
			func(ev Evidence) error { return c.compare(ctx, src, ns, drill, ev) })
	}
	if created {
		restoreDeleteStep(ctx, c.kubectl, rec, restoreDatabaseID, 4, src.region, ns, c.wait.gone)
	}
	return nil
}

// pick finds the ScheduledBackup, its newest completed Backup and its Cluster.
func (c restoreDatabaseCheck) pick(ctx context.Context, regions []kube.Region, ev Evidence) (restoreDBSource, error) {
	var src restoreDBSource
	var schedule kube.Object
	for _, region := range regions {
		out, err := c.kubectl(region, ctx, nil, "get", "namespaces", "-l", kube.OrganizationLabel, "-o", "jsonpath={.items[*].metadata.name}")
		if err != nil {
			return src, err
		}
		organization := map[string]bool{}
		for _, name := range strings.Fields(string(out)) {
			organization[name] = true
		}
		list, err := restoreList(ctx, c.kubectl, region, "get", "scheduledbackups.postgresql.cnpg.io", "-A", "-l", restoreScheduleLabel, "-o", "json")
		if err != nil {
			return src, err
		}
		platform := []kube.Object{}
		for _, o := range list {
			if !organization[o.Namespace()] {
				platform = append(platform, o)
			}
		}
		if len(platform) > 0 {
			sort.Slice(platform, func(i, j int) bool {
				return platform[i].Namespace()+"/"+platform[i].Name() < platform[j].Namespace()+"/"+platform[j].Name()
			})
			src.region, schedule = region, platform[0]
			break
		}
	}
	if schedule == nil {
		return src, fmt.Errorf("no region holds a ScheduledBackup labelled %s in a platform namespace: no database is backed up, nothing was measured", restoreScheduleLabel)
	}
	src.ns, src.name = schedule.Namespace(), schedule.Str("spec", "cluster", "name")
	ev["region"], ev["namespace"], ev["cluster"], ev["schedule"] = src.region.ID, src.ns, src.name, schedule.Name()
	backups, err := restoreList(ctx, c.kubectl, src.region, "-n", src.ns, "get", "backups.postgresql.cnpg.io", "-l", "cnpg.io/scheduled-backup="+schedule.Name(), "-o", "json")
	if err != nil {
		return src, err
	}
	var newest kube.Object
	var started time.Time
	for _, b := range backups {
		if b.Str("status", "phase") != "completed" || b.Str("spec", "cluster", "name") != src.name {
			continue
		}
		at, err := time.Parse(time.RFC3339, b.Str("status", "startedAt"))
		if err != nil {
			return src, fmt.Errorf("the completed Backup %s has no start time: %v", b.Name(), err)
		}
		if newest == nil || at.After(started) {
			newest, started = b, at
		}
	}
	if newest == nil {
		return src, fmt.Errorf("ScheduledBackup %s/%s has no completed Backup: nothing was measured", src.ns, schedule.Name())
	}
	src.backupID = newest.Str("status", "backupId")
	age := c.now().Sub(started)
	ev["backup"], ev["backup_id"], ev["started_at"], ev["age_minutes"] = newest.Name(), src.backupID, started.UTC().Format(time.RFC3339), int(age.Minutes())
	if age >= restoreDatabaseMaxAge {
		return src, fmt.Errorf("the newest completed Backup %s started %s ago, 48 hours or more", newest.Name(), age.Round(time.Minute))
	}
	if src.backupID == "" {
		return src, fmt.Errorf("the Backup %s names no backupId to recover", newest.Name())
	}
	out, err := c.kubectl(src.region, ctx, nil, "-n", src.ns, "get", "clusters.postgresql.cnpg.io", src.name, "-o", "json")
	if err != nil {
		return src, err
	}
	if err := json.Unmarshal(out, &src.cluster); err != nil {
		return src, fmt.Errorf("the Cluster %s is not JSON: %v", src.name, err)
	}
	born, err := time.Parse(time.RFC3339, src.cluster.Str("metadata", "creationTimestamp"))
	if err != nil {
		return src, fmt.Errorf("the Cluster %s has no creation time: %v", src.name, err)
	}
	if !born.Before(started) {
		return src, fmt.Errorf("the Cluster %s was created at %s, not before its Backup %s started", src.name, born.UTC().Format(time.RFC3339), newest.Name())
	}
	return src, nil
}

// restore creates the scratch namespace, the key copy and the Cluster drill,
// and waits until the drill is Ready.
func (c restoreDatabaseCheck) restore(ctx context.Context, src restoreDBSource, ns string, created *bool, ev Evidence) (kube.Object, error) {
	ev["namespace"] = ns
	store, ok := src.cluster.Get("spec", "backup", "barmanObjectStore").(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the Cluster %s/%s has no spec.backup.barmanObjectStore", src.ns, src.name)
	}
	bos := kube.Object(store)
	copies, creds := []restoreKey{}, map[string]any{}
	for _, field := range []string{"accessKeyId", "secretAccessKey", "region"} {
		name, key := bos.Str("s3Credentials", field, "name"), bos.Str("s3Credentials", field, "key")
		if name == "" && field == "region" {
			continue // the operator's region is optional; the drill names one only when the source does
		}
		if name == "" || key == "" {
			return nil, fmt.Errorf("the Cluster %s/%s names no Secret key for s3Credentials.%s", src.ns, src.name, field)
		}
		copies = append(copies, restoreKey{secret: name, key: key, as: field})
		creds[field] = map[string]any{"name": restoreBucketSecret, "key": field}
	}
	spec, ok := src.cluster.Get("spec").(map[string]any)
	if !ok || spec["storage"] == nil {
		return nil, fmt.Errorf("the Cluster %s/%s names no storage", src.ns, src.name)
	}
	origin := map[string]any{"destinationPath": bos.Str("destinationPath"), "serverName": bos.Str("serverName"),
		"s3Credentials": creds, "wal": map[string]any{"maxParallel": 4}}
	if origin["serverName"] == "" {
		origin["serverName"] = src.name // the operator's own default
	}
	if endpoint := bos.Str("endpointURL"); endpoint != "" {
		origin["endpointURL"] = endpoint
	}
	drillSpec := map[string]any{"instances": 1, "storage": spec["storage"],
		"bootstrap":        map[string]any{"recovery": map[string]any{"source": "origin", "recoveryTarget": map[string]any{"backupID": src.backupID}}},
		"externalClusters": []any{map[string]any{"name": "origin", "barmanObjectStore": origin}}}
	for _, k := range []string{"imageName", "imageCatalogRef", "walStorage", "resources"} {
		if v, ok := spec[k]; ok {
			drillSpec[k] = v
		}
	}
	if p := src.cluster.Get("spec", "postgresql", "parameters"); p != nil {
		drillSpec["postgresql"] = map[string]any{"parameters": p}
	}
	ev["destination_path"], ev["server_name"] = origin["destinationPath"], origin["serverName"]
	if _, err := c.kubectl(src.region, ctx, nil, "create", "namespace", ns); err != nil {
		return nil, err
	}
	*created = true
	if err := restoreCopySecret(ctx, c.kubectl, src.region, src.ns, copies, ns, restoreBucketSecret); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": restoreDatabaseName, "namespace": ns}, "spec": drillSpec})
	if err != nil {
		return nil, err
	}
	if _, err := c.kubectl(src.region, ctx, bytes.NewReader(body), "-n", ns, "create", "-f", "-"); err != nil {
		return nil, err
	}
	_, werr := c.kubectl(src.region, ctx, nil, "-n", ns, "wait", "clusters.postgresql.cnpg.io/"+restoreDatabaseName,
		"--for=condition=Ready", "--timeout="+c.wait.ready.String())
	out, err := c.kubectl(src.region, ctx, nil, "-n", ns, "get", "clusters.postgresql.cnpg.io", restoreDatabaseName, "-o", "json")
	if err != nil {
		return nil, errors.Join(werr, err)
	}
	var drill kube.Object
	if err := json.Unmarshal(out, &drill); err != nil {
		return nil, fmt.Errorf("the Cluster %s is not JSON: %v", restoreDatabaseName, err)
	}
	ev["phase"] = drill.Str("status", "phase")
	if werr != nil {
		return nil, fmt.Errorf("the Cluster %s is not Ready (phase %q, %q): %w", restoreDatabaseName, drill.Str("status", "phase"), drill.Str("status", "phaseReason"), werr)
	}
	return drill, nil
}

// compare reads the system identifier and the bootstrap row in both primaries.
func (c restoreDatabaseCheck) compare(ctx context.Context, src restoreDBSource, ns string, drill kube.Object, ev Evidence) error {
	db := restoreBootstrapDatabase(src.cluster)
	ev["database"] = db
	if !restoreIdentifier.MatchString(db) {
		return fmt.Errorf("the bootstrap database %q of the Cluster %s is not a plain name", db, src.name)
	}
	sql := "SELECT (SELECT system_identifier FROM pg_control_system())::text || ' ' || d.oid::text || ' ' || d.datname || ' ' || " +
		"pg_get_userbyid(d.datdba) FROM pg_database d WHERE d.datname = '" + db + "'"
	source, err := c.psql(ctx, src.region, src.ns, src.cluster.Str("status", "currentPrimary"), sql)
	if err != nil {
		return err
	}
	ev["source"] = source
	if len(strings.Fields(source)) != 4 {
		return fmt.Errorf("the source primary of %s/%s holds no row of database %s in pg_database (it answered %q)", src.ns, src.name, db, source)
	}
	restored, err := c.psql(ctx, src.region, ns, drill.Str("status", "currentPrimary"), sql)
	if err != nil {
		return err
	}
	ev["restored"] = restored
	if restored != source {
		return fmt.Errorf("the scratch cluster answers %q for the system identifier and the row of database %s, the source %q", restored, db, source)
	}
	return nil
}

// psql runs one SELECT in a READ ONLY transaction in the postgres container
// of pod, as the postgres superuser over the unix socket, like kube.PSQLSelect.
func (c restoreDatabaseCheck) psql(ctx context.Context, region kube.Region, ns, pod, sql string) (string, error) {
	if pod == "" {
		return "", fmt.Errorf("the Cluster of namespace %s names no current primary", ns)
	}
	script := "BEGIN READ ONLY;\n" + sql + ";\nROLLBACK;\n"
	out, err := c.kubectl(region, ctx, strings.NewReader(script), "-n", ns, "exec", "-i", pod, "-c", "postgres", "--",
		"psql", "-X", "-q", "-tA", "-v", "ON_ERROR_STOP=1", "-d", "postgres")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// restoreBootstrapDatabase is the database the Cluster was bootstrapped with:
// that of initdb, pg_basebackup or recovery, else app, the operator's default.
func restoreBootstrapDatabase(cluster kube.Object) string {
	for _, method := range []string{"initdb", "pg_basebackup", "recovery"} {
		if db := cluster.Str("spec", "bootstrap", method, "database"); db != "" {
			return db
		}
	}
	return "app"
}

// restoreList runs a kubectl get of a list and returns its items.
func restoreList(ctx context.Context, kubectl kubectlFunc, region kube.Region, args ...string) ([]kube.Object, error) {
	out, err := kubectl(region, ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("[%s] kubectl %s is not a JSON list: %v", region.ID, strings.Join(args, " "), err)
	}
	return l.Items, nil
}

// restoreKey is one value a drill copies: key of Secret secret, written as as.
type restoreKey struct{ secret, key, as string }

// restoreCopySecret creates Secret name in namespace dst with the values that
// keys name in the Secrets of namespace srcNS. The values pass through memory
// only: the check never prints one, and an error names keys, never a value.
func restoreCopySecret(ctx context.Context, kubectl kubectlFunc, region kube.Region, srcNS string, keys []restoreKey, dst, name string) error {
	secrets, data := map[string]map[string]string{}, map[string]string{}
	for _, k := range keys {
		if _, read := secrets[k.secret]; !read {
			out, err := kubectl(region, ctx, nil, "-n", srcNS, "get", "secret", k.secret, "-o", "json")
			if err != nil {
				return err
			}
			var s struct {
				Data map[string]string `json:"data"`
			}
			if json.Unmarshal(out, &s) != nil {
				return fmt.Errorf("the Secret %s/%s is not JSON", srcNS, k.secret)
			}
			secrets[k.secret] = s.Data
		}
		v := secrets[k.secret][k.key]
		if v == "" {
			return fmt.Errorf("the Secret %s/%s holds no key %s", srcNS, k.secret, k.key)
		}
		data[k.as] = v
	}
	body, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": name, "namespace": dst}, "data": data})
	if err != nil {
		return err
	}
	_, err = kubectl(region, ctx, bytes.NewReader(body), "-n", dst, "create", "-f", "-")
	return err
}
