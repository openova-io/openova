package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// migrationRepo is the root of this repository, where the release of the local
// pack is read.
var migrationRepo = filepath.Join("..", "..", "..", "..", "..")

// migrationCluster is a fake of the cluster the migration journeys talk to. It
// keeps the objects kubectl writes and plays the vm-migration controller on
// each read of a Migration. Its knobs are the faults of the scenarios.
type migrationCluster struct {
	now     time.Time
	objects map[string]obj // "resource|namespace|name" -> object
	created map[string]obj // what a run applied or created, as written
	calls   []string
	release string // the release document a run applied
	kinds   string // that of the platform's part
	up      map[string]bool
	dials   []string
	landed  int

	releaseConditions []obj
	noController      bool
	broken            string // every call fails with this
	notReady          string // the resource whose fixture object stays not Ready
	machine           string // "running" stays Running, "failed" fails the machine
	info, hash        string // the logs of the hash Job, when set
	jobFails          bool
	stage             string
	noPortIP          bool
	unreachable       bool
	keepVolume        bool
	keepWorkspace     bool
	downAfterAccept   bool
	admitForeign      bool
	refusal           string
	noHooks           bool                     // the release records no test hook
	hookName          string                   // the test hook it records, migrationFunctionTest when ""
	testJob           string                   // its Job: "failed", "running", "gone" or completed when ""
	hookPhase         string                   // the phase of the test hook, Succeeded when ""
	onCancel          string                   // "machine" (only the machine ends), "phase" (only the Migration phase ends), "deleting", "removed", "other" (another machine ends) or "ignored"; "" ends both
	noServerID        bool                     // a landed machine records no server id
	lingers           string                   // a deleted object whose name starts with this stays, being deleted
	fault             func(call string) string // a call it answers fails with this
	disks             []any                    // the disks a copied machine records, its one disk when nil
	landings          int                      // the landing Workspaces of a landed machine: one when 0, none when -1
	landingNotReady   bool                     // the landing Workspace stays not Ready
}

func migrationKey(resource, ns, name string) string { return resource + "|" + ns + "|" + name }

// newMigrationCluster is a cluster with a control-plane node, a worker node, a
// default storage class and the Sovereign's variables.
func newMigrationCluster() *migrationCluster {
	c := &migrationCluster{
		now:               time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC),
		objects:           map[string]obj{},
		created:           map[string]obj{},
		up:                map[string]bool{},
		releaseConditions: kubeConditions("Ready", "True", "TestSuccess", "True"),
	}
	c.put("node", "", obj{"metadata": obj{"name": "cp-1", "labels": obj{"node-role.kubernetes.io/control-plane": ""}},
		"status": obj{"addresses": []any{obj{"type": "Hostname", "address": "cp-1"}, obj{"type": "InternalIP", "address": "10.0.0.5"}}}})
	c.put("node", "", obj{"metadata": obj{"name": "worker-1", "labels": obj{"kubernetes.io/os": "linux"}},
		"status": obj{"addresses": []any{obj{"type": "InternalIP", "address": "10.0.0.6"}}}})
	c.put("storageclass", "", obj{"metadata": obj{"name": "slow"}})
	c.put("storageclass", "", obj{"metadata": obj{"name": "local-path",
		"annotations": obj{"storageclass.kubernetes.io/is-default-class": "true"}}})
	c.put("configmap", migrationReleaseNS, obj{"metadata": obj{"name": "sovereign-variables", "namespace": migrationReleaseNS},
		"data": obj{"SOVEREIGN_PRIMARY_REGION": "region-b"}})
	return c
}

func (c *migrationCluster) put(resource, ns string, o obj) {
	meta, _ := o["metadata"].(obj)
	name, _ := meta["name"].(string)
	c.objects[migrationKey(resource, ns, name)] = o
}

