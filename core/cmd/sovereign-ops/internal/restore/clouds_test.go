package restore

import (
	"os"
	"strings"
	"testing"
)

const farDoc = `{"version":4,"serial":5,"lineage":"far","resources":[{"mode":"managed","type":"aws_vpc","name":"main","instances":[{}]}]}`

// takenOver makes the estate one on two clouds whose second one, with the
// bootstrap unit access, the ownership pivot has taken over: both its states are
// in the bucket, and the owner exported the variables of each.
func takenOver(t *testing.T, e *estate) {
	twoClouds("")(t, e)
	write(t, e.at("providers/aws/pack.yaml"), "spec:\n  bootstrapUnits: [access]\n")
	write(t, e.at("providers/aws/day2/access/main.tf"), "# a unit of the second cloud\n")
	write(t, e.at("inputs/sovereign-base-r1-inputs.json"), `{"sovereign_fqdn":"`+ownerFQDN+`"}`)
	write(t, e.at("inputs/sovereign-base-r1-access-inputs.json"), `{}`)
	e.s.pulls["sovereign-base-r1"], e.s.pulls["sovereign-base-r1-access"] = farDoc, farDoc
}

// The command destroys every cloud through the Sovereign's own states: the
// second one first, its unit before its base, each in its provider's module and
// with its own var-file alone, then the first cloud as before.
func TestDecommissionDestroysEveryCloud(t *testing.T) {
	e := newEstate(t)
	takenOver(t, e)
	ev, err := e.run()
	if err != nil {
		t.Fatalf("decommission: %v (evidence %q)", err, ev)
	}
	if got := strings.Join(destroyed(e.s.calls), " "); got != "access aws nodepool provisioner-access huawei" {
		t.Errorf("destroyed in %q", got)
	}
	calls := "\n" + strings.Join(e.s.calls, "\n") + "\n"
	for _, want := range []string{
		"access: init -input=false -no-color @tofu-state/sovereign-base-r1-access/terraform.tfstate",
		"access: " + destroyArgs + "sovereign-base-r1-access-inputs.json",
		"aws: init -input=false -no-color @tofu-state/sovereign-base-r1/terraform.tfstate",
		"aws: " + destroyArgs + "sovereign-base-r1-inputs.json",
	} {
		if !strings.Contains(calls, "\n"+want+"\n") {
			t.Errorf("OpenTofu did not run %q: %q", want, e.s.calls)
		}
	}
	if !strings.Contains(strings.Join(ev, "\n"), "the state sovereign-base-r1 is destroyed: ") {
		t.Errorf("the evidence %q", ev)
	}
	stopped(t, ev)
	e.clean(t)

	// The check names the same destroys and runs none.
	e = newEstate(t)
	takenOver(t, e)
	e.c.check = true
	ev, err = e.run()
	if err != nil || len(destroyed(e.s.calls)) != 0 || !strings.Contains(strings.Join(ev, "\n"), "would destroy sovereign-base-r1-access, sovereign-base-r1, catalyst-infra-nodepool") {
		t.Errorf("the check: %v, %q", err, ev)
	}

	// A second run after the second cloud is gone needs neither its var-files nor
	// a state its destroy left.
	e = newEstate(t)
	takenOver(t, e)
	e.s.pulls["sovereign-base-r1"], e.s.pulls["sovereign-base-r1-access"] = emptied, emptied
	must(t, os.Remove(e.at("inputs/sovereign-base-r1-inputs.json")))
	ev, err = e.run()
	if err != nil || strings.Join(destroyed(e.s.calls), " ") != "nodepool provisioner-access huawei" ||
		!strings.Contains(strings.Join(ev, "\n"), "of the cloud of provider aws (group ~r1) nothing is left in sovereign-base-r1-access, sovereign-base-r1") {
		t.Errorf("a destroyed second cloud: %v, %q", err, ev)
	}
}

// A bucket of the second cloud that has the name of the bucket of the states is
// another one: names are the cloud's own. It is destroyed with that cloud, and
// only the first cloud's stays.
func TestABucketOfTheSecondCloudDoesNotStay(t *testing.T) {
	e := newEstate(t)
	takenOver(t, e)
	for _, n := range []string{"sovereign-base-r1", "sovereign-base-r1-access"} {
		e.s.pulls[n] = strings.Replace(farDoc, `[{}]`, `[{"attributes":{"bucket":"sovereign-state"}}]`, 1)
	}
	ev, err := e.run()
	if err != nil {
		t.Fatalf("decommission: %v (evidence %q)", err, ev)
	}
	var removed []string
	for _, c := range e.s.calls {
		if strings.Contains(c, "state rm") {
			removed = append(removed, c)
		}
	}
	if len(removed) != 1 || !strings.HasPrefix(removed[0], "huawei: ") {
		t.Errorf("left out of a state: %q", removed)
	}
}

// What cannot be destroyed of the second cloud stops the command before it
// destroys anything of either.
func TestDecommissionRefusesACloudItCannotDestroy(t *testing.T) {
	for name, c := range map[string]struct {
		want string
		set  func(t *testing.T, e *estate)
	}{
		"its base is not in the bucket": {"the bucket holds no state sovereign-base-r1, and read the state its destroy left", func(_ *testing.T, e *estate) { delete(e.s.pulls, "sovereign-base-r1") }},
		"its unit is not in the bucket": {"the bucket holds no state sovereign-base-r1-access, and ", func(_ *testing.T, e *estate) { e.s.pulls["sovereign-base-r1-access"] = "" }},
		"no variables":                  {"they are the field variables of secret/catalyst/tofu/sovereign-base-r1-inputs", func(t *testing.T, e *estate) { must(t, os.Remove(e.at("inputs/sovereign-base-r1-inputs.json"))) }},
		"no variables of the unit": {"the field variables of secret/catalyst/tofu/sovereign-base-r1-access-inputs", func(t *testing.T, e *estate) {
			must(t, os.Remove(e.at("inputs/sovereign-base-r1-access-inputs.json")))
		}},
		"variables of another Sovereign": {"sovereign-base-r1-inputs.json are not of the Sovereign t1.omani.works", func(t *testing.T, e *estate) {
			write(t, e.at("inputs/sovereign-base-r1-inputs.json"), `{"sovereign_fqdn":"t2.omani.works"}`)
		}},
		"variables that name no Sovereign": {"sovereign-base-r1-inputs.json are not of the Sovereign", func(t *testing.T, e *estate) {
			write(t, e.at("inputs/sovereign-base-r1-inputs.json"), `{}`)
		}},
		"the state of another Sovereign": {"the state sovereign-base-r1 names the Sovereign t2.omani.works", func(_ *testing.T, e *estate) {
			e.s.pulls["sovereign-base-r1"] = strings.Replace(farDoc, `"resources"`, `"outputs":{"sovereign_fqdn":{"value":"t2.omani.works"}},"resources"`, 1)
		}},
		"inputs that name one cloud": {"the bucket holds the state sovereign-base-r1", func(t *testing.T, e *estate) {
			write(t, e.at("inputs/"+baseInputs), `{"sovereign_fqdn":"`+ownerFQDN+`"}`)
			delete(e.s.pulls, "sovereign-base-r1-access")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEstate(t)
			takenOver(t, e)
			c.set(t, e)
			ev, err := e.run()
			if err == nil || !strings.Contains(err.Error(), c.want) || len(destroyed(e.s.calls)) != 0 {
				t.Errorf("want %q, got %v, destroyed %q", c.want, err, destroyed(e.s.calls))
			}
			stopped(t, ev)
			e.clean(t)
		})
	}
}
