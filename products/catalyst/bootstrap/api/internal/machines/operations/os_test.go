package operations

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// factsWithOS is the result of a facts run that pinned key and read the machine id m-1
// and the operating system os.
func factsWithOS(t *testing.T, key string, os *runresult.OS) string {
	return encode(t, runresult.Document{Outcome: runresult.Succeeded, Completed: true, Fingerprint: &runresult.Fingerprint{MachineID: "m-1"},
		HostKeys: []runresult.HostKey{{Type: "ssh-ed25519", SHA256: key}}, OS: os})
}

// setOS writes status.os of a machine the way the facts run does.
func (w *world) setOS(name, family, version string) {
	w.t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		w.t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(u.Object, map[string]interface{}{"family": family, "version": version}, "status", "os"); err != nil {
		w.t.Fatal(err)
	}
	if err := w.c.Status().Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

// A virtual machine's OS is a fact of its facts run: the run writes the OS it read on the
// Machine, the trigger then starts the scan, and every container of the scan Job carries
// the whole argument list of the SSH mode, which the runner accepts with the family and
// version the facts run wrote.
func TestFactsRunWritesTheOSAndTheScanCarriesIt(t *testing.T) {
	w := newWorld(t, nil, vmPolicy(nil, "inventory", "hardening"), vmObject("vm-1", nil))
	key := "SHA256:" + strings.Repeat("A", 43)
	read := &runresult.OS{Family: "ubuntu", Version: "22.04", Arch: "x86_64", Kernel: "5.15.0"}
	if tg := w.factsRunWith(factsRun("f1"), factsWithOS(t, key, read)); tg.Outcome != string(runresult.Succeeded) {
		t.Fatalf("the facts run did not succeed: %+v", tg)
	}
	m := w.machine("vm-1")
	if want := (v1alpha1.OS{Family: "ubuntu", Version: "22.04", Arch: "x86_64", Kernel: "5.15.0"}); m.Status.OS == nil || *m.Status.OS != want {
		t.Fatalf("the facts run did not write the OS it read: %+v", m.Status.OS)
	}
	var name string
	for _, run := range w.trigger("vm-1") {
		if run.Spec.Kind == v1alpha1.RunKindScan {
			name = run.Name
		}
	}
	if name == "" {
		t.Fatal("the trigger started no scan run after the facts run wrote the OS")
	}
	w.startFacts(name)
	job := JobName(ns+"/"+name, ns+"/vm-1")
	common := "--mode=ssh --machine=" + ns + "/vm-1 --run=" + ns + "/" + name + " --os-family=ubuntu --os-version=22.04 --evidence-endpoint=https://s3.example " +
		"--evidence-region=region-1 --evidence-bucket=machine-evidence --evidence-prefix=" + ns + "/vm-1/" + name + "/ --address=10.0.0.5"
	identity := " --openbao-address=http://openbao.openbao.svc.cluster.local:8200" + ` --pinned-host-keys=[{"type":"ssh-ed25519","sha256":"` + key + `"}]`
	want := map[string]string{
		runner.TaskInventory: "--task=inventory " + common + identity,
		runner.TaskHardening: "--task=hardening " + common + " --profile-id=" + profile + " --content-release=0.1.82 " +
			"--disabled-rules=xccdf_org.ssgproject.content_rule_a,xccdf_org.ssgproject.content_rule_b" + identity,
	}
	seen := 0
	for _, j := range w.jobs() {
		if j.Name != job {
			continue
		}
		for _, c := range j.Spec.Template.Spec.Containers {
			seen++
			if got := strings.Join(c.Args, " "); got != want[c.Name] {
				t.Errorf("container %s:\n got %s\nwant %s", c.Name, got, want[c.Name])
			}
			cfg, err := runner.ParseArgs(c.Args)
			if err != nil {
				t.Fatalf("container %s: the runner refuses its arguments: %v", c.Name, err)
			}
			if cfg.OSFamily != m.Status.OS.Family || cfg.OSVersion != m.Status.OS.Version {
				t.Errorf("container %s: the runner reads the OS %s %s, the facts run wrote %s %s", c.Name, cfg.OSFamily, cfg.OSVersion, m.Status.OS.Family, m.Status.OS.Version)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("the scan Job %s has %d containers, want the inventory and the hardening", job, seen)
	}
}

// A source that reports the OS itself stays its writer: a facts run that read another OS
// leaves the one the source reported.
func TestFactsRunLeavesTheOSOfASourceThatReportsIt(t *testing.T) {
	src := object(v1alpha1.MachineSourceKind, ns, "vms", map[string]interface{}{"spec": map[string]interface{}{"type": v1alpha1.SourceTypeNodes}})
	w := factsWorld(t, nil, src, vmObject("vm-1", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "20.04"}}))
	read := &runresult.OS{Family: "ubuntu", Version: "22.04"}
	if tg := w.factsRunWith(factsRun("f1"), factsWithOS(t, "key-a", read)); tg.Outcome != string(runresult.Succeeded) {
		t.Fatalf("the facts run did not succeed: %+v", tg)
	}
	if m := w.machine("vm-1"); m.Status.OS == nil || m.Status.OS.Version != "20.04" || len(m.Status.HostKeys) != 1 {
		t.Fatalf("the facts run overwrote the OS its source reported: %+v %+v", m.Status.OS, m.Status.HostKeys)
	}
}

// A scan of a machine whose OS is not known yet starts no Job with an empty OS: its
// target waits with the reason OSUnknown and the run looks again within OSWaitInterval;
// once the facts run wrote the OS the Job starts with it and the reason is gone.
func TestScanWaitsWithOSUnknownUntilTheFactsRunWroteTheOS(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", enrolledWithoutOS(t0.Add(-time.Minute), "True")), runObject("s1"))
	run, wait := w.step("s1")
	if run == nil || len(run.Status.Targets) != 1 {
		t.Fatalf("the run has no one target: %+v", run)
	}
	if tg := run.Status.Targets[0]; tg.Outcome != "" || tg.JobName != "" || tg.Message != MessageOSUnknown || len(w.jobs()) != 0 || wait <= 0 || wait > OSWaitInterval {
		t.Fatalf("the scan did not wait for the OS: %+v, %d Jobs, wait %s", tg, len(w.jobs()), wait)
	}
	if !strings.HasPrefix(MessageOSUnknown, ReasonOSUnknown+": ") {
		t.Fatalf("the message does not name the reason: %s", MessageOSUnknown)
	}
	w.setOS("vm-1", "ubuntu", "22.04")
	w.now = w.now.Add(wait)
	run, _ = w.step("s1")
	if tg := run.Status.Targets[0]; tg.JobName == "" || tg.Message != "" || len(w.jobs()) != 1 {
		t.Fatalf("the scan did not start once the OS was known: %+v, %d Jobs", tg, len(w.jobs()))
	}
	if args := strings.Join(w.jobs()[0].Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, " --os-family=ubuntu --os-version=22.04 ") {
		t.Fatalf("the scan Job does not carry the OS the facts run wrote: %s", args)
	}
}

// A machine whose OS is still not known OSWaitLimit after the run started is refused
// with the reason and starts no Job.
func TestScanIsRefusedWhenTheOSIsNeverKnown(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", enrolledWithoutOS(t0.Add(-time.Minute), "True")), runObject("s1"))
	if run, _ := w.step("s1"); run.Status.Targets[0].Message != MessageOSUnknown {
		t.Fatalf("the scan did not wait for the OS: %+v", run.Status.Targets[0])
	}
	w.now = t0.Add(OSWaitLimit)
	run, _ := w.step("s1")
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Refused) || tg.Message != MessageOSNeverKnown || len(w.jobs()) != 0 {
		t.Fatalf("the scan of a machine whose OS was never known was not refused: %+v, %d Jobs", tg, len(w.jobs()))
	}
}

// A virtual machine quarantined for its identity is not scanned, even when the run names
// it: its target is refused and no Job reaches it.
func TestScanOfAnIdentityQuarantinedMachineIsRefused(t *testing.T) {
	st := enrolledAt(t0.Add(-2*time.Minute), "True")
	st["conditions"] = append(st["conditions"].([]interface{}), identityQuarantine(t0.Add(-time.Minute))...)
	w := factsWorld(t, nil, vmObject("vm-1", st), runObject("s1", ns+"/vm-1"))
	run, _ := w.step("s1")
	if run == nil || len(run.Status.Targets) != 1 {
		t.Fatalf("the run has no one target: %+v", run)
	}
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Refused) || len(w.jobs()) != 0 {
		t.Fatalf("an identity-quarantined machine was scanned: %+v, %d Jobs", tg, len(w.jobs()))
	}
}
