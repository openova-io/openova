package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g03World is the primary region of a Sovereign, the Git host of its fleet
// repository and the container engine of the local pack, as the check sees
// them. The ConfigMaps and the Git host are those of g04World. The Workspace
// controller and the module are played by applyG03: lag reads after a commit
// they bring the Workspace and the machine to the file on main.
type g03World struct {
	*g04World
	pack string

	// The faults of the controller and of the machine.
	notSynced, wsNotReady bool
	stuck                 bool   // a change of the file is never applied once the Workspace exists
	power                 string // the power_state reported whatever the file asks; "" reports the machine's
	providerPrefix        string // the prefix of provider_id; "" for the pack's
	noCloudID, noAddress  bool
	wsStays               bool // the Workspace stays after its file is deleted
	joins                 bool // the machine joins the cluster as a node, which stays
	nodeGoes              bool // a node of the region goes when the machine is made

	// The faults of the dial.
	refused     bool // TCP 22 of the machine refuses
	sshOnce     bool // TCP 22 answers only before the first power change
	noControl   bool // the control dial to the cluster DNS times out
	podNotReady bool // the dial Pod never gets Ready
	deleteFails bool // the delete of the dial Pod is refused

	// The faults of the engine.
	containerStays, volumeStays, engineDown bool

	// The state.
	workspace  bool
	change     string // the change-id annotation of the Workspace
	machine    string // the instance name of the machine
	running    bool
	cloudID    string
	address    string
	made       int      // the containers or servers made
	powerFlips int      // the power changes applied
	containers []string // the identifiers of the containers the engine has
	volume     bool     // the engine has the volume of the data disk
	pods       []string // the dial Pods that exist
	created    []string // the dial Pods created, as namespace/name
	dials      []string // the addresses dialed, in order
	asked      []string // the paths asked of the engine, in order
}

const (
	g03Prefix  = "catalyst-t42-0123abcd"
	g03Image   = "harbor.openova.io/openova/machine:1.4@sha256:0123abcd"
	g03RepoURL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/fleet-mirror"
)

func newG03World(t *testing.T, pack string) *g03World {
	w := &g03World{g04World: newG04World(t, pack), pack: pack}
	w.facts["image_ref"] = g03Image
	w.facts["name_prefix"] = g03Prefix
	w.vars["GITOPS_REPO_URL"] = g03RepoURL // not the default of the check
	return w
}

var (
	g03NameLine   = regexp.MustCompile(`(?m)^  name: "(g03-[0-9]{6}-[0-9a-f]{4})"$`)
	g03ChangeLine = regexp.MustCompile(`(?m)^    catalyst\.openova\.io/change-id: "([0-9A-Z]{26})"$`)
	g03PowerLine  = regexp.MustCompile(`(?m)^      - key: power_state\n        value: "(Running|Stopped)"$`)
	g03DialArgs   = []string{"-c", "dial", "--", "sh", "-s", "--", "kube-dns.kube-system.svc.cluster.local", "53"}
)

// kubectl answers the Workspace, the nodes and the dial Pods; the rest is
// g04World's. A question neither knows fails the test.
func (w *g03World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.ID != "region-a" {
		w.t.Errorf("asked region %s; the check runs in the first region", r.ID)
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(joined, "get workspaces.opentofu.m.upbound.io ") && strings.HasSuffix(joined, " -n catalyst-infra --ignore-not-found -o json"):
		w.readG03()
		return w.workspaceJSON(args[2]), nil
	case joined == "get nodes -o json":
		w.readG03()
		return w.nodesJSON(), nil
	case joined == "-n catalyst-infra create -f -":
		var pod struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(stdin).Decode(&pod); err != nil || pod.Metadata.Name == "" {
			w.t.Errorf("the dial Pod %q: %v", pod.Metadata.Name, err)
		}
		w.pods = append(w.pods, pod.Metadata.Name)
		w.created = append(w.created, "catalyst-infra/"+pod.Metadata.Name)
		return []byte("pod/" + pod.Metadata.Name + " created\n"), nil
	case len(args) == 6 && strings.Join(args[:4], " ") == "-n catalyst-infra wait --for=condition=Ready" && args[5] == "--timeout=180s":
		if w.podNotReady {
			return nil, errors.New("kubectl: error: timed out waiting for the condition on pods/" + strings.TrimPrefix(args[4], "pod/"))
		}
		return []byte(args[4] + " condition met\n"), nil
	case len(args) == 15 && strings.Join(args[:4], " ") == "-n catalyst-infra exec -i" && slices.Equal(args[5:13], g03DialArgs) && args[14] == "22":
		b, err := io.ReadAll(stdin)
		if err != nil || string(b) != dialScript {
			w.t.Errorf("the dial runs %q (%v), not the dial script", b, err)
		}
		return w.dial(args[4], args[13]), nil
	case len(args) == 7 && strings.Join(args[:4], " ") == "-n catalyst-infra delete pod" && strings.Join(args[5:], " ") == "--wait=false --ignore-not-found":
		if w.deleteFails {
			return nil, errors.New("kubectl: Error from server (Forbidden): pods is forbidden")
		}
		w.pods = slices.DeleteFunc(w.pods, func(p string) bool { return p == args[4] })
		return nil, nil
	}
	return w.g04World.kubectl(r, ctx, stdin, args...)
}

