package suite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G03, a virtual machine as an Application (INF-220, INF-230,
// INF-240; ADR-0031; contract C6, docs/contracts/c6-crossplane-conventions.md,
// sections Compositions and selection, Workspace object, Inputs and Errors and
// polling).
//
// The walk installs the Blueprint bp-virtual-machine
// (platform/virtual-machine) through the console, as a User would: an
// Organization of its own (EnsureOrganization), one Application of the
// Blueprint, singleton in the first region of the run (InstallBlueprint), its
// parameters edited through the edit route of the Application and the
// Application deleted through the same route. The Application's chart renders
// one VirtualMachine named as the Application in the Organization's
// namespace; the definition's default Composition, virtualmachine-native of
// the pack, makes of it a unit Workspace of the module day2/virtualmachine,
// named as the machine. The machine boots the image of the bootstrap nodes
// (the fact image_ref): the key of the image catalogue whose native reference
// it is. It has one data disk and no public address: the walk reaches TCP 22
// of its private address from a Pod of catalyst-infra on the Pod network,
// never through a port of a node. Two edits are the parameters deletionProtection
// (true is the annotation helm.sh/resource-policy keep on the VirtualMachine)
// and powerState; a third, a change of the Application's region, is refused
// with 422 placement-immutable, since the Blueprint pins each Application to
// its region. The steps are infG03Steps. Each wait for the machine fails after
// cldG04Wait, the time after which a Workspace that is not Synced is a failure
// (contract C6); a read that fails during a wait is reported as what was
// observed, and the wait goes on. Steps 6 and 8 run whenever step 1 passed: a
// failed walk leaves no machine and no Organization.
const infG03ID = "INF-G03"

const (
	infG03Running  = "Running"
	infG03Stopped  = "Stopped"
	infG03Machines = "virtualmachines.compose.openova.io"
	// infG03Blueprint is the Blueprint the walk installs.
	infG03Blueprint = "bp-virtual-machine"
	// infG03Impl is the key of refs in the image catalogue that the
	// Composition virtualmachine-native passes as the module's implementation.
	infG03Impl    = "native"
	infG03Disk    = "data" // the name of the machine's one data disk
	infG03DiskGiB = 10     // its size, the least the definition takes
	infG03SSH     = 22
	// infG03Keep is the annotation deletionProtection true puts on the
	// VirtualMachine, with the value keep: Helm leaves the object in place
	// when the Application's release is removed.
	infG03Keep = "helm.sh/resource-policy"
	// infG03ChangeHeader is the header in which the edit route names the
	// change it wrote.
	infG03ChangeHeader = "Catalyst-Change-Id"
	// infG03Pinned is the code of the edit route's refusal of a change of the
	// region of an Application of a region-pinned Blueprint.
	infG03Pinned = "placement-immutable"
	// infG03EngineWait bounds one request to the container engine.
	infG03EngineWait = 30 * time.Second
)

var (
	// infG03Key and infG03Flavor are the patterns of spec.image and
	// spec.flavor of the definition; each holds at most 63 characters.
	infG03Key    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	infG03Flavor = regexp.MustCompile(`^[a-z0-9]+([.][a-z0-9]+)*$`)
)

// infG03Steps are the names of the steps, by number.
var infG03Steps = [...]string{
	1: "the inputs of a virtual machine in the primary region: the pack, the facts, the flavor of the bootstrap workers, the module the machine's Composition runs, the catalogue's image of the bootstrap nodes, the names of the walk's Organization and Application, and the nodes",
	2: "an Application of bp-virtual-machine installed in the walk's Organization with powerState Running and deletionProtection false is Ready; its VirtualMachine composes one Workspace, Synced and Ready, and reports powerState Running, a providerId of the pack and a private address whose TCP 22 answers from a Pod of catalyst-infra",
	3: "an edit of the Application's parameters to powerState Stopped and deletionProtection true is accepted with a change identifier; the VirtualMachine carries the annotation helm.sh/resource-policy keep, is Synced and Ready and reports powerState Stopped",
	4: "an edit of the Application's placement to another region is refused with 422 placement-immutable, and the machine stays as step 3 left it",
	5: "an edit back to powerState Running and deletionProtection false: the VirtualMachine has no keep annotation and reports powerState Running, and the private address answers on TCP 22 again",
	6: "the Application deleted: the VirtualMachine and its Workspace are gone (one deletion protection kept, the walk deletes and waits for), the dial Pod is deleted, and only then the walk's Organization is removed",
	7: "on the local pack, the container engine has no container of the machine, by its name and by every cloudId the VirtualMachine reported, and no volume of its data disk",
	8: "the nodes of the region are the nodes of step 1: the machine never joined the cluster",
}

type infG03Check struct {
	kubectl  kubectlFunc
	engine   func(ctx context.Context, path string) (int, error) // the HTTP status of a GET of the container engine
	wait     time.Duration                                       // the longest wait for the machine to reach a state
	interval time.Duration                                       // between two reads of the machine
}

func init() {
	RegisterCheck(infG03Check{kubectl: kube.Region.Run, engine: infG03Engine, wait: cldG04Wait, interval: cldG04Interval})
}

func (infG03Check) ID() string { return infG03ID }

// infG03Machine is what step 1 read: everything the install and the edits
// of the machine need.
type infG03Machine struct {
	provider, fqdn, regionCode string
	flavor, imageRef, image    string            // image: the catalogue's key of imageRef
	prefix                     string            // the fact name_prefix
	composition, module        string            // the Composition of the machine and the module of its Workspace
	org, name                  string            // the walk's Organization (its namespace) and Application (the machine)
	app                        string            // the path of the Application in the API
	nodes                      map[string]string // uid to name of every node of the region
}

// infG03Out are the module's outputs as the VirtualMachine reports them.
type infG03Out struct{ cloudID, providerID, address, power string }

func (c infG03Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case len(cc.Regions) == 0:
		return errors.New("the run has no region")
	case cc.API == nil:
		return errors.New("the run has no console session to install the machine's Application with")
	case cc.Deploy == nil || cc.Deploy.ID == "":
		return errors.New("the run names no deployment, so the machine's Application cannot be read")
	}
	region := cc.Regions[0]
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", infG03ID, n), infG03Steps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	var m infG03Machine
	if !checkStep(rec, infG03ID, 1, infG03Steps[1], func(ev Evidence) (err error) {
		m, err = c.inputs(ctx, cc.Deploy.ID, region, time.Now(), ev)
		return err
	}) {
		skip(2, 8, 1)
		return nil
	}
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: m.name}
	// seen are the cloud identifiers the VirtualMachine reported; kept is
	// whether an edit with deletionProtection true may be in force.
	seen, kept := []string{}, false
	machine := func(ev Evidence, want string, keep bool) error {
		out, err := c.await(ctx, region, m, want, keep, d, ev)
		if out.cloudID != "" && !slices.Contains(seen, out.cloudID) {
			seen = append(seen, out.cloudID)
		}
		return err
	}
	walk := [...]func(ev Evidence) error{
		2: func(ev Evidence) error {
			if err := EnsureOrganization(ctx, cc, m.org); err != nil {
				return err
			}
			if err := InstallBlueprint(ctx, cc, m.org, infG03Blueprint, m.name, m.values(infG03Running, false)); err != nil {
				return err
			}
			return machine(ev, infG03Running, false)
		},
		3: func(ev Evidence) error {
			kept = true
			if err := c.edit(ctx, cc, m, map[string]any{"parameters": m.values(infG03Stopped, true)}, ev); err != nil {
				return err
			}
			return machine(ev, infG03Stopped, true)
		},
		4: func(ev Evidence) error {
			if err := c.move(ctx, cc, m, cc.Regions[1].ID, ev); err != nil {
				return err
			}
			return machine(ev, infG03Stopped, true)
		},
		5: func(ev Evidence) error {
			if err := c.edit(ctx, cc, m, map[string]any{"parameters": m.values(infG03Running, false)}, ev); err != nil {
				return err
			}
			err := machine(ev, infG03Running, false)
			if err == nil {
				kept = false
			}
			return err
		},
	}
	ok := true
	for n := 2; n <= 5; n++ {
		if !ok {
			skip(n, 5, n-1)
			break
		}
		if n == 4 && len(cc.Regions) < 2 {
			rec.Skip(fmt.Sprintf("%s.%d", infG03ID, n), infG03Steps[n], "the run has one region: an edit that moves the Application to another region needs a second")
			continue
		}
		ok = checkStep(rec, infG03ID, n, infG03Steps[n], walk[n])
	}
	// Step 6 runs whatever steps 2 to 5 did: step 2 may have installed.
	gone := checkStep(rec, infG03ID, 6, infG03Steps[6], func(ev Evidence) error {
		ev["dial_pods"] = d.Pods()
		stopped := d.Stop(ctx)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait+fixtureWaits.gone+cldG04Cleanup)
		defer cancel()
		// The Organization's namespace holds the inputs the machine reads, so
		// it is removed only once the machine is confirmed gone.
		left, removed := c.remove(cleanup, cc, region, m, kept, ev)
		ev["machine_gone"] = left
		if !left {
			return errors.Join(removed, fmt.Errorf("the walk keeps the Organization %s: the machine is not confirmed gone, and its namespace may still hold the VirtualMachine %s/%s and the inputs the machine reads", m.org, m.org, m.name), stopped)
		}
		return errors.Join(removed, RemoveOrganization(cleanup, cc, m.org), stopped)
	})
	id7 := fmt.Sprintf("%s.%d", infG03ID, 7)
	switch {
	case !gone:
		rec.Skip(id7, infG03Steps[7], "step 6 must pass first")
	case m.provider != "local":
		rec.Skip(id7, infG03Steps[7], fmt.Sprintf("the suite reads the machines of the local pack's container engine only; it lists no servers of the cloud of the pack %s", m.provider))
	default:
		checkStep(rec, infG03ID, 7, infG03Steps[7], func(ev Evidence) error { return c.vanished(ctx, m, seen, ev) })
	}
	checkStep(rec, infG03ID, 8, infG03Steps[8], func(ev Evidence) error { return c.untouched(ctx, region, m, ev) })
	return nil
}