// installRelease puts the release and its controller in the cluster, as a
// cluster that already has them.
func (c *migrationCluster) installRelease() {
	status := obj{"conditions": c.releaseConditions}
	if !c.noHooks {
		status["history"] = []any{obj{"namespace": migrationNS, "testHooks": obj{nonEmpty(c.hookName, migrationFunctionTest): obj{
			"phase": nonEmpty(c.hookPhase, "Succeeded"), "lastStarted": "2026-12-19T07:00:00Z"}}}}
	}
	if c.testJob != "gone" {
		job := proofsJobOf(migrationNS, migrationFunctionTest, map[string]string{"": "Complete", "failed": "Failed"}[c.testJob])
		c.put("jobs.batch", migrationNS, job)
	}
	c.put(resHelmRelease, migrationReleaseNS, obj{"metadata": obj{"name": migrationRelease, "namespace": migrationReleaseNS},
		"spec": obj{"test": obj{"enable": true}}, "status": status})
	if !c.noController {
		c.put("deployment", migrationNS, obj{"metadata": obj{"name": migrationController, "namespace": migrationNS},
			"spec": obj{"template": obj{"spec": obj{"containers": []any{obj{"name": "controller",
				"env": []any{obj{"name": "POD_NAMESPACE", "value": migrationNS}, obj{"name": "WORKER_IMAGE", "value": "registry.local/vm-migration-worker:1"}}}}}}}})
	}
}

// env is the environment of the journeys on this cluster, with a clock that
// moves only when the journey pauses.
func (c *migrationCluster) env() migrationEnv {
	return migrationEnv{
		kubectl: c.kubectl,
		now:     func() time.Time { return c.now },
		sleep: func(ctx context.Context, d time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			c.now = c.now.Add(d)
			return nil
		},
		dial: func(_ context.Context, address string) error {
			c.dials = append(c.dials, address)
			if c.up[address] {
				return nil
			}
			return fmt.Errorf("dial tcp %s: connect: connection refused", address)
		},
	}
}

func (c *migrationCluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	c.calls = append(c.calls, strings.Join(args, " "))
	ns := ""
	if len(args) > 1 && args[0] == "-n" {
		ns, args = args[1], args[2:]
	}
	fail := func(format string, a ...any) ([]byte, error) {
		return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, strings.Join(args, " "), fmt.Sprintf(format, a...))
	}
	if c.broken != "" {
		return fail("%s", c.broken)
	}
	if c.fault != nil {
		if msg := c.fault(strings.Join(args, " ")); msg != "" {
			return fail("%s", msg)
		}
	}
	switch {
	case len(args) == 5 && args[0] == "get" && args[3] == "-o":
		o, ok := c.read(args[1], ns, args[2])
		if !ok {
			return fail("Error from server (NotFound): %s %q not found", args[1], args[2])
		}
		return json.Marshal(o)
	case len(args) >= 4 && args[0] == "get" && args[2] == "-o":
		return json.Marshal(obj{"items": c.listOf(args[1], ns, args[4:])})
	case len(args) == 3 && (args[0] == "apply" || args[0] == "create") && args[1] == "-f" && args[2] == "-":
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if refused := c.write(args[0], string(raw)); refused != "" {
			return fail("%s", refused)
		}
		return []byte("created"), nil
	case len(args) == 5 && args[0] == "delete":
		key := migrationKey(args[1], ns, args[2])
		if o, ok := c.objects[key]; ok && c.lingers != "" && strings.HasPrefix(args[2], c.lingers) {
			o["metadata"].(obj)["deletionTimestamp"] = c.now.Format(time.RFC3339)
			return []byte("deleted"), nil
		}
		delete(c.objects, key)
		return []byte("deleted"), nil
	case len(args) == 7 && args[0] == "patch" && args[5] == "-p":
		o, ok := c.objects[migrationKey(args[1], ns, args[2])]
		if !ok {
			return fail("Error from server (NotFound): %s %q not found", args[1], args[2])
		}
		var patch obj
		if err := json.Unmarshal([]byte(args[6]), &patch); err != nil {
			return fail("the patch is not JSON: %v", err)
		}
		migrationMergePatch(o, patch)
		return []byte("patched"), nil
	case len(args) == 4 && args[0] == "logs" && args[2] == "-c":
		if _, ok := c.objects[migrationKey("job", ns, strings.TrimPrefix(args[1], "job/"))]; !ok {
			return fail("Error from server (NotFound): %s not found", args[1])
		}
		if args[3] == "info" {
			return []byte(nonEmpty(c.info, `{"virtual-size": 2147483648, "filename": "/target/disk.img", "format": "raw"}`)), nil
		}
		return []byte(nonEmpty(c.hash, migrationRawSHA256+"  /target/disk.img\n")), nil
	case len(args) == 4 && args[0] == "label" && args[1] == "node":
		n, ok := c.objects[migrationKey("node", "", args[2])]
		if !ok {
			return fail("Error from server (NotFound): nodes %q not found", args[2])
		}
		labels := n["metadata"].(obj)["labels"].(obj)
		if k, removed := strings.CutSuffix(args[3], "-"); removed {
			delete(labels, k)
		} else {
			k, v, _ := strings.Cut(args[3], "=")
			labels[k] = v
		}
		return []byte("labeled"), nil
	}
	return fail("the fake has no answer for %v", args)
}