// dial is what the dial script prints in the Pod pod for the address to.
func (w *g03World) dial(pod, to string) []byte {
	if !slices.Contains(w.pods, pod) {
		w.t.Errorf("a dial from %s, which is not a dial Pod that exists (%q)", pod, w.pods)
	}
	w.dials = append(w.dials, to)
	control := "control_rc=0\ncontrol_out=kube-dns (10.43.0.10:53) open\n"
	if w.noControl {
		control = "control_rc=1\ncontrol_out=nc: kube-dns (10.43.0.10:53): timed out\n"
	}
	if w.running && to == w.address && !w.refused && (!w.sshOnce || w.powerFlips == 0) {
		return []byte(control + "target_rc=0\ntarget_out=" + to + " (" + to + ":22) open\n")
	}
	return []byte(control + "target_rc=1\ntarget_out=nc: " + to + " (" + to + ":22): Connection refused\n")
}

func (w *g03World) readG03() {
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.applyG03()
	}
}

func (w *g03World) applyG03() {
	var file string
	for _, f := range w.files {
		file = f.content
	}
	if file == "" {
		if w.wsStays {
			return
		}
		w.workspace, w.running, w.volume = false, false, w.volumeStays
		if !w.containerStays {
			w.containers = nil
		}
		return
	}
	if w.workspace && w.stuck {
		return
	}
	name, change, power := g03NameLine.FindStringSubmatch(file), g03ChangeLine.FindStringSubmatch(file), g03PowerLine.FindStringSubmatch(file)
	if name == nil || change == nil || power == nil {
		w.t.Errorf("the committed file has no name, change-id or power_state:\n%s", file)
		return
	}
	running := power[1] == infG03Running
	switch {
	case !w.workspace:
		// The name of 55 characters is kept whole (TestINFG03Instance).
		w.machine = g03Prefix + "-vm-catalyst-infra-" + name[1]
		w.newMachine()
		if w.joins {
			w.base = append(w.base, cldG04Node{name: w.machine, uid: "u-vm", ready: true})
		}
		if w.nodeGoes {
			w.base = w.base[1:]
		}
	case running != w.running:
		w.powerFlips++
		if w.pack == "local" {
			w.newMachine() // the local module replaces the container; the cloud keeps the server
		}
	}
	w.workspace, w.change, w.running, w.volume = true, change[1], running, true
}

// newMachine makes the next container or server, with its own identifier and
// address; the engine drops the previous container.
func (w *g03World) newMachine() {
	if !w.containerStays {
		w.containers = slices.DeleteFunc(w.containers, func(id string) bool { return id == w.cloudID })
	}
	w.made++
	w.cloudID = g03ID(w.made)
	w.containers = append(w.containers, w.cloudID)
	w.address = fmt.Sprintf("10.0.9.%d", w.made)
}

func (w *g03World) workspaceJSON(name string) []byte {
	if !w.workspace {
		return nil // --ignore-not-found prints nothing
	}
	synced := map[string]any{"type": "Synced", "status": "True", "reason": "ReconcileSuccess"}
	if w.notSynced {
		synced = map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError", "message": "cannot run apply: boom"}
	}
	ready := map[string]any{"type": "Ready", "status": "True", "reason": "Available"}
	if w.wsNotReady {
		ready = map[string]any{"type": "Ready", "status": "False", "reason": "Creating"}
	}
	power := infG03Stopped
	if w.running {
		power = infG03Running
	}
	if w.power != "" {
		power = w.power
	}
	address := w.address
	if (w.pack == "local" && !w.running) || w.noAddress {
		address = "" // a stopped container has no address; a server keeps its port
	}
	cloudID := w.cloudID
	if w.noCloudID {
		cloudID = ""
	}
	prefix := w.pack
	if w.providerPrefix != "" {
		prefix = w.providerPrefix
	}
	outputs := map[string]any{"cloud_id": cloudID, "provider_id": prefix + ":" + cloudID, "private_address": address, "power_state": power}
	return g04JSON(w.t, map[string]any{
		"metadata": map[string]any{"name": name, "namespace": "catalyst-infra", "annotations": map[string]any{"catalyst.openova.io/change-id": w.change}},
		"status":   map[string]any{"conditions": []any{synced, ready}, "atProvider": map[string]any{"outputs": outputs}}})
}

// engine is the container engine's API: the HTTP status of one GET.
func (w *g03World) engine(ctx context.Context, path string) (int, error) {
	if ctx.Err() != nil {
		w.t.Errorf("the engine was asked %s with a done context", path)
	}
	w.asked = append(w.asked, path)
	if w.engineDown {
		return 0, errors.New("the container engine at unix:///var/run/docker.sock does not answer GET " + path + ": connection refused")
	}
	found := false
	id, isContainer := strings.CutPrefix(strings.TrimSuffix(path, "/json"), "/containers/")
	switch {
	case isContainer && strings.HasSuffix(path, "/json") && id == w.machine:
		found = slices.Contains(w.containers, w.cloudID)
	case isContainer && strings.HasSuffix(path, "/json"):
		found = slices.Contains(w.containers, id)
	case path == "/volumes/"+w.machine+"-data":
		found = w.volume
	default:
		w.t.Errorf("unexpected engine path %q", path)
		return http.StatusBadRequest, nil
	}
	if found {
		return http.StatusOK, nil
	}
	return http.StatusNotFound, nil
}

// g03ID is the identifier of the n-th container or server, 64 hexadecimal
// digits as the engine's.
func g03ID(n int) string { return fmt.Sprintf("%064x", n) }

func TestINFG03Registered(t *testing.T) {
	c, ok := registry[infG03ID].(infG03Check)
	if !ok || infG03ID != "INF-G03" {
		t.Fatalf("the registry must hold the check INF-G03")
	}
	if c.kubectl == nil || c.engine == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second {
		t.Errorf("the registered check waits %s every %s (kubectl set: %t, engine set: %t); want 30m0s every 15s", c.wait, c.interval, c.kubectl != nil, c.engine != nil)
	}
}

