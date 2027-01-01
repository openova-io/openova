package release

import (
	"reflect"
	"strings"
	"testing"
)

const d1, d2, d3 = "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	"sha256:2222222222222222222222222222222222222222222222222222222222222222",
	"sha256:3333333333333333333333333333333333333333333333333333333333333333"

// valid is the example of contract 4.4 in block YAML, one line a field, so
// that a test can drop one line.
const valid = `schemaVersion: release.catalyst.openova.io/v1
version: 2.3.0
channel: stable
upgradeFrom: ['>=2.1.0 <2.3.0']
kubernetes:
  minimum: v1.31.0
  maximum: v1.33.99
kit:
  path: openova-io/release/catalyst-kit
  digest: '` + d1 + `'
artifacts:
  - tags: ['1.4.2']
    path: openova-io/bp-cilium
    digest: '` + d2 + `'
    kind: chart
`

func without(line string) string {
	var out []string
	for _, l := range strings.Split(valid, "\n") {
		if strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- ")) != line {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// TestParserRejectsMissingField: each required field, dropped from a valid
// document, is an error that names it; the valid document parses.
func TestParserRejectsMissingField(t *testing.T) {
	r, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("the valid document: %v", err)
	}
	want := Release{SchemaVersion: SchemaVersion, Version: "2.3.0", Channel: "stable", UpgradeFrom: []string{">=2.1.0 <2.3.0"},
		Kubernetes: Kubernetes{"v1.31.0", "v1.33.99"}, Kit: Kit{"openova-io/release/catalyst-kit", d1},
		Artifacts: []Artifact{{Path: "openova-io/bp-cilium", Digest: d2, Kind: KindChart, Tags: []string{"1.4.2"}}}}
	if !reflect.DeepEqual(*r, want) {
		t.Fatalf("parsed %+v, want %+v", *r, want)
	}
	for line, field := range map[string]string{
		"schemaVersion: release.catalyst.openova.io/v1": "schemaVersion",
		"version: 2.3.0":                        "version",
		"channel: stable":                       "channel",
		"upgradeFrom: ['>=2.1.0 <2.3.0']":       "upgradeFrom",
		"minimum: v1.31.0":                      "kubernetes.minimum",
		"maximum: v1.33.99":                     "kubernetes.maximum",
		"path: openova-io/release/catalyst-kit": "kit.path",
		"digest: '" + d1 + "'":                  "kit.digest",
		"path: openova-io/bp-cilium":            "artifacts[0].path",
		"digest: '" + d2 + "'":                  "artifacts[0].digest",
		"kind: chart":                           "artifacts[0].kind",
	} {
		doc := without(line)
		if doc == valid {
			t.Fatalf("the line %q is not in the valid document", line)
		}
		_, err := Parse([]byte(doc))
		if err == nil || err.Error() != "release.yaml: the required field "+field+" is missing" {
			t.Errorf("without %q: error %v, want the required field %s is missing", line, err, field)
		}
	}
	if _, err := Parse([]byte(strings.Replace(valid, "artifacts:\n", "artifacts: null\nx:\n", 1))); err == nil || !strings.Contains(err.Error(), "artifacts is missing") {
		t.Errorf("artifacts: null: error %v, want artifacts is missing", err)
	}
}

// TestParseIgnoresUnknownFields: a field the reader does not know, at the
// top or inside an artifact, changes nothing.
func TestParseIgnoresUnknownFields(t *testing.T) {
	doc := "builtBy: someone\n" + strings.Replace(valid, "    kind: chart\n", "    kind: chart\n    size: 12\n", 1)
	r, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := Parse([]byte(valid))
	if !reflect.DeepEqual(r, plain) {
		t.Errorf("with unknown fields %+v, without %+v", r, plain)
	}
}

// TestParseRejectsBadValue: a value outside its pattern or list is refused.
func TestParseRejectsBadValue(t *testing.T) {
	for old, repl := range map[string]string{
		"schemaVersion: release.catalyst.openova.io/v1": "schemaVersion: release.catalyst.openova.io/v2",
		"version: 2.3.0":                  "version: 2.3",
		"channel: stable":                 "channel: nightly",
		"upgradeFrom: ['>=2.1.0 <2.3.0']": "upgradeFrom: ['after 2.1']",
		"minimum: v1.31.0":                "minimum: 1.31.0",
		"digest: '" + d1 + "'":            "digest: 'sha256:abc'",
		"kind: chart":                     "kind: helm",
		"path: openova-io/bp-cilium":      "path: ghcr.io:443/Openova",
		"tags: ['1.4.2']":                 "tags: ['a tag']",
		"kind: chart\n":                   "kind: chart\n    source: https://registry.example.net/team\n",
	} {
		if _, err := Parse([]byte(strings.Replace(valid, old, repl, 1))); err == nil {
			t.Errorf("%q parses", repl)
		}
	}
	if _, err := Parse([]byte(strings.Replace(valid, "artifacts:\n", "artifacts: []\nx:\n", 1))); err == nil {
		t.Error("an empty artifact list parses")
	}
}

// TestMarshalOneByteForm: Marshal sorts the artifacts by path and digest and
// their tags, writes JSON that Parse reads back to the same release, and
// refuses a release listing one artifact twice.
func TestMarshalOneByteForm(t *testing.T) {
	r := Release{SchemaVersion: SchemaVersion, Version: "1.0.0", Channel: "candidate", Kubernetes: Kubernetes{"v1.31.0", "v1.31.99"},
		Kit: Kit{"openova-io/release/catalyst-kit", d1}, Artifacts: []Artifact{
			{Path: "proxy-quay/b", Digest: d3, Kind: KindImage},
			{Path: "proxy-quay/b", Digest: d2, Kind: KindImage, Tags: []string{"v2", "v1", "v2"}},
			{Path: "openova-io/a", Digest: d3, Kind: KindChart},
			{Path: "team/c", Digest: d3, Kind: KindImage, Source: "registry.example.net:5000"},
		}}
	b, err := Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse(Marshal(r)): %v\n%s", err, b)
	}
	order := []string{}
	for _, a := range back.Artifacts {
		order = append(order, a.Path+"@"+a.Digest[7:8]+strings.Join(a.Tags, ","))
	}
	if strings.Join(order, " ") != "openova-io/a@3 proxy-quay/b@2v1,v2 proxy-quay/b@3 team/c@3" || len(back.UpgradeFrom) != 0 || back.UpgradeFrom == nil {
		t.Errorf("order %v, upgradeFrom %#v", order, back.UpgradeFrom)
	}
	if s := back.Artifacts[3].Source; s != "registry.example.net:5000" || strings.Count(string(b), `"source"`) != 1 {
		t.Errorf("source %q, in\n%s", s, b)
	}
	if again, _ := Marshal(*back); string(again) != string(b) {
		t.Errorf("a second Marshal differs:\n%s\n%s", b, again)
	}
	if !strings.HasPrefix(string(b), "{\n  \"schemaVersion\": \"release.catalyst.openova.io/v1\",\n") || strings.Contains(string(b), `\u003`) {
		t.Errorf("not the indented JSON form:\n%s", b)
	}
	r.Artifacts = append(r.Artifacts, Artifact{Path: "openova-io/a", Digest: d3, Kind: KindChart})
	if _, err := Marshal(r); err == nil || !strings.Contains(err.Error(), "openova-io/a@"+d3+" is listed twice") {
		t.Errorf("a twice listed artifact: %v", err)
	}
}

