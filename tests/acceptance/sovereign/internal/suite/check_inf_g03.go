package suite

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

// Check INF-G03, a virtual machine by Git (INF-220, INF-230; ADR-0031;
// contract C6, docs/contracts/c6-crossplane-conventions.md, sections
// Compositions and selection, Workspace object, Inputs, Errors and polling and
// Single writer; contract C4, section 2.1).
//
// The Workspaces of the ClusterProviderConfig cloud run in the primary region
// (as for CLD-G04), so the walk runs in the first region of the run. The check
// stands in for the writer of virtual machines: it renders the pack's
// template infra/providers/<PROVIDER>/workspaces/virtualmachine.yaml of the
// tree under test, a VirtualMachine
// (platform/crossplane-claims/chart/templates/xrds/virtualmachine.yaml), the
// whole file for every change, and commits it through the Git host and token
// of catalyst-api to the region's folder of the fleet repository
// openova/sovereign-regions, which the Kustomization sovereign-region applies
// and prunes; the commits are those of CLD-G04 (cldG04Check.commit). The
// definition's default Composition, virtualmachine-native of the pack, makes
// of the machine a unit Workspace of the module day2/virtualmachine, named as
// the machine. The machine boots the image of the bootstrap nodes (the fact
// image_ref): the key of the image catalogue, ConfigMap machine-images of
// catalyst-infra, whose native reference it is. It has one data disk and no
// public address: the walk reaches TCP 22 of its private address from a Pod of
// catalyst-infra on the Pod network, never through a port of a node. The steps
// are infG03Steps. Each wait fails after cldG04Wait, the time after which a
// Workspace that is not Synced is a failure (contract C6); a read that fails
// during a wait is reported as what was observed, and the wait goes on. Steps
// 5 and 7 run whenever step 1 passed: a failed walk leaves no machine.
//
// INF-240 walks the same machine as an Application.
const infG03ID = "INF-G03"

const (
	infG03Running  = "Running"
	infG03Stopped  = "Stopped"
	infG03Machines = "virtualmachines.compose.openova.io"
	// infG03Impl is the key of refs in the image catalogue that the
	// Composition virtualmachine-native passes as the module's implementation.
	infG03Impl    = "native"
	infG03Disk    = "data" // the name of the machine's one data disk
	infG03DiskGiB = 10     // its size, the least the definition takes
	infG03SSH     = 22
	// infG03Change is the annotation of the commit that wrote the machine.
	infG03Change = "catalyst.openova.io/change-id"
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
	1: "the inputs of a virtual machine in the primary region: the pack, the region folder, the facts, the flavor of the bootstrap workers, the module the machine's Composition runs, the catalogue's image of the bootstrap nodes, a free machine name and the nodes",
	2: "a VirtualMachine committed to Git with powerState Running composes one Workspace, Synced and Ready, and reports powerState Running, a providerId of the pack and a private address whose TCP 22 answers from a Pod of catalyst-infra",
	3: "powerState Stopped committed to Git: the VirtualMachine and its Workspace are Synced and Ready and the VirtualMachine reports powerState Stopped",
	4: "powerState Running committed to Git again: the VirtualMachine reports powerState Running and the private address answers on TCP 22 again",
	5: "the VirtualMachine's file deleted in Git: the VirtualMachine and its Workspace are gone, and the dial Pod is deleted",
	6: "on the local pack, the container engine has no container of the machine, by its name and by every cloudId the VirtualMachine reported, and no volume of its data disk",
	7: "the nodes of the region are the nodes of step 1: the machine never joined the cluster",
}

type infG03Check struct {
	kubectl  kubectlFunc
	engine   func(ctx context.Context, path string) (int, error) // the HTTP status of a GET of the container engine
	wait     time.Duration                                       // the longest wait for the machine to reach a state
	interval time.Duration                                       // between two reads of the machine
	git      *retry.Policy                                       // the retry of the removal of step 5
}

func init() {
	RegisterCheck(infG03Check{kubectl: kube.Region.Run, engine: infG03Engine, wait: cldG04Wait, interval: cldG04Interval, git: retry.Default()})
}

func (infG03Check) ID() string { return infG03ID }