func TestINFG03Walk(t *testing.T) {
	pathRE := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/workspaces/(g03-[0-9]{6}-[0-9a-f]{4})\.yaml$`)
	cloud := "the suite reads the machines of the local pack's container engine only; it lists no servers of the cloud of the pack huawei"
	walked := "create update update delete"
	id1 := "0000000000000000000000000000000000000000000000000000000000000001"
	rows := []struct {
		name, pack string
		world      func(w *g03World)
		want       string   // the status of steps 1 to 7
		errs       []string // a part of the error of each failed step, in order
		commits    string   // the operations committed
	}{
		{name: "a local machine is made, stopped, started and removed", pack: "local", want: "PPPPPPP", commits: walked},
		{name: "a Huawei machine is made, stopped, started and removed", pack: "huawei", want: "PPPPPSP", commits: walked},
		{name: "without GITOPS_REPO_URL the module comes from the default of the check", pack: "huawei", want: "PPPPPSP", commits: walked, world: func(w *g03World) { delete(w.vars, "GITOPS_REPO_URL") }},
		{name: "the Workspace is not Synced", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.notSynced = true },
			errs: []string{`timed out after 100ms; last observed: the Workspace of change "`, `" is Synced=False (ReconcileError: cannot run apply: boom), Ready=True (Available: ), outputs power_state "Running", cloud_id "` + id1 + `", provider_id "huawei:` + id1 + `", private_address "10.0.9.1"`}},
		{name: "the Workspace is not Ready", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.wsNotReady = true }, errs: []string{`Synced=True (ReconcileSuccess: ), Ready=False (Creating: )`}},
		{name: "a change is never applied", pack: "local", want: "PPFSPPP", commits: "create update delete", world: func(w *g03World) { w.stuck = true }, errs: []string{`outputs power_state "Running"`, `private_address "10.0.9.1"; change `, ` is not applied yet`}},
		{name: "the machine stays Running when Stopped is asked", pack: "huawei", want: "PPFSPSP", commits: "create update delete", world: func(w *g03World) { w.power = infG03Running }, errs: []string{`outputs power_state "Running", cloud_id "` + id1 + `"`}},
		{name: "the machine reports Stopped when Running is asked", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.power = infG03Stopped }, errs: []string{`outputs power_state "Stopped"`}},
		{name: "a provider_id of another pack", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.providerPrefix = "docker" }, errs: []string{`provider_id "docker:` + id1 + `"`}},
		{name: "no cloud_id", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.noCloudID = true }, errs: []string{`cloud_id "", provider_id "huawei:", private_address "10.0.9.1"`}},
		{name: "no private address", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.noAddress = true }, errs: []string{`provider_id "huawei:` + id1 + `", private_address ""`}},
		{name: "TCP 22 refuses", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.refused = true },
			errs: []string{`; TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused "nc: 10.0.9.1 (10.0.9.1:22): Connection refused" (the control dial to the cluster DNS: connected)`}},
		{name: "TCP 22 does not answer after the machine is started again", pack: "huawei", want: "PPPFPSP", commits: walked, world: func(w *g03World) { w.sshOnce = true }, errs: []string{`; TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused`}},
		{name: "the dial Pod cannot reach the cluster DNS", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.noControl = true },
			errs: []string{`TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: connected "10.0.9.1 (10.0.9.1:22) open" (the control dial to the cluster DNS: timed-out)`}},
		{name: "the dial Pod is not Ready", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.podNotReady = true }, errs: []string{`the dial Pod catalyst-infra/pol-dial-g03-`, `-1 is not Ready: kubectl: error: timed out waiting for the condition`}},
		{name: "the dial Pod cannot be deleted", pack: "local", want: "PPPPFSP", commits: walked, world: func(w *g03World) { w.deleteFails = true }, errs: []string{`delete the dial Pod catalyst-infra/pol-dial-g03-`, `-1: kubectl: Error from server (Forbidden)`}},
		{name: "the Workspace stays after the delete", pack: "local", want: "PPPPFSP", commits: walked, world: func(w *g03World) { w.wsStays = true }, errs: []string{`timed out after 100ms; last observed: the Workspace of change "`}},
		{name: "the engine keeps the machine's containers", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.containerStays = true },
			errs: []string{`after the Workspace is gone the container engine still answers for the machine catalyst-t42-0123abcd-vm-catalyst-infra-g03-`, `, want 404 for each: GET /containers/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`,
				`/json answers 200; GET /containers/` + id1 + `/json answers 200; GET /containers/` + id1[:63] + `2/json answers 200; GET /containers/` + id1[:63] + `3/json answers 200`}},
		{name: "the engine keeps the data disk's volume", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.volumeStays = true }, errs: []string{`want 404 for each: GET /volumes/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`, `-data answers 200`}},
		{name: "the engine does not answer", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.engineDown = true }, errs: []string{`the container engine at unix:///var/run/docker.sock does not answer GET /containers/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`}},
		{name: "the machine joins the cluster", pack: "local", want: "PPPPPPF", commits: walked, world: func(w *g03World) { w.joins = true },
			errs: []string{`the nodes of the region changed during the walk of the machine: gone [], added ["catalyst-t42-0123abcd-vm-catalyst-infra-g03-`}},
		{name: "a node of the region goes", pack: "huawei", want: "PPPPPSF", commits: walked, world: func(w *g03World) { w.nodeGoes = true }, errs: []string{`the nodes of the region changed during the walk of the machine: gone ["sov-cp-0"], added []`}},
		{name: "the Git host refuses the create", pack: "huawei", want: "PFSSPSP", commits: "", world: func(w *g03World) { w.answers["create"] = []string{"500"} },
			errs: []string{`the Git host answers 500 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/workspaces/g03-`}},
		{name: "the Git host refuses the delete", pack: "local", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["delete"] = []string{"403"} }, errs: []string{"the Git host answers 403 to the delete of clusters/"}},
		{name: "the file cannot be read before the delete", pack: "huawei", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["read"] = []string{"500"} }, errs: []string{`.yaml, the Git host answers 500: "{\"message\":\"boom\"}"`}},
		{name: "the contents answer names no blob", pack: "local", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["read"] = []string{"200"} }, errs: []string{`.yaml names no blob: "{\"message\":\"boom\"}"`}},
		{name: "the Git host's answer names no blob", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.strip = "file" }, errs: []string{`the Git host's answer names no blob of clusters/`}},
		{name: "no PROVIDER", pack: "", want: "FSSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "", not the name of a provider pack`}},
		{name: "no SOVEREIGN_FQDN", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.vars["SOVEREIGN_FQDN"] = "t42" }, errs: []string{`SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is "t42", not a domain name`}},
		{name: "a GITOPS_REPO_URL a module source cannot hold", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.vars["GITOPS_REPO_URL"] = "http://x/y z" }, errs: []string{`GITOPS_REPO_URL of ConfigMap flux-system/sovereign-variables is "http://x/y z", not a Git address`}},
		{name: "no GITOPS_REVISION", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.revision = "" }, errs: []string{`GITOPS_REVISION of ConfigMap flux-system/sovereign-release is "", not a tag`}},
		{name: "the region folder of another Sovereign", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.folder = "./clusters/t41.omani.works/regions/me-east-215-a" }, errs: []string{`applies "./clusters/t41.omani.works/regions/me-east-215-a", want ./clusters/t42.omani.works/regions/<region-id>`}},
		{name: "no ConfigMap infrastructure-facts", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.noConfigMap = "infrastructure-facts" }, errs: []string{`configmaps "infrastructure-facts" not found`}},
		{name: "facts without region_code", pack: "local", want: "FSSSSSS", world: func(w *g03World) { delete(w.facts, "region_code") }, errs: []string{"the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code"}},
		{name: "facts without image_ref", pack: "local", want: "FSSSSSS", world: func(w *g03World) { delete(w.facts, "image_ref") }, errs: []string{`give image_ref "", not an image reference the catalogue of the walk can hold`}},
		{name: "an image_ref that needs an escape", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.facts["image_ref"] = `img"1` }, errs: []string{`give image_ref "img\"1", not an image reference`}},
		{name: "facts without name_prefix", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { delete(w.facts, "name_prefix") }, errs: []string{`give name_prefix "", not a prefix of resource names`}},
		{name: "a name_prefix that is no name", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.facts["name_prefix"] = "Sov_1" }, errs: []string{`give name_prefix "Sov_1", not a prefix`}},
		{name: "no ConfigMap sovereign-base-inputs", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.noConfigMap = "sovereign-base-inputs" }, errs: []string{`configmaps "sovereign-base-inputs" not found`}},
		{name: "inputs without the region of the facts", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.facts["region_code"] = "mec" }, errs: []string{"the regions of the bootstrap inputs have no entry with the code mec of the facts"}},
		{name: "a region without nodes", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.base = nil }, errs: []string{"the region lists no node"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := newG03World(t, row.pack)
			if row.world != nil {
				row.world(w)
			}
			c := infG03Check{kubectl: w.kubectl, engine: w.engine, wait: 100 * time.Millisecond, interval: time.Millisecond}
			r := runCheck(t, "inf-g03", c, &CheckContext{})
			got, skips := g04Statuses(r)
			failed := failedSteps(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failed, skips)
			}
			if len(failed) > 0 && len(row.errs) == 0 {
				t.Errorf("failed %q; the row names no error", failed)
			}
			joined, at := strings.Join(failed, "\n"), 0
			for _, part := range row.errs {
				i := strings.Index(joined[at:], part)
				if i < 0 {
					t.Errorf("failed steps %q; want %q after offset %d", failed, part, at)
					break
				}
				at += i + len(part)
			}
			wantSkips, ran := []string{}, 0
			for i, letter := range row.want {
				switch {
				case letter != 'S':
					ran = i + 1
				case i == 5 && row.want[4] == 'P':
					wantSkips = append(wantSkips, "INF-G03.6: "+cloud)
				default:
					wantSkips = append(wantSkips, fmt.Sprintf("INF-G03.%d: step %d must pass first", i+1, ran))
				}
			}
			if strings.Join(skips, "|") != strings.Join(wantSkips, "|") {
				t.Errorf("skipped %q; want %q", skips, wantSkips)
			}
			ops := []string{}
			for _, cm := range w.commits {
				ops = append(ops, cm.operation)
			}
			if strings.Join(ops, " ") != row.commits {
				t.Errorf("commits %q; want %q", ops, row.commits)
			}
			if len(w.pods) != 0 && !w.deleteFails {
				t.Errorf("dial Pods left: %q", w.pods)
			}
			if row.pack != "local" && len(w.asked) != 0 {
				t.Errorf("the engine was asked %q on the pack %s", w.asked, row.pack)
			}
			if row.want[0] == 'F' {
				if len(w.commits)+len(w.pods)+len(w.dials) != 0 {
					t.Errorf("step 1 failed, yet %d commits, dial Pods %q, dials %q", len(w.commits), w.pods, w.dials)
				}
				return
			}
			// A walk whose steps 2 to 4 pass dials twice, each time the
			// address of the machine as it runs: the local pack's second
			// running container has the third address, the server keeps its
			// first.
			if row.want[1:4] == "PPP" {
				want := map[string]string{"local": "10.0.9.1 10.0.9.3", "huawei": "10.0.9.1 10.0.9.1"}[row.pack]
				if strings.Join(w.dials, " ") != want {
					t.Errorf("dialed %q; want %s", w.dials, want)
				}
			}
			if row.want[5] == 'P' || (row.want[5] == 'F' && !w.engineDown) {
				want := []string{"/containers/" + w.machine + "/json"}
				for n := 1; n <= w.made; n++ {
					want = append(want, "/containers/"+g03ID(n)+"/json")
				}
				want = append(want, "/volumes/"+w.machine+"-data")
				if !slices.Equal(w.asked, want) {
					t.Errorf("the engine was asked %q; want %q", w.asked, want)
				}
			}
			g03Evidence(t, w, r, row.pack, row.want)
			g03Commits(t, w, row.pack, pathRE)
		})
	}
}

