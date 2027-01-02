package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	helper = `{{/* a comment that names barmanObjectStore: */}}
{{- define "x.cnpgArchiveName" -}}
{{- $live := lookup "postgresql.cnpg.io/v1" "Cluster" .namespace .name | default dict -}}
{{- end -}}
{{- define "x.cnpgBackupSpec" -}}
env:
  - name: AWS_REQUEST_CHECKSUM_CALCULATION
    value: when_required
  - name: AWS_RESPONSE_CHECKSUM_VALIDATION
    value: when_required
projectedVolumeTemplate:
  sources:
    - secret:
        name: login
        items:
          - key: s3-region
            path: archive-login/region
backup:
  barmanObjectStore:
    destinationPath: s3://b/database/r/n
    serverName: {{ include "x.cnpgArchiveName" . | quote }}
{{- end -}}
{{- define "x.cnpgBackupSchedule" -}}
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
---
apiVersion: v1
kind: ConfigMap
metadata:
  labels:
    catalyst.openova.io/role: backup-archives
  annotations:
    helm.sh/resource-policy: keep
{{- end -}}
`
	cluster = `{{- if .Values.on }}
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
spec:
  instances: 1
  {{- with include "x.cnpgBackupSpec" . }}
  {{- . | nindent 2 }}
  {{- end }}
{{- with include "x.cnpgBackupSchedule" . }}
---
{{ . }}
{{- end }}
{{- end }}
`
	slot = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
spec:
  chart:
    spec:
      chart: bp-x
  valuesFrom:
    - kind: Secret
      name: object-storage
      valuesKey: s3-bucket
      targetPath: postgres.backup.objectStore.bucket
    - kind: Secret
      name: object-storage
      valuesKey: s3-endpoint
      targetPath: postgres.backup.objectStore.endpoint
  values:
    postgres:
      backup:
        region: r