// infG03Machine is what step 1 read: everything a commit of the machine needs.
type infG03Machine struct {
	provider, fqdn, regionID, regionCode string
	flavor, imageRef, image              string // image: the catalogue's key of imageRef
	prefix                               string // the fact name_prefix
	composition, module                  string // the Composition of the machine and the module of its Workspace
	name, path, template                 string
	nodes                                map[string]string // uid to name of every node of the region
}

// infG03Out are the module's outputs as the VirtualMachine reports them.
type infG03Out struct{ cloudID, providerID, address, power string }

func (c infG03Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to read the virtual machine template from")
	}
	region := cc.Regions[0]
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", infG03ID, n), infG03Steps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	var m infG03Machine
	if !checkStep(rec, infG03ID, 1, infG03Steps[1], func(ev Evidence) (err error) {
		m, err = c.inputs(ctx, cc.RepoRoot, region, time.Now(), ev)
		return err
	}) {
		skip(2, 7, 1)
		return nil
	}
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: m.name}
	// sha is the blob of the machine's file on main, the base of the next
	// update; seen the cloud identifiers the VirtualMachine reported.
	sha, seen, ok := "", []string{}, true
	for _, s := range []struct {
		n     int
		power string
	}{{2, infG03Running}, {3, infG03Stopped}, {4, infG03Running}} {
		if !ok {
			skip(s.n, 4, s.n-1)
			break
		}
		ok = checkStep(rec, infG03ID, s.n, infG03Steps[s.n], func(ev Evidence) error {
			blob, id, err := c.write(ctx, region, m, s.power, sha, ev)
			if err != nil {
				return err
			}
			sha = blob
			out, err := c.await(ctx, region, m, id, s.power, d, ev)
			if out.cloudID != "" && !slices.Contains(seen, out.cloudID) {
				seen = append(seen, out.cloudID)
			}
			return err
		})
	}
	// Steps 5 and 7 run whatever steps 2 to 4 did: step 2 may have committed.
	gone := checkStep(rec, infG03ID, 5, infG03Steps[5], func(ev Evidence) error {
		ev["dial_pods"] = d.Pods()
		stopped := d.Stop(ctx)
		if err := c.remove(ctx, region, m, ev); err != nil {
			return errors.Join(err, stopped)
		}
		_, err := c.await(ctx, region, m, "", "", d, ev)
		return errors.Join(err, stopped)
	})
	id6 := fmt.Sprintf("%s.%d", infG03ID, 6)
	switch {
	case !gone:
		rec.Skip(id6, infG03Steps[6], "step 5 must pass first")
	case m.provider != "local":
		rec.Skip(id6, infG03Steps[6], fmt.Sprintf("the suite reads the machines of the local pack's container engine only; it lists no servers of the cloud of the pack %s", m.provider))
	default:
		checkStep(rec, infG03ID, 6, infG03Steps[6], func(ev Evidence) error { return c.vanished(ctx, m, seen, ev) })
	}
	checkStep(rec, infG03ID, 7, infG03Steps[7], func(ev Evidence) error { return c.untouched(ctx, region, m, ev) })
	return nil
}