// g03Evidence checks the evidence of a walk whose step 1 passed: step 1 names
// the machine, a passed step 2 records the outputs of the first machine, and
// step 5 lists the dial Pods it deletes, one per walk that dialed.
func g03Evidence(t *testing.T, w *g03World, r *runner, pack, want string) {
	t.Helper()
	ev := map[string]Evidence{}
	for _, s := range r.run.Steps {
		ev[s.ID] = s.Evidence
	}
	// The name of the walk is random; the machine's name is the module's rule
	// on it, and the machine the world made, when it made one, has that name.
	name := fmt.Sprint(ev["INF-G03.1"]["workspace"])
	machine := g03Prefix + "-vm-catalyst-infra-" + name
	if !regexp.MustCompile(`^g03-[0-9]{6}-[0-9a-f]{4}$`).MatchString(name) || fmt.Sprint(ev["INF-G03.1"]["machine"]) != machine || (w.machine != "" && w.machine != machine) {
		t.Errorf("step 1 records Workspace %s, machine %v; the world made %q", name, ev["INF-G03.1"]["machine"], w.machine)
	}
	if want[1] == 'P' {
		got := fmt.Sprint(ev["INF-G03.2"]["power_state"], " ", ev["INF-G03.2"]["cloud_id"], " ", ev["INF-G03.2"]["provider_id"], " ", ev["INF-G03.2"]["private_address"])
		if wantOut := "Running " + g03ID(1) + " " + pack + ":" + g03ID(1) + " 10.0.9.1"; got != wantOut {
			t.Errorf("step 2 records the outputs %s; want %s", got, wantOut)
		}
	}
	wantPods := []string{}
	if len(w.dials) > 0 || w.podNotReady {
		wantPods = []string{"catalyst-infra/pol-dial-" + name + "-1"}
	}
	if pods, ok := ev["INF-G03.5"]["dial_pods"].([]string); !ok || !slices.Equal(pods, wantPods) || !slices.Equal(w.created, wantPods) {
		t.Errorf("step 5 records the dial Pods %v, the Pods created are %q; want %q", ev["INF-G03.5"]["dial_pods"], w.created, wantPods)
	}
}

