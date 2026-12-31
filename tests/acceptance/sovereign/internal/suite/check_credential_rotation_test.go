package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// rotRequested is the clock of the request in the tests; rotJob the Job the check creates.
var rotRequested = time.Date(2026, 12, 17, 10, 15, 0, 0, time.UTC)

const rotJob = "credential-rotation-sov-g13-20261217t101500z"

// rotFake answers the reads and the create of check SOV-G13. A list is a
// []obj or an error; created records the arguments of every kubectl call.
type rotFake struct {
	lists     map[string]any
	createErr error
	created   [][]string
}

func (f *rotFake) get(r kube.Region, _ context.Context, resource, ns string, _ ...string) ([]kube.Object, error) {
	switch v := f.lists[r.ID+" "+resource+" "+ns].(type) {
	case error:
		return nil, v
	case []obj:
		out := []kube.Object{}
		for _, o := range v {
			b, err := json.Marshal(o)
			if err != nil {
				return nil, err
			}
			var k kube.Object
			if err := json.Unmarshal(b, &k); err != nil {
				return nil, err
			}
			out = append(out, k)
		}
		return out, nil
	}
	return []kube.Object{}, nil
}

func (f *rotFake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	f.created = append(f.created, args)
	if f.createErr != nil {
		return []byte("Error from server (Forbidden)"), f.createErr
	}
	return nil, nil
}

func rotCron(edit func(o obj)) obj {
	o := obj{"metadata": kubeMeta("catalyst", "credential-rotation"), "spec": obj{"schedule": "0 2 1 * *",
		"jobTemplate": obj{"spec": obj{"template": obj{"spec": obj{"containers": []any{
			obj{"name": "rotate-credential", "args": []any{"rotate-credential", "--nonce=scheduled"}}}}}}}}}
	if edit != nil {
		edit(o)
	}
	return o
}

func rotJobObj(name, condition, reason, message string) obj {
	o := obj{"metadata": kubeMeta("catalyst", name), "status": obj{"active": 1}}
	if condition != "" {
		o["status"] = obj{"conditions": []any{obj{"type": condition, "status": "True", "reason": reason, "message": message}}}
	}
	return o
}

func rotStatus(data obj) obj {
	return obj{"metadata": kubeMeta("catalyst", "self-sovereign-cutover-status"), "data": data}
}

// rotReplaced is the status of a Sovereign that replaced its own key; edit
// changes it.
func rotReplaced(edit obj) obj {
	o := obj{"rotation.lastError": "", "cloudKey.state": "replacing", "cloudKey.shared": "false", "cloudKey.notice": "",
		"cloudKey.replacedAt": "2026-12-17T10:41:07Z", "cloudKey.fingerprints": `{"current":"new","old":"first"}`}
	for k, v := range edit {
		o[k] = v
	}
	return o
}

// rotLists is a Sovereign whose requested rotation passed; edit changes it.
func rotLists(edit func(m map[string]any)) map[string]any {
	m := map[string]any{
		"region-a cronjobs catalyst":   []obj{rotCron(nil)},
		"region-b cronjobs catalyst":   []obj{},
		"region-a jobs catalyst":       []obj{rotJobObj("credential-rotation-28912345", "Complete", "", ""), rotJobObj(rotJob, "Complete", "", "")},
		"region-a configmaps catalyst": []obj{rotStatus(rotReplaced(nil))},
	}
	if edit != nil {
		edit(m)
	}
	return m
}

