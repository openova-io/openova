package pivot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
)

// A release adds two resources to the module of a cloud nothing applies. They
// are a difference until an owner accepts that they wait, and that says nothing
// of a port, of another release, or of what an apply leaves.
func TestAnOwnerAcceptsADeclaredChangeThatWaits(t *testing.T) {
	const list, attached, group = "aws_iam_user_policies_exclusive.obj ", "aws_iam_user_policy_attachments_exclusive.obj ", "aws_security_group.region "
	fresh := list + "created; " + attached + "created"
	port := group + leftAsIs + atTheCloud + "ingress"
	p := &pivot{red: &redactor{}}
	n := 0
	var rec *cloudwatch.Record
	wantOf := func(s seen, what, want string) {
		t.Helper()
		n++
		now := "t" + strconv.Itoa(n)
		rec = p.accept(rec, now)
		plans := []seen{s}
		r := cloudwatch.Record{Result: cloudwatch.NoChange}
		r.Changes, r.Begins, r.WatchedSince = compare(plans, rec, now)
		r.Open, r.Kept = carry(plans, r.Begins, rec, now)
		r.Changes = withKept(r.Changes, r.Kept)
		r.Waiting = waitingOf(plans, r.Begins)
		if rec != nil {
			r.Accepted = rec.Accepted
		}
		rec = &r
		var said []string
		for _, c := range r.Changes {
			said = append(said, c.Address+" "+c.Action)
		}
		if got := strings.Join(said, "; "); got != want {
			t.Fatalf("look %d, %s: %q, want %q", n, what, got, want)
		}
	}
	want := func(state, scene, want string) {
		t.Helper()
		wantOf(realLook(t, state, scene), scene+" on "+state, want)
	}
	accept := func() { rec.Accept = &cloudwatch.Accept{By: "an owner"} }

	want("s1", "calm fresh", fresh)
	want("s1", "calm fresh", fresh)
	if rec.WatchedSince != "" || len(rec.Waiting) != 2 {
		t.Errorf("before the acceptance: %+v", rec)
	}
	accept()
	want("s1", "calm fresh", "")
	if rec.WatchedSince != "t3" || len(rec.Waiting) != 0 || len(rec.Begins[0].Waits) != 2 {
		t.Errorf("after the acceptance: %+v", rec)
	}
	if a := rec.Accepted; len(a) != 1 || len(a[0].Changes) != 2 || a[0].Changes[0].Action != "would be created" || a[0].By != "an owner" {
		t.Errorf("the record does not say who accepted what: %+v", a)
	}
	if s := sentence(*rec); !strings.Contains(s, "2 declared changes wait for an apply, which an owner accepted") {
		t.Errorf("the run is silent about what waits: %s", s)
	}
	want("s1", "calm fresh port", port) // a port beside them is named
	want("s1", "calm fresh", "")
	want("s2", "calm fresh", fresh) // an apply that left them
	accept()
	want("s2", "calm fresh", "")
	want("s2", "calm", "") // the release was taken back
	want("s2", "calm fresh", fresh)

	// What somebody attached is one value, and another policy is another one.
	rec = nil
	want("s1", "calm", "")
	attachedByHand := attached + "changed in place" + atTheCloud + "policy_arns"
	want("s1", "calm userpolicy", attachedByHand)
	accept()
	want("s1", "calm userpolicy", "")
	_, plans := realPlans(t)
	raw := strings.ReplaceAll(string(plans["calm userpolicy"]), "AdministratorAccess", "PowerUserAccess")
	other := realLook(t, "s1", "calm userpolicy")
	waits, err := p.waitsOf([]byte(raw), nil, []byte("s1"))
	must(t, err)
	other.waits = waits
	n--
	before := *rec
	wantOf(other, "another policy", attachedByHand)
	rec = &before
	want("s1", "calm userpolicy", "")
	want("s1", "calm userinline", list+"changed in place"+atTheCloud+"policy_names")
	want("s1", "calm userpolicy", attachedByHand) // taken back and made again
}