// g03Commits checks the committed files: the path of the region folder, one
// Workspace name in every commit, and the whole Workspace of each commit.
func g03Commits(t *testing.T, w *g03World, pack string, pathRE *regexp.Regexp) {
	t.Helper()
	name := ""
	power := []string{infG03Running, infG03Stopped, infG03Running}
	repoURL := g03RepoURL
	if _, ok := w.vars["GITOPS_REPO_URL"]; !ok {
		repoURL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack" // the default of contract C5
	}
	for i, cm := range w.commits {
		m := pathRE.FindStringSubmatch(cm.path)
		if m == nil {
			t.Fatalf("commit %d writes %q, not a workspace file of the region folder", i, cm.path)
		}
		if name == "" {
			name = m[1]
		}
		if m[1] != name || len(cm.changeID) != 26 {
			t.Errorf("commit %d: Workspace %s, change identifier %q; want %s and 26 characters", i, m[1], cm.changeID, name)
		}
		if cm.operation == "delete" {
			continue
		}
		secret := ""
		if pack == "huawei" {
			secret = "      - source: SecretKey\n        format: JSON\n        secretKeyRef:\n          name: sovereign-base-secret-inputs\n          key: secret.auto.tfvars.json\n"
		}
		want := `apiVersion: opentofu.m.upbound.io/v1beta1
kind: Workspace
metadata:
  name: "` + name + `"
  namespace: "catalyst-infra"
  labels:
    app.kubernetes.io/managed-by: "flux"
    compose.openova.io/workspace-class: "unit"
  annotations:
    catalyst.openova.io/change-id: "` + cm.changeID + `"
    crossplane.io/external-name: "catalyst-infra-` + name + `"
spec:
  providerConfigRef:
    kind: ClusterProviderConfig
    name: cloud
  forProvider:
    source: Remote
    module: "git::` + repoURL + `//infra/providers/` + pack + `/day2/virtualmachine?ref=v0.1.7"
    vars:
      - key: machine_name
        value: "` + name + `"
      - key: machine_namespace
        value: "catalyst-infra"
      - key: flavor
        value: "m7n.xlarge.8"
      - key: image
        value: "g03"
      - key: implementation
        value: "native"
      - key: machine_images
        value: "{\"g03\":{\"refs\":{\"native\":\"harbor.openova.io/openova/machine:1.4@sha256:0123abcd\"},\"os_family\":\"linux\",\"os_version\":\"\",\"arch\":\"\",\"default_user\":\"\"}}"
      - key: power_state
        value: "` + power[i] + `"
      - key: root_disk_gib
        value: "40"
      - key: data_disks
        value: "[{\"name\":\"data\",\"size_gib\":10}]"
    varFiles:
      - source: ConfigMapKey
        format: JSON
        configMapKeyRef:
          name: infrastructure-facts
          key: facts.auto.tfvars.json
` + secret + `      - source: ConfigMapKey
        format: JSON
        configMapKeyRef:
          name: sovereign-base-inputs
          key: inputs.auto.tfvars.json
`
		if cm.content != want {
			t.Errorf("commit %d (%s) is\n%s\nwant\n%s", i, cm.operation, cm.content, want)
		}
	}
}

