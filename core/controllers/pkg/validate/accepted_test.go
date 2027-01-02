package validate

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func schemaOf(names ...string) map[string]interface{} {
	props := map[string]interface{}{}
	for _, n := range names {
		props[n] = map[string]interface{}{"type": "string"}
	}
	return map[string]interface{}{"type": "object", "additionalProperties": false, "properties": props}
}

// moved is a Blueprint object after the catalog replaced it by version.
func moved(bp map[string]interface{}, version string, schema map[string]interface{}, inUse ...string) map[string]interface{} {
	spec := map[string]interface{}{"version": version, "visibility": "listed"}
	if schema != nil {
		spec["configSchema"] = schema
	}
	next := map[string]interface{}{"spec": spec}
	if bp != nil {
		next["status"] = bp["status"]
	}
	used := map[string]bool{}
	for _, v := range inUse {
		used[v] = true
	}
	if record, changed := Accept(next, used); changed {
		next["status"] = map[string]interface{}{AcceptedSettings: record, "phase": "kept"}
	}
	return next
}

func TestEachVersionIsJudgedByItsOwnSettings(t *testing.T) {
	bp := moved(nil, "1.0.0", schemaOf("old", "both"))
	bp = moved(bp, "2.0.0", schemaOf("new", "both"))
	for version, want := range map[string]map[string]bool{
		"1.0.0": {"old": true, "both": true, "new": false},
		"2.0.0": {"old": false, "both": true, "new": true},
	} {
		spec, ok := SpecOf(bp, version)
		if !ok || spec["version"] != version || spec["visibility"] != "listed" {
			t.Fatalf("%s: ok=%v spec=%v", version, ok, spec)
		}
		for name, offered := range want {
			schema, _ := spec["configSchema"].(map[string]interface{})
			if got := len(Unnamed(schema, map[string]interface{}{name: "x"})) == 0; got != offered {
				t.Errorf("version %s offers %s: %v, want %v", version, name, got, offered)
			}
		}
	}
	for _, unknown := range []string{"1.0.1", "", "v1.0.0", "latest"} {
		if spec, ok := SpecOf(bp, unknown); ok {
			t.Errorf("version %q is judged by %v", unknown, spec)
		}
	}
	if got := VersionNotKnown("bp-web", "1.0.1", bp); !strings.Contains(got, "1.0.1") || !strings.Contains(got, "holds version 2.0.0") {
		t.Error(got)
	}
}

// A version that offered nothing by a schema does not borrow the next one's.
func TestAVersionWithoutASchemaHasNone(t *testing.T) {
	bp := moved(moved(nil, "1.0.0", nil), "2.0.0", schemaOf("new"))
	spec, ok := SpecOf(bp, "1.0.0")
	if _, has := spec["configSchema"]; !ok || has {
		t.Errorf("ok=%v spec=%v", ok, spec)
	}
}

func TestTheRecordSettlesAndJoinsEqualSchemas(t *testing.T) {
	bp := moved(moved(moved(nil, "1.0.0", schemaOf("a")), "1.0.1", schemaOf("a")), "1.1.0", schemaOf("b"))
	if record, changed := Accept(bp, nil); changed {
		t.Errorf("a second pass changes the record: %v", record)
	}
	if n := len(accepted(bp)); n != 2 {
		t.Errorf("%d entries for two schemas", n)
	}
	if got := AcceptedVersions(bp); !reflect.DeepEqual(got, []string{"1.0.0", "1.0.1", "1.1.0"}) {
		t.Errorf("versions %v", got)
	}
	// The same version with another schema: the last accepted one counts.
	bp = moved(bp, "1.1.0", schemaOf("c"))
	bp = moved(bp, "1.2.0", schemaOf("d"))
	spec, _ := SpecOf(bp, "1.1.0")
	if !reflect.DeepEqual(spec["configSchema"], schemaOf("c")) || len(AcceptedVersions(bp)) != 4 {
		t.Errorf("1.1.0 is %v in %v", spec["configSchema"], AcceptedVersions(bp))
	}
}

// The record is bounded, and a version an Application runs never falls out.
func TestAVersionInUseStaysInTheRecord(t *testing.T) {
	bp := moved(nil, "0.0.0", schemaOf("first"))
	for i := 1; i <= 3*keptVersions; i++ {
		bp = moved(bp, fmt.Sprintf("0.0.%d", i), schemaOf(fmt.Sprintf("s%d", i)), "0.0.0")
	}
	got := AcceptedVersions(bp)
	if len(got) != keptVersions+2 {
		t.Errorf("%d versions: %v", len(got), got)
	}
	if spec, ok := SpecOf(bp, "0.0.0"); !ok || !reflect.DeepEqual(spec["configSchema"], schemaOf("first")) {
		t.Errorf("the version in use: ok=%v %v", ok, spec)
	}
}

func TestAnObjectWithoutAVersionRecordsNothing(t *testing.T) {
	if _, changed := Accept(map[string]interface{}{"spec": map[string]interface{}{}}, nil); changed {
		t.Error("recorded")
	}
	if _, changed := Accept(map[string]interface{}{}, nil); changed {
		t.Error("recorded")
	}
}
