package pivot

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
)

// schemaFix is what the providers of the fixture's two clouds say of their types.
const schemaFix = `{"provider_schemas":{
"aws":{"resource_schemas":{"aws_security_group":{"block":{"attributes":{"ingress":{"optional":true,"computed":true},"arn":{"computed":true}}}},
"aws_route":{"block":{"attributes":{"gateway_id":{"optional":true}}}}}},
"huaweicloud":{"resource_schemas":{"huaweicloud_networking_secgroup":{"block":{"attributes":{"tags":{"optional":true},"rules":{"computed":true},"updated_at":{"computed":true}}}}}}}}`

// driftShow is a plan that changes nothing and lists the resource at address as
// changed at the cloud from before to after.
func driftShow(address, before, after string) string {
	kind, _, _ := strings.Cut(address, ".")
	return `{"errored":false,"resource_changes":[{"address":"` + address + `","change":{"actions":["no-op"]}}],"resource_drift":[{"address":"` + address +
		`","type":"` + kind + `","change":{"actions":["update"],"before":` + before + `,"after":` + after + `}}]}`
}

// listDrift lets the plan of each state list a drift and exit 0.
func (w *watchWorld) listDrift(shows map[string]string) { w.shows, w.exitsZero = shows, true }

// realPlans are plans OpenTofu and a cloud's own provider made against a
// stand-in for that cloud's API, one for each thing done by hand: "bare" is the
// cloud as the state has it, "calm" the same after the module made its separate
// rule and route, and the others are "calm" with a change.
func realPlans(t *testing.T) (map[string]block, map[string]json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "watch-plans.json"))
	must(t, err)
	var doc struct {
		Schemas json.RawMessage
		Plans   map[string]json.RawMessage
	}
	must(t, json.Unmarshal(raw, &doc))
	kinds, err := parseSchemas(doc.Schemas)
	must(t, err)
	return kinds, doc.Plans
}

// Each change by hand on a real cloud's resource is a difference with its
// address and its attribute, although most of the plans exit 0. What stood when
// the watch began is none, nor is what moves without a hand.
func TestTheWatchSeesWhatAHandChanged(t *testing.T) {
	look := func(scene string) seen {
		return realLook(t, "s1", scene)
	}
	_, begins, since := compare([]seen{look("calm")}, nil, "t0")
	if since != "t0" || len(begins) != 1 || len(begins[0].Stood) != 2 || begins[0].Stood["aws_security_group.region"]["ingress"] == "" || begins[0].Stood["aws_route_table.public"]["route"] == "" {
		t.Fatalf("the begin lists %+v", begins)
	}
	prev := &cloudwatch.Record{Begins: begins}
	group, table, left := "aws_security_group.region ", "aws_route_table.public ", leftAsIs+atTheCloud
	for scene, want := range map[string]string{
		"calm":            "",
		"calm port":       group + left + "ingress",
		"calm route":      table + left + "route",
		"calm port route": table + left + "route; " + group + left + "ingress",
		"calm policy":     "aws_iam_role.node " + left + "managed_policy_arns",
		"calm stopped":    "aws_instance.cp " + left + "instance_state",
		"calm tag":        group + "changed in place" + atTheCloud + "tags, tags_all",
		"calm hop":        table + left + "route", // to a machine, as the platform's own, and outside the pods' range
		"calm userpolicy": "aws_iam_user_policy_attachments_exclusive.obj changed in place" + atTheCloud + "policy_arns",
		"calm userinline": "aws_iam_user_policies_exclusive.obj changed in place" + atTheCloud + "policy_names",
		"calm node":       "", // the route the cloud controller writes for a node
		"calm volume":     "",
		"calm moved":      "",
		"bare":            "",
	} {
		changes, _, _ := compare([]seen{look(scene)}, prev, "t1")
		var said []string
		for _, c := range changes {
			said = append(said, c.Address+" "+c.Action)
		}
		if got := strings.Join(said, "; "); got != want {
			t.Errorf("%s: %q, want %q", scene, got, want)
		}
	}
	// The port was open before the watch began: the record says so, once.
	_, begins, _ = compare([]seen{look("calm port")}, nil, "t0")
	if changes, _, _ := compare([]seen{look("calm port")}, &cloudwatch.Record{Begins: begins}, "t1"); len(changes) != 0 {
		t.Errorf("what stood at the begin is a difference later: %v", changes)
	}
	if changes, _, _ := compare([]seen{look("calm")}, &cloudwatch.Record{Begins: begins}, "t1"); len(changes) != 1 {
		t.Errorf("a port that stood open and was closed by hand: %v", changes)
	}
}