// inputs is step 1.
func (c infG03Check) inputs(ctx context.Context, deployment string, region kube.Region, now time.Time, ev Evidence) (infG03Machine, error) {
	g04 := cldG04Check{kubectl: c.kubectl}
	vars, err := g04.data(ctx, region, "flux-system", "sovereign-variables")
	if err != nil {
		return infG03Machine{}, err
	}
	m := infG03Machine{provider: vars["PROVIDER"], fqdn: vars["SOVEREIGN_FQDN"]}
	ev["provider"], ev["fqdn"] = m.provider, m.fqdn
	switch {
	case !cldG04Pack.MatchString(m.provider):
		return m, fmt.Errorf("PROVIDER of ConfigMap flux-system/sovereign-variables is %q, not the name of a provider pack", m.provider)
	case !cldG04FQDN.MatchString(m.fqdn):
		return m, fmt.Errorf("SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is %q, not a domain name", m.fqdn)
	}
	facts, err := g04.document(ctx, region, "infrastructure-facts", "facts.auto.tfvars.json")
	if err != nil {
		return m, err
	}
	m.regionCode, _ = facts["region_code"].(string)
	m.imageRef, _ = facts["image_ref"].(string)
	m.prefix, _ = facts["name_prefix"].(string)
	ev["region_code"], ev["image_ref"], ev["name_prefix"] = m.regionCode, m.imageRef, m.prefix
	switch {
	case m.regionCode == "":
		return m, errors.New("the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code")
	case m.imageRef == "":
		return m, errors.New("the facts of ConfigMap catalyst-infra/infrastructure-facts have no image_ref")
	case !cldG04Pack.MatchString(m.prefix):
		return m, fmt.Errorf("the facts of ConfigMap catalyst-infra/infrastructure-facts give name_prefix %q, not a prefix of resource names", m.prefix)
	}
	inputs, err := g04.document(ctx, region, "sovereign-base-inputs", "inputs.auto.tfvars.json")
	if err != nil {
		return m, err
	}
	if m.flavor, err = cldG04WorkerFlavor(inputs, m.regionCode); err != nil {
		return m, err
	}
	ev["flavor"] = m.flavor
	if len(m.flavor) > 63 || !infG03Flavor.MatchString(m.flavor) {
		return m, fmt.Errorf("the flavor %q of the bootstrap workers is not a flavor a VirtualMachine takes (%s, at most 63 characters)", m.flavor, infG03Flavor)
	}
	m.composition, m.module, err = g04.module(ctx, region, m.provider, infG03Machines, "VirtualMachine", "day2/virtualmachine", "machine's")
	ev["composition"], ev["module"] = m.composition, m.module
	if err != nil {
		return m, err
	}
	catalogue, err := g04.document(ctx, region, "machine-images", "machine-images.auto.tfvars.json")
	if err != nil {
		return m, err
	}
	if m.image, err = infG03Image(catalogue, m.imageRef); err != nil {
		return m, err
	}
	ev["image"] = m.image
	m.name = infG03Name(NewRunID(now))
	m.org = "gate-" + m.name
	m.app = "/api/v1/sovereigns/" + url.PathEscape(deployment) + "/applications/" + url.PathEscape(m.name) + "?namespace=" + url.QueryEscape(m.org)
	ev["organization"], ev["application"], ev["blueprint"] = m.org, m.name, infG03Blueprint
	ev["workspace"], ev["machine"] = m.name, infG03Instance(m.prefix, m.org, m.name)
	nodes, err := g04.nodes(ctx, region)
	if err != nil {
		return m, err
	}
	m.nodes = map[string]string{}
	for _, n := range nodes {
		m.nodes[n.uid] = n.name
	}
	ev["nodes"] = len(m.nodes)
	if len(m.nodes) == 0 {
		return m, errors.New("the region lists no node")
	}
	return m, nil
}