// read is one object, with the controller's step of a Migration played first.
func (c *migrationCluster) read(resource, ns, name string) (obj, bool) {
	o, ok := c.objects[migrationKey(resource, ns, name)]
	if ok && resource == resMigration {
		c.advance(o, name)
	}
	return o, ok
}

// listOf lists the objects of a resource in name order, filtered by one
// "-l key=value" when given.
func (c *migrationCluster) listOf(resource, ns string, extra []string) []obj {
	var key, value string
	if len(extra) == 2 && extra[0] == "-l" {
		key, value, _ = strings.Cut(extra[1], "=")
	}
	var keys []string
	for k := range c.objects {
		if strings.HasPrefix(k, resource+"|"+ns+"|") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := []obj{}
	for _, k := range keys {
		o := c.objects[k]
		if key != "" && kube.Object(o).Str("metadata", "labels", key) != value {
			continue
		}
		out = append(out, o)
	}
	return out
}

// write is apply or create of one document: the release as YAML, or one JSON
// object. It returns the message of a refusal, or "" when the cluster took the
// document.
func (c *migrationCluster) write(verb, doc string) string {
	if !strings.HasPrefix(strings.TrimSpace(doc), "{") {
		if strings.Contains(doc, "${") {
			return "error: the release has a variable left unsubstituted"
		}
		if strings.Contains(doc, "\n  name: "+migrationKinds+"\n") {
			c.kinds = doc
			c.put(resHelmRelease, migrationReleaseNS, obj{"metadata": obj{"name": migrationKinds, "namespace": migrationReleaseNS}})
			c.created[migrationKey(resHelmRelease, migrationReleaseNS, migrationKinds)] = obj{"yaml": doc}
			return ""
		}
		if _, ok := c.objects[migrationKey(resHelmRelease, migrationReleaseNS, migrationKinds)]; !ok {
			return "error: the release came before the platform's part it depends on"
		}
		c.release = doc
		c.installRelease()
		c.created[migrationKey(resHelmRelease, migrationReleaseNS, migrationRelease)] = obj{"yaml": doc}
		return ""
	}
	var o, copied obj
	if err := json.Unmarshal([]byte(doc), &o); err != nil {
		return "error: the document is not JSON: " + err.Error()
	}
	_ = json.Unmarshal([]byte(doc), &copied)
	resource := map[string]string{
		"SourceProvider": resProvider, "StorageMap": resStorageMap, "NetworkMap": resNetworkMap,
		"MigrationPlan": resPlan, "Migration": resMigration, "Workspace": resWorkspace, "Job": "job",
	}[kube.Object(o).Str("kind")]
	if resource == "" {
		return fmt.Sprintf("error: the fake does not serve kind %q", kube.Object(o).Str("kind"))
	}
	name, ns := kube.Object(o).Name(), kube.Object(o).Namespace()
	key := migrationKey(resource, ns, name)
	if _, exists := c.objects[key]; exists && verb == "create" {
		return fmt.Sprintf("Error from server (AlreadyExists): %s %q already exists", resource, name)
	}
	if resource == resWorkspace && kube.Object(o).Str("spec", "forProvider", "module") == migrationForeignModule && !c.admitForeign {
		return nonEmpty(c.refusal, `admission webhook "validate.kyverno.svc-fail" denied the request: resource Workspace/`+
			ns+"/"+name+" was blocked due to the following policies vm-migration-landing-workspaces: check-module: module address not allowed in "+ns)
	}
	c.created[key] = copied
	switch {
	case resource == "job" && c.jobFails:
		o["status"] = obj{"conditions": kubeConditions("Failed", "True")}
	case resource == "job":
		o["status"] = obj{"conditions": kubeConditions("Complete", "True")}
	case resource == c.notReady:
		o["status"] = obj{"conditions": []obj{{"type": "Ready", "status": "False", "reason": "DatastoreNotFound", "message": "no datastore image"}}}
	case resource != resMigration:
		o["status"] = obj{"conditions": kubeConditions("Ready", "True")}
	}
	c.objects[key] = o
	return ""
}

// advance plays one step of the controller on a Migration.
func (c *migrationCluster) advance(m obj, name string) {
	status, _ := m["status"].(obj)
	if status == nil {
		status = obj{}
		m["status"] = status
	}
	spec, _ := m["spec"].(obj)
	rollback, _ := spec["rollback"].(obj)
	phase, _ := status["phase"].(string)
	claim, volume, workspace := name+"-disk-0", "pvc-"+name, "landing-"+name
	if cancel, _ := spec["cancel"].([]any); len(cancel) == 1 && cancel[0] == migrationVM && !migrationEnded(phase) {
		switch c.onCancel {
		case "":
			status["phase"] = "Canceled"
			status["vms"] = []any{obj{"id": migrationVM, "phase": "Canceled"}}
		case "machine":
			status["vms"] = []any{obj{"id": migrationVM, "phase": "Canceled"}}
		case "phase":
			status["phase"] = "Canceled"
		case "deleting":
			m["metadata"].(obj)["deletionTimestamp"] = c.now.Format(time.RFC3339)
		case "removed":
			delete(c.objects, migrationKey(resMigration, migrationNS, name))
		case "other":
			status["vms"] = []any{obj{"id": "vm-other", "phase": "Canceled"}, obj{"id": migrationVM, "phase": "Copying"}}
		}
		return
	}
	if holder := c.holder(name); holder != "" && c.machine == "" && (phase == "" || phase == "Running") {
		status["phase"] = "Running"
		status["vms"] = []any{obj{"id": migrationVM, "phase": "Pending", "error": obj{"reason": "MachineBusy",
			"message": fmt.Sprintf("the Migration %q holds the machine", holder)}}}
		return
	}
	switch {
	case c.machine == "running":
		status["phase"] = "Running"
		status["vms"] = []any{obj{"id": migrationVM, "phase": "Copying"}}
	case c.machine == "failed":
		status["phase"] = "Failed"
		status["vms"] = []any{obj{"id": migrationVM, "phase": "Failed",
			"error": obj{"reason": "SourceNotDescribable", "message": "the image provider cannot describe debian-12"}}}
	case phase == "":
		status["phase"] = "Running"
	case phase == "Running":
		c.put("persistentvolumeclaim", migrationNS, obj{"metadata": obj{"name": claim, "namespace": migrationNS}})
		c.put("persistentvolume", "", obj{"metadata": obj{"name": volume}})
		disks := []any{obj{"claim": claim, "volume": volume, "volumeId": "local-" + name}}
		if c.disks != nil {
			disks = c.disks
		}
		vm := obj{"id": migrationVM, "phase": "AwaitingCutover", "disks": disks}
		status["phase"] = "AwaitingCutover"
		if spec["cutover"] != nil {
			c.landed++
			status["phase"], vm["phase"] = "Landed", "Landed"
			if !c.noServerID {
				vm["serverId"] = "vm-" + name
			}
			if !c.noPortIP {
				ip := fmt.Sprintf("10.0.0.%d", 40+c.landed)
				vm["port"] = obj{"ip": ip}
				c.up[net.JoinHostPort(ip, "22")] = !c.unreachable
			}
			ready := kubeConditions("Ready", "True")
			if c.landingNotReady {
				ready = kubeConditions("Ready", "False")
			}
			count := 1
			if c.landings != 0 {
				count = max(c.landings, 0)
			}
			for i := range count {
				c.put(resWorkspace, migrationNS, obj{
					"metadata": obj{"name": workspace + strings.Repeat("-b", i), "namespace": migrationNS, "labels": obj{migrationLabel: name}},
					"spec": obj{
						"providerConfigRef": obj{"kind": "ProviderConfig", "name": "vm-migration-landing"},
						"forProvider": obj{"source": "Remote", "module": migrationLandingModule, "varFiles": []any{obj{"key": "facts.json", "source": "SecretKey"}},
							"vars": []any{obj{"key": "landing_stage", "value": nonEmpty(c.stage, "server")}, obj{"key": "machine_name", "value": migrationVM},
								obj{"key": migrationAdoptVar, "value": ""}}}},
					"status": obj{"conditions": ready},
				})
			}
		}
		status["vms"] = []any{vm}
	case phase == "Landed" && rollback["requested"] == true:
		status["phase"] = "RolledBack"
		delete(c.objects, migrationKey(resWorkspace, migrationNS, workspace))
		delete(c.objects, migrationKey("persistentvolumeclaim", migrationNS, claim))
		if !c.keepVolume {
			delete(c.objects, migrationKey("persistentvolume", "", volume))
		}
	case phase == "Landed" && spec["accept"] == true:
		status["phase"] = "Accepted"
		if !c.keepWorkspace {
			delete(c.objects, migrationKey(resWorkspace, migrationNS, workspace))
		}
		if c.downAfterAccept {
			for a := range c.up {
				c.up[a] = false
			}
		}
	}
}

// migrationLandingModule is the module address of the fake's landing
// Workspaces.
const migrationLandingModule = "git::https://gitea.local/catalog/openova.git//infra/providers/local/day2/virtualmachine"

// holder is the other Migration that holds the machine, by the controller's
// rule: one that has started and has not ended, nor has its machine.
func (c *migrationCluster) holder(name string) string {
	for _, o := range c.listOf(resMigration, migrationNS, nil) {
		m := kube.Object(o)
		phase := m.Str("status", "phase")
		if m.Name() == name || phase == "" || migrationEnded(phase) || m.Str("metadata", "deletionTimestamp") != "" {
			continue
		}
		for _, vm := range m.Objects("status", "vms") {
			if vm.Str("id") == migrationVM && vm.Str("phase") != "Pending" && !migrationEnded(vm.Str("phase")) {
				return m.Name()
			}
		}
	}
	return ""
}

// migrationMergePatch applies a JSON merge patch to o in place.
func migrationMergePatch(o, patch obj) {
	for k, v := range patch {
		sub, isObj := v.(obj)
		dst, hasObj := o[k].(obj)
		switch {
		case v == nil:
			delete(o, k)
		case isObj && hasObj:
			migrationMergePatch(dst, sub)
		default:
			o[k] = v
		}
	}
}

// createdOf is what a run wrote of one resource.
func (c *migrationCluster) createdOf(resource string) []kube.Object {
	var keys []string
	for k := range c.created {
		if strings.HasPrefix(k, resource+"|") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []kube.Object
	for _, k := range keys {
		out = append(out, kube.Object(c.created[k]))
	}
	return out
}

// leftBehind lists what a run created and the cluster still has.
func (c *migrationCluster) leftBehind() []string {
	var out []string
	for k := range c.created {
		if _, ok := c.objects[k]; ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// runMigration runs one migration check on the fake cluster and then the
// clean-ups the run registered, as the runner does at the end of a run.
func runMigration(t *testing.T, check Check, repo string) *runner {
	t.Helper()
	atEnd = nil
	r := runCheck(t, "none", check, &CheckContext{RepoRoot: repo})
	r.runAtEnd(context.Background())
	return r
}

// migrationSteps is the status of each step of a run by id, with the error of
// a failed one.
func migrationSteps(r *runner) map[string]string {
	out := map[string]string{}
	for _, s := range r.run.Steps {
		out[s.ID] = string(s.Status)
		if s.Error != "" {
			out[s.ID] += ": " + s.Error
		}
	}
	return out
}

func TestMigrationWaitFor_ReadsUntilDoneAndPausesBetween(t *testing.T) {
	c := newMigrationCluster()
	e, start, reads := c.env(), c.now, 0
	err := e.waitFor(context.Background(), time.Minute, "x", func() (bool, string, error) {
		reads++
		return reads == 3, fmt.Sprint("read ", reads), nil
	})
	if err != nil || reads != 3 || c.now.Sub(start) != 2*migrationPoll {
		t.Errorf("err=%v after %d reads and %s", err, reads, c.now.Sub(start))
	}
}

func TestMigrationWaitFor_EndsAtTheLimitWithTheLastState(t *testing.T) {
	c := newMigrationCluster()
	e, start, reads := c.env(), c.now, 0
	err := e.waitFor(context.Background(), time.Minute, "the thing Ready", func() (bool, string, error) {
		reads++
		return false, fmt.Sprint("read ", reads), nil
	})
	if err == nil || err.Error() != "the thing Ready: not reached within 1m0s; last state: read 13" || c.now.Sub(start) != time.Minute {
		t.Errorf("err=%v after %d reads and %s", err, reads, c.now.Sub(start))
	}
	err = e.waitFor(context.Background(), 0, "y", func() (bool, string, error) { return false, "", nil })
	if err == nil || !strings.HasSuffix(err.Error(), "last state: nothing read") {
		t.Errorf("a wait with no state read: %v", err)
	}
}

func TestMigrationWaitFor_AProbeErrorEndsTheWaitAtOnce(t *testing.T) {
	c := newMigrationCluster()
	e, start, reads := c.env(), c.now, 0
	err := e.waitFor(context.Background(), time.Hour, "z", func() (bool, string, error) {
		reads++
		return false, "phase=Failed", errors.New("phase=Failed")
	})
	if err == nil || err.Error() != "z: phase=Failed" || reads != 1 || !c.now.Equal(start) {
		t.Errorf("err=%v after %d reads and %s", err, reads, c.now.Sub(start))
	}
}

func TestMigrationWaitFor_AnEndedContextEndsTheWait(t *testing.T) {
	c := newMigrationCluster()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.env().waitFor(ctx, time.Hour, "w", func() (bool, string, error) { return false, "phase=Running", nil })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "last state: phase=Running") {
		t.Errorf("err=%v", err)
	}
}

// A Migration that reaches a phase it cannot leave ends the wait for another
// phase at once, without a pause, naming the phase it reached.
func TestMigrationWaitPhase_AnEndedPhaseEndsTheWaitAtOnce(t *testing.T) {
	for _, phase := range []string{"Accepted", "RolledBack", "Failed", "Canceled"} {
		c := newMigrationCluster()
		c.put(resMigration, migrationNS, obj{"metadata": obj{"name": "m", "namespace": migrationNS}, "status": obj{"phase": phase}})
		start := c.now
		m, err := c.env().waitPhase(context.Background(), kube.Region{ID: "a"}, "m", "Landed", time.Hour)
		if err == nil || err.Error() != "Migration m Landed: phase="+phase || !c.now.Equal(start) || m.Str("status", "phase") != phase {
			t.Errorf("phase %s: err=%v after %s", phase, err, c.now.Sub(start))
		}
	}
	c := newMigrationCluster()
	c.put(resMigration, migrationNS, obj{"metadata": obj{"name": "m", "namespace": migrationNS}, "status": obj{"phase": "AwaitingCutover"}})
	if _, err := c.env().waitPhase(context.Background(), kube.Region{ID: "a"}, "m", "AwaitingCutover", time.Hour); err != nil {
		t.Errorf("the phase waited for: %v", err)
	}
	if _, err := c.env().waitPhase(context.Background(), kube.Region{ID: "a"}, "gone", "Landed", time.Minute); err == nil ||
		err.Error() != "Migration gone Landed: not reached within 1m0s; last state: absent" {
		t.Errorf("an absent Migration: %v", err)
	}
	c.fault = func(string) string { return "etcdserver: request timed out" }
	start := c.now
	if _, err := c.env().waitPhase(context.Background(), kube.Region{ID: "a"}, "m", "Landed", time.Hour); err == nil ||
		!strings.HasSuffix(err.Error(), "etcdserver: request timed out") || !c.now.Equal(start) {
		t.Errorf("a read that fails: %v after %s", err, c.now.Sub(start))
	}
}

// The run puts the first worker node in the machine pool, the first node when
// the cluster has only control-plane nodes, and fails on a cluster that lists
// none. The network map takes the /24 of the first IPv4 internal address.
func TestMigrationFixture_ThePoolNodeAndTheNodeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name, label, fail string
		set               func(c *migrationCluster)
	}{
		{"two workers", "worker-1", "", func(c *migrationCluster) {
			c.put("node", "", obj{"metadata": obj{"name": "worker-2", "labels": obj{}},
				"status": obj{"addresses": []any{obj{"type": "InternalIP", "address": "10.0.1.7"}}}})
		}},
		{"control-plane nodes only", "cp-1", "", func(c *migrationCluster) { delete(c.objects, migrationKey("node", "", "worker-1")) }},
		{"no node", "", "the cluster lists no node", func(c *migrationCluster) {
			delete(c.objects, migrationKey("node", "", "cp-1"))
			delete(c.objects, migrationKey("node", "", "worker-1"))
		}},
		{"other addresses first", "worker-1", "", func(c *migrationCluster) {
			c.objects[migrationKey("node", "", "cp-1")]["status"] = obj{"addresses": []any{obj{"type": "ExternalIP", "address": "203.0.113.7"},
				obj{"type": "InternalIP", "address": "fd00::5"}, obj{"type": "InternalIP", "address": "10.0.0.5"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			tc.set(c)
			r := runMigration(t, migrationCopyCheck{env: c.env()}, migrationRepo)
			got := migrationSteps(r)
			if tc.fail != "" {
				if !strings.HasPrefix(got["MIG-G01.1"], string(Fail)+": ") || !strings.Contains(got["MIG-G01.1"], tc.fail) {
					t.Errorf("step MIG-G01.1: %q, want a failure naming %q", got["MIG-G01.1"], tc.fail)
				}
				return
			}
			if !strings.Contains(strings.Join(c.calls, "\n"), "label node "+tc.label+" "+migrationPoolLabel+"=migration") {
				t.Errorf("node %s was not put in the pool: %v", tc.label, c.calls)
			}
			networks := c.createdOf(resNetworkMap)
			if len(networks) != 1 || networks[0].Objects("spec", "map")[0].Str("destination", "cidr") != "10.0.0.0/24" {
				t.Errorf("the network map does not land on the node network 10.0.0.0/24: %v", networks)
			}
		})
	}
}

func TestMigrationFixture_ANeedsOneRegion(t *testing.T) {
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := newMigrationCluster()
	f, ok := c.env().prepare(context.Background(), &CheckContext{}, checkRecorder{r: r, id: migrationCopyID}, migrationCopyID)
	got := migrationSteps(r)
	if f != nil || ok || len(got) != 1 || !strings.Contains(got["MIG-G01.1"], "the check needs one region") {
		t.Errorf("prepare with no region: %v %t %v", f, ok, got)
	}
}

func TestMigrationFixture_LeavesWhatItFoundAndUsesTheWriterRegion(t *testing.T) {
	c := newMigrationCluster()
	c.installRelease()
	c.objects[migrationKey("node", "", "worker-1")]["metadata"].(obj)["labels"].(obj)[migrationPoolLabel] = "migration"
	c.put(resProvider, migrationNS, obj{"metadata": obj{"name": migrationProvider, "namespace": migrationNS},
		"status": obj{"conditions": kubeConditions("Ready", "True")}})
	c.objects[migrationKey("configmap", migrationReleaseNS, "sovereign-variables")]["data"].(obj)["SOVEREIGN_WRITER_REGION_ID"] = "region-c"
	r := runMigration(t, migrationCopyCheck{env: c.env()}, t.TempDir())
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G01.1", "MIG-G01.2", "MIG-G01.3", "MIG-G01.4"} {
		if got[id] != string(Pass) {
			t.Errorf("step %s: %q", id, got[id])
		}
	}
	for _, id := range []string{"MIG-G01.end-pool", "MIG-G01.end-" + migrationRelease, "MIG-G01.end-" + migrationProvider} {
		if _, ran := got[id]; ran {
			t.Errorf("step %s removed what the run found", id)
		}
	}
	if c.release != "" || c.kinds != "" {
		t.Error("the run applied a release the cluster already had")
	}
	for _, call := range c.calls {
		if strings.HasPrefix(call, "label ") {
			t.Errorf("the run labelled a node with one already in the pool: %s", call)
		}
	}
	for _, key := range []string{migrationKey(resHelmRelease, migrationReleaseNS, migrationRelease), migrationKey(resProvider, migrationNS, migrationProvider)} {
		if _, ok := c.objects[key]; !ok {
			t.Errorf("%s was removed", key)
		}
	}
	if plans := c.createdOf(resPlan); len(plans) != 1 || plans[0].Str("spec", "target", "region") != "region-c" {
		t.Errorf("the plan lands in %v, want the writer region region-c", plans)
	}
}

func TestMigrationFixture_WithoutTheVariablesTheRegionIsTheWriter(t *testing.T) {
	c := newMigrationCluster()
	delete(c.objects, migrationKey("configmap", migrationReleaseNS, "sovereign-variables"))
	r := runMigration(t, migrationCopyCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	if !strings.Contains(c.release, `writerRegion: "region-a"`) {
		t.Errorf("the release does not write in region-a:\n%s", c.release)
	}
}