// The run holds drift against the begin of the watch on either cloud, at exit 0
// and at exit 2 alike, and the record names what stood without any value.
func TestAWatchNamesDriftThatCameAfterItsBegin(t *testing.T) {
	const firewall, group, port = "huaweicloud_networking_secgroup.main", "aws_security_group.main", "0.0.0.0/22"
	w := watchedWorld(t, twoClouds(t))
	w.packs["huawei"] = map[string]string{"pack.yaml": packFile(t, "huawei", "pack.yaml")}
	stood := map[string]string{
		stateKey:   driftShow(firewall, `{"tags":{},"rules":[],"updated_at":"1"}`, `{"tags":{},"rules":["a","b"],"updated_at":"2"}`),
		awsKeyName: driftShow(group, `{"ingress":[],"arn":"x"}`, `{"ingress":["443"],"arn":"x"}`),
	}
	w.listDrift(stood)
	ev, err := w.watch()
	must(t, err)
	for cloud, want := range map[string][2]string{cloudwatch.First: {firewall, "rules"}, "r1": {group, "ingress"}} {
		r := w.want(cloud, cloudwatch.NoChange, "")
		if r.WatchedSince != r.CheckedAt || r.Stood() != 1 || len(r.Begins[0].Stood[want[0]]) != 1 || r.Begins[0].Stood[want[0]][want[1]] == "" {
			t.Errorf("%s does not say what stood when its watch began: %+v", cloud, r.Begins)
		}
	}
	if !strings.Contains(ev[0], "1 resources already stood changed at the cloud at the first look") {
		t.Errorf("evidence %q", ev)
	}
	since := w.found("r1").WatchedSince

	// The same list in another order and a time the cloud set are no difference.
	w.listDrift(map[string]string{stateKey: driftShow(firewall, `{"tags":{},"rules":[],"updated_at":"1"}`, `{"tags":null,"rules":["b","a"],"updated_at":"3"}`), awsKeyName: stood[awsKeyName]})
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NoChange, "")
	w.want("r1", cloudwatch.NoChange, "")

	// A tag on the first cloud, a port on the further one.
	w.listDrift(map[string]string{stateKey: driftShow(firewall, `{"tags":{},"rules":[]}`, `{"tags":{"by":"hand"},"rules":["a","b"]}`),
		awsKeyName: driftShow(group, `{"ingress":[]}`, `{"ingress":["443","`+port+`"]}`)})
	_, err = w.watch()
	must(t, err)
	if r := w.want(cloudwatch.First, cloudwatch.Difference, firewall+" "+leftAsIs+atTheCloud+"tags;"); len(r.Changes) != 1 {
		t.Errorf("the first cloud names %v", r.Changes)
	}
	if r := w.want("r1", cloudwatch.Difference, group+" "+leftAsIs+atTheCloud+"ingress;"); r.WatchedSince != since {
		t.Error("a difference ended the watch")
	}
	for _, entry := range w.cms["catalyst/cloud-watch"] {
		if strings.Contains(entry, port) || strings.Contains(entry, `"by"`) {
			t.Errorf("the record holds a value of the cloud: %s", entry)
		}
	}

	// A rule on the first cloud, and on the further one a plan that exits 2 for
	// an output alone: what stood is no difference there either.
	w.nothingDiffers()
	output := `,"output_changes":{"x":{"actions":["update"]}}}`
	w.planExit = 2
	w.shows = map[string]string{stateKey: strings.TrimSuffix(driftShow(firewall, `{"rules":[]}`, `{"rules":["a","b","c"]}`), "}") + output,
		awsKeyName: strings.TrimSuffix(stood[awsKeyName], "}") + output}
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.Difference, firewall+" "+leftAsIs+atTheCloud+"rules;")
	w.want("r1", cloudwatch.NoChange, "")
}

