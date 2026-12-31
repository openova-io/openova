package pivot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// openedTfvars are the variables of a run that opened a range for the parent.
func openedTfvars(t *testing.T, raw []byte) []byte {
	t.Helper()
	var doc map[string]interface{}
	must(t, json.Unmarshal(raw, &doc))
	doc["provisioner_cidrs"], doc["admin_cidrs"] = []string{"192.0.2.10/32"}, []string{"198.51.100.0/24"}
	b, err := json.Marshal(doc)
	must(t, err)
	return b
}

// lists is the parent's address list in the JSON variables raw.
func parentList(t *testing.T, raw string) string {
	t.Helper()
	var doc map[string]json.RawMessage
	must(t, json.Unmarshal([]byte(raw), &doc))
	return string(doc["provisioner_cidrs"])
}

// Once a cloud is read as closed for the parent, a later plan of it, here with
// another key of the owner, does not open the port again, and neither do the
// variables the Sovereign keeps. Before that both are the ones of the creation.
func TestALaterPlanDoesNotOpenAClosedCloudForTheParent(t *testing.T) {
	w := twoClouds(t)
	w.addCustody(map[string][]byte{
		awsFolder + varsName:                      openedTfvars(t, awsTfvars()),
		awsFolder + "tofu-state/edge/" + varsName: openedTfvars(t, awsTfvars()),
	})
	kept := func() []string {
		out := []string{parentList(t, string(w.plans[awsKeyName].vars))}
		for _, name := range []string{"sovereign-base-r1", "sovereign-base-r1-edge"} {
			v, _ := w.kv[GroupInputsPath(name)]["variables"].(string)
			out = append(out, parentList(t, v))
		}
		return out
	}
	_, err := w.run()
	must(t, err)
	if got := kept(); !slices.Equal(got, []string{`["192.0.2.10/32"]`, `["192.0.2.10/32"]`, `["192.0.2.10/32"]`}) {
		t.Errorf("before the release: %q", got)
	}
	group := CloudGroup{Name: "r1", Provider: "aws"}
	w.status()[AccessClosedKey(&group)] = "true"
	raw := map[string]interface{}{}
	for k, v := range awsOwnFix {
		raw[k] = v
	}
	w.kv[OwnKeyPath("aws")] = map[string]interface{}{"credentials": raw}
	_, err = w.run()
	must(t, err)
	if got := kept(); w.plans[awsKeyName].n != 2 || !slices.Equal(got, []string{`[]`, `[]`, `[]`}) {
		t.Errorf("after it, plan %d: %q", w.plans[awsKeyName].n, got)
	}
}

// The same for the first cloud, which the gate plans by itself.
func TestAPlanOfTheFirstCloudDoesNotOpenItForTheParentOnceClosed(t *testing.T) {
	for closed, want := range map[string]string{"": `["192.0.2.10/32"]`, "true": `[]`} {
		w := newWorld(t, "huawei", "supplied")
		w.setOwnKey(ownKeyFix)
		w.addCustody(map[string][]byte{varsName: openedTfvars(t, custodyTfvars())})
		w.status()[AccessClosedKey(nil)] = closed
		_, err := w.run()
		must(t, err)
		if got := parentList(t, string(w.plans[stateKey].vars)); got != want {
			t.Errorf("closed %q: the plan opens %s, want %s", closed, got, want)
		}
	}
}

func TestParentRangesLeaveTheOwnersOut(t *testing.T) {
	got, err := ParentRanges(
		[]byte(`{"provisioner_cidrs":["192.0.2.11/32","198.51.100.0/24"],"admin_cidrs":["198.51.100.0/24"]}`),
		[]byte(`{"provisioner_cidrs":["192.0.2.10/32","192.0.2.11/32"]}`), []byte(`{}`))
	if err != nil || !slices.Equal(got, []string{"192.0.2.10/32", "192.0.2.11/32"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{`[]`, `{"provisioner_cidrs":"192.0.2.10/32"}`, `{"admin_cidrs":["x"]}`} {
		if got, err := ParentRanges([]byte(bad)); err == nil {
			t.Errorf("%s: %v and no error", bad, got)
		}
	}
}

func TestClosedInputsChangeTheOneListOnly(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":12345678901234567890,"provisioner_cidrs":["192.0.2.10/32"]}`: `{"a":12345678901234567890,"provisioner_cidrs":[]}`,
		`{"provisioner_cidrs":[], "a":1}`:                                  `{"provisioner_cidrs":[], "a":1}`,
		`{"a": 1}`:                                                         `{"a": 1}`,
	} {
		if got, err := ClosedInputs([]byte(in)); err != nil || string(got) != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	if _, err := ClosedInputs([]byte(`null`)); err == nil {
		t.Error("null is no variables")
	}
}

func TestRunVariablesNameTheMissingFile(t *testing.T) {
	files := map[string][]byte{varsName: []byte("{}"), "tofu-state/u/terraform.tfstate": []byte("{}")}
	if _, _, err := RunVariables(files, ""); err == nil || !strings.Contains(err.Error(), "tofu-state/u/"+varsName) {
		t.Errorf("a unit without variables: %v", err)
	}
	files["tofu-state/u/"+varsName] = []byte(`{"a":1}`)
	if base, units, err := RunVariables(files, ""); err != nil || string(base) != "{}" || len(units) != 1 || string(units["u"]) != `{"a":1}` {
		t.Errorf("%s %v %v", base, units, err)
	}
	if _, _, err := RunVariables(files, "dep~r1/"); err == nil {
		t.Error("a cloud without variables is no error")
	}
}