// inputs is step 1.
func (c infG03Check) inputs(ctx context.Context, root string, region kube.Region, now time.Time, ev Evidence) (infG03Machine, error) {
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
	ks, err := g04.object(ctx, region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return m, err
	}
	folder := ks.Str("spec", "path")
	match := cldG04Folder.FindStringSubmatch(folder)
	if match == nil || match[1] != m.fqdn {
		return m, fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/%s/regions/<region-id>", folder, m.fqdn)
	}
	m.regionID = match[2]
	facts, err := g04.document(ctx, region, "infrastructure-facts", "facts.auto.tfvars.json")
	if err != nil {
		return m, err
	}
	m.regionCode, _ = facts["region_code"].(string)
	m.imageRef, _ = facts["image_ref"].(string)
	m.prefix, _ = facts["name_prefix"].(string)
	ev["region_id"], ev["region_code"], ev["image_ref"], ev["name_prefix"] = m.regionID, m.regionCode, m.imageRef, m.prefix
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
	file := filepath.Join(root, "infra", "providers", m.provider, "workspaces", "virtualmachine.yaml")
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return m, fmt.Errorf("the pack %s has no virtual machine template: %v", m.provider, err)
	}
	m.template = string(b)
	catalogue, err := g04.document(ctx, region, "machine-images", "machine-images.auto.tfvars.json")
	if err != nil {
		return m, err
	}
	if m.image, err = infG03Image(catalogue, m.imageRef); err != nil {
		return m, err
	}
	ev["image"] = m.image
	m.name = infG03Name(NewRunID(now))
	m.path = "clusters/" + m.fqdn + "/regions/" + m.regionID + "/platform/infrastructure/virtualmachines/" + m.name + ".yaml"
	ev["workspace"], ev["machine"], ev["path"] = m.name, infG03Instance(m.prefix, cldG04NS, m.name), m.path
	if err := c.free(ctx, region, m.name); err != nil {
		return m, err
	}
	if _, err := m.render(infG03Running, cldG04ChangeID(now)); err != nil {
		return m, err
	}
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

