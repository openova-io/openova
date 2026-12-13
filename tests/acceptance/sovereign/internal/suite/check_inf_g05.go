package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G05, per-run certificate. In every region a facts run reaches every
// Active virtual machine of catalyst-infra over SSH with a key pair it made and a
// certificate OpenBao signed for that run only, which the machine trusts from its
// first boot. The check:
//  1. reads in every region ConfigMap catalyst-infra/machine-access, whose key
//     access.auto.tfvars.json gives the first boot at least one public key of the
//     SSH certificate authority, and the Machines of catalyst-infra: at least one
//     is of class virtual-machine, in phase Active and has a primary address;
//  2. creates in every region a ScanPolicy inf-g05-<run> that selects class
//     virtual-machine with the profile inventory and no schedule, and a
//     MachineRun inf-g05-<run> of kind facts for it;
//  3. waits until the run of every region has a final phase, at most 15 minutes
//     in all; each must be Succeeded;
//  4. judges every such machine: its target is Succeeded and says the
//     certificate is valid for 30 minutes until a time that lies 30 minutes
//     after a moment of the run (two minutes of clock difference allowed), so
//     it was signed for this run; the Machine has pinned SSH host keys and the
//     condition Enrolled is True;
//  5. deletes the run and the policy in every region it sent a create to, also
//     when the create returned an error, whatever happened before.
const (
	infCertID        = "INF-G05"
	infCertNamespace = "catalyst-infra"
	infCertAccess    = "machine-access"
	infCertAccessKey = "access.auto.tfvars.json"
	infCertLimit     = 15 * time.Minute
	infCertPoll      = 10 * time.Second
	infCertTTL       = 30 * time.Minute
	infCertSkew      = 2 * time.Minute
	infCertClass     = "virtual-machine"
	infCertRuns      = "machineruns.machines.openova.io"
	infCertPolicies  = "scanpolicies.machines.openova.io"
	infCertMachines  = "machines.machines.openova.io"
)

// infCertPolicy and infCertRun are the objects the check creates: namespace, name.
const infCertPolicy = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "ScanPolicy",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"machineSelector": {"matchLabels": {"machines.openova.io/class": "virtual-machine"}}, "profiles": ["inventory"]}}`

const infCertRun = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MachineRun",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"kind": "facts", "policyRef": {"kind": "ScanPolicy", "name": %q},
    "requestedBy": "acceptance-suite", "reason": "gate check INF-G05"}}`

var (
	infCertKey     = regexp.MustCompile(`^[a-z0-9@.-]+ [A-Za-z0-9+/]+={0,2}( [^\r\n]*)?$`)
	infCertMessage = regexp.MustCompile(`certificate valid until (\S+) \(30m0s\)`)
)

type infCertCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infCertCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infCertCheck) ID() string { return infCertID }

func (c infCertCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append(append([]string{"get"}, args...), "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("[%s] decode %s: %w", region.ID, strings.Join(args, " "), err)
	}
	return o, nil
}

// trust returns the public keys of the certificate authority the first boot of a
// region's machines trusts, and the names of its Active virtual machines, sorted.
func (c infCertCheck) trust(ctx context.Context, region kube.Region) (keys, machines []string, err error) {
	cm, err := c.get(ctx, region, "configmap", infCertAccess, "-n", infCertNamespace)
	if err != nil {
		return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s: %w", region.ID, infCertNamespace, infCertAccess, err)
	}
	var access struct {
		Keys []string `json:"ssh_ca_public_keys"`
	}
	if err := json.Unmarshal([]byte(cm.Str("data", infCertAccessKey)), &access); err != nil || len(access.Keys) == 0 {
		return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s gives no public key of the SSH certificate authority in %s (%v)",
			region.ID, infCertNamespace, infCertAccess, infCertAccessKey, err)
	}
	for _, k := range access.Keys {
		if !infCertKey.MatchString(k) {
			return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s holds %q, not one SSH public key on one line", region.ID, infCertNamespace, infCertAccess, k)
		}
	}
	list, err := c.get(ctx, region, infCertMachines, "-n", infCertNamespace)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range list.Objects("items") {
		if m.Str("spec", "class") == infCertClass && m.Str("status", "phase") == "Active" && m.Str("status", "primaryAddress") != "" {
			machines = append(machines, m.Name())
		}
	}
	sort.Strings(machines)
	if len(machines) == 0 {
		return nil, nil, fmt.Errorf("[%s] %s has no Active Machine of class %s with a primary address", region.ID, infCertNamespace, infCertClass)
	}
	return access.Keys, machines, nil
}

