package main

import (
	"strings"
	"testing"
)

const orderedBlueprint = `apiVersion: catalyst.openova.io/v1
kind: Blueprint
spec:
  manifests:
    chart: bp-x
    databaseClusters:
      value: database.name
      # the name without a topology
      default: x-db
  requires:
    - capability: cache
      contract: v1
      alias: cache
    - capability: object-storage
      contract: v1
      alias: backup
      backupOf: x-db
      optional: true
`

func TestOrderedByTheBlueprint(t *testing.T) {
	const c, b, k = "platform/x/chart/templates/cluster.yaml", "platform/x/blueprint.yaml", "clusters/_template/bootstrap-kit/10-x.yaml"
	outside := strings.Replace(slot, "chart: bp-x", "chart: bp-y", 1)
	bound := strings.Replace(cluster, "{{- if .Values.on }}", "{{- if .Values.on }}\n{{- $b := .Values.backup }}", 1)
	for _, tc := range []struct {
		name               string
		blueprint, cluster string
		noKit              map[string]string
		want               []string
	}{
		{name: "covered", blueprint: orderedBlueprint, cluster: bound},
		{name: "the entry is gone", blueprint: strings.Replace(orderedBlueprint, "      backupOf: x-db\n", "", 1), cluster: bound,
			want: []string{"orders no backup of it"}},
		{name: "the entry stands in a comment", blueprint: strings.Replace(orderedBlueprint, "      backupOf: x-db\n", "      # backupOf: x-db\n", 1), cluster: bound,
			want: []string{"orders no backup of it"}},
		{name: "the entry names another database", blueprint: strings.Replace(orderedBlueprint, "backupOf: x-db", "backupOf: y-db", 1), cluster: bound,
			want: []string{"orders no backup of it"}},
		{name: "backupOf on another capability", blueprint: strings.Replace(orderedBlueprint, "capability: object-storage", "capability: search", 1), cluster: bound,
			want: []string{"orders no backup of it"}},
		{name: "the Cluster reads other values", blueprint: orderedBlueprint, cluster: strings.Replace(cluster, ".Values.on", ".Values.database.backup", 1),
			want: []string{"takes its archive from other values"}},
		{name: "a noKit entry nothing needs", blueprint: orderedBlueprint, cluster: bound, noKit: map[string]string{"bp-x": "why"},
			want: []string{"stands in noKit without need"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := run(tree(t, map[string]string{c: tc.cluster, b: tc.blueprint, k: outside}), nil, tc.noKit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("findings %q, want %d", got, len(tc.want))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("finding %q does not say %q", got[i], w)
				}
			}
		})
	}
}

func TestReleasesMadeAtRunTime(t *testing.T) {
	const p = "core/x/release.go"
	release := "const r = `\n  valuesFrom:\n    - kind: Secret\n      targetPath: cnpg.backup.objectStore.bucket\n" +
		"    - kind: Secret\n      targetPath: cnpg.backup.objectStore.endpoint\n  values:\n    cnpg:\n      backup:\n        region: {{ .Region }}\n`\n"
	for _, tc := range []struct{ name, text, want string }{
		{name: "covered", text: release},
		{name: "no bucket", text: strings.Replace(release, "objectStore.bucket", "other", 1), want: "objectStore.bucket"},
		{name: "no endpoint", text: strings.Replace(release, "objectStore.endpoint", "other", 1), want: "objectStore.endpoint"},
		{name: "no region", text: strings.Replace(release, "        region: {{ .Region }}\n", "", 1), want: "no backup.region"},
	} {
		got := judgeRunTime(tree(t, map[string]string{p: tc.text}), map[string]string{p: "a release"})
		if (tc.want == "") != (len(got) == 0) || len(got) > 1 || len(got) == 1 && !strings.Contains(got[0], tc.want) {
			t.Errorf("%s: findings %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := judgeRunTime(t.TempDir(), map[string]string{p: "a release"}); len(got) != 1 {
		t.Errorf("a source that is gone: findings %q", got)
	}
}

func TestNoDatabaseIsLeftOut(t *testing.T) {
	if len(noKit) != 0 {
		t.Errorf("noKit names %v: every database has an archive and a backup (decision record 0083)", noKit)
	}
}

// A source that writes a release or a database at run time is found by what it writes, in each form the tree knows.
func TestSourcesAreFoundByTheirTrait(t *testing.T) {
	const p = "core/x/new.go"
	for name, text := range map[string]string{
		"a release in a text":   "const r = `\nkind: HelmRelease\n`\n",
		"a release in a map":    "var r = map[string]any{\"kind\": \"HelmRelease\"}\n",
		"a release by its kind": "func f() { o.SetKind(\"HelmRelease\") }\n",
		"a Cluster in a text":   "const r = `\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\n`\n",
		"a Cluster in a map":    "var r = map[string]any{\"apiVersion\": \"postgresql.cnpg.io/v1\"}\n",
	} {
		root := tree(t, map[string]string{p: text, "core/x/new_test.go": text, "core/x/reader.go": "var k = Kind{Group: \"postgresql.cnpg.io\", Kind: \"Cluster\"}\n"})
		if got := judgeSources(root, nil, nil); len(got) != 1 || !strings.Contains(got[0], p+": writes a HelmRelease or a database Cluster") {
			t.Errorf("%s: findings %q", name, got)
		}
		for where, lists := range map[string][2]map[string]string{"atRunTime": {{p: "why"}, nil}, "otherObjects": {nil, {p: "why"}}} {
			if got := judgeSources(root, lists[0], lists[1]); len(got) != 0 {
				t.Errorf("%s, named in %s: findings %q", name, where, got)
			}
		}
	}
	if got := judgeSources(t.TempDir(), nil, map[string]string{p: "why"}); len(got) != 1 || !strings.Contains(got[0], "without need") {
		t.Errorf("an entry nothing needs: findings %q", got)
	}
}