// An apply writes another state: the watch of that state begins again with what
// then stands and the other states keep their begin. What somebody changed at
// the cloud and the apply left is a difference still.
func TestAnApplyBeginsTheWatchOfItsStateAgain(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	_, err := w.watch()
	must(t, err)
	begin := w.found("r1").Begins
	if len(begin) != 2 || begin[0].Unit != "" || begin[1].Unit != "edge" {
		t.Fatalf("the begins of a cloud with a unit: %+v", begin)
	}
	open := driftShow("aws_security_group.main", `{"ingress":[]}`, `{"ingress":["22"]}`)
	w.listDrift(map[string]string{awsKeyName: open})
	_, err = w.watch()
	must(t, err)
	w.want("r1", cloudwatch.Difference, "aws_security_group.main")

	w.buckets[awsKeyName] = stateDoc(awsLineage, 6, 2)
	_, err = w.watch()
	must(t, err)
	r := w.want("r1", cloudwatch.Difference, "aws_security_group.main "+keptBy+"ingress;")
	if r.Stood() != 1 || r.Begins[0].State == begin[0].State || r.Begins[0].Since != r.CheckedAt || r.WatchedSince != r.CheckedAt {
		t.Errorf("the watch did not begin again after an apply: %+v", r)
	}
	if r.Begins[1].Since != begin[1].Since || r.Begins[1].State != begin[1].State {
		t.Errorf("the apply of the base began the watch of the unit again: %+v", r.Begins[1])
	}

	// After an apply that leaves a declared change the watch waits for its time.
	// What stands is taken all the same, so the port is named once, as kept.
	w.buckets[awsKeyName] = stateDoc(awsLineage, 7, 2)
	w.exitsZero = false
	w.shows = map[string]string{awsKeyName: strings.Replace(open, `"resource_changes":[`, `"resource_changes":[{"address":"aws_vpc.this","change":{"actions":["update"]}},`, 1)}
	_, err = w.watch()
	must(t, err)
	r = w.want("r1", cloudwatch.Difference, "aws_security_group.main "+keptBy+"ingress; aws_vpc.this changed in place;")
	if r.WatchedSince != "" || len(r.Begins) != 2 || r.Begins[0].Since != "" || r.Stood() != 1 || r.Begins[1].Since == "" {
		t.Errorf("a plan with a change began the watch: %+v", r)
	}
}

// realLook is the plan of a scene a real OpenTofu and provider made, on a state.
func realLook(t *testing.T, state, scene string) seen {
	t.Helper()
	kinds, plans := realPlans(t)
	rules, err := packRules(filepath.Join(repoRoot, "infra", "providers", "aws"))
	must(t, err)
	exit := 0
	if strings.Contains(scene, "tag") || strings.Contains(scene, "user") || strings.Contains(scene, "fresh") {
		exit = 2 // the module declares these
	}
	declared, err := changesOf(exit, plans[scene])
	must(t, err)
	ds, err := driftOf(plans[scene])
	must(t, err)
	prints, err := fingerprints(ds, kinds, rules, []byte(state))
	must(t, err)
	undone, err := undoneBy(plans[scene])
	must(t, err)
	markUndone(prints, undone)
	waits, err := (&pivot{red: &redactor{}}).waitsOf(plans[scene], prints, []byte(state))
	must(t, err)
	return seen{state: state, declared: declared, drift: prints, waits: waits}
}

