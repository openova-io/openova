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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G03, a virtual machine by Git (INF-220; ADR-0031; contract C6,
// docs/contracts/c6-crossplane-conventions.md, sections Workspace object,
// Inputs and Errors and polling).
//
// The check walks a plain unit Workspace of the pack's module
// infra/providers/<PROVIDER>/day2/virtualmachine, written as the writer of
// unit Workspaces writes it, in the primary region: the Workspaces of the
// ClusterProviderConfig cloud run there (as for CLD-G04). It commits the
// Workspace through the Git host and token of catalyst-api to the region's
// folder of the fleet repository openova/sovereign-regions, which the
// Kustomization sovereign-region applies and prunes; the commits are those of
// CLD-G04 (cldG04Check.commit). The machine boots the image of the bootstrap
// nodes (the fact image_ref), named g03 in a catalogue of one entry that the
// Workspace passes itself, with one data disk. It gets no public address: the
// walk reaches TCP 22 of its private address from a Pod of catalyst-infra on
// the Pod network, never through a port of a node. The steps are infG03Steps.
// Each wait fails after cldG04Wait, the time after which a Workspace that is
// not Synced is a failure (contract C6). Steps 5 and 7 run whenever step 1
// passed: a failed walk leaves no machine.
//
// Later work walks the same machine through the VirtualMachine definition
// (INF-230) and then as an Application (INF-240).
const infG03ID = "INF-G03"

const (
	infG03Running = "Running"
	infG03Stopped = "Stopped"
	infG03Image   = "g03"    // the key of the one image of the catalogue the Workspace passes
	infG03Impl    = "native" // the implementation whose reference the machine boots
	infG03Disk    = "data"   // the name of the machine's one data disk
	infG03SSH     = 22
	// infG03Change is the annotation of the commit that wrote the Workspace.
	infG03Change = "catalyst.openova.io/change-id"
	// infG03EngineWait bounds one request to the container engine.
	infG03EngineWait = 30 * time.Second
)

// infG03Steps are the names of the steps, by number.
var infG03Steps = [...]string{
	1: "the inputs of a virtual machine in the primary region: the pack, the region folder, the module source, the flavor of the bootstrap workers, the image and name prefix of the facts and the nodes",
	2: "a unit Workspace of day2/virtualmachine committed to Git with power_state Running is Synced and Ready and reports power_state Running, a provider_id of the pack and a private address whose TCP 22 answers from a Pod of catalyst-infra",
	3: "power_state Stopped committed to Git: the Workspace is Synced and Ready and reports power_state Stopped",
	4: "power_state Running committed to Git again: the Workspace reports power_state Running and the private address answers on TCP 22 again",
	5: "the Workspace's file deleted in Git: the Workspace is gone, and the dial Pod is deleted",
	6: "on the local pack, the container engine has no container of the machine, by its name and by every cloud_id the Workspace reported, and no volume of its data disk",
	7: "the nodes of the region are the nodes of step 1: the machine never joined the cluster",
}

type infG03Check struct {
	kubectl  kubectlFunc
	engine   func(ctx context.Context, path string) (int, error) // the HTTP status of a GET of the container engine
	wait     time.Duration                                       // the longest wait for the Workspace to reach a state
	interval time.Duration                                       // between two reads of the Workspace
}

func init() {
	RegisterCheck(infG03Check{kubectl: kube.Region.Run, engine: infG03Engine, wait: cldG04Wait, interval: cldG04Interval})
}

func (infG03Check) ID() string { return infG03ID }

// infG03Machine is what step 1 read: everything a commit of the machine needs.
type infG03Machine struct {
	provider, fqdn, regionID, regionCode string
	repoURL, revision, flavor, imageRef  string
	prefix                               string // the fact name_prefix
	name, path                           string
	nodes                                map[string]string // uid to name of every node of the region
}

// infG03Out are the module's outputs as the Workspace reports them.
type infG03Out struct{ cloudID, providerID, address, power string }

func (c infG03Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", infG03ID, n), infG03Steps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	var m infG03Machine
	if !checkStep(rec, infG03ID, 1, infG03Steps[1], func(ev Evidence) (err error) {
		m, err = c.inputs(ctx, region, time.Now(), ev)
		return err
	}) {
		skip(2, 7, 1)
		return nil
	}
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: m.name}
	// sha is the blob of the Workspace's file on main, the base of the next
	// update; seen the cloud identifiers the Workspace reported.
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
func (c infG03Check) inputs(ctx context.Context, region kube.Region, now time.Time, ev Evidence) (infG03Machine, error) {
	g04 := cldG04Check{kubectl: c.kubectl}
	vars, err := g04.data(ctx, region, "flux-system", "sovereign-variables")
	if err != nil {
		return infG03Machine{}, err
	}
	release, err := g04.data(ctx, region, "flux-system", "sovereign-release")
	if err != nil {
		return infG03Machine{}, err
	}
	m := infG03Machine{provider: vars["PROVIDER"], fqdn: vars["SOVEREIGN_FQDN"], repoURL: nonEmpty(vars["GITOPS_REPO_URL"], cldG04RepoURL), revision: release["GITOPS_REVISION"]}
	ev["provider"], ev["fqdn"], ev["repo_url"], ev["revision"] = m.provider, m.fqdn, m.repoURL, m.revision
	switch {
	case !cldG04Pack.MatchString(m.provider):
		return m, fmt.Errorf("PROVIDER of ConfigMap flux-system/sovereign-variables is %q, not the name of a provider pack", m.provider)
	case !cldG04FQDN.MatchString(m.fqdn):
		return m, fmt.Errorf("SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is %q, not a domain name", m.fqdn)
	case !cldG04Safe.MatchString(m.repoURL):
		return m, fmt.Errorf("GITOPS_REPO_URL of ConfigMap flux-system/sovereign-variables is %q, not a Git address a module source can hold", m.repoURL)
	case !cldG04Safe.MatchString(m.revision):
		return m, fmt.Errorf("GITOPS_REVISION of ConfigMap flux-system/sovereign-release is %q, not a tag a module source can hold", m.revision)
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
	case !cldG04Safe.MatchString(m.imageRef):
		return m, fmt.Errorf("the facts of ConfigMap catalyst-infra/infrastructure-facts give image_ref %q, not an image reference the catalogue of the walk can hold", m.imageRef)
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
	m.name = infG03Name(NewRunID(now))
	m.path = "clusters/" + m.fqdn + "/regions/" + m.regionID + "/platform/infrastructure/workspaces/" + m.name + ".yaml"
	ev["flavor"], ev["workspace"], ev["machine"], ev["path"] = m.flavor, m.name, infG03Instance(m.prefix, cldG04NS, m.name), m.path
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

// infG03Name is the Workspace's name for a run identifier: the time and the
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

// render is the Workspace with power_state power: the unit Workspace of
// contract C6, with the label app.kubernetes.io/managed-by: flux and the
// annotation change-id of the commit (contract C4, section 2.1). Every value
// is a quoted scalar. The cloud credential file, Secret
// sovereign-base-secret-inputs, is a variable file on every pack but local,
// whose engine asks for none.
func (m infG03Machine) render(power, changeID string) string {
	q := strconv.Quote
	module := "git::" + m.repoURL + "//infra/providers/" + m.provider + "/day2/virtualmachine?ref=" + m.revision
	// The image reference holds only the characters of cldG04Safe (step 1):
	// it needs no escape in a JSON string.
	images := `{"` + infG03Image + `":{"refs":{"` + infG03Impl + `":"` + m.imageRef + `"},"os_family":"linux","os_version":"","arch":"","default_user":""}}`
	vars := [][2]string{
		{"machine_name", m.name}, {"machine_namespace", cldG04NS}, {"flavor", m.flavor},
		{"image", infG03Image}, {"implementation", infG03Impl}, {"machine_images", images},
		{"power_state", power}, {"root_disk_gib", "40"},
		{"data_disks", `[{"name":"` + infG03Disk + `","size_gib":10}]`},
	}
	var b strings.Builder
	b.WriteString("apiVersion: opentofu.m.upbound.io/v1beta1\nkind: Workspace\nmetadata:\n")
	b.WriteString("  name: " + q(m.name) + "\n  namespace: " + q(cldG04NS) + "\n")
	b.WriteString("  labels:\n    app.kubernetes.io/managed-by: \"flux\"\n    compose.openova.io/workspace-class: \"unit\"\n")
	b.WriteString("  annotations:\n    " + infG03Change + ": " + q(changeID) + "\n")
	b.WriteString("    crossplane.io/external-name: " + q(cldG04NS+"-"+m.name) + "\n")
	b.WriteString("spec:\n  providerConfigRef:\n    kind: ClusterProviderConfig\n    name: cloud\n")
	b.WriteString("  forProvider:\n    source: Remote\n    module: " + q(module) + "\n    vars:\n")
	for _, v := range vars {
		b.WriteString("      - key: " + v[0] + "\n        value: " + q(v[1]) + "\n")
	}
	files := [][3]string{{"ConfigMapKey", "infrastructure-facts", "facts.auto.tfvars.json"}}
	if m.provider != "local" {
		files = append(files, [3]string{"SecretKey", "sovereign-base-secret-inputs", "secret.auto.tfvars.json"})
	}
	files = append(files, [3]string{"ConfigMapKey", "sovereign-base-inputs", "inputs.auto.tfvars.json"})
	b.WriteString("    varFiles:\n")
	for _, f := range files {
		ref := "configMapKeyRef"
		if f[0] == "SecretKey" {
			ref = "secretKeyRef"
		}
		b.WriteString("      - source: " + f[0] + "\n        format: JSON\n        " + ref + ":\n")
		b.WriteString("          name: " + f[1] + "\n          key: " + f[2] + "\n")
	}
	return b.String()
}

// write commits the Workspace with power_state power on main: a create when
// sha is empty, else an update of the blob sha. It returns the blob written
// and the change identifier of the commit.
func (c infG03Check) write(ctx context.Context, region kube.Region, m infG03Machine, power, sha string, ev Evidence) (string, string, error) {
	id := cldG04ChangeID(time.Now())
	change := map[string]string{"operation": "create", "path": m.path, "content": base64.StdEncoding.EncodeToString([]byte(m.render(power, id)))}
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

// remove deletes the Workspace's file on main, if it is there. It runs also
// when the run is cancelled: a walk that fails leaves no machine behind.
func (c infG03Check) remove(ctx context.Context, region kube.Region, m infG03Machine, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	out, err := c.kubectl(region, cleanup, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", cldG04Read, "sh", m.path)
	if err != nil {
		return err
	}
	body, status := cldG04Status(out)
	ev["read_status"] = status
	if status == "404" {
		return nil // no commit of step 2 reached the Git host
	}
	if status != "200" {
		return fmt.Errorf("reading %s, the Git host answers %s: %s", m.path, status, cldG04Short(body))
	}
	var file struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &file); err != nil || file.SHA == "" {
		return fmt.Errorf("the Git host's answer for %s names no blob: %s", m.path, cldG04Short(body))
	}
	id := cldG04ChangeID(time.Now())
	ev["change_id"] = id
	_, err = cldG04Check{kubectl: c.kubectl}.commit(cleanup, region, map[string]string{"operation": "delete", "path": m.path, "sha": file.SHA},
		fmt.Sprintf("Remove virtual machine %s of gate check %s", m.name, infG03ID), id, ev)
	return err
}

// await polls until the Workspace is in the state of the change changeID
// with power_state want (infG03State); for Running, until TCP 22 of the
// private address also answers a dial from a Pod of catalyst-infra. An empty
// want waits until the Workspace is gone. It returns the outputs last read.
func (c infG03Check) await(ctx context.Context, region kube.Region, m infG03Machine, changeID, want string, d *Dialer, ev Evidence) (infG03Out, error) {
	start := time.Now()
	from := DialSource{Namespace: cldG04NS}
	var out infG03Out
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		ws, err := cldG04Check{kubectl: c.kubectl}.object(ctx, region, "get", cldG04Workspaces, m.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			return false, "", err
		}
		o, detail, done := infG03State(ws, m.provider, changeID, want)
		if ws != nil {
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
	ev["after"], ev["observed"] = time.Since(start).Round(time.Second).String(), last
	ev["cloud_id"], ev["provider_id"], ev["private_address"], ev["power_state"] = out.cloudID, out.providerID, out.address, out.power
	return out, err
}

// infG03State describes the Workspace (nil: absent), returns its outputs and
// says whether it is in the state of the change changeID with power_state
// want: the change applied, Synced and Ready, power_state want, a cloud_id,
// provider_id <pack>:<cloud_id> and, for Running, an IPv4 private address.
// An empty want is the state of no Workspace.
func infG03State(ws kube.Object, pack, changeID, want string) (infG03Out, string, bool) {
	if ws == nil {
		return infG03Out{}, "the Workspace does not exist", want == ""
	}
	output := func(k string) string { return ws.Str("status", "atProvider", "outputs", k) }
	out := infG03Out{cloudID: output("cloud_id"), providerID: output("provider_id"), address: output("private_address"), power: output("power_state")}
	synced, sReason, sMessage, _ := ws.Condition("Synced")
	ready, rReason, rMessage, _ := ws.Condition("Ready")
	applied := ws.Str("metadata", "annotations", infG03Change)
	detail := fmt.Sprintf("the Workspace of change %q is Synced=%s (%s: %s), Ready=%s (%s: %s), outputs power_state %q, cloud_id %q, provider_id %q, private_address %q",
		applied, nonEmpty(synced, "absent"), sReason, sMessage, nonEmpty(ready, "absent"), rReason, rMessage, out.power, out.cloudID, out.providerID, out.address)
	switch {
	case want == "":
		return out, detail, false
	case applied != changeID:
		return out, detail + "; change " + changeID + " is not applied yet", false
	}
	done := synced == "True" && ready == "True" && out.power == want && out.cloudID != "" && out.providerID == pack+":"+out.cloudID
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
		return fmt.Errorf("after the Workspace is gone the container engine still answers for the machine %s, want 404 for each: %s", machine, strings.Join(left, "; "))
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