// TestINFG03State walks every combination of the Workspace's conditions, the
// change it applied and its outputs: it is in the state asked only when every
// part is.
func TestINFG03State(t *testing.T) {
	type part struct {
		value string
		good  bool
	}
	conditions := []part{{"True", true}, {"False", false}, {"", false}}
	errs := 0
	for _, want := range []string{infG03Running, infG03Stopped} {
		other := map[string]string{infG03Running: infG03Stopped, infG03Stopped: infG03Running}[want]
		for _, synced := range conditions {
			for _, ready := range conditions {
				for _, applied := range []part{{"C1", true}, {"C0", false}} {
					for _, power := range []part{{want, true}, {other, false}, {"", false}} {
						for _, cloud := range []part{{"abc", true}, {"", false}} {
							for _, provider := range []part{{"huawei:" + cloud.value, true}, {"local:" + cloud.value, false}, {"huawei:zzz", false}} {
								for _, address := range []part{{"10.0.0.5", true}, {"fd00::5", false}, {"", false}, {"10.0.0", false}} {
									conds := []any{}
									for _, c := range []struct{ kind, status string }{{"Synced", synced.value}, {"Ready", ready.value}} {
										if c.status != "" {
											conds = append(conds, map[string]any{"type": c.kind, "status": c.status, "reason": "R" + c.kind})
										}
									}
									ws := kube.Object{"metadata": map[string]any{"annotations": map[string]any{"catalyst.openova.io/change-id": applied.value}},
										"status": map[string]any{"conditions": conds, "atProvider": map[string]any{"outputs": map[string]any{
											"cloud_id": cloud.value, "provider_id": provider.value, "private_address": address.value, "power_state": power.value}}}}
									out, detail, done := infG03State(ws, "huawei", "C1", want)
									wantDone := synced.good && ready.good && applied.good && power.good && cloud.good && provider.good && (want == infG03Stopped || address.good)
									wantOut := infG03Out{cloudID: cloud.value, providerID: provider.value, address: address.value, power: power.value}
									notApplied := strings.HasSuffix(detail, "; change C1 is not applied yet")
									if done != wantDone || out != wantOut || notApplied == applied.good {
										if errs++; errs <= 10 {
											t.Errorf("want %s, Synced %q, Ready %q, change %s, outputs %+v: done %t, outputs %+v, %s; want done %t", want, synced.value, ready.value, applied.value, wantOut, done, out, detail, wantDone)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	ws := kube.Object{"metadata": map[string]any{"annotations": map[string]any{"catalyst.openova.io/change-id": "C1"}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Creating", "message": "waiting"}},
			"atProvider": map[string]any{"outputs": map[string]any{"cloud_id": "abc", "provider_id": "local:abc", "private_address": "10.0.0.5", "power_state": "Running"}}}}
	if _, detail, done := infG03State(ws, "local", "C1", infG03Running); done || detail != `the Workspace of change "C1" is Synced=absent (: ), Ready=False (Creating: waiting), outputs power_state "Running", cloud_id "abc", provider_id "local:abc", private_address "10.0.0.5"` {
		t.Errorf("done %t, detail %s", done, detail)
	}
	// An empty want is the state of no Workspace.
	for _, row := range []struct {
		ws   kube.Object
		want string
		done bool
	}{{nil, "", true}, {nil, infG03Running, false}, {nil, infG03Stopped, false}, {ws, "", false}} {
		if _, detail, done := infG03State(row.ws, "local", "C1", row.want); done != row.done || (row.ws == nil && detail != "the Workspace does not exist") {
			t.Errorf("Workspace %t, want %q: done %t, %s", row.ws != nil, row.want, done, detail)
		}
	}
}

// TestINFG03Module holds the Workspace to the module of each pack: every key
// of vars is a variable of the module, every variable without a default is a
// key of vars or of a variable file (the facts, the bootstrap inputs and, on
// Huawei, the credential), and the JSON values have the attributes of the
// object types of their variables.
func TestINFG03Module(t *testing.T) {
	fromFiles := map[string][]string{
		"local":  {"region_code", "network_ids_json", "name_prefix"},
		"huawei": {"region_code", "subnet_ids_json", "security_group_ids_json", "name_prefix", "regions", "huawei_access_key", "huawei_secret_key", "huawei_project_id"},
	}
	varRE := regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)" \{\n((?:.*\n)*?)\}\n`)
	typeRE := regexp.MustCompile(`(?s)\A  type = (?:map|list)\(object\(\{\n(.*?\n)  \}\)\)\n`)
	attrRE := regexp.MustCompile(`(?m)^    ([a-z_]+) += `)
	keyRE := regexp.MustCompile(`(?m)^      - key: ([a-z0-9_]+)\n        value: (".*")$`)
	for _, pack := range []string{"huawei", "local"} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "day2", "virtualmachine", "variables.tf")))
		if err != nil {
			t.Fatal(err)
		}
		bodies, required := map[string]string{}, []string{}
		for _, m := range varRE.FindAllStringSubmatch(string(b), -1) {
			bodies[m[1]] = m[2]
			if !strings.Contains(m[2], "\n  default ") {
				required = append(required, m[1])
			}
		}
		if len(bodies) < 15 || len(required) < 8 {
			t.Fatalf("%s: read %d variables, %d without a default; the pattern no longer matches variables.tf", pack, len(bodies), len(required))
		}
		m := infG03Machine{provider: pack, repoURL: "http://g/r", revision: "v1", flavor: "f", imageRef: "img", name: "g03-1"}
		given := map[string]bool{}
		for _, f := range fromFiles[pack] {
			given[f] = true
		}
		set := keyRE.FindAllStringSubmatch(m.render(infG03Running, "C"), -1)
		if len(set) != 9 {
			t.Fatalf("%s: the Workspace sets %d vars; want 9", pack, len(set))
		}
		for _, kv := range set {
			if bodies[kv[1]] == "" {
				t.Errorf("%s: vars sets %s, which the module does not declare", pack, kv[1])
			}
			given[kv[1]] = true
			var value string
			if err := json.Unmarshal([]byte(kv[2]), &value); err != nil {
				t.Errorf("%s: the value of %s is not a quoted scalar: %v", pack, kv[1], err)
			}
			var keys []string
			switch kv[1] {
			case "machine_images":
				var images map[string]map[string]json.RawMessage
				if err := json.Unmarshal([]byte(value), &images); err != nil || len(images) != 1 || string(images["g03"]["refs"]) != `{"native":"img"}` {
					t.Errorf("%s: machine_images %s (%v); want the one entry g03 with refs {\"native\":\"img\"}", pack, value, err)
				}
				for k := range images["g03"] {
					keys = append(keys, k)
				}
			case "data_disks":
				var disks []map[string]json.RawMessage
				if err := json.Unmarshal([]byte(value), &disks); err != nil || len(disks) != 1 || string(disks[0]["name"]) != `"data"` || string(disks[0]["size_gib"]) != "10" {
					t.Errorf("%s: data_disks %s (%v); want one disk data of 10 GiB", pack, value, err)
					continue
				}
				for k := range disks[0] {
					keys = append(keys, k)
				}
			default:
				continue
			}
			var attrs []string
			if typ := typeRE.FindStringSubmatch(bodies[kv[1]]); typ != nil {
				for _, a := range attrRE.FindAllStringSubmatch(typ[1], -1) {
					attrs = append(attrs, a[1])
				}
			}
			sort.Strings(attrs)
			sort.Strings(keys)
			if len(attrs) == 0 || !slices.Equal(keys, attrs) {
				t.Errorf("%s: %s has the attributes %q; the module's type has %q", pack, kv[1], keys, attrs)
			}
		}
		for _, v := range required {
			if !given[v] {
				t.Errorf("%s: the variable %s has no default and no source in the Workspace", pack, v)
			}
		}
	}
}

// TestINFG03NoPublicAddress holds the module of each pack to kinds that give
// the machine no public address. The kinds are an allow list, because each
// cloud has many kinds that do give one (on Huawei an elastic address, its
// bind to the server's port, a floating address, a NAT rule): a resource of
// another kind, a data source, a call of another module or a file in JSON
// syntax fails. A plan holds only the resources its module declares, so the
// declared kinds bound the planned ones. The attributes of the allowed kinds
// are held by the modules' own tests: run no_public_address on Huawei (the
// server's elastic address and bandwidth), run one_machine on the local pack
// (published ports and the host's network).
func TestINFG03NoPublicAddress(t *testing.T) {
	allowed := map[string][]string{
		"huawei": {"huaweicloud_compute_instance", "huaweicloud_compute_volume_attach", "huaweicloud_evs_volume", "huaweicloud_networking_secgroup", "huaweicloud_networking_secgroup_rule", "terraform_data"},
		"local":  {"docker_container", "docker_volume", "terraform_data"},
	}
	blockRE := regexp.MustCompile(`(?m)^[ \t]*(resource|data|module)[ \t]+"?([A-Za-z0-9_-]+)"?`)
	for _, pack := range []string{"huawei", "local"} {
		dir := filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "day2", "virtualmachine"))
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]bool{}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tf.json") {
				t.Errorf("%s: %s is in JSON syntax, which this test does not read", pack, e.Name())
			}
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".tf") {
				continue
			}
			b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, e.Name())))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range blockRE.FindAllStringSubmatch(string(b), -1) {
				if m[1] != "resource" {
					t.Errorf("%s: %s declares %s %q; the module declares resources only", pack, e.Name(), m[1], m[2])
					continue
				}
				kinds[m[2]] = true
				if !slices.Contains(allowed[pack], m[2]) {
					t.Errorf("%s: %s declares a resource of kind %s, which is not one of the kinds that give no public address %q", pack, e.Name(), m[2], allowed[pack])
				}
			}
		}
		for _, k := range allowed[pack] {
			if !kinds[k] {
				t.Errorf("%s: the module declares no resource of kind %s; the pattern no longer matches the module or the list is out of date", pack, k)
			}
		}
	}
}

