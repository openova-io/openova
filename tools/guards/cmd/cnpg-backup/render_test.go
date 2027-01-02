package main

import (
	"bytes"
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	source = "metadata:\n  name: object-storage\n  annotations:\n    reflector.v1.k8s.emberstack.com/reflection-auto-namespaces: \"ns-b,ns-a\"\ndata:\n  a: \"${A}\"\n  s3-region: \"${R}\"\n"
	good   = `{"apiVersion":"postgresql.cnpg.io/v1","kind":"Cluster","metadata":{"name":"pg"},"spec":{` +
		`"imageName":"r/postgresql:16.15-1",` +
		`"env":[{"name":"AWS_REQUEST_CHECKSUM_CALCULATION","value":"when_required"},{"name":"AWS_RESPONSE_CHECKSUM_VALIDATION","value":"when_required"}],` +
		`"projectedVolumeTemplate":{"sources":[{"secret":{"name":"object-storage","items":[{"key":"s3-region","path":"p"}]}}]},` +
		`"backup":{"barmanObjectStore":{"s3Credentials":{"accessKeyId":{"name":"object-storage","key":"a"},"region":{"name":"object-storage","key":"s3-region"}}}}}}` + "\n"
	ownSecret = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"object-storage"},"data":{"a":"eA=="},"stringData":{"s3-region":"x"}}` + "\n"
)

func TestRender(t *testing.T) {
	const a, other = "1.bp-a.ns-a.jsonl", "1.bp-a.ns-other.jsonl"
	with := func(from, to string) string {
		if !strings.Contains(good, from) {
			t.Fatalf("the fixture has no %q", from)
		}
		return strings.Replace(good, from, to, 1)
	}
	pair := func(c string) string {
		return strings.Replace(c, `"name":"pg"`, `"name":"pg","labels":{"openova.io/managed-by":"qa-fixtures"}`, 1)
	}
	half := func(c, role string) string {
		return strings.Replace(c, `"name":"pg"`, `"name":"pg-`+role+`","labels":{"catalyst.openova.io/cnpg-pair":"pg","openova.io/cnpg-role":"`+role+`"}`, 1)
	}
	// The two halves of a pair, as the two regions render them; a case that needs
	// another render of a region gives that file itself, "" for none.
	const first, second = "8.bp-p.ns-a.jsonl", "9.bp-p.ns-a.jsonl"
	regions := map[string]string{first: half(good, "primary"), second: half(good, "replica")}
	for _, tc := range []struct {
		name   string
		files  map[string]string
		rc     int
		says   string
		source string // the copy source, when it is not the constant
	}{
		{"covered", map[string]string{a: "null\n" + good}, 0, "each of the 3 rendered Clusters", ""},
		{"pinned by digest", map[string]string{a: with(":16.15-1", ":16@sha256:"+strings.Repeat("a", 64))}, 0, "3 rendered", ""},
		{"a floating tag", map[string]string{a: with(":16.15-1", ":16")}, 1, "is not pinned", ""},
		{"no image", map[string]string{a: with(`"imageName":"r/postgresql:16.15-1",`, "")}, 1, "is not pinned", ""},
		{"no request setting", map[string]string{a: with("AWS_REQUEST_CHECKSUM_CALCULATION", "X")}, 1, "without AWS_REQUEST_CHECKSUM_CALCULATION", ""},
		{"another response value", map[string]string{a: with(`VALIDATION","value":"when_required"`, `VALIDATION","value":"when_supported"`)}, 1, "without AWS_RESPONSE_CHECKSUM_VALIDATION", ""},
		{"no backup section", map[string]string{a: with(`"backup"`, `"other"`)}, 1, "no backup section", ""},
		{"no wait", map[string]string{a: with(`"projectedVolumeTemplate"`, `"other"`)}, 1, "does not wait for its login Secret object-storage", ""},
		{"an optional wait", map[string]string{a: with(`"items"`, `"optional":true,"items"`)}, 1, "does not wait", ""},
		{"a wait for another Secret", map[string]string{a: with(`{"secret":{"name":"object-storage"`, `{"secret":{"name":"another"`)}, 1, "does not wait", ""},
		{"the test pair waits for nothing", map[string]string{other: pair(with(`"projectedVolumeTemplate"`, `"other"`))}, 0, "3 rendered", ""},
		{"the replica half of the test pair has no backup", map[string]string{a: pair(with(`"backup"`, `"other"`))}, 0, "3 rendered", ""},
		{"the test pair needs the settings", map[string]string{a: pair(with("AWS_REQUEST_CHECKSUM_CALCULATION", "X"))}, 1, "1 findings", ""},
		{"the test pair needs a pinned image", map[string]string{a: pair(with(":16.15-1", ":16"))}, 1, "1 findings", ""},
		{"no login", map[string]string{a: with(`"s3Credentials"`, `"other"`)}, 1, "names no login Secret", ""},
		{"a namespace without the copy", map[string]string{other: good}, 1, "never comes into its namespace", ""},
		{"the release renders the login itself", map[string]string{other: good + ownSecret}, 0, "3 rendered", ""},
		{"the release's own login lacks the mounted key", map[string]string{other: good + strings.Replace(ownSecret, `"stringData":{"s3-region":"x"}`, `"stringData":{}`, 1)}, 1, "comes without the key s3-region", ""},
		{"the release's own login lacks the key of the login", map[string]string{other: good + strings.Replace(ownSecret, `"a":"eA=="`, "", 1)}, 1, "comes without the key a", ""},
		{"the release's own login counts before the copy", map[string]string{a: good + strings.Replace(ownSecret, `"a":"eA=="`, "", 1)}, 1, "comes without the key a", ""},
		{"the copy source lacks the mounted key", map[string]string{a: good}, 1, "comes without the key s3-region", strings.Replace(source, "  s3-region:", "  #s3-region:", 1)},
		{"the copy source without data", map[string]string{a: good}, 2, "no key under data", source[:strings.Index(source, "\ndata:")+1]},
		{"the test pair is not counted as waiting", map[string]string{a: good, other: pair(with(`"projectedVolumeTemplate"`, `"other"`))}, 0, "each of the 4 rendered Clusters of the kit, both halves of every pair among them, has a pinned image; 3 archive", ""},
		{"two value sets are one finding", map[string]string{a: with(":16.15-1", ":16"), "2.bp-a.ns-a.jsonl": with(":16.15-1", ":16")}, 1, "1 findings (4 rendered", ""},
		{"the first region's half of the pair has no archive", map[string]string{first: half(with(`"backup"`, `"other"`), "primary")}, 1, "Cluster ns-a/pg-primary: no backup section", ""},
		{"the second region's half of the pair has no archive", map[string]string{second: half(with(`"backup"`, `"other"`), "replica")}, 1, "Cluster ns-a/pg-replica: no backup section", ""},
		{"a half of the pair does not wait for its login", map[string]string{second: half(with(`"projectedVolumeTemplate"`, `"other"`), "replica")}, 1, "Cluster ns-a/pg-replica: does not wait", ""},
		{"the pair is off", map[string]string{a: good, first: "", second: ""}, 2, "holds no database of a two-region pair", ""},
		{"the test pair is not the pair", map[string]string{first: pair(good), second: pair(good)}, 2, "holds no database of a two-region pair", ""},
		{"the pair is on in the second region only", map[string]string{a: good, first: ""}, 1, "database pair ns-a/pg: the render holds no primary half", ""},
		{"the pair is on in the first region only", map[string]string{a: good, second: ""}, 1, "database pair ns-a/pg: the render holds no replica half", ""},
		{"another pair does not stand in for a missing half", map[string]string{a: strings.Replace(half(good, "primary"), `cnpg-pair":"pg"`, `cnpg-pair":"other"`, 1)}, 1, "database pair ns-a/other: the render holds no replica half", ""},
		{"no Cluster", map[string]string{a: ownSecret, first: "", second: ""}, 2, "holds no CloudNativePG Cluster", ""},
		{"no render", nil, 2, "holds no release render", ""},
		{"not JSON", map[string]string{a: "x"}, 2, "not a JSON object", ""},
		{"a file name without its parts", map[string]string{"a.jsonl": "null"}, 2, "the name is not", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, root := t.TempDir(), tree(t, map[string]string{loginSource: cmp.Or(tc.source, source)})
			files := map[string]string{}
			if tc.files != nil {
				maps.Copy(files, regions)
			}
			maps.Copy(files, tc.files)
			for name, text := range files {
				if text == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if rc := runRender(root, dir, &out, &out); rc != tc.rc || !strings.Contains(out.String(), tc.says) {
				t.Errorf("exit %d, want %d; says %q, want %q", rc, tc.rc, out.String(), tc.says)
			}
		})
	}
	t.Run("no copy source", func(t *testing.T) {
		var out bytes.Buffer
		if rc := runRender(tree(t, nil), t.TempDir(), &out, &out); rc != 2 {
			t.Errorf("exit %d, want 2: %s", rc, out.String())
		}
	})
}