// judge returns what is wrong with the facts run of the machines of one region:
// from is the moment before the run was created, to the moment it was seen final.
func (c infCertCheck) judge(ctx context.Context, region kube.Region, run kube.Object, machines []string, from, to time.Time, ev map[string]any) ([]string, error) {
	targets := map[string]kube.Object{}
	for _, t := range run.Objects("status", "targets") {
		targets[t.Str("machine")] = t
	}
	list, err := c.get(ctx, region, infCertMachines, "-n", infCertNamespace)
	if err != nil {
		return nil, err
	}
	byName := map[string]kube.Object{}
	for _, m := range list.Objects("items") {
		byName[m.Name()] = m
	}
	wrong, valid := []string{}, map[string]string{}
	for _, name := range machines {
		t, m := targets[infCertNamespace+"/"+name], byName[name]
		switch {
		case t == nil:
			wrong = append(wrong, name+": the run has no target "+infCertNamespace+"/"+name)
		case t.Str("outcome") != "Succeeded":
			wrong = append(wrong, fmt.Sprintf("%s: the target ended %q (%s)", name, t.Str("outcome"), t.Str("message")))
		default:
			until, ok := infCertUntil(t.Str("message"))
			switch {
			case !ok:
				wrong = append(wrong, fmt.Sprintf("%s: the target names no certificate valid for %s (%s)", name, infCertTTL, t.Str("message")))
			case until.Before(from.Add(infCertTTL-infCertSkew)) || until.After(to.Add(infCertTTL+infCertSkew)):
				wrong = append(wrong, fmt.Sprintf("%s: the certificate is valid until %s, not %s after a moment of the run (%s to %s)",
					name, until.Format(time.RFC3339), infCertTTL, from.Format(time.RFC3339), to.Format(time.RFC3339)))
			case len(m.Objects("status", "hostKeys")) == 0:
				wrong = append(wrong, name+": Machine.status.hostKeys is empty, no SSH host key is pinned")
			case !infCertEnrolled(m):
				wrong = append(wrong, name+": the Machine has no condition Enrolled that is True")
			default:
				valid[name] = until.Format(time.RFC3339)
			}
		}
	}
	ev[region.ID] = valid
	return wrong, nil
}

// infCertUntil reads the end of the certificate's validity from the message of a
// target that succeeded.
func infCertUntil(message string) (time.Time, bool) {
	m := infCertMessage.FindStringSubmatch(message)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, m[1])
	return t, err == nil
}

func infCertEnrolled(m kube.Object) bool {
	for _, c := range m.Objects("status", "conditions") {
		if c.Str("type") == "Enrolled" && c.Str("status") == "True" {
			return true
		}
	}
	return false
}