// free refuses a machine name that is not the writer's to take: a name of
// cldG04Reserved, and the name of a VirtualMachine or a Workspace that exists
// in the namespace. The Composition names the machine's Workspace as the
// machine, and a Workspace has one writer.
func (c infG03Check) free(ctx context.Context, region kube.Region, name string) error {
	if slices.Contains(cldG04Reserved, name) {
		return fmt.Errorf("the machine name %s is reserved: the bootstrap writes the Workspace %s/%s, and a machine's Workspace takes the machine's name", name, cldG04NS, name)
	}
	g04 := cldG04Check{kubectl: c.kubectl}
	for _, kind := range []struct{ resource, noun string }{{infG03Machines, "VirtualMachine"}, {cldG04Workspaces, "Workspace"}} {
		o, err := g04.object(ctx, region, "get", kind.resource, name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			return err
		}
		if o != nil {
			return fmt.Errorf("a %s %s/%s exists: the walk writes a machine of a name no VirtualMachine or Workspace of the namespace has", kind.noun, cldG04NS, name)
		}
	}
	return nil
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

// render is the file of the machine with powerState power: the template's
// four placeholders replaced, the label app.kubernetes.io/managed-by: flux
// and the annotation catalyst.openova.io/change-id added under metadata
// (contract C4, section 2.1), powerState set and the one data disk of the
// walk in place of the template's empty list. It refuses, before any commit,
// a template that leaves a placeholder or a variable, or that does not hold
// each line the writer edits once, and a file that is not the VirtualMachine
// of this machine as asked: the Kustomization of the region would fail with
// it, not only the machine.
func (m infG03Machine) render(power, changeID string) (string, error) {
	out := strings.NewReplacer("__NAME__", m.name, "__FLAVOR__", m.flavor, "__IMAGE__", m.image, "__ZONE__", "").Replace(m.template)
	for _, line := range []string{"\nmetadata:\n", "\nspec:\n", "\n  dataDisks: []\n"} {
		if n := strings.Count(out, line); n != 1 {
			return "", fmt.Errorf("the template of the pack %s has %d lines %q, want 1", m.provider, n, strings.TrimSpace(line))
		}
	}
	out = strings.Replace(out, "\nmetadata:\n", "\nmetadata:\n  labels:\n    app.kubernetes.io/managed-by: flux\n  annotations:\n    "+infG03Change+": \""+changeID+"\"\n", 1)
	out = strings.Replace(out, "\nspec:\n", "\nspec:\n  powerState: "+power+"\n", 1)
	out = strings.Replace(out, "\n  dataDisks: []\n", fmt.Sprintf("\n  dataDisks:\n    - name: %s\n      sizeGiB: %d\n", infG03Disk, infG03DiskGiB), 1)
	if left := cldG04Left.FindString(out); left != "" {
		return "", fmt.Errorf("the template of the pack %s holds %s, which the writer does not replace", m.provider, left)
	}
	if err := m.check(out, power, changeID); err != nil {
		return "", fmt.Errorf("the template of the pack %s makes a file the writer refuses: %w", m.provider, err)
	}
	return out, nil
}

// check reads the rendered file as the API server would take it.
func (m infG03Machine) check(file, power, changeID string) error {
	tree, err := bornLocalYAML([]byte(file))
	if err != nil {
		return fmt.Errorf("it is not one YAML document the writer reads (%v)", err)
	}
	doc, _ := tree.(map[string]any)
	o := kube.Object(doc)
	disks, _ := o.Get("spec", "dataDisks").([]any)
	disk := kube.Object{}
	if len(disks) == 1 {
		disk, _ = disks[0].(map[string]any)
	}
	switch {
	case o.Str("apiVersion") != cldG04API || o.Str("kind") != "VirtualMachine":
		return fmt.Errorf("it is a %q of %q, not a VirtualMachine of %s", o.Str("kind"), o.Str("apiVersion"), cldG04API)
	case o.Name() != m.name || o.Namespace() != cldG04NS:
		return fmt.Errorf("it names the machine %q in %q, not %s in %s", o.Name(), o.Namespace(), m.name, cldG04NS)
	case o.Str("metadata", "annotations", infG03Change) != changeID || o.Str("metadata", "labels", "app.kubernetes.io/managed-by") != "flux":
		return fmt.Errorf("it gives the change %q and the manager %q, not %s and flux", o.Str("metadata", "annotations", infG03Change), o.Str("metadata", "labels", "app.kubernetes.io/managed-by"), changeID)
	case o.Str("spec", "flavor") != m.flavor || o.Str("spec", "image") != m.image || o.Str("spec", "powerState") != power:
		return fmt.Errorf("it gives flavor %q, image %q and powerState %q, not %q, %q and %s", o.Str("spec", "flavor"), o.Str("spec", "image"), o.Str("spec", "powerState"), m.flavor, m.image, power)
	case len(disks) != 1 || disk.Str("name") != infG03Disk || disk.Str("sizeGiB") != fmt.Sprint(infG03DiskGiB):
		return fmt.Errorf("it gives the data disks %v, not the one disk %s of %d GiB", o.Get("spec", "dataDisks"), infG03Disk, infG03DiskGiB)
	}
	return nil
}

// write commits the file of the machine with powerState power on main: a
// create when sha is empty, else an update of the blob sha. It returns the
// blob written and the change identifier of the commit.
func (c infG03Check) write(ctx context.Context, region kube.Region, m infG03Machine, power, sha string, ev Evidence) (string, string, error) {
	id := cldG04ChangeID(time.Now())
	file, err := m.render(power, id)
	if err != nil {
		return "", "", err
	}
	change := map[string]string{"operation": "create", "path": m.path, "content": base64.StdEncoding.EncodeToString([]byte(file))}
	if sha != "" {
		change["operation"], change["sha"] = "update", sha
	}
	ev["change_id"], ev["power"] = id, power
	answer, err := cldG04Check{kubectl: c.kubectl}.commit(ctx, region, change,
		fmt.Sprintf("Set virtual machine %s of gate check %s to %s", m.name, infG03ID, power), id, ev)
	if err != nil {
		return "", "", err
	}
	var out struct {
		Files []*struct {
			SHA string `json:"sha"`
		} `json:"files"`
	}
	if err := json.Unmarshal(answer, &out); err != nil || len(out.Files) != 1 || out.Files[0] == nil || out.Files[0].SHA == "" {
		return "", "", fmt.Errorf("the Git host's answer names no blob of %s: %s", m.path, cldG04Short(answer))
	}
	return out.Files[0].SHA, id, nil
}

// remove deletes the machine's file on main, if it is there. It runs also
// when the run is cancelled: a walk that fails leaves no machine behind. Each
// attempt reads the file and deletes the blob it read; c.git retries an
// attempt that got no answer or an answer that means "try again"
// (cldG04Again), and the next attempt reads again: a delete whose answer was
// lost ends at the read's 404.
func (c infG03Check) remove(ctx context.Context, region kube.Region, m infG03Machine, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG04Cleanup)
	defer cancel()
	attempts := 0
	err := c.git.Do(cleanup, func() (retry.Kind, error) {
		attempts++
		return c.removeOnce(cleanup, region, m, ev)
	})
	ev["attempts"] = attempts
	return err
}