// infG03Image is the key of the image catalogue (the document of ConfigMap
// catalyst-infra/machine-images, schema
// infra/providers/_contract/machine-images.schema.json) whose native
// reference is ref, the first in order of the keys a VirtualMachine's
// spec.image takes.
func infG03Image(catalogue map[string]any, ref string) (string, error) {
	images, _ := catalogue["machine_images"].(map[string]any)
	keys := make([]string, 0, len(images))
	for k := range images {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entry, _ := images[k].(map[string]any)
		if len(k) <= 63 && infG03Key.MatchString(k) && kube.Object(entry).Str("refs", infG03Impl) == ref {
			return k, nil
		}
	}
	return "", fmt.Errorf("the image catalogue of ConfigMap %s/machine-images has no image whose %s reference is the image_ref %q of the facts, keys %q", cldG04NS, infG03Impl, ref, keys)
}

// infG03Name is the machine's name for a run identifier: the time and the
// random part of it.
func infG03Name(runID string) string {
	id := strings.ToLower(runID) // 20060102t150405z-abcd
	return "g03-" + id[9:15] + "-" + id[17:]
}

// infG03Instance is the name the module gives the machine (behaviour 1 of
// the module): <prefix>-vm-<namespace>-<name>; when that is longer than 63
// characters, its first 54 characters, a dash and the first 8 hexadecimal
// characters of the SHA-256 of <namespace>/<name>.
func infG03Instance(prefix, namespace, name string) string {
	full := prefix + "-vm-" + namespace + "-" + name
	if len(full) <= 63 {
		return full
	}
	sum := sha256.Sum256([]byte(namespace + "/" + name))
	return full[:54] + "-" + hex.EncodeToString(sum[:])[:8]
}