// A port opened by hand, an apply that changes nothing, and a plan that lists
// nothing any more: the port is a difference until an owner accepts it, and the
// next one that somebody opens is a difference again.
func TestAnApplyDoesNotEndADifference(t *testing.T) {
	p := &pivot{red: &redactor{}}
	n := 0
	var rec *cloudwatch.Record
	look := func(state, scene string) string {
		n++
		now := "t" + strconv.Itoa(n)
		rec = p.accept(rec, now)
		r := cloudwatch.Record{}
		plans := []seen{realLook(t, state, scene)}
		r.Changes, r.Begins, r.WatchedSince = compare(plans, rec, now)
		r.Open, r.Kept = carry(plans, r.Begins, rec, now)
		r.Changes = withKept(r.Changes, r.Kept)
		if rec != nil {
			r.Accepted = rec.Accepted
		}
		rec = &r
		var said []string
		for _, c := range r.Changes {
			said = append(said, c.Address+" "+c.Action)
		}
		return strings.Join(said, "; ")
	}
	want := func(state, scene, want string) {
		t.Helper()
		if got := look(state, scene); got != want {
			t.Fatalf("look %d, %s on %s: %q, want %q", n, scene, state, got, want)
		}
	}
	const group, table = "aws_security_group.region ", "aws_route_table.public "
	open, kept := group+leftAsIs+atTheCloud+"ingress", group+keptBy+"ingress"
	want("s1", "calm", "")
	want("s1", "calm port", open)
	want("s2", "bare", kept) // the plan after an apply with nothing changed lists no drift
	want("s2", "bare", kept)
	want("s3", "bare", kept) // another apply
	if rec.Kept[0].Since != "t2" {
		t.Errorf("the port is said to be open since %s", rec.Kept[0].Since)
	}
	rec.Accept = &cloudwatch.Accept{By: " an  owner "}
	want("s3", "bare", "")
	want("s3", "bare", "")
	if a := rec.Accepted; len(a) != 1 || a[0].By != "an owner" || a[0].At != "t6" || len(a[0].Changes) != 1 || a[0].Changes[0] != (cloudwatch.Change{Address: "aws_security_group.region", Action: "ingress"}) {
		t.Errorf("the record does not say who accepted what: %+v", a)
	}
	want("s3", "calm port", table+leftAsIs+atTheCloud+"route; "+open)

	// Accepted before an apply: it stands, and only something other is named.
	rec = nil
	want("s1", "calm", "")
	want("s1", "calm port", open)
	rec.Accept = &cloudwatch.Accept{By: "  "}
	want("s1", "calm port", open) // nobody accepted
	rec.Accept = &cloudwatch.Accept{By: "an owner"}
	want("s1", "calm port", "")
	want("s1", "calm port route", table+leftAsIs+atTheCloud+"route")
	want("s2", "bare", table+keptBy+"route")

	// What the module declares otherwise is taken back by the apply.
	rec = nil
	want("s1", "calm", "")
	tagged := realLook(t, "s1", "calm tag")
	for i := range tagged.drift {
		tagged.drift[i].undone = nil
	}
	plans := []seen{tagged}
	undone, err := undoneBy([]byte(`{"resource_changes":[{"address":"aws_security_group.region","change":{"actions":["update"],
		"before":{"tags":{"by":"hand"},"ingress":["22"],"tags_all":{"by":"hand"}},"after":{"tags":{},"ingress":["22"]}}}]}`))
	must(t, err)
	if u := undone["aws_security_group.region"]; !u["tags"] || !u["tags_all"] || u["ingress"] {
		t.Fatalf("an apply would change %v", u)
	}
	if o, _ := carry(plans, rec.Begins, rec, "t"); len(o) != 1 {
		t.Fatalf("the tag is no change at the cloud: %+v", o)
	}
	for i := range tagged.drift {
		tagged.drift[i].undone = undone[tagged.drift[i].address]
	}
	if o, _ := carry(plans, rec.Begins, rec, "t"); len(o) != 0 {
		t.Errorf("a tag the apply takes back is open after it: %+v", o)
	}
}