// The print of a declared change is another one for everything an apply would
// do otherwise, and the same for what it would not touch.
func TestThePrintOfADeclaredChange(t *testing.T) {
	p := &pivot{red: &redactor{}}
	of := func(key, actions, before, after string, drift ...fingerprint) string {
		t.Helper()
		got, err := p.waitsOf([]byte(fmt.Sprintf(`{"resource_changes":[{"address":"a.b","change":{"actions":[%s],"before":%s,"after":%s}}]}`, actions, before, after)), drift, []byte(key))
		must(t, err)
		if got["a.b"] == "" {
			t.Fatal("no print")
		}
		return got["a.b"]
	}
	up := `"update"`
	base := of("k", up, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":[],"time":"1"}`)
	if of("k", up, `{"id":"1","x":["22"],"time":"2"}`, `{"id":"1","x":[],"time":"2"}`) != base {
		t.Error("an attribute the apply leaves changes the print")
	}
	for what, got := range map[string]string{
		"another value at the cloud": of("k", up, `{"id":"1","x":["23"],"time":"1"}`, `{"id":"1","x":[],"time":"1"}`),
		"another value declared":     of("k", up, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":["80"],"time":"1"}`),
		"a value not known yet":      of("k", up, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":[]}`),
		"another action":             of("k", `"delete","create"`, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":[],"time":"1"}`),
		"another key":                of("l", up, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":[],"time":"1"}`),
		"drift it would take back": of("k", up, `{"id":"1","x":["22"],"time":"1"}`, `{"id":"1","x":[],"time":"1"}`,
			fingerprint{address: "a.b", prints: map[string]string{"y": "p"}, undone: map[string]bool{"y": true}}),
	} {
		if got == base {
			t.Errorf("%s leaves the print as it was", what)
		}
	}
	gone := of("k", `"delete"`, `{"id":"1","time":"1"}`, `null`)
	if of("k", `"delete"`, `{"id":"1","time":"2"}`, `null`) != gone || of("k", `"delete"`, `{"id":"2","time":"1"}`, `null`) == gone {
		t.Error("of a resource that would go the id alone counts")
	}
	if _, err := p.waitsOf([]byte(`{"resource_changes":"SECRET"}`), nil, nil); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("a plan that cannot be read: %v", err)
	}
}

// Through whole runs: the alert ends with the acceptance and not before, a run
// that cannot say loses nothing, and the record holds no value.
func TestTheAlertEndsWhenAnOwnerLetsADeclaredChangeWait(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	look := func() {
		t.Helper()
		_, err := w.watch()
		must(t, err)
	}
	w.secondDiffers(`{"errored":false,"resource_changes":[{"address":"aws_iam_user_policies_exclusive.obj","change":{"actions":["create"],"before":null,"after":{"user_name":"VALUE0042"}}}]}`)
	look()
	w.want("r1", cloudwatch.Difference, "aws_iam_user_policies_exclusive.obj created;")
	w.failAt = "plan:" + awsKeyName
	look()
	if r := w.want("r1", cloudwatch.NotKnown, ""); len(r.Waiting) != 1 {
		t.Errorf("a plan that failed loses what waits: %+v", r)
	}
	r := w.found("r1")
	r.Accept = &cloudwatch.Accept{By: "an owner"}
	b, err := json.Marshal(r)
	must(t, err)
	w.cms["catalyst/cloud-watch"]["r1"] = string(b)
	w.failAt = "plan:" + awsKeyName // the word waits for a run that can say
	look()
	if r := w.want("r1", cloudwatch.NotKnown, ""); r.Accept == nil {
		t.Error("the word of the owner is lost")
	}
	w.failAt = ""
	for range 2 {
		look()
		if r := w.want("r1", cloudwatch.NoChange, ""); r.Accept != nil || len(r.Accepted) != 1 || r.WatchedSince == "" || len(r.Begins[0].Waits) != 1 {
			t.Errorf("the record %+v", r)
		}
	}
	if strings.Contains(w.cms["catalyst/cloud-watch"]["r1"], "VALUE0042") {
		t.Error("the record holds a value")
	}
}

// A key that may not read the policies of a user: the cloud is not known, and
// the reason names the right that is missing.
func TestAKeyWithoutTheRightToReadPoliciesIsNotKnown(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.tofu = func(next func() ([]byte, []byte, int, error), dir string, args []string) ([]byte, []byte, int, error) {
		if args[0] == "plan" && w.keyOf(dir) == awsKeyName {
			return nil, []byte(deniedPlan), 1, nil
		}
		return next()
	}
	_, err := w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.NotKnown, "iam:ListAttachedUserPolicies"); !strings.Contains(r.Reason, "AccessDenied") {
		t.Errorf("the reason is %q", r.Reason)
	}
}

// deniedPlan is what the real provider says when the cloud refuses the read.
const deniedPlan = `
Error: reading AWS IAM (Identity & Access Management) User Policy Attachments Exclusive ("obj"): operation error IAM: ListAttachedUserPolicies, https response error StatusCode: 403, RequestID: r, api error AccessDenied: User: arn:aws:iam::000000000000:user/deploy is not authorized to perform: iam:ListAttachedUserPolicies on resource: user obj because no identity-based policy allows the iam:ListAttachedUserPolicies action

  with aws_iam_user_policy_attachments_exclusive.obj,
  on main.tf line 50, in resource "aws_iam_user_policy_attachments_exclusive" "obj":
  50: resource "aws_iam_user_policy_attachments_exclusive" "obj" {

operation error IAM: ListAttachedUserPolicies, https response error
StatusCode: 403, RequestID: r, api error AccessDenied: User:
arn:aws:iam::000000000000:user/deploy is not authorized to perform:
iam:ListAttachedUserPolicies on resource: user obj because no identity-based
policy allows the iam:ListAttachedUserPolicies action

Error: reading AWS IAM (Identity & Access Management) User Policies Exclusive ("obj"): operation error IAM: ListUserPolicies, https response error StatusCode: 403, RequestID: r, api error AccessDenied: User: arn:aws:iam::000000000000:user/deploy is not authorized to perform: iam:ListUserPolicies on resource: user obj because no identity-based policy allows the iam:ListUserPolicies action

  with aws_iam_user_policies_exclusive.obj,
  on main.tf line 54, in resource "aws_iam_user_policies_exclusive" "obj":
  54: resource "aws_iam_user_policies_exclusive" "obj" {

operation error IAM: ListUserPolicies, https response error StatusCode: 403,
RequestID: r, api error AccessDenied: User:
arn:aws:iam::000000000000:user/deploy is not authorized to perform:
iam:ListUserPolicies on resource: user obj because no identity-based policy
allows the iam:ListUserPolicies action
`
