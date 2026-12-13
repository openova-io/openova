package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// certWorld is the fake cluster of check INF-G05: two regions, each with the
// virtual machine vm-1 and the node cp-1 in catalyst-infra, and an operations
// controller that ends a facts run after `reads` readings of it. fault names what
// is wrong; "" is a platform that reaches every virtual machine with a
// certificate of the run.
type certWorld struct {
	t     *testing.T
	clock time.Time
	fault string
	reads int
	name  string         // the name the check sends in a create
	read  map[string]int // region -> readings of its run
	calls []string       // the writes, in order
}

func (w *certWorld) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	final := w.read[r.ID] > w.reads
	switch {
	case args[0] == "create":
		var m struct {
			Kind     string
			Metadata struct{ Namespace, Name string }
			Spec     struct {
				Kind            string
				PolicyRef       struct{ Kind, Name string }
				MachineSelector struct{ MatchLabels map[string]string }
				Profiles        []string
			}
		}
		body, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(body, &m); err != nil || m.Metadata.Namespace != "catalyst-infra" || !strings.HasPrefix(m.Metadata.Name, "inf-g05-") ||
			(m.Kind == "MachineRun" && (m.Spec.Kind != "facts" || m.Spec.PolicyRef != (struct{ Kind, Name string }{"ScanPolicy", m.Metadata.Name}))) ||
			(m.Kind == "ScanPolicy" && (m.Spec.MachineSelector.MatchLabels["machines.openova.io/class"] != "virtual-machine" || strings.Join(m.Spec.Profiles, ",") != "inventory")) {
			w.t.Errorf("the check created %s", body)
		}
		w.calls, w.name = append(w.calls, "create "+m.Kind+" "+r.ID), m.Metadata.Name
		if w.fault == "lost" && r.ID == "region-b" && m.Kind == "MachineRun" {
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		return nil, nil
	case args[0] == "delete":
		w.calls = append(w.calls, "delete "+args[1]+" "+r.ID)
		if joined != "delete "+args[1]+" "+w.name+" -n catalyst-infra --wait=false --ignore-not-found" {
			w.t.Errorf("the check ran kubectl %s", joined)
		}
		if w.fault == "delete refused" && r.ID == "region-a" && args[1] == "machineruns.machines.openova.io" {
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		return nil, nil
	case joined == "get configmap machine-access -n catalyst-infra -o json":
		keys := []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl openbao"}
		switch w.fault {
		case "no access":
			return nil, errors.New(`Error from server (NotFound): configmaps "machine-access" not found`)
		case "no keys":
			keys = nil
		case "two lines":
			keys = []string{"ssh-ed25519 AAAA ca\nMatch all"}
		}
		data, _ := json.Marshal(obj{"ssh_ca_public_keys": keys})
		return json.Marshal(obj{"data": obj{"access.auto.tfvars.json": string(data)}})
	case joined == "get machines.machines.openova.io -n catalyst-infra -o json":
		vm := obj{"metadata": obj{"name": "vm-1"}, "spec": obj{"class": "virtual-machine"},
			"status": obj{"phase": "Active", "primaryAddress": "10.0.0.5"}}
		st := vm["status"].(obj)
		switch w.fault {
		case "no address":
			delete(st, "primaryAddress")
		case "stale":
			st["phase"] = "Stale"
		}
		if final && w.fault != "no host keys" {
			st["hostKeys"] = []any{obj{"type": "ssh-ed25519", "sha256": "SHA256:abc", "pinnedAt": "2026-12-13T10:01:00Z"}}
		}
		if final && w.fault != "not enrolled" {
			st["conditions"] = []any{obj{"type": "Enrolled", "status": "True", "reason": "HostKeysPinned"}}
		}
		if final && w.fault == "enrolled false" {
			st["conditions"] = []any{obj{"type": "Enrolled", "status": "False", "reason": "NoHostKeys"}}
		}
		node := obj{"metadata": obj{"name": "cp-1"}, "spec": obj{"class": "node"}, "status": obj{"phase": "Active", "primaryAddress": "10.0.0.2"}}
		return json.Marshal(obj{"items": []obj{node, vm}})
	case w.name != "" && joined == "get machineruns.machines.openova.io "+w.name+" -n catalyst-infra -o json":
		w.read[r.ID]++
		status := obj{"phase": "Running"}
		if final && w.fault != "never ends" {
			until := w.clock.Add(30 * time.Minute).Format(time.RFC3339)
			t := obj{"machine": "catalyst-infra/vm-1", "outcome": "Succeeded", "message": "certificate valid until " + until + " (30m0s)"}
			switch w.fault {
			case "long certificate":
				t["message"] = "certificate valid until " + w.clock.Add(24*time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "hour certificate":
				t["message"] = "certificate valid until " + w.clock.Add(time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "short certificate":
				t["message"] = "certificate valid until " + w.clock.Add(10*time.Minute).Format(time.RFC3339) + " (30m0s)"
			case "target failed":
				t["outcome"] = "IdentityMismatch"
			case "old certificate":
				t["message"] = "certificate valid until " + w.clock.Add(-time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "other ttl":
				t["message"] = "certificate valid until " + until + " (24h0m0s)"
			case "refused":
				t["outcome"], t["message"] = "AuthFailed", "the machine at 10.0.0.5:22 refused the certificate"
			case "no target":
				t["machine"] = "catalyst-infra/cp-1"
			}
			status = obj{"phase": "Succeeded", "targets": []any{t}}
			if w.fault == "refused" {
				status["phase"] = "Failed"
			}
		}
		return json.Marshal(obj{"metadata": obj{"name": w.name}, "status": status})
	}
	return nil, fmt.Errorf("the fake cluster cannot answer kubectl %s", joined)
}

func TestPerRunCertificateCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		fault   string
		fails   string // a part of the reason; "" when the check passes
		created int    // the regions the check sends a create to, and must send the deletes to
	}{
		"every virtual machine is reached with a certificate of the run": {created: 2},
		"the access ConfigMap is missing":                                {fault: "no access", fails: "[region-a] ConfigMap catalyst-infra/machine-access"},
		"the access gives no key":                                        {fault: "no keys", fails: "gives no public key of the SSH certificate authority"},
		"the access holds a key of two lines":                            {fault: "two lines", fails: "not one SSH public key on one line"},
		"no virtual machine has an address":                              {fault: "no address", fails: "has no Active Machine of class virtual-machine with a primary address"},
		"the virtual machine is not Active":                              {fault: "stale", fails: "has no Active Machine of class virtual-machine"},
		"the answer to a create is lost":                                 {fault: "lost", created: 2, fails: "[region-b] create MachineRun catalyst-infra/inf-g05-"},
		"the run never ends":                                             {fault: "never ends", created: 2, fails: "after 15m0s 0 of 2 runs have a final phase"},
		"the machine refuses the certificate":                            {fault: "refused", created: 2, fails: "ended Failed"},
		"the certificate lives longer than the run":                      {fault: "long certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate is of an earlier run":                           {fault: "old certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate lives an hour":                                  {fault: "hour certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate lives ten minutes":                              {fault: "short certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the run succeeded but the machine's target did not":             {fault: "target failed", created: 2, fails: `vm-1: the target ended "IdentityMismatch"`},
		"the condition Enrolled is False":                                {fault: "enrolled false", created: 2, fails: "vm-1: the Machine has no condition Enrolled that is True"},
		"the certificate has another lifetime":                           {fault: "other ttl", created: 2, fails: "vm-1: the target names no certificate valid for 30m0s"},
		"the run has no target for the machine":                          {fault: "no target", created: 2, fails: "[region-a] vm-1: the run has no target catalyst-infra/vm-1"},
		"no host key is pinned":                                          {fault: "no host keys", created: 2, fails: "vm-1: Machine.status.hostKeys is empty"},
		"the machine is not Enrolled":                                    {fault: "not enrolled", created: 2, fails: "vm-1: the Machine has no condition Enrolled that is True"},
		"a delete fails in one region":                                   {fault: "delete refused", created: 2, fails: "[region-a] delete machineruns.machines.openova.io catalyst-infra/inf-g05-"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &certWorld{t: t, clock: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), fault: tc.fault, reads: 3, read: map[string]int{}}
			c := infCertCheck{kubectl: w.kubectl, now: func() time.Time { return w.clock },
				wait: func(_ context.Context, d time.Duration) error { w.clock = w.clock.Add(d); return nil }}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			m := &Manifest{Checks: []ManifestCheck{entry(infCertID, StateExpectedFail)}}
			r.runChecks(context.Background(), m, []Check{c}, &CheckContext{RunIn: RunInLocal, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}, true)
			res := r.run.Checks[0]
			if (res.Status == Pass) != (tc.fails == "") || !strings.Contains(res.Reason, tc.fails) {
				t.Errorf("the check is %s (%s), want the reason %q", res.Status, res.Reason, tc.fails)
			}
			want := []string{}
			for _, region := range []string{"region-a", "region-b"}[:tc.created] {
				want = append(want, "create ScanPolicy "+region, "create MachineRun "+region)
			}
			for _, region := range []string{"region-a", "region-b"}[:tc.created] {
				want = append(want, "delete machineruns.machines.openova.io "+region, "delete scanpolicies.machines.openova.io "+region)
			}
			if strings.Join(w.calls, ", ") != strings.Join(want, ", ") {
				t.Errorf("the writes are %v, want %v", w.calls, want)
			}
		})
	}
}