// A plan that holds a declared change is the first one of a state: a port that
// somebody opens after it stays a difference when the declared change goes away
// without an apply, and only the time of the begin waits for that.
func TestAPortStaysNamedWhenADeclaredChangeGoes(t *testing.T) {
	const group, vpc = "aws_security_group.region ", "aws_vpc.this changed in place"
	port := group + leftAsIs + atTheCloud + "ingress"
	p := &pivot{red: &redactor{}}
	n := 0
	var rec *cloudwatch.Record
	want := func(state, scene string, declares bool, want string) {
		t.Helper()
		n++
		now := "t" + strconv.Itoa(n)
		rec = p.accept(rec, now)
		s := realLook(t, state, scene)
		if declares {
			s.declared = append(s.declared, cloudwatch.Change{Address: "aws_vpc.this", Action: "changed in place"})
		}
		r := cloudwatch.Record{}
		r.Changes, r.Begins, r.WatchedSince = compare([]seen{s}, rec, now)
		r.Open, r.Kept = carry([]seen{s}, r.Begins, rec, now)
		r.Changes = withKept(r.Changes, r.Kept)
		rec = &r
		var said []string
		for _, c := range r.Changes {
			said = append(said, c.Address+" "+c.Action)
		}
		if got := strings.Join(said, "; "); got != want {
			t.Fatalf("look %d, %s on %s: %q, want %q", n, scene, state, got, want)
		}
	}
	want("s1", "calm", false, "")
	want("s2", "calm", true, vpc) // an apply left a declared change
	want("s2", "calm port", true, port+"; "+vpc)
	if rec.WatchedSince != "" {
		t.Errorf("the watch began at %s with a declared change", rec.WatchedSince)
	}
	want("s2", "calm port", false, port) // the declared change is gone, nobody applied
	if rec.WatchedSince != "t4" || len(rec.Open) != 1 || rec.Open[0].Since != "t3" {
		t.Errorf("since %q, open %+v", rec.WatchedSince, rec.Open)
	}
	want("s2", "calm port", false, port)
	want("s2", "calm port", true, port+"; "+vpc)
	if rec.WatchedSince != "t4" {
		t.Errorf("a later declared change moved the begin to %q", rec.WatchedSince)
	}
	want("s3", "bare", true, group+keptBy+"ingress; "+vpc) // an apply takes the port in and leaves the change
	want("s3", "bare", false, group+keptBy+"ingress")
	rec.Accept = &cloudwatch.Accept{By: "an owner"}
	want("s3", "bare", false, "")

	// A tag the apply would take back, found by the first plan, is named also
	// after the module declares nothing against it any more.
	s := realLook(t, "s4", "calm tag")
	for i := range s.drift {
		if s.drift[i].address == "aws_security_group.region" {
			s.drift[i].undone = map[string]bool{"tags": true, "tags_all": true}
		}
	}
	_, begins, _ := compare([]seen{s}, nil, "t0")
	s.declared = nil
	for i := range s.drift {
		s.drift[i].undone = nil
	}
	if changes, _, _ := compare([]seen{s}, &cloudwatch.Record{Begins: begins}, "t1"); len(changes) != 1 || changes[0].Action != leftAsIs+atTheCloud+"tags, tags_all" {
		t.Errorf("a tag the module no longer declares: %+v", changes)
	}
}

// The same through whole runs, up to the result the alert follows.
func TestTheAlertStaysWhenADeclaredChangeGoes(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	look := func() {
		t.Helper()
		_, err := w.watch()
		must(t, err)
	}
	look()
	w.buckets[awsKeyName] = stateDoc(awsLineage, 6, 2)
	w.secondDiffers(showOf("update", "aws_vpc.this"))
	look()
	w.want("r1", cloudwatch.Difference, "aws_vpc.this")
	open := driftShow("aws_security_group.main", `{"ingress":[]}`, `{"ingress":["22"]}`)
	w.secondDiffers(strings.Replace(open, `"resource_changes":[`, `"resource_changes":[{"address":"aws_vpc.this","change":{"actions":["update"]}},`, 1))
	look()
	w.want("r1", cloudwatch.Difference, "aws_security_group.main "+leftAsIs+atTheCloud+"ingress; aws_vpc.this")
	w.failAt = "providers" // a run in between that cannot say
	look()
	w.want("r1", cloudwatch.NotKnown, "")
	w.failAt = ""
	w.nothingDiffers()
	w.listDrift(map[string]string{awsKeyName: open})
	for range 2 {
		look()
		if r := w.want("r1", cloudwatch.Difference, "aws_security_group.main "+leftAsIs+atTheCloud+"ingress;"); len(r.Accepted) != 0 || len(r.Open) != 1 || r.WatchedSince == "" {
			t.Errorf("the record %+v", r)
		}
	}
}