// removeOnce is one attempt of remove and how it failed.
func (c infG03Check) removeOnce(ctx context.Context, region kube.Region, m infG03Machine, ev Evidence) (retry.Kind, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", cldG04Read, "sh", m.path)
	if err != nil {
		return cldG04Failed(err), err
	}
	body, status := cldG04Status(out)
	ev["read_status"] = status
	switch {
	case status == "404":
		return retry.Final, nil // no commit of step 2 reached the Git host, or the delete is made
	case status != "200":
		return cldG04Again(status), fmt.Errorf("reading %s, the Git host answers %s: %s", m.path, status, cldG04Short(body))
	}
	var file struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &file); err != nil || file.SHA == "" {
		return retry.Final, fmt.Errorf("the Git host's answer for %s names no blob: %s", m.path, cldG04Short(body))
	}
	id := cldG04ChangeID(time.Now())
	ev["change_id"] = id
	_, kind, err := cldG04Check{kubectl: c.kubectl}.commitKind(ctx, region, map[string]string{"operation": "delete", "path": m.path, "sha": file.SHA},
		fmt.Sprintf("Remove virtual machine %s of gate check %s", m.name, infG03ID), id, ev)
	return kind, err
}

// await polls until the VirtualMachine and its Workspace are in the state of
// the change changeID with powerState want (infG03State); for Running, until
// TCP 22 of the private address also answers a dial from a Pod of
// catalyst-infra. An empty want waits until both are gone. A read that fails
// is what that poll observed, and the wait goes on: only the end of the wait
// fails the step. It returns the outputs last read.
func (c infG03Check) await(ctx context.Context, region kube.Region, m infG03Machine, changeID, want string, d *Dialer, ev Evidence) (infG03Out, error) {
	start, failed := time.Now(), 0
	from := DialSource{Namespace: cldG04NS}
	g04 := cldG04Check{kubectl: c.kubectl}
	var out infG03Out
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		vm, err := g04.object(ctx, region, "get", infG03Machines, m.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		ws, err := g04.object(ctx, region, "get", cldG04Workspaces, m.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		o, detail, done := infG03State(m.name, m.provider, vm, ws, changeID, want)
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
// of the change changeID with powerState want. An empty want is the state of
// neither. Else the change is applied, the VirtualMachine and the Workspace
// are Synced and Ready, the Workspace is the one the VirtualMachine composed,
// the status gives powerState want, a cloudId, providerId <pack>:<cloudId>
// and, for Running, an IPv4 private address.
func infG03State(name, pack string, vm, ws kube.Object, changeID, want string) (infG03Out, string, bool) {
	var out infG03Out
	vd, vmOK, applied := "the VirtualMachine does not exist", false, ""
	if vm != nil {
		out = infG03Out{cloudID: vm.Str("status", "cloudId"), providerID: vm.Str("status", "providerId"), address: vm.Str("status", "privateAddress"), power: vm.Str("status", "powerState")}
		applied = vm.Str("metadata", "annotations", infG03Change)
		var conditions string
		conditions, vmOK = cldG04Conditions(vm)
		vd = fmt.Sprintf("the VirtualMachine of change %q is %s, status powerState %q, cloudId %q, providerId %q, privateAddress %q",
			applied, conditions, out.power, out.cloudID, out.providerID, out.address)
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
	case applied != changeID:
		return out, detail + "; change " + changeID + " is not applied yet", false
	}
	done := vmOK && wsOK && composite == name && out.power == want && out.cloudID != "" && out.providerID == pack+":"+out.cloudID
	if want == infG03Running {
		ip := net.ParseIP(out.address)
		done = done && ip != nil && ip.To4() != nil
	}
	return out, detail, done
}

// vanished is step 6: the engine answers 404 for the machine's container, by
// its name and by every identifier seen, and for the volume of its data disk.
func (c infG03Check) vanished(ctx context.Context, m infG03Machine, seen []string, ev Evidence) error {
	machine := infG03Instance(m.prefix, cldG04NS, m.name)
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

// untouched is step 7.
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