// values are the Application's parameters for powerState power and
// deletionProtection protect. An edit sends them all: the parameters of an
// edit replace the ones stored.
func (m infG03Machine) values(power string, protect bool) map[string]any {
	return map[string]any{"flavor": m.flavor, "image": m.image, "powerState": power,
		"dataDisks":          []map[string]any{{"name": infG03Disk, "sizeGiB": infG03DiskGiB}},
		"deletionProtection": protect}
}

// edit sends body to the Application's edit route and wants it accepted
// (200, or 202 for a change the controller applies) with the identifier of
// the change it wrote.
func (c infG03Check) edit(ctx context.Context, cc *CheckContext, m infG03Machine, body map[string]any, ev Evidence) error {
	res, err := cc.API.Do(ctx, http.MethodPut, m.app, body)
	if err != nil {
		return err
	}
	change := res.Header.Get(infG03ChangeHeader)
	ev["edit_status"], ev["change_id"] = res.Status, change
	switch {
	case res.Status != http.StatusOK && res.Status != http.StatusAccepted:
		return fmt.Errorf("PUT %s: HTTP %d (want 200 or 202): %s", m.app, res.Status, trunc(string(res.Body), 300))
	case change == "":
		return fmt.Errorf("PUT %s answers %d without the header %s naming the change it wrote", m.app, res.Status, infG03ChangeHeader)
	}
	return nil
}