// TestINFG03Instance holds the name rule to the cases of the modules' own
// tests (tests/virtualmachine.tftest.hcl of both packs), whose hashes were
// computed apart from the code with sha256sum: 63 characters are kept; 64
// and more are cut to 54, a dash and 8 digits of the hash.
func TestINFG03Instance(t *testing.T) {
	for name, want := range map[string]string{
		"ledger-database-pri-1":        "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-database-pri-1",
		"ledger-database-prim-1":       "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-5cddcefc",
		"ledger-database-primary-0001": "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc",
	} {
		if got := infG03Instance("catalyst-t01-omani-works-0123abcd", "acme", name); got != want {
			t.Errorf("infG03Instance(%s) = %q; want %q", name, got, want)
		}
	}
	if got := infG03Name("20261207T150405Z-ab12"); got != "g03-150405-ab12" {
		t.Errorf("infG03Name = %q; want g03-150405-ab12", got)
	}
	// The walk's own machine name, 55 characters, is kept whole.
	if got := infG03Instance(g03Prefix, "catalyst-infra", "g03-150405-ab12"); got != "catalyst-t42-0123abcd-vm-catalyst-infra-g03-150405-ab12" {
		t.Errorf("the walk's machine is named %q", got)
	}
}

// TestINFG03Engine sends GETs to an engine on a TCP address and on a Unix
// socket, and to a socket nobody listens on.
func TestINFG03Engine(t *testing.T) {
	asked := make(chan string, 4)
	answer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.URL.RequestURI()
		if r.URL.Path == "/volumes/m1-data" {
			_, _ = w.Write([]byte(`{"Name":"m1-data"}`))
			return
		}
		http.Error(w, `{"message":"No such container: m1"}`, http.StatusNotFound)
	})
	tcp := httptest.NewServer(answer)
	defer tcp.Close()
	dir := t.TempDir()
	sock := filepath.Join(dir, "e.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	unix := httptest.NewUnstartedServer(answer)
	_ = unix.Listener.Close()
	unix.Listener = l
	unix.Start()
	defer unix.Close()
	for _, row := range []struct {
		host, path string
		want       int
	}{
		{"tcp://" + tcp.Listener.Addr().String(), "/containers/m1/json", http.StatusNotFound},
		{"unix://" + sock, "/volumes/m1-data", http.StatusOK},
		{"unix://" + sock, "/containers/" + g03ID(1) + "/json", http.StatusNotFound},
	} {
		t.Setenv("DOCKER_HOST", row.host)
		got, err := infG03Engine(context.Background(), row.path)
		seen := ""
		select {
		case seen = <-asked:
		default:
		}
		if err != nil || got != row.want || seen != "GET "+row.path {
			t.Errorf("GET %s at %s: %d, %v, the engine saw %q; want %d", row.path, row.host, got, err, seen, row.want)
		}
	}
	none := "unix://" + filepath.Join(dir, "none.sock")
	t.Setenv("DOCKER_HOST", none)
	if _, err := infG03Engine(context.Background(), "/containers/m1/json"); err == nil || !strings.HasPrefix(err.Error(), "the container engine at "+none+" does not answer GET /containers/m1/json: ") {
		t.Errorf("an engine that does not listen: %v", err)
	}
}

