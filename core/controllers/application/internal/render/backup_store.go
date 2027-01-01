package render

import (
	"fmt"
	"regexp"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The bucket of a database's backup (docs/adr/0053).
//
// A binding with backupOf is the bucket that keeps the backup of a database
// the Application's own chart brings. No Pod reads it: the path lies in the
// backup tier of the secret store, which no Pod's role reads. The database
// operator takes an object-store login only as a Secret reference, so the
// login goes from the store into ONE Secret, which only the backup section of
// that database names.
//
// The chart never learns the login. It is told the name of the Secret, and
// the bucket and its endpoint reach its values from the same Secret through
// spec.valuesFrom. So the release is not tried before the login exists, a
// wait that uses up no install try, and the database archives from its first
// segment.
const (
	backupStoreSuffix = "-backup-store"
	// backupStoreRegisterID is the Secret's entry in the exception register
	// (scripts/secret-guard-baselines/secret-object-register.yaml).
	backupStoreRegisterID = "organization-database-backup-store"
	// backupSecretStore is the SecretStore of an Organization's namespace that
	// reads the backup tier (organization controller, esoStoresTemplate).
	backupSecretStore = "openbao-backup"
)

// backupPath is the path of a backup binding below the store's mount: the
// namespace, the alias and the epoch.
var backupPath = regexp.MustCompile(`^mounted/data/(([a-z0-9-]+)/backup/binding-([a-z][a-z0-9-]*)/e[1-9][0-9]*)$`)

// BackupAliases are the bindings of values that hold the backup of a database,
// in the order of their names. With one, BackupStore writes
// values.backup.objectStore.
func BackupAliases(values map[string]interface{}) []string {
	bindings, _ := values["bindings"].(map[string]interface{})
	var out []string
	for alias, v := range bindings {
		b, _ := v.(map[string]interface{})
		if of, _ := b["backupOf"].(string); of != "" {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}

// BackupStore delivers the bucket of hr's backup binding: it wires hr to the
// Secret and returns the ExternalSecret that writes it. A release without such
// a binding stays as it is and gets nil. region is the canonical region the
// release runs in; it is part of the archive's path, so that two regions never
// share one.
func BackupStore(hr *unstructured.Unstructured, region string) (*unstructured.Unstructured, error) {
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	aliases := BackupAliases(values)
	if len(aliases) == 0 {
		return nil, nil
	}
	if len(aliases) > 1 {
		return nil, fmt.Errorf("backup store: the bindings %q and %q both hold the backup of a database; the chart has one backup section", aliases[0], aliases[1])
	}
	alias := aliases[0]
	path, _, _ := unstructured.NestedString(values, "bindings", alias, "path")
	release, ns := HelmReleaseName(hr), HelmReleaseNamespace(hr)
	m := backupPath.FindStringSubmatch(path)
	if m == nil || m[2] != ns || m[3] != alias {
		return nil, fmt.Errorf("backup store: path %q of binding %q is not mounted/data/%s/backup/binding-%s/e<N>", path, alias, ns, alias)
	}
	if _, pivots, _ := unstructured.NestedMap(hr.Object, "spec", "kubeConfig"); pivots || ns != hr.GetNamespace() {
		return nil, fmt.Errorf("backup store: release %s does not run in the namespace %s of its Organization, where the login of its backup is delivered", release, hr.GetNamespace())
	}
	name := release + backupStoreSuffix

	backup, _, err := unstructured.NestedMap(hr.Object, "spec", "values", "backup")
	if err != nil {
		return nil, fmt.Errorf("backup store: values.backup of release %s: %w", release, err)
	}
	if backup == nil {
		backup = map[string]interface{}{}
	}
	if given, _ := backup["region"].(string); given == "" {
		backup["region"] = region
	}
	// An inline value wins over valuesFrom, so nothing of an earlier bucket stays here.
	backup["objectStore"] = map[string]interface{}{"secretName": name}
	if err := unstructured.SetNestedMap(hr.Object, backup, "spec", "values", "backup"); err != nil {
		return nil, fmt.Errorf("backup store: %w", err)
	}
	from, _, err := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	if err != nil {
		return nil, fmt.Errorf("backup store: valuesFrom of release %s: %w", release, err)
	}
	for _, key := range []string{"bucket", "endpoint"} {
		from = append(from, map[string]interface{}{
			"kind": "Secret", "name": name, "valuesKey": key, "targetPath": "backup.objectStore." + key,
		})
	}
	if err := unstructured.SetNestedSlice(hr.Object, from, "spec", "valuesFrom"); err != nil {
		return nil, fmt.Errorf("backup store: %w", err)
	}

	var data []interface{}
	for _, k := range [][2]string{
		{"s3-access-key", "access-key-id"}, {"s3-secret-key", "secret-access-key"}, {"s3-region", "region"},
		{"bucket", "bucket"}, {"endpoint", "endpoint"},
	} {
		data = append(data, map[string]interface{}{
			"secretKey": k[0], "remoteRef": map[string]interface{}{"key": m[1], "property": k[1]},
		})
	}
	labels := map[string]interface{}{}
	for k, v := range hr.GetLabels() {
		labels[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ExternalSecret",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   ns,
			"labels":      labels,
			"annotations": map[string]interface{}{"secrets.openova.io/register-id": backupStoreRegisterID},
		},
		"spec": map[string]interface{}{
			"refreshInterval": "1h",
			"secretStoreRef":  map[string]interface{}{"kind": "SecretStore", "name": backupSecretStore},
			"target": map[string]interface{}{
				"name":           name,
				"creationPolicy": "Owner",
				"template": map[string]interface{}{
					"engineVersion": "v2",
					"metadata": map[string]interface{}{
						// A changed login reaches the release and the running database at once.
						"labels":      map[string]interface{}{"reconcile.fluxcd.io/watch": "Enabled", "cnpg.io/reload": "true"},
						"annotations": map[string]interface{}{"secrets.openova.io/register-id": backupStoreRegisterID},
					},
				},
			},
			"data": data,
		},
	}}, nil
}