// Through whole runs: the alert stays on after the apply, a plan that fails
// loses nothing, and the word of an owner is carried out at the next run.
func TestTheRecordKeepsWhatAnApplyLeft(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	look := func() {
		t.Helper()
		_, err := w.watch()
		must(t, err)
	}
	look()
	// The same resource has a port an apply leaves and a tag it takes back.
	w.shows = map[string]string{awsKeyName: `{"errored":false,"resource_changes":[{"address":"aws_security_group.main","change":{"actions":["update"],"before":{"ingress":["22"],"arn":"y"},"after":{"ingress":["22"],"arn":"x"}}}],"resource_drift":[{"address":"aws_security_group.main","type":"aws_security_group","change":{"actions":["update"],"before":{"ingress":[]},"after":{"ingress":["22"]}}}]}`}
	look()
	w.want("r1", cloudwatch.Difference, "aws_security_group.main changed in place"+atTheCloud+"ingress;")
	w.buckets[awsKeyName] = stateDoc(awsLineage, 6, 2)
	w.nothingDiffers()
	look()
	w.want("r1", cloudwatch.Difference, "aws_security_group.main "+keptBy+"ingress;")
	w.failAt = "providers"
	w.listDrift(map[string]string{awsKeyName: driftShow("aws_route.a", `{}`, `{"gateway_id":"x"}`)})
	look()
	if r := w.want("r1", cloudwatch.NotKnown, ""); len(r.Kept) != 1 {
		t.Errorf("a plan that failed loses what was kept: %+v", r)
	}
	w.failAt = ""
	w.nothingDiffers()
	look()
	r := w.want("r1", cloudwatch.Difference, keptBy)
	r.Accept = &cloudwatch.Accept{By: "an owner"}
	b, err := json.Marshal(r)
	must(t, err)
	w.cms["catalyst/cloud-watch"]["r1"] = string(b)
	w.now = w.now.Add(-cloudwatch.Every) // at once, not when the cloud is due
	look()
	if r := w.want("r1", cloudwatch.NoChange, ""); r.Accept != nil || len(r.Kept) != 0 || len(r.Accepted) != 1 {
		t.Errorf("the word of the owner was not carried out: %+v", r)
	}
}

// Drift of a unit is held against the begin of that unit.
func TestDriftOfAUnitIsNamedWithTheUnit(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	_, err := w.watch()
	must(t, err)
	w.listDrift(map[string]string{awsUnitKey: driftShow("aws_route.edge", `{"gateway_id":"a"}`, `{"gateway_id":"b"}`)})
	_, err = w.watch()
	must(t, err)
	w.want("r1", cloudwatch.Difference, "edge: aws_route.edge "+leftAsIs+atTheCloud+"gateway_id;")
}

// Drift the watch cannot judge makes the cloud not known, never no change, and
// the begin of its watch is kept.
func TestDriftThatCannotBeJudgedIsNotKnown(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	_, err := w.watch()
	must(t, err)
	since := w.found("r1").WatchedSince
	for name, show := range map[string]string{
		"has the resource type": driftShow("aws_new.a", `{}`, `{"a":"b"}`),
		"does not name it":      `{"errored":false,"resource_drift":[{"type":"aws_route","change":{"actions":["update"],"before":{},"after":{}}}]}`,
		"cannot be read":        `{"errored":false,"resource_drift":[{"address":"aws_route.a","type":"aws_route","change":{"actions":["update"],"before":{},"after":"x"}}]}`,
	} {
		w.listDrift(map[string]string{awsKeyName: show})
		_, err = w.watch()
		must(t, err)
		if r := w.want("r1", cloudwatch.NotKnown, name); r.WatchedSince != since || len(r.Begins) != 2 {
			t.Errorf("%s: the begin of the watch is lost: %+v", name, r)
		}
	}
	w.listDrift(map[string]string{stateKey: driftShow("huaweicloud_networking_secgroup.main", `{}`, `{"tags":{"a":"b"}}`)})
	w.failAt = "providers"
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NotKnown, "tofu providers schema exited 1")
}