func TestINFG03NoRegion(t *testing.T) {
	if err := (infG03Check{}).Run(context.Background(), &CheckContext{}, nil); err == nil || err.Error() != "the run has no region" {
		t.Errorf("without a region: %v", err)
	}
}

func TestINFG03Remove(t *testing.T) {
	// The delete is made also when the run is cancelled.
	w := newG03World(t, "local")
	w.files["clusters/x/a.yaml"] = g04File{content: "x", sha: "b9"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	region := kube.Region{ID: "region-a"}
	c := infG03Check{kubectl: w.kubectl}
	ev := Evidence{}
	if err := c.remove(ctx, region, infG03Machine{name: "g03-1", path: "clusters/x/a.yaml"}, ev); err != nil {
		t.Fatalf("remove with a cancelled run: %v", err)
	}
	if len(w.files) != 0 || len(w.commits) != 1 || w.commits[0].operation != "delete" || ev["read_status"] != "200" || ev["commit"] != "c1" {
		t.Errorf("after remove: files %v, commits %+v, evidence %v; want the file deleted in commit c1", w.files, w.commits, ev)
	}
	// A file that is not on main is nothing to delete.
	if err := c.remove(context.Background(), region, infG03Machine{name: "g03-1", path: "clusters/x/a.yaml"}, ev); err != nil || len(w.commits) != 1 || ev["read_status"] != "404" {
		t.Errorf("remove of a file not on main: %v, %d commits, read %v", err, len(w.commits), ev["read_status"])
	}
	// A read that answers neither 200 nor 404 is an error, and nothing is
	// deleted: the file may still be there.
	w.files["clusters/x/a.yaml"] = g04File{content: "x", sha: "b9"}
	w.answers["read"] = []string{"500"}
	err := c.remove(context.Background(), region, infG03Machine{name: "g03-1", path: "clusters/x/a.yaml"}, ev)
	if err == nil || err.Error() != `reading clusters/x/a.yaml, the Git host answers 500: "{\"message\":\"boom\"}"` || len(w.commits) != 1 || len(w.files) != 1 || ev["read_status"] != "500" {
		t.Errorf("remove when the read answers 500: %v, %d commits, files %v, read %v; want the error, no commit and the file kept", err, len(w.commits), w.files, ev["read_status"])
	}
}