// move asks the edit route to place the Application in the region to, and
// wants the refusal of a region-pinned Blueprint: 422 placement-immutable on
// the field placement.
func (c infG03Check) move(ctx context.Context, cc *CheckContext, m infG03Machine, to string, ev Evidence) error {
	res, err := cc.API.Do(ctx, http.MethodPut, m.app, map[string]any{"placement": map[string]any{"mode": "singleton", "regions": []string{to}}})
	if err != nil {
		return err
	}
	var refusal struct {
		Code  string `json:"code"`
		Field string `json:"field"`
	}
	_ = res.JSON(&refusal)
	ev["to"], ev["edit_status"], ev["code"], ev["field"] = to, res.Status, refusal.Code, refusal.Field
	if res.Status != http.StatusUnprocessableEntity || refusal.Code != infG03Pinned || refusal.Field != "placement" {
		return fmt.Errorf("PUT %s moving the Application to region %s: HTTP %d code %q field %q (want 422 %s on placement): %s",
			m.app, to, res.Status, refusal.Code, refusal.Field, infG03Pinned, trunc(string(res.Body), 300))
	}
	return nil
}

// remove deletes the Application, which may be gone already, and waits
// until the VirtualMachine and its Workspace are gone. When an edit with
// deletionProtection true may be in force (kept), the release's removal
// leaves the VirtualMachine: the walk deletes it and waits until it is gone,
// so that a failed walk leaves no machine, and the step fails. gone is true
// only when the console accepted the DELETE and the VirtualMachine and its
// Workspace were seen gone; the caller removes the Organization only then.
func (c infG03Check) remove(ctx context.Context, cc *CheckContext, region kube.Region, m infG03Machine, kept bool, ev Evidence) (gone bool, err error) {
	res, err := cc.API.Do(ctx, http.MethodDelete, m.app, nil)
	if err != nil {
		return false, err
	}
	ev["delete_status"], ev["kept"] = res.Status, kept
	if res.Status != http.StatusOK && res.Status != http.StatusAccepted && res.Status != http.StatusNotFound {
		return false, fmt.Errorf("DELETE %s: HTTP %d (want 200, 202 or 404): %s", m.app, res.Status, trunc(string(res.Body), 300))
	}
	var left error
	if kept {
		left = fmt.Errorf("deletionProtection true may still be in force (step 5 did not pass), so the walk deletes the VirtualMachine %s/%s itself", m.org, m.name)
		if _, err := c.kubectl(region, ctx, nil, "delete", infG03Machines, m.name, "-n", m.org, "--ignore-not-found", "--wait=false"); err != nil {
			return false, errors.Join(left, err)
		}
	}
	if _, err := c.await(ctx, region, m, "", false, nil, ev); err != nil {
		return false, errors.Join(left, err)
	}
	return true, left
}