// What a fingerprint holds, by the schema and by the pack.
func TestFingerprints(t *testing.T) {
	kinds, err := parseSchemas([]byte(`{"provider_schemas":{"p":{"resource_schemas":{"m":{"block":{
		"attributes":{"name":{"required":true},"size":{"optional":true},"count_used":{"computed":true},"power":{"computed":true},"disks":{"optional":true}},
		"block_types":{"root":{"block":{"attributes":{"gb":{"optional":true},"id":{"computed":true}}}}}}}}}}}`))
	must(t, err)
	rules := watchRules{AlsoCompared: map[string][]string{"m": {"power"}}, MovesByItself: map[string]map[string]itemRule{"m": {"disks": nil}}}
	before := `{"name":"a","size":1,"count_used":1,"power":"on","disks":["a"],"root":[{"gb":20,"id":"x"}]}`
	prints := func(after, key, previous string) map[string]string {
		t.Helper()
		ds, err := driftOf([]byte(`{"resource_drift":[{"address":"m.a","previous_address":"` + previous + `","type":"m","change":{"actions":["update"],"before":` + before + `,"after":` + after + `}}]}`))
		must(t, err)
		got, err := fingerprints(ds, kinds, rules, []byte(key))
		must(t, err)
		if len(got) == 0 {
			return nil
		}
		return got[0].prints
	}
	for name, c := range map[string]struct{ after, want string }{
		"one the module sets":        {strings.Replace(before, `"a"`, `"b"`, 1), "name"},
		"a whole number":             {strings.Replace(before, `"size":1`, `"size":9007199254740993`, 1), "size"},
		"a counter of the cloud":     {strings.Replace(before, `"count_used":1`, `"count_used":2`, 1), ""},
		"the state of a machine":     {strings.Replace(before, `"on"`, `"off"`, 1), "power"},
		"one the platform moves":     {strings.Replace(before, `["a"]`, `["a","b"]`, 1), ""},
		"set in a block":             {strings.Replace(before, `"gb":20`, `"gb":30`, 1), "root"},
		"set by the cloud in one":    {strings.Replace(before, `"id":"x"`, `"id":"y"`, 1), ""},
		"two of them":                {`{"name":"b","power":"off"}`, "name power"},
		"gone at the cloud":          {"null", goneMark},
		"nothing that counts at all": {before, ""},
	} {
		got := strings.Join(slices.Sorted(maps.Keys(prints(c.after, "k", ""))), " ")
		if name == "two of them" {
			got = strings.ReplaceAll(strings.ReplaceAll(got, " root", ""), " size", "")
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	off := strings.Replace(before, `"on"`, `"off"`, 1)
	if prints(off, "k", "")["power"] == prints(off, "other", "")["power"] {
		t.Error("a print is made without the key of the state")
	}
	if prints(off, "k", "")["power"] == prints(strings.Replace(before, `"on"`, `"gone"`, 1), "k", "")["power"] {
		t.Error("two values have one print")
	}
	if prints(off, "k", "m.b")["power"] != printOf([]byte("k"), "m.b", "power", `"off"`) {
		t.Error("a resource the module renamed is not held against its former address")
	}
}

// The attributes a pack names exist in no fixture alone: every pack that stands
// for a cloud whose machines can be stopped compares their state, and every one whose provider
// lets no module set the rules of a firewall or the routes of a network, those.
func TestThePacksRulesAreRead(t *testing.T) {
	for _, want := range [][3]string{
		{"aws_instance", "instance_state", "aws"}, {"hcloud_server", "status", "hetzner"}, {"huaweicloud_compute_instance", "status", "huawei"},
		{"huaweicloud_networking_secgroup", "rules", "huawei"}, {"huaweicloud_vpc", "routes", "huawei"},
	} {
		r, err := packRules(filepath.Join(repoRoot, "infra", "providers", want[2]))
		must(t, err)
		if !slices.Contains(r.AlsoCompared[want[0]], want[1]) {
			t.Errorf("%v: %+v", want, r)
		}
	}
	if r, err := packRules(t.TempDir()); err != nil || r.AlsoCompared != nil {
		t.Errorf("a pack without the file: %v, %v", r, err)
	}
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte("spec: ["), 0o600))
	if _, err := packRules(dir); err == nil {
		t.Error("a pack.yaml that is none has rules")
	}
}