func TestCredentialRotationCheck(t *testing.T) {
	if c, ok := registry[credentialRotationID].(credentialRotationCheck); !ok || credentialRotationID != "SOV-G13" ||
		c.kubectl == nil || c.get == nil || c.now == nil || c.settle != 90*time.Minute || c.every != 30*time.Second {
		t.Fatalf("check %s is not registered with its reads, clock and wait", credentialRotationID)
	}
	set := func(key string, v any) func(m map[string]any) { return func(m map[string]any) { m[key] = v } }
	status := func(edit obj) func(m map[string]any) {
		return set("region-a configmaps catalyst", []obj{rotStatus(rotReplaced(edit))})
	}
	for name, c := range map[string]struct {
		lists     map[string]any
		createErr error
		want      []string // the errors of the failed steps; none = PASS
	}{
		"the rotation is requested, completes and is recorded": {lists: rotLists(nil)},
		"the primary region has no CronJob": {lists: rotLists(set("region-a cronjobs catalyst", []obj{})),
			want: []string{"region region-a has no CronJob catalyst/credential-rotation"}},
		"the CronJobs cannot be read": {lists: rotLists(set("region-a cronjobs catalyst", errors.New("connection refused"))),
			want: []string{"connection refused"}},
		"the CronJobs of a secondary region cannot be read": {lists: rotLists(set("region-b cronjobs catalyst", errors.New("timeout"))),
			want: []string{"timeout"}},
		"a secondary region runs the CronJob": {lists: rotLists(set("region-b cronjobs catalyst", []obj{rotCron(nil)})),
			want: []string{"region region-b runs the CronJob catalyst/credential-rotation; only the primary region rotates the credential"}},
		"the CronJob is suspended": {lists: rotLists(set("region-a cronjobs catalyst", []obj{rotCron(func(o obj) { o["spec"].(obj)["suspend"] = true })})),
			want: []string{"the CronJob credential-rotation is suspended"}},
		"the CronJob has no schedule": {lists: rotLists(set("region-a cronjobs catalyst", []obj{rotCron(func(o obj) { o["spec"].(obj)["schedule"] = "" })})),
			want: []string{"the CronJob credential-rotation has no schedule"}},
		"the CronJob runs another command": {lists: rotLists(set("region-a cronjobs catalyst", []obj{rotCron(func(o obj) {
			o["spec"].(obj)["jobTemplate"] = obj{"spec": obj{"template": obj{"spec": obj{"containers": []any{obj{"args": []any{"pivot-ownership"}}}}}}}
		})})), want: []string{"no container of the CronJob credential-rotation runs sovereign-ops rotate-credential"}},
		"the request is refused": {lists: rotLists(nil), createErr: errors.New("exit status 1"),
			want: []string{"the rotation cannot be requested: exit status 1: Error from server (Forbidden)"}},
		"the Job fails": {lists: rotLists(set("region-a jobs catalyst", []obj{rotJobObj(rotJob, "Failed", "PodFailurePolicy",
			"Container rotate-credential exited with 1")})),
			want: []string{"the Job " + rotJob + " failed: PodFailurePolicy: Container rotate-credential exited with 1"}},
		"the Job still runs when the wait ends": {lists: rotLists(set("region-a jobs catalyst", []obj{rotJobObj(rotJob, "", "", "")})),
			want: []string{"timed out after 0s; last observed: the Job " + rotJob + " runs (1 active)"}},
		"the Job is gone": {lists: rotLists(set("region-a jobs catalyst", []obj{rotJobObj("credential-rotation-28912345", "Complete", "", "")})),
			want: []string{"the Job " + rotJob + " is gone"}},
		"the Jobs cannot be read": {lists: rotLists(set("region-a jobs catalyst", errors.New("forbidden"))), want: []string{"forbidden"}},
		"the status ConfigMap does not exist": {lists: rotLists(set("region-a configmaps catalyst", []obj{})),
			want: []string{"the ConfigMap catalyst/self-sovereign-cutover-status does not exist"}},
		"the status ConfigMaps cannot be read": {lists: rotLists(set("region-a configmaps catalyst", errors.New("unauthorized"))),
			want: []string{"unauthorized"}},
		"a shared key stays, and a notice says so": {lists: rotLists(status(obj{"cloudKey.shared": "true", "cloudKey.replacedAt": "",
			"cloudKey.notice": `{"reason":"shared-key","provider":"p"}`}))},
		"a pack without the calls, and a notice says so": {lists: rotLists(status(obj{"cloudKey.replacedAt": "",
			"cloudKey.notice": `{"reason":"no-api","provider":"p"}`}))},
		"a shared key and no notice": {lists: rotLists(status(obj{"cloudKey.shared": "true"})),
			want: []string{"cloudKey.notice is missing"}},
		"no mark and no notice": {lists: rotLists(status(obj{"cloudKey.shared": ""})),
			want: []string{"cloudKey.notice is missing"}},
		"the notice names no reason": {lists: rotLists(status(obj{"cloudKey.shared": "true", "cloudKey.notice": `{"provider":"p"}`})),
			want: []string{"names no reason or no pack"}},
		"a reader is still on the old key": {lists: rotLists(status(obj{"cloudKey.replacedAt": ""})),
			want: []string{"cloudKey.replacedAt is missing: a reader is still on the old key"}},
		"the replacement waits for the owner": {lists: rotLists(status(obj{"cloudKey.notice": `{"reason":"right-missing","provider":"p"}`})),
			want: []string{"the Sovereign waits for its owner"}},
		"the old key is the one in use": {lists: rotLists(status(obj{"cloudKey.fingerprints": `{"current":"a","old":"a"}`})),
			want: []string{"names the old key as the one in use"}},
		"an error is recorded": {lists: rotLists(status(obj{"rotation.lastError": "propagate: the base Secret holds the old key"})),
			want: []string{`rotation.lastError is "propagate: the base Secret holds the old key"`}},
	} {
		f := &rotFake{lists: c.lists, createErr: c.createErr}
		check := credentialRotationCheck{kubectl: f.kubectl, get: f.get, now: func() time.Time { return rotRequested.Add(400 * time.Millisecond) }}
		r := runCheck(t, "credential-rotation", check, &CheckContext{})
		got := failedSteps(r)
		if len(got) != len(c.want) {
			t.Errorf("%s: want the failed steps %q, got %q", name, c.want, got)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], c.want[i]) {
				t.Errorf("%s: want the failed steps %q, got %q", name, c.want, got)
			}
		}
		if len(c.want) == 0 && r.run.Checks[0].Status != Pass {
			t.Errorf("%s: want PASS, got %+v", name, r.run.Checks[0])
		}
	}
}

func TestCredentialRotationRequest(t *testing.T) {
	f := &rotFake{lists: rotLists(nil)}
	check := credentialRotationCheck{kubectl: f.kubectl, get: f.get, now: func() time.Time { return rotRequested }}
	r := runCheck(t, "credential-rotation", check, &CheckContext{})
	want := "region-a -n catalyst create job " + rotJob + " --from=cronjob/credential-rotation"
	if len(f.created) != 1 || "region-a "+strings.Join(f.created[0], " ") != want {
		t.Fatalf("want the one write %q, got %q", want, f.created)
	}
	if len(r.run.Steps) != 3 || r.run.Steps[0].ID != "SOV-G13.1" || r.run.Steps[2].ID != "SOV-G13.3" {
		t.Fatalf("want the steps SOV-G13.1 to SOV-G13.3, got %+v", r.run.Steps)
	}
	b, err := json.Marshal(r.run.Steps)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"schedule":"0 2 1 * *"`, `"job":"` + rotJob + `"`, `"reads":1`, `"cloudKey.replacedAt":"2026-12-17T10:41:07Z"`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("the evidence lacks %s: %s", s, b)
		}
	}
}