// TestCapabilities: an image is left out only when every capability it belongs
// to is known to be off; a switch nobody names, or with a value that is neither
// true nor false, counts as on.
func TestCapabilities(t *testing.T) {
	for _, c := range []struct {
		names []string
		state string
		want  bool
	}{
		{nil, "", true}, {nil, "A=false", true},
		{[]string{"A"}, "", true}, {[]string{"A"}, "B=false", true},
		{[]string{"A"}, "A=false", false}, {[]string{"A"}, "A=true", true},
		{[]string{"A"}, "A=", true}, {[]string{"A"}, "A=no", true},
		{[]string{"A", "B"}, "A=false,B=false", false}, {[]string{"A", "B"}, "A=false,B=true", true}, {[]string{"A", "B"}, "A=false", true},
	} {
		state, err := ParseCapabilities(c.state)
		if err != nil {
			t.Fatal(err)
		}
		if got := (Artifact{Capabilities: c.names}).Needed(state); got != c.want {
			t.Errorf("an image of %v with %q is needed: %v, want %v", c.names, c.state, got, c.want)
		}
	}
	for _, s := range []string{"A", "a=true", "A=true,", "=true", "A=true,A=false"} {
		if _, err := ParseCapabilities(s); err == nil {
			t.Errorf("%q was read", s)
		}
	}
	r := Release{SchemaVersion: SchemaVersion, Version: "1.0.0", Channel: "stable", Kubernetes: Kubernetes{"v1.31.0", "v1.31.99"},
		Kit: Kit{"openova-io/release/catalyst-kit", d1}, Artifacts: []Artifact{
			{Path: "proxy-quay/b", Digest: d2, Kind: KindImage, Capabilities: []string{"B_2", "A", "B_2"}}}}
	b, err := Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(b)
	if err != nil || strings.Join(back.Artifacts[0].Capabilities, " ") != "A B_2" {
		t.Fatalf("%v\n%s", err, b)
	}
	for name, a := range map[string]Artifact{
		"no variable's name": {Path: "proxy-quay/b", Digest: d2, Kind: KindImage, Capabilities: []string{"a-b"}},
		"a chart":            {Path: "openova-io/a", Digest: d2, Kind: KindChart, Capabilities: []string{"A"}},
	} {
		r.Artifacts = []Artifact{a}
		if _, err := Marshal(r); err == nil || !strings.Contains(err.Error(), "artifacts[0].capabilities[0]") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