// await polls until the VirtualMachine and its Workspace are in the state of
// an edit to powerState want and deletionProtection keep (infG03State); for
// Running, until TCP 22 of the private address also answers a dial from a
// Pod of catalyst-infra. An empty want waits until both are gone. A read
// that fails is what that poll observed, and the wait goes on: only the end
// of the wait fails the step. It returns the outputs last read.
func (c infG03Check) await(ctx context.Context, region kube.Region, m infG03Machine, want string, keep bool, d *Dialer, ev Evidence) (infG03Out, error) {
	start, failed := time.Now(), 0
	from := DialSource{Namespace: cldG04NS}
	g04 := cldG04Check{kubectl: c.kubectl}
	var out infG03Out
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		vm, err := g04.object(ctx, region, "get", infG03Machines, m.name, "-n", m.org, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		ws, err := g04.object(ctx, region, "get", cldG04Workspaces, m.name, "-n", m.org, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		o, detail, done := infG03State(m.name, m.provider, vm, ws, want, keep)
		if vm != nil {
			out = o
		}
		if !done || want != infG03Running {
			return done, detail, nil
		}
		if err := d.Start(ctx, []DialSource{from}); err != nil {
			return false, detail, err
		}
		res, err := d.Dial(ctx, from, DialTarget{Address: o.address, Port: infG03SSH})
		if err != nil {
			return false, detail, err
		}
		detail += fmt.Sprintf("; TCP %d of %s from a Pod of %s: %s %q (the control dial to the cluster DNS: %s)", infG03SSH, o.address, cldG04NS, res.Outcome, res.Output, res.Control)
		return res.Control == DialConnected && res.Outcome == DialConnected, detail, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	ev["cloud_id"], ev["provider_id"], ev["private_address"], ev["power_state"] = out.cloudID, out.providerID, out.address, out.power
	return out, err
}

// infG03State describes the VirtualMachine vm and the Workspace ws of the
// machine name (nil: absent), returns the machine's outputs as the
// VirtualMachine's status reports them and says whether they are in the state
// of an edit to powerState want and deletionProtection keep. An empty want is
// the state of neither. Else the edit is applied (spec.powerState want, and
// the annotation helm.sh/resource-policy keep exactly when keep), the
// VirtualMachine and the Workspace are Synced and Ready, the Workspace is the
// one the VirtualMachine composed, the status gives powerState want, a
// cloudId, providerId <pack>:<cloudId> and, for Running, an IPv4 private
// address.
func infG03State(name, pack string, vm, ws kube.Object, want string, keep bool) (infG03Out, string, bool) {
	var out infG03Out
	vd, vmOK, applied := "the VirtualMachine does not exist", false, false
	if vm != nil {
		out = infG03Out{cloudID: vm.Str("status", "cloudId"), providerID: vm.Str("status", "providerId"), address: vm.Str("status", "privateAddress"), power: vm.Str("status", "powerState")}
		spec, policy := vm.Str("spec", "powerState"), vm.Str("metadata", "annotations", infG03Keep)
		applied = spec == want && (policy == "keep") == keep
		var conditions string
		conditions, vmOK = cldG04Conditions(vm)
		vd = fmt.Sprintf("the VirtualMachine of spec powerState %q and %s %q is %s, status powerState %q, cloudId %q, providerId %q, privateAddress %q",
			spec, infG03Keep, policy, conditions, out.power, out.cloudID, out.providerID, out.address)
	}
	wd, wsOK, composite := "the Workspace does not exist", false, ""
	if ws != nil {
		var conditions string
		conditions, wsOK = cldG04Conditions(ws)
		composite = ws.Str("metadata", "labels", cldG04Composite)
		wd = fmt.Sprintf("the Workspace is %s, composed by %q", conditions, composite)
	}
	detail := vd + "; " + wd
	switch {
	case want == "":
		return out, detail, vm == nil && ws == nil
	case !applied:
		return out, detail + fmt.Sprintf("; the edit to powerState %s with deletionProtection %t is not applied yet", want, keep), false
	}
	done := vmOK && wsOK && composite == name && out.power == want && out.cloudID != "" && out.providerID == pack+":"+out.cloudID
	if want == infG03Running {
		ip := net.ParseIP(out.address)
		done = done && ip != nil && ip.To4() != nil
	}
	return out, detail, done
}

// vanished is step 7: the engine answers 404 for the machine's container, by
// its name and by every identifier seen, and for the volume of its data disk.
func (c infG03Check) vanished(ctx context.Context, m infG03Machine, seen []string, ev Evidence) error {
	machine := infG03Instance(m.prefix, m.org, m.name)
	paths := []string{"/containers/" + url.PathEscape(machine) + "/json"}
	for _, id := range seen {
		paths = append(paths, "/containers/"+url.PathEscape(id)+"/json")
	}
	paths = append(paths, "/volumes/"+url.PathEscape(machine+"-"+infG03Disk))
	answers := map[string]int{}
	var left []string
	for _, p := range paths {
		status, err := c.engine(ctx, p)
		if err != nil {
			return err
		}
		answers[p] = status
		if status != http.StatusNotFound {
			left = append(left, fmt.Sprintf("GET %s answers %d", p, status))
		}
	}
	ev["engine"] = answers
	if len(left) > 0 {
		return fmt.Errorf("after the VirtualMachine is gone the container engine still answers for the machine %s, want 404 for each: %s", machine, strings.Join(left, "; "))
	}
	return nil
}

// untouched is step 8.
func (c infG03Check) untouched(ctx context.Context, region kube.Region, m infG03Machine, ev Evidence) error {
	nodes, err := cldG04Check{kubectl: c.kubectl}.nodes(ctx, region)
	if err != nil {
		return err
	}
	now := map[string]string{}
	for _, n := range nodes {
		now[n.uid] = n.name
	}
	var gone, added []string
	for uid, name := range m.nodes {
		if _, ok := now[uid]; !ok {
			gone = append(gone, name)
		}
	}
	for uid, name := range now {
		if _, ok := m.nodes[uid]; !ok {
			added = append(added, name)
		}
	}
	sort.Strings(gone)
	sort.Strings(added)
	ev["nodes"], ev["gone"], ev["added"] = len(now), gone, added
	if len(gone)+len(added) > 0 {
		return fmt.Errorf("the nodes of the region changed during the walk of the machine: gone %q, added %q", gone, added)
	}
	return nil
}

// infG03Engine sends GET path to the container engine of DOCKER_HOST, or of
// the default socket (cldG17DockerHost), and returns the HTTP status. The
// engine's API answers a path without a version with its own version.
func infG03Engine(ctx context.Context, path string) (int, error) {
	host := cldG17DockerHost()
	network, address := "unix", strings.TrimPrefix(host, "unix://")
	if strings.HasPrefix(host, "tcp://") {
		network, address = "tcp", strings.TrimPrefix(host, "tcp://")
	}
	ctx, cancel := context.WithTimeout(ctx, infG03EngineWait)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://engine"+path, nil)
	if err != nil {
		return 0, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the container engine at %s does not answer GET %s: %v", host, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	return res.StatusCode, nil
}