`
)

func tree(t *testing.T, change map[string]string) string {
	t.Helper()
	files := map[string]string{
		"platform/x/chart/Chart.yaml":                "name: bp-x\n",
		"platform/x/chart/templates/_backup.tpl":     helper,
		"platform/x/chart/templates/cluster.yaml":    cluster,
		"clusters/_template/bootstrap-kit/10-x.yaml": slot,
	}
	for name, text := range change {
		files[name] = text
	}
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// second is one more release of the chart in the same slot, without the bucket.
func second(name, enabled string) string {
	return "\n---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: " + name +
		"\nspec:\n  chart:\n    spec:\n      chart: bp-x\n  values:\n    enabled: " + enabled + "\n"
}

func TestRules(t *testing.T) {
	const c, h, k = "platform/x/chart/templates/cluster.yaml", "platform/x/chart/templates/_backup.tpl", "clusters/_template/bootstrap-kit/10-x.yaml"
	const v = "platform/x/chart/values.yaml"
	digest := "@sha256:" + strings.Repeat("a", 64)
	cut := func(text, part string) string {
		if !strings.Contains(text, part) {
			t.Fatalf("the fixture has no %q", part)
		}
		return strings.Replace(text, part, "", 1)
	}
	for _, tc := range []struct {
		name          string
		change        map[string]string
		exempt, noKit map[string]string
		want          []string
	}{
		{name: "covered"},
		{name: "the section is gone", change: map[string]string{c: cut(cluster, "  {{- with include \"x.cnpgBackupSpec\" . }}\n  {{- . | nindent 2 }}\n  {{- end }}\n")},
			want: []string{"without a backup section"}},
		{name: "the section stands in a comment", change: map[string]string{c: strings.Replace(cluster, "  {{- with include \"x.cnpgBackupSpec\" . }}", "  # {{- with include \"x.cnpgBackupSpec\" . }}", 1)},
			want: []string{"without a backup section"}},
		{name: "the schedule is gone", change: map[string]string{c: cut(cluster, "{{- with include \"x.cnpgBackupSchedule\" . }}\n---\n{{ . }}\n{{- end }}\n")},
			want: []string{"without a ScheduledBackup"}},
		{name: "a fixed archive name", change: map[string]string{h: strings.Replace(helper, `{{ include "x.cnpgArchiveName" . | quote }}`, "{{ .name }}", 1)},
			want: []string{"the archive has a fixed name"}},
		{name: "no archive name, which is the Cluster's", change: map[string]string{h: cut(helper, "    serverName: {{ include \"x.cnpgArchiveName\" . | quote }}\n")},
			want: []string{"the archive has a fixed name"}},
		{name: "an archive name that does not read the live Cluster", change: map[string]string{h: strings.Replace(helper, `lookup "postgresql.cnpg.io/v1" "Cluster" .namespace .name`, "now", 1)},
			want: []string{"the archive has a fixed name"}},
		{name: "the record of the archives is gone", change: map[string]string{h: cut(helper, "    catalyst.openova.io/role: backup-archives\n")},
			want: []string{"no record of the archives' names"}},
		{name: "the record goes with the release", change: map[string]string{h: cut(helper, "    helm.sh/resource-policy: keep\n")},
			want: []string{"no record of the archives' names"}},
		{name: "a second Cluster in one file without a section", change: map[string]string{c: cluster + "---\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nspec:\n  instances: 1\n"},
			want: []string{"without a backup section"}},
		{name: "an exempt template", change: map[string]string{c: "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\n"}, exempt: map[string]string{c: "why"}},
		{name: "an exempt template covers one Cluster", change: map[string]string{c: "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\n---\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\n"}, exempt: map[string]string{c: "why"},
			want: []string{"without a ScheduledBackup", "without a backup section"}},
		{name: "a named release that installs no Cluster", change: map[string]string{k: slot + second("bp-postgres-shared-retire", "false")}},
		{name: "a named release that is switched on", change: map[string]string{k: slot + second("bp-postgres-shared-retire", "true")},
			want: []string{"no backup.region", "backup.objectStore.bucket", "backup.objectStore.endpoint"}},
		{name: "another release that is switched off", change: map[string]string{k: slot + second("bp-other", "false")},
			want: []string{"no backup.region", "backup.objectStore.bucket", "backup.objectStore.endpoint"}},
		{name: "a named release without the agent platform", change: map[string]string{k: slot + strings.Replace(second("bp-kagent-crds", "false"), "enabled:", "clusterSubstrate:", 1)}},
		{name: "a named release with the agent platform", change: map[string]string{k: slot + strings.Replace(second("bp-kagent-crds", "true"), "enabled:", "clusterSubstrate:", 1)},
			want: []string{"no backup.region", "backup.objectStore.bucket", "backup.objectStore.endpoint"}},
		{name: "the release of the database, switched off", change: map[string]string{k: slot + strings.Replace(second("bp-kagent", "false"), "enabled:", "clusterSubstrate:", 1)},
			want: []string{"no backup.region", "backup.objectStore.bucket", "backup.objectStore.endpoint"}},
		{name: "an exempt entry nothing needs", exempt: map[string]string{"platform/x/chart/templates/gone.yaml": "why"},
			want: []string{"stands in exempt without need"}},
		{name: "no request checksum setting", change: map[string]string{h: cut(helper, "  - name: AWS_REQUEST_CHECKSUM_CALCULATION\n    value: when_required\n")},
			want: []string{"without AWS_REQUEST_CHECKSUM_CALCULATION=when_required"}},
		{name: "no response checksum setting", change: map[string]string{h: cut(helper, "  - name: AWS_RESPONSE_CHECKSUM_VALIDATION\n    value: when_required\n")},
			want: []string{"without AWS_RESPONSE_CHECKSUM_VALIDATION=when_required"}},
		{name: "another checksum value", change: map[string]string{h: strings.Replace(helper, "value: when_required", "value: when_supported", 1)},
			want: []string{"without AWS_REQUEST_CHECKSUM_CALCULATION=when_required"}},
		{name: "no wait for the login", change: map[string]string{h: cut(helper, "        name: login\n")},
			want: []string{"does not wait for the login"}},
		{name: "a wait that is optional", change: map[string]string{h: strings.Replace(helper, "        name: login\n        items:\n          - key: s3-region\n            path: archive-login/region\n", "        name: login\n        items:\n          - key: s3-region\n            path: archive-login/region\n        optional: true\n", 1)},
			want: []string{"does not wait for the login"}},
		{name: "a pin by digest in each place", change: map[string]string{
			v:                           "a:\n  pgVersion: \"16" + digest + "\"\nb:\n  repository: ghcr.io/cloudnative-pg/postgresql\n  tag: \"16" + digest + "\"\n",
			c:                           cluster + "# note\n{{- $v := .Values.pgVersion | default \"16" + digest + "\" }}\n",
			"platform/x/blueprint.yaml": "properties:\n  pgVersion:\n    type: string\n    default: \"16" + digest + "\"\n"}},
		{name: "half a digest", change: map[string]string{v: "pgVersion: \"16@sha256:abc\"\n"},
			want: []string{"floating tag 16:"}},
		{name: "a floating version in the values", change: map[string]string{v: "cluster:\n  pgVersion: \"16\"\n"},
			want: []string{v + ": the database image stands on the floating tag 16:"}},
		{name: "a floating default in the template", change: map[string]string{c: cluster + "# note\n{{- $v := .Values.pgVersion | default \"16\" }}\n"},
			want: []string{"floating tag 16:"}},
		{name: "a floating image in the values", change: map[string]string{v: "image: ghcr.io/cloudnative-pg/postgresql:latest\n"},
			want: []string{"floating tag latest:"}},
		{name: "a flavour of a major version", change: map[string]string{v: "image: ghcr.io/cloudnative-pg/postgresql:16-bullseye\n"},
			want: []string{"floating tag 16-bullseye:"}},
		{name: "a floating tag beside its repository", change: map[string]string{v: "image:\n  repository: ghcr.io/cloudnative-pg/postgresql\n  # why\n  tag: \"16\"\n"},
			want: []string{"floating tag 16:"}},
		{name: "a floating default of the Blueprint", change: map[string]string{"platform/x/blueprint.yaml": "properties:\n  pgVersion:\n    type: string\n    description: the version\n    default: \"16\"\n"},
			want: []string{"floating tag 16:"}},
		{name: "a floating version in the kit", change: map[string]string{k: slot + "      pgVersion: \"17\"\n"},
			want: []string{"floating tag 17:"}},
		{name: "a floating image in the first boot", change: map[string]string{"infra/x/boot.tftpl": "  imageName: ghcr.io/cloudnative-pg/postgresql:16\n"},
			want: []string{"floating tag 16:"}},
		{name: "pinned images", change: map[string]string{
			v:                    "a: ghcr.io/cloudnative-pg/postgresql:16.4\nb: ghcr.io/cloudnative-pg/postgresql:16@sha256:" + strings.Repeat("a", 64) + "\npgVersion: \"16.4-1\"\nrepository: ghcr.io/cloudnative-pg/postgresql\ntag: \"16.4\"\n# pgVersion: \"16\"\n",
			"infra/x/boot.tftpl": "  # ghcr.io/cloudnative-pg/postgresql:16\n  imageName: ghcr.io/cloudnative-pg/postgresql:16.4-1\n"}},
		{name: "a slot without the bucket", change: map[string]string{k: strings.Replace(slot, "postgres.backup.objectStore.bucket", "postgres.other", 1)},
			want: []string{"backup.objectStore.bucket"}},
		{name: "a slot with an optional endpoint", change: map[string]string{k: strings.Replace(slot, "objectStore.endpoint\n", "objectStore.endpoint\n      optional: true\n", 1)},
			want: []string{"backup.objectStore.endpoint is optional"}},
		{name: "a slot without the region", change: map[string]string{k: cut(slot, "        region: r\n")},
			want: []string{"no backup.region"}},
		{name: "a chart outside the kit", change: map[string]string{k: strings.Replace(slot, "chart: bp-x", "chart: bp-y", 1)},
			want: []string{"no kit release installs and no Blueprint describes"}},
		{name: "a named chart outside the kit", change: map[string]string{k: strings.Replace(slot, "chart: bp-x", "chart: bp-y", 1)}, noKit: map[string]string{"bp-x": "why"}},
		{name: "a noKit entry nothing needs", noKit: map[string]string{"bp-x": "why"},
			want: []string{"stands in noKit without need"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := run(tree(t, tc.change), tc.exempt, tc.noKit)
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

func TestNothingJudgedIsAnError(t *testing.T) {
	if _, _, err := run(t.TempDir(), nil, nil); err == nil {
		t.Fatal("an empty tree passed")
	}
}
