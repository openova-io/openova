package cloudwatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

var noon = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func entry(t *testing.T, r Record) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A run that has no plan to hold against the begin of the watch keeps it, and a
// plan brings its own; the last difference stays in both cases.
func TestTheBeginOfTheWatchIsKept(t *testing.T) {
	diff := []Change{{"aws_vpc.this", "changed in place"}}
	begins := []Begin{{State: "s1", Since: Stamp(noon), Stood: map[string]map[string]string{"aws_route_table.a": {"route": "0011"}, "aws_vpc.b": {"tags": "22"}}}}
	a := Record{Cloud: "r1", Provider: "aws", Result: Difference, Changes: diff, Begins: begins, WatchedSince: Stamp(noon)}.Next(nil, noon)
	if a.Stood() != 2 {
		t.Errorf("%d resources stood, want 2", a.Stood())
	}
	b := Record{Cloud: "r1", Provider: "aws", Result: NotKnown, Reason: "x"}.Next(&a, noon.Add(time.Hour))
	if b.WatchedSince != Stamp(noon) || len(b.Begins) != 1 || b.LastDifference.At != Stamp(noon) {
		t.Errorf("a plan that failed: %+v", b)
	}
	c := Record{Cloud: "r1", Provider: "aws", Result: NoChange, WatchedSince: Stamp(noon.Add(2 * time.Hour)), Begins: []Begin{{State: "s2"}}}.Next(&b, noon.Add(2*time.Hour))
	if c.WatchedSince != Stamp(noon.Add(2*time.Hour)) || c.Begins[0].State != "s2" || c.LastDifference == nil || c.LastDifference.Changes[0] != diff[0] {
		t.Errorf("a watch that began again: %+v", c)
	}
	if d := (Record{Cloud: "r1", Provider: "aws", Result: Difference, Changes: diff}).Next(&c, noon); d.WatchedSince != "" || d.Begins != nil {
		t.Errorf("a plan without a begin took over the one before: %+v", d)
	}
	if f := (Record{Cloud: "r1", Provider: "hetzner", Result: NotKnown}).Next(&c, noon); f.WatchedSince != "" || f.Begins != nil || f.LastDifference != nil {
		t.Errorf("a cloud of another provider took over the watch of the one before: %+v", f)
	}
}

func TestARecordNamesAtMostSoManyResources(t *testing.T) {
	var all []Change
	for i := range MaxChanges + 7 {
		all = append(all, Change{fmt.Sprintf("x.y[%d]", i), "changed in place"})
	}
	r := Record{Cloud: First, Provider: "huawei", Result: Difference, Changes: all}.Next(nil, noon)
	if len(r.Changes) != MaxChanges || r.More != 7 || r.LastDifference.More != 7 {
		t.Errorf("%d named, %d more", len(r.Changes), r.More)
	}
}

// Whatever a reader cannot rely on is not known, never no change.
func TestReadNeverTakesAnEntryItCannotRelyOnForNoChange(t *testing.T) {
	good := Record{Cloud: First, Provider: "huawei", Result: NoChange, CheckedAt: Stamp(noon.Add(-time.Hour))}
	old, ahead := good, good
	old.CheckedAt, ahead.CheckedAt = Stamp(noon.Add(-TooOld-time.Minute)), Stamp(noon.Add(time.Hour))
	for name, c := range map[string]struct {
		data map[string]string
		want Result
		why  string
	}{
		"fresh":              {map[string]string{First: entry(t, good)}, NoChange, ""},
		"none yet":           {nil, NotKnown, "has not recorded"},
		"emptied":            {map[string]string{First: ""}, NotKnown, "has not recorded"},
		"too old":            {map[string]string{First: entry(t, old)}, NotKnown, "too long ago"},
		"from the future":    {map[string]string{First: entry(t, ahead)}, NotKnown, "not come yet"},
		"no JSON":            {map[string]string{First: "{"}, NotKnown, "no record"},
		"another result":     {map[string]string{First: `{"cloud":"first","result":"fine","checkedAt":"2026-12-06T11:00:00Z"}`}, NotKnown, "which is none"},
		"another cloud's":    {map[string]string{First: strings.Replace(entry(t, good), `"first"`, `"r1"`, 1)}, NotKnown, "another cloud"},
		"no time":            {map[string]string{First: `{"cloud":"first","result":"no-change"}`}, NotKnown, "when"},
		"a nameless finding": {map[string]string{First: `{"cloud":"first","result":"difference","checkedAt":"2026-12-06T11:00:00Z"}`}, NotKnown, "names no resource"},
	} {
		got := Read(c.data, noon)
		if len(got) != 1 || got[0].Cloud != First || got[0].Result != c.want || !strings.Contains(got[0].Reason, c.why) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A cloud that left the list of clouds keeps its entry, with the reason however
// old it is, and is never no change.
func TestACloudThatLeftStaysNamed(t *testing.T) {
	diff := []Change{{"aws_vpc.this", "changed in place"}}
	was := Record{Cloud: "r1", Provider: "aws", Result: NoChange}.Next(nil, noon)
	was = Record{Cloud: "r1", Provider: "aws", Result: Difference, Changes: diff, WatchedSince: Stamp(noon), Begins: []Begin{{State: "s1"}}}.Next(&was, noon.Add(time.Hour))
	left := was.Left(noon.Add(2 * time.Hour)).Left(noon.Add(3 * time.Hour))
	got := Read(map[string]string{First: entry(t, Record{Cloud: First, Result: NoChange, CheckedAt: Stamp(noon)}), "r1": entry(t, left)}, noon.Add(40*TooOld))[1]
	if got.Result != NotKnown || len(got.Changes) != 0 || got.WatchedSince != "" || got.Begins != nil || got.LastDifference == nil ||
		!strings.Contains(got.Reason, "not watched since "+Stamp(noon.Add(2*time.Hour))) || !strings.Contains(got.Reason, Stamp(noon.Add(time.Hour))+" (difference)") {
		t.Errorf("%+v", got)
	}
	// An entry nobody wrote as such is no way around the age of a plan.
	odd := Record{Cloud: First, Result: NoChange, CheckedAt: Stamp(noon), LeftAt: Stamp(noon)}
	if got := Read(map[string]string{First: entry(t, odd)}, noon.Add(2*TooOld))[0]; got.Result != NotKnown {
		t.Errorf("%+v", got)
	}
}

func TestReadNamesTheFirstCloudFirst(t *testing.T) {
	data := map[string]string{}
	for _, c := range []string{"a1", First, "r2", "r1"} {
		data[c] = entry(t, Record{Cloud: c, Provider: "x", Result: NoChange, CheckedAt: Stamp(noon)})
	}
	var order []string
	for _, r := range Read(data, noon) {
		order = append(order, r.Cloud)
	}
	if strings.Join(order, " ") != "first a1 r1 r2" {
		t.Errorf("order %v", order)
	}
}