func (c infCertCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return fmt.Errorf("the check needs one region")
	}
	name := "inf-g05-" + strings.ToLower(NewRunID(c.now()))
	machines, runs := map[string][]string{}, map[string]kube.Object{}
	created := []kube.Region{}
	var from, to time.Time

	ok := checkStep(rec, infCertID, 1, "ConfigMap "+infCertNamespace+"/"+infCertAccess+" gives the first boot the SSH certificate authority and an Active virtual machine has an address", func(ev Evidence) error {
		for _, region := range cc.Regions {
			keys, names, err := c.trust(ctx, region)
			if err != nil {
				return err
			}
			machines[region.ID], ev[region.ID] = names, map[string]any{"keys": len(keys), "machines": names}
		}
		return nil
	})
	ok = ok && checkStep(rec, infCertID, 2, "a ScanPolicy of class "+infCertClass+" and a MachineRun of kind facts are created in every region", func(ev Evidence) error {
		ev["run"], from = name, c.now()
		for _, region := range cc.Regions {
			// a create whose answer is lost may still have stored the object: step 5
			// deletes in every region a create was sent to (--ignore-not-found)
			created = append(created, region)
			// the policy first: the run names it
			for _, o := range [][2]string{{"ScanPolicy", fmt.Sprintf(infCertPolicy, infCertNamespace, name)},
				{"MachineRun", fmt.Sprintf(infCertRun, infCertNamespace, name, name)}} {
				if _, err := c.kubectl(region, ctx, strings.NewReader(o[1]), "create", "-f", "-"); err != nil {
					return fmt.Errorf("[%s] create %s %s/%s: %w", region.ID, o[0], infCertNamespace, name, err)
				}
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, infCertID, 3, "the run of every region is Succeeded within "+infCertLimit.String(), func(ev Evidence) error {
		deadline, phases := c.now().Add(infCertLimit), map[string]string{}
		var last error
		for {
			final := 0
			for _, region := range cc.Regions {
				run, err := c.get(ctx, region, infCertRuns, name, "-n", infCertNamespace)
				if err != nil {
					last = err // a reading that fails is no observation
					continue
				}
				runs[region.ID], phases[region.ID] = run, run.Str("status", "phase")
				if p := phases[region.ID]; p == "Succeeded" || p == "PartiallyFailed" || p == "Failed" {
					final++
				}
			}
			ev["phases"] = phases
			if final == len(cc.Regions) {
				to = c.now()
				break
			}
			if !c.now().Before(deadline) {
				return fmt.Errorf("after %s %d of %d runs have a final phase: %v (last failed reading: %v)", infCertLimit, final, len(cc.Regions), phases, last)
			}
			if err := c.wait(ctx, infCertPoll); err != nil {
				return err
			}
		}
		for _, region := range cc.Regions {
			if p := phases[region.ID]; p != "Succeeded" {
				return fmt.Errorf("[%s] MachineRun %s/%s ended %s, counts %v", region.ID, infCertNamespace, name, p, runs[region.ID].Get("status", "counts"))
			}
		}
		return nil
	})
	if ok {
		checkStep(rec, infCertID, 4, "every virtual machine was reached with a certificate of the run and has pinned host keys", func(ev Evidence) error {
			wrong := []string{}
			for _, region := range cc.Regions {
				w, err := c.judge(ctx, region, runs[region.ID], machines[region.ID], from, to, ev)
				if err != nil {
					return err
				}
				for _, line := range w {
					wrong = append(wrong, "["+region.ID+"] "+line)
				}
			}
			if len(wrong) > 0 {
				return fmt.Errorf("%d machines were not reached with a certificate of the run: %s", len(wrong), strings.Join(wrong, "; "))
			}
			return nil
		})
	}
	if len(created) > 0 {
		checkStep(rec, infCertID, 5, "the run and the policy the check created are deleted", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			deleted, failed := []string{}, []string{}
			for _, region := range created {
				for _, kind := range []string{infCertRuns, infCertPolicies} {
					if _, err := c.kubectl(region, cleanup, nil, "delete", kind, name, "-n", infCertNamespace,
						"--wait=false", "--ignore-not-found"); err != nil {
						failed = append(failed, fmt.Sprintf("[%s] delete %s %s/%s: %v", region.ID, kind, infCertNamespace, name, err))
						continue // the other objects are still deleted
					}
					deleted = append(deleted, region.ID+" "+kind)
				}
			}
			ev["deleted"] = deleted
			if len(failed) > 0 {
				return fmt.Errorf("%s", strings.Join(failed, "; "))
			}
			return nil
		})
	}
	return nil
}
