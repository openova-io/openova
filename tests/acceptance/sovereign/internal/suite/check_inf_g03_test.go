package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g03World is the region of gate check CLD-G04's fake with a machine in place
// of a pool: the definition, the Composition, the ConfigMaps (with the image
// catalogue machine-images), the commits and the reads of the Git host are
// g04World's; the VirtualMachine, its Workspace, the dial Pods and the
// container engine are this world's. A committed file is applied after
// g04World's lag of reads, as Flux and Crossplane would.
type g03World struct {
	*g04World

	vmExists       bool   // a VirtualMachine of every name exists before the walk
	vmNotReady     bool   // the VirtualMachine is Ready=False
	vmStays        bool   // the VirtualMachine stays after the file is deleted
	stuck          bool   // a change after the first is never applied
	power          string // the powerState the VirtualMachine reports, "" for the one asked
	providerPrefix string // the pack the providerId names, "" for the provider's
	noCloudID      bool   // the VirtualMachine reports no cloudId
	noAddress      bool   // the VirtualMachine reports no privateAddress
	joins          bool   // the machine joins the cluster as a node
	nodeGoes       bool   // a node of the region goes when the machine is made
	refused        bool   // TCP 22 of the machine refuses
	sshOnce        bool   // TCP 22 answers only before the first change of power
	noControl      bool   // the dial Pod cannot reach the cluster DNS
	podNotReady    bool   // the dial Pod is never Ready
	deleteFails    bool   // the dial Pod cannot be deleted
	containerStays bool   // the engine keeps the machine's containers after the delete
	volumeStays    bool   // the engine keeps the data disk's volume after the delete
	engineDown     bool   // the container engine does not answer

	vm              bool   // the VirtualMachine exists
	changeID        string // the change the VirtualMachine applied
	machine         string // the name the module gives the machine
	running, volume bool   // the machine runs; the volume of its data disk exists
	cloudID         string // the identifier of the running container or server
	address         string
	made            int // the containers or servers made so far
	powerFlips      int
	containers      []string // the containers the engine has
	pods, created   []string // the dial Pods that exist, and every one created
	dials, asked    []string // the addresses dialed; the paths the engine was asked
}

const (
	g03Prefix = "catalyst-t42-0123abcd"
	g03Image  = "harbor.openova.io/openova/machine:1.4@sha256:0123abcd"
)

var g03DialArgs = []string{"-c", "dial", "--", "sh", "-s", "--", "kube-dns.kube-system.svc.cluster.local", "53"}

func newG03World(t *testing.T, pack string) *g03World {
	w := &g03World{g04World: newG04World(t, pack)}
	w.contract, w.defaultComp = "virtualmachine", "virtualmachine-native"
	w.facts["image_ref"] = g03Image
	w.facts["name_prefix"] = g03Prefix
	w.images = map[string]any{"machine_images": map[string]any{
		"base": map[string]any{"refs": map[string]any{"native": "harbor.openova.io/openova/base:1.0"}},
		"g03":  map[string]any{"refs": map[string]any{"native": g03Image}},
	}}
	return w
}

func (w *g03World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.ID != "region-a" {
		w.t.Errorf("asked region %s; the check runs in the first region", r.ID)
	}
	joined := strings.Join(args, " ")
	switch {
	case len(args) == 8 && args[0] == "get" && (args[1] == infG03Machines || args[1] == cldG04Workspaces) && strings.Join(args[3:], " ") == "-n catalyst-infra --ignore-not-found -o json":
		if err := w.readG03(r, joined); err != nil {
			return nil, err
		}
		if args[1] == infG03Machines {
			return w.vmJSON(args[2]), nil
		}
		return w.workspaceJSON(args[2]), nil
	case joined == "get nodes -o json":
		if err := w.readG03(r, joined); err != nil {
			return nil, err
		}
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

// readG03 is g04World.read with the machine's apply.
func (w *g03World) readG03(r kube.Region, joined string) error {
	if len(w.commits) > 0 && w.failing > 0 {
		w.failing--
		return fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, joined, g04TLS)
	}
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.applyG03()
	}
	return nil
}

// applyG03 applies the last commit: the VirtualMachine of the file, its
// Workspace of the same name, and the machine; the local pack replaces the
// container on each change of power, a server keeps its identity.
func (w *g03World) applyG03() {
	cm := w.commits[len(w.commits)-1]
	if cm.operation == "delete" {
		w.vm, w.workspace = w.vm && w.vmStays, w.workspace && w.wsStays
		if w.vm || w.workspace {
			return
		}
		w.running, w.volume = false, w.volumeStays
		if !w.containerStays {
			w.containers = nil
		}
		return
	}
	if w.vm && w.stuck {
		return
	}
	v, err := bornLocalYAML([]byte(cm.content))
	doc, _ := v.(map[string]any)
	if err != nil || doc == nil {
		w.t.Errorf("the committed file is no VirtualMachine (%v): %s", err, cm.content)
		return
	}
	o := kube.Object(doc)
	name, running := o.Name(), o.Str("spec", "powerState") == infG03Running
	switch {
	case !w.vm:
		w.machine = g03Prefix + "-vm-catalyst-infra-" + name
		w.newMachine()
		if w.joins {
			w.base = append(w.base, cldG04Node{name: w.machine, uid: "u-vm", ready: true})
		}
		if w.nodeGoes {
			w.base = w.base[1:]
		}
	case running != w.running:
		w.powerFlips++
		if w.provider == "local" {
			w.newMachine()
		}
	}
	w.vm, w.workspace, w.named, w.running, w.volume = true, true, name, running, true
	w.changeID = o.Str("metadata", "annotations", infG03Change)
}

func (w *g03World) newMachine() {
	if !w.containerStays {
		w.containers = slices.DeleteFunc(w.containers, func(id string) bool { return id == w.cloudID })
	}
	w.made++
	w.cloudID = g03ID(w.made)
	w.containers = append(w.containers, w.cloudID)
	w.address = fmt.Sprintf("10.0.9.%d", w.made)
}

// vmJSON is the VirtualMachine: Crossplane copies the Workspace's outputs to
// its status. Only the machine of the committed file exists.
func (w *g03World) vmJSON(name string) []byte {
	if !w.vm || name != w.named {
		if w.vmExists {
			return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra"}})
		}
		return nil
	}
	ready := g04Condition("Ready", "True", "Available", "")
	if w.vmNotReady {
		ready = g04Condition("Ready", "False", "Creating", "")
	}
	power := infG03Stopped
	if w.running {
		power = infG03Running
	}
	cloudID, address := w.cloudID, w.address
	if w.noCloudID {
		cloudID = ""
	}
	if w.noAddress || (w.provider == "local" && !w.running) {
		address = ""
	}
	return g04JSON(w.t, map[string]any{
		"metadata": map[string]any{"name": name, "namespace": "catalyst-infra", "annotations": map[string]any{infG03Change: w.changeID}},
		"status": map[string]any{"conditions": []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), ready},
			"powerState": cmp.Or(w.power, power), "cloudId": cloudID, "providerId": cmp.Or(w.providerPrefix, w.provider) + ":" + cloudID, "privateAddress": address}})
}

// g03ID is the identifier of the n-th container or server, 64 hexadecimal
// digits as the engine's.
func g03ID(n int) string { return fmt.Sprintf("%064x", n) }

func TestINFG03Registered(t *testing.T) {
	c, ok := registry[infG03ID].(infG03Check)
	if !ok || infG03ID != "INF-G03" {
		t.Fatalf("the registry must hold the check INF-G03")
	}
	if c.kubectl == nil || c.engine == nil || c.git == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second {
		t.Errorf("the registered check waits %s every %s (kubectl set: %t, engine set: %t, git set: %t); want 30m0s every 15s", c.wait, c.interval, c.kubectl != nil, c.engine != nil, c.git != nil)
	}
}

func TestINFG03Walk(t *testing.T) {
	pathRE := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/virtualmachines/(g03-[0-9]{6}-[0-9a-f]{4})\.yaml$`)
	cloud := "the suite reads the machines of the local pack's container engine only; it lists no servers of the cloud of the pack huawei"
	walked := "create update update delete"
	id1 := g03ID(1)
	timedOut := `timed out after 100ms; last observed: the VirtualMachine of change "`
	rows := []struct {
		name, pack  string
		world       func(w *g03World)
		want        string   // the status of steps 1 to 7
		errs        []string // a part of the error of each failed step, in order
		commits     string   // the operations committed
		failedReads int      // the reads of step 2 that got no answer
		noTemplate  bool     // the checkout has no template
	}{
		{name: "the local pack", pack: "local", want: "PPPPPPP", commits: walked},
		{name: "the huawei pack", pack: "huawei", want: "PPPPPSP", commits: walked},
		{name: "two reads get no answer", pack: "huawei", want: "PPPPPSP", commits: walked, failedReads: 2, world: func(w *g03World) { w.failing = 2 }},
		{name: "the Workspace is not Synced", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.notSynced = true },
			errs: []string{timedOut, `" is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), status powerState "Running", cloudId "` + id1 + `", providerId "huawei:` + id1 + `", privateAddress "10.0.9.1"; the Workspace is Synced=False (ReconcileError: cannot run plan: boom), Ready=True (Available: ), composed by "g03-`}},
		{name: "the Workspace is not Ready", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.wsNotReady = true },
			errs: []string{`; the Workspace is Synced=True (ReconcileSuccess: ), Ready=False (Creating: )`}},
		{name: "the VirtualMachine is not Ready", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.vmNotReady = true },
			errs: []string{timedOut, `" is Synced=True (ReconcileSuccess: ), Ready=False (Creating: ), status powerState "Running"`}},
		{name: "the Workspace names another composite", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.composite = "g03-other" },
			errs: []string{`composed by "g03-other"`}},
		{name: "a change after the first is not applied", pack: "local", want: "PPFSPPP", commits: "create update delete", world: func(w *g03World) { w.stuck = true },
			errs: []string{timedOut, `status powerState "Running"`, `privateAddress "10.0.9.1"; the Workspace is Synced=True`, `; change `, ` is not applied yet`}},
		{name: "the machine does not stop", pack: "huawei", want: "PPFSPSP", commits: "create update delete", world: func(w *g03World) { w.power = infG03Running },
			errs: []string{`status powerState "Running", cloudId "` + id1 + `"`}},
		{name: "the machine does not start", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.power = infG03Stopped },
			errs: []string{`status powerState "Stopped"`}},
		{name: "the providerId names another pack", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.providerPrefix = "docker" },
			errs: []string{`providerId "docker:` + id1 + `"`}},
		{name: "no cloudId", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.noCloudID = true },
			errs: []string{`cloudId "", providerId "huawei:", privateAddress "10.0.9.1"`}},
		{name: "no privateAddress", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.noAddress = true },
			errs: []string{`providerId "huawei:` + id1 + `", privateAddress ""`}},
		{name: "TCP 22 refuses", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.refused = true },
			errs: []string{`; TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused "nc: 10.0.9.1 (10.0.9.1:22): Connection refused" (the control dial to the cluster DNS: connected)`}},
		{name: "TCP 22 does not answer after the machine is started again", pack: "huawei", want: "PPPFPSP", commits: walked, world: func(w *g03World) { w.sshOnce = true }, errs: []string{`; TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused`}},
		{name: "the dial Pod cannot reach the cluster DNS", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.noControl = true },
			errs: []string{`TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: connected "10.0.9.1 (10.0.9.1:22) open" (the control dial to the cluster DNS: timed-out)`}},
		{name: "the dial Pod is not Ready", pack: "local", want: "PFSSPPP", commits: "create delete", world: func(w *g03World) { w.podNotReady = true }, errs: []string{`the dial Pod catalyst-infra/pol-dial-g03-`, `-1 is not Ready: kubectl: error: timed out waiting for the condition`}},
		{name: "the dial Pod cannot be deleted", pack: "local", want: "PPPPFSP", commits: walked, world: func(w *g03World) { w.deleteFails = true }, errs: []string{`delete the dial Pod catalyst-infra/pol-dial-g03-`, `-1: kubectl: Error from server (Forbidden)`}},
		{name: "the Workspace stays after the delete", pack: "local", want: "PPPPFSP", commits: walked, world: func(w *g03World) { w.wsStays = true },
			errs: []string{`timed out after 100ms; last observed: the VirtualMachine does not exist; the Workspace is Synced=True`}},
		{name: "the VirtualMachine stays after the delete", pack: "huawei", want: "PPPPFSP", commits: walked, world: func(w *g03World) { w.vmStays = true },
			errs: []string{timedOut, `; the Workspace does not exist`}},
		{name: "the engine keeps the machine's containers", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.containerStays = true },
			errs: []string{`after the VirtualMachine is gone the container engine still answers for the machine catalyst-t42-0123abcd-vm-catalyst-infra-g03-`, `, want 404 for each: GET /containers/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`,
				`/json answers 200; GET /containers/` + id1 + `/json answers 200; GET /containers/` + id1[:63] + `2/json answers 200; GET /containers/` + id1[:63] + `3/json answers 200`}},
		{name: "the engine keeps the data disk's volume", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.volumeStays = true }, errs: []string{`want 404 for each: GET /volumes/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`, `-data answers 200`}},
		{name: "the engine does not answer", pack: "local", want: "PPPPPFP", commits: walked, world: func(w *g03World) { w.engineDown = true }, errs: []string{`the container engine at unix:///var/run/docker.sock does not answer GET /containers/catalyst-t42-0123abcd-vm-catalyst-infra-g03-`}},
		{name: "the machine joins the cluster", pack: "local", want: "PPPPPPF", commits: walked, world: func(w *g03World) { w.joins = true },
			errs: []string{`the nodes of the region changed during the walk of the machine: gone [], added ["catalyst-t42-0123abcd-vm-catalyst-infra-g03-`}},
		{name: "a node of the region goes", pack: "huawei", want: "PPPPPSF", commits: walked, world: func(w *g03World) { w.nodeGoes = true }, errs: []string{`the nodes of the region changed during the walk of the machine: gone ["sov-cp-0"], added []`}},
		{name: "the Git host refuses the create", pack: "huawei", want: "PFSSPSP", commits: "", world: func(w *g03World) { w.answers["create"] = []string{"500"} },
			errs: []string{`the Git host answers 500 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/virtualmachines/g03-`}},
		{name: "the Git host refuses the delete", pack: "local", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["delete"] = []string{"403"} }, errs: []string{"the Git host answers 403 to the delete of clusters/"}},
		{name: "the file cannot be read before the delete", pack: "huawei", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["read"] = []string{"500"} }, errs: []string{`.yaml, the Git host answers 500: "{\"message\":\"boom\"}"`}},
		{name: "the contents answer names no blob", pack: "local", want: "PPPPFSP", commits: "create update update", world: func(w *g03World) { w.answers["read"] = []string{"200"} }, errs: []string{`.yaml names no blob: "{\"message\":\"boom\"}"`}},
		{name: "the Git host's answer names no blob", pack: "huawei", want: "PFSSPSP", commits: "create delete", world: func(w *g03World) { w.strip = "file" }, errs: []string{`the Git host's answer names no blob of clusters/`}},
		{name: "no PROVIDER", pack: "", want: "FSSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "", not the name of a provider pack`}},
		{name: "no SOVEREIGN_FQDN", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.vars["SOVEREIGN_FQDN"] = "t42" }, errs: []string{`SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is "t42", not a domain name`}},
		{name: "the region folder of another Sovereign", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.folder = "./clusters/t41.omani.works/regions/me-east-215-a" }, errs: []string{`applies "./clusters/t41.omani.works/regions/me-east-215-a", want ./clusters/t42.omani.works/regions/<region-id>`}},
		{name: "no ConfigMap infrastructure-facts", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.noConfigMap = "infrastructure-facts" }, errs: []string{`configmaps "infrastructure-facts" not found`}},
		{name: "facts without region_code", pack: "local", want: "FSSSSSS", world: func(w *g03World) { delete(w.facts, "region_code") }, errs: []string{"the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code"}},
		{name: "facts without image_ref", pack: "local", want: "FSSSSSS", world: func(w *g03World) { delete(w.facts, "image_ref") }, errs: []string{"the facts of ConfigMap catalyst-infra/infrastructure-facts have no image_ref"}},
		{name: "no ConfigMap machine-images", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.noConfigMap = "machine-images" }, errs: []string{`configmaps "machine-images" not found`}},
		{name: "an image_ref the catalogue has not", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.facts["image_ref"] = "harbor.openova.io/openova/other:1" },
			errs: []string{`the image catalogue of ConfigMap catalyst-infra/machine-images has no image whose native reference is the image_ref "harbor.openova.io/openova/other:1" of the facts, keys ["base" "g03"]`}},
		{name: "a worker flavor a VirtualMachine does not take", pack: "huawei", want: "FSSSSSS",
			world: func(w *g03World) {
				w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": "M7N_bad"}}
			},
			errs: []string{`the flavor "M7N_bad" of the bootstrap workers is not a flavor a VirtualMachine takes`}},
		{name: "a worker flavor of 64 characters", pack: "local", want: "FSSSSSS",
			world: func(w *g03World) {
				w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": strings.Repeat("m", 64)}}
			},
			errs: []string{`is not a flavor a VirtualMachine takes`}},
		{name: "the definition names no default Composition", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.defaultComp = "" }, errs: []string{`virtualmachines.compose.openova.io`}},
		{name: "the default Composition is not installed", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.defaultComp = "virtualmachine-other" }, errs: []string{`not found`}},
		{name: "the Composition of another pack", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.compPack = "local" },
			errs: []string{`/infra/providers/local/day2/virtualmachine?ref=v0.1.7`}},
		{name: "a Composition installed without substitution", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.raw = true }, errs: []string{`${GITOPS_REPO_URL}`}},
		{name: "a VirtualMachine of the walk's name exists", pack: "local", want: "FSSSSSS", world: func(w *g03World) { w.vmExists = true },
			errs: []string{`a VirtualMachine catalyst-infra/g03-`, ` exists: the walk writes a machine of a name no VirtualMachine or Workspace of the namespace has`}},
		{name: "a Workspace of the walk's name exists", pack: "huawei", want: "FSSSSSS", world: func(w *g03World) { w.collide = true },
			errs: []string{`a Workspace catalyst-infra/g03-`, ` exists: the walk writes`}},
		{name: "the checkout has no template", pack: "huawei", want: "FSSSSSS", noTemplate: true, errs: []string{`the pack huawei has no virtual machine template`}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := newG03World(t, row.pack)
			if row.world != nil {
				row.world(w)
			}
			root := cldG04Repo
			if row.noTemplate {
				root = t.TempDir()
			}
			c := infG03Check{kubectl: w.kubectl, engine: w.engine, wait: 100 * time.Millisecond, interval: time.Millisecond}
			r := runCheck(t, "inf-g03", c, &CheckContext{RepoRoot: root})
			got, skips := g04Statuses(r)
			failed := failedSteps(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failed, skips)
			}
			ev := map[string]Evidence{}
			for _, s := range r.run.Steps {
				ev[s.ID] = s.Evidence
			}
			if row.want[0] == 'P' {
				one := ev["INF-G03.1"]
				got := fmt.Sprint(one["composition"], " ", one["module"], " ", one["image"], " ", one["image_ref"], " ", one["flavor"], " ", one["nodes"])
				want := "virtualmachine-native git::" + g04Gitea + "//infra/providers/" + row.pack + "/day2/virtualmachine?ref=v0.1.7 g03 " + g03Image + " m7n.xlarge.8 3"
				if got != want {
					t.Errorf("step 1 records %s; want %s", got, want)
				}
			}
			if row.want[1] == 'P' && fmt.Sprint(ev["INF-G03.2"]["failed_reads"]) != fmt.Sprint(row.failedReads) {
				t.Errorf("step 2 records %v failed reads; want %d", ev["INF-G03.2"]["failed_reads"], row.failedReads)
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
// machine name in every commit, and the whole VirtualMachine of each commit.
// The templates of the two packs are one file, so the pack changes nothing.
func g03Commits(t *testing.T, w *g03World, _ string, pathRE *regexp.Regexp) {
	t.Helper()
	name := ""
	power := []string{infG03Running, infG03Stopped, infG03Running}
	for i, cm := range w.commits {
		m := pathRE.FindStringSubmatch(cm.path)
		if m == nil {
			t.Fatalf("commit %d writes %q, not a virtual machine file of the region folder", i, cm.path)
		}
		if name == "" {
			name = m[1]
		}
		if m[1] != name || len(cm.changeID) != 26 {
			t.Errorf("commit %d: machine %s, change identifier %q; want %s and 26 characters", i, m[1], cm.changeID, name)
		}
		if cm.operation == "delete" {
			continue
		}
		if i >= len(power) {
			t.Errorf("commit %d is a %s; want the delete", i, cm.operation)
			continue
		}
		tree, err := bornLocalYAML([]byte(cm.content))
		if err != nil {
			t.Errorf("commit %d is no YAML document: %v", i, err)
			continue
		}
		want := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine",
			"metadata": map[string]any{"name": name, "namespace": "catalyst-infra",
				"labels": map[string]any{"app.kubernetes.io/managed-by": "flux"}, "annotations": map[string]any{"catalyst.openova.io/change-id": cm.changeID}},
			"spec": map[string]any{"powerState": power[i], "flavor": "m7n.xlarge.8", "image": "g03", "zone": "", "rootDisk": map[string]any{"sizeGiB": "40"},
				"dataDisks": []any{map[string]any{"name": "data", "sizeGiB": "10"}}, "network": map[string]any{"privateAddress": "", "ingress": []any{}}}}
		if got, wantJSON := string(g04JSON(t, tree)), string(g04JSON(t, want)); got != wantJSON {
			t.Errorf("commit %d (%s) is\n%s\nwant\n%s", i, cm.operation, got, wantJSON)
		}
	}
}

// TestINFG03State walks every combination of the conditions of the
// VirtualMachine and of its Workspace, the machine that composed the
// Workspace, the change the VirtualMachine applied and its status: it is in
// the state asked only when every part is.
func TestINFG03State(t *testing.T) {
	type part struct {
		value string
		good  bool
	}
	type pair struct {
		synced, ready string
		good          bool
	}
	pairs := []pair{{"True", "True", true}, {"False", "True", false}, {"True", "False", false}, {"", "True", false}, {"True", "", false}}
	conditions := func(p pair) []any {
		out := []any{}
		for _, c := range []struct{ kind, status string }{{"Synced", p.synced}, {"Ready", p.ready}} {
			if c.status != "" {
				out = append(out, map[string]any{"type": c.kind, "status": c.status, "reason": "R" + c.kind})
			}
		}
		return out
	}
	errs, runs := 0, 0
	for _, want := range []string{infG03Running, infG03Stopped} {
		other := map[string]string{infG03Running: infG03Stopped, infG03Stopped: infG03Running}[want]
		for _, vmc := range pairs {
			for _, wsc := range pairs {
				for _, composite := range []part{{"m1", true}, {"m2", false}, {"", false}} {
					for _, applied := range []part{{"C1", true}, {"C0", false}} {
						for _, power := range []part{{want, true}, {other, false}, {"", false}} {
							for _, cloud := range []part{{"abc", true}, {"", false}} {
								for _, provider := range []part{{"huawei:" + cloud.value, true}, {"local:" + cloud.value, false}, {"huawei:zzz", false}} {
									for _, address := range []part{{"10.0.0.5", true}, {"fd00::5", false}, {"", false}, {"10.0.0", false}} {
										runs++
										vm := kube.Object{"metadata": map[string]any{"annotations": map[string]any{"catalyst.openova.io/change-id": applied.value}},
											"status": map[string]any{"conditions": conditions(vmc), "cloudId": cloud.value, "providerId": provider.value, "privateAddress": address.value, "powerState": power.value}}
										ws := kube.Object{"metadata": map[string]any{"labels": map[string]any{"crossplane.io/composite": composite.value}}, "status": map[string]any{"conditions": conditions(wsc)}}
										out, detail, done := infG03State("m1", "huawei", vm, ws, "C1", want)
										wantDone := vmc.good && wsc.good && composite.good && applied.good && power.good && cloud.good && provider.good && (want == infG03Stopped || address.good)
										wantOut := infG03Out{cloudID: cloud.value, providerID: provider.value, address: address.value, power: power.value}
										notApplied := strings.HasSuffix(detail, "; change C1 is not applied yet")
										if done != wantDone || out != wantOut || notApplied == applied.good || !strings.Contains(detail, `composed by "`+composite.value+`"`) {
											if errs++; errs <= 10 {
												t.Errorf("want %s, machine %+v, Workspace %+v of %q, change %s, status %+v: done %t, status %+v, %s; want done %t",
													want, vmc, wsc, composite.value, applied.value, wantOut, done, out, detail, wantDone)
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
	}
	if runs != 2*5*5*3*2*3*2*3*4 {
		t.Errorf("%d combinations walked", runs)
	}
	vm := kube.Object{"metadata": map[string]any{"annotations": map[string]any{"catalyst.openova.io/change-id": "C1"}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Creating", "message": "waiting"}},
			"cloudId": "abc", "providerId": "local:abc", "privateAddress": "10.0.0.5", "powerState": "Running"}}
	ws := kube.Object{"metadata": map[string]any{"labels": map[string]any{"crossplane.io/composite": "m1"}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Synced", "status": "True"}, map[string]any{"type": "Ready", "status": "True", "reason": "Available"}}}}
	want := `the VirtualMachine of change "C1" is Synced=absent (: ), Ready=False (Creating: waiting), status powerState "Running", cloudId "abc", providerId "local:abc", privateAddress "10.0.0.5"; ` +
		`the Workspace is Synced=True (: ), Ready=True (Available: ), composed by "m1"`
	if _, detail, done := infG03State("m1", "local", vm, ws, "C1", infG03Running); done || detail != want {
		t.Errorf("done %t, detail\n%s\nwant\n%s", done, detail, want)
	}
	// An empty want is the state of no VirtualMachine and no Workspace.
	for _, row := range []struct {
		vm, ws kube.Object
		want   string
		done   bool
		detail string
	}{
		{nil, nil, "", true, "the VirtualMachine does not exist; the Workspace does not exist"},
		{vm, nil, "", false, ""},
		{nil, ws, "", false, ""},
		{nil, nil, infG03Running, false, "the VirtualMachine does not exist; the Workspace does not exist; change C1 is not applied yet"},
		{nil, nil, infG03Stopped, false, "the VirtualMachine does not exist; the Workspace does not exist; change C1 is not applied yet"},
	} {
		if _, detail, done := infG03State("m1", "local", row.vm, row.ws, "C1", row.want); done != row.done || (row.detail != "" && detail != row.detail) {
			t.Errorf("VirtualMachine %t, Workspace %t, want %q: done %t, %s", row.vm != nil, row.ws != nil, row.want, done, detail)
		}
	}
}

// TestINFG03Image holds the key the walk takes from the image catalogue: the
// first in sorted order that the definition takes and whose native reference
// is the image_ref of the facts.
func TestINFG03Image(t *testing.T) {
	const ref = "harbor.openova.io/openova/machine:1.4"
	native := map[string]any{"refs": map[string]any{"native": ref}}
	long := strings.Repeat("a", 64)
	for _, row := range []struct {
		name   string
		images map[string]any
		want   string
		err    string
	}{
		{"the one key", map[string]any{"g03": native}, "g03", ""},
		{"the first in sorted order", map[string]any{"b": native, "a": native}, "a", ""},
		{"a key of 64 characters", map[string]any{long: native, "z": native}, "z", ""},
		{"a key of 63 characters", map[string]any{long[:63]: native, "z": native}, long[:63], ""},
		{"keys the definition refuses", map[string]any{"-a": native, "A1": native, "a-": native, "a_b": native, "b.1": native}, "b.1", ""},
		{"another reference", map[string]any{"a": map[string]any{"refs": map[string]any{"native": "other"}}, "b": native}, "b", ""},
		{"the reference of another implementation", map[string]any{"g03": map[string]any{"refs": map[string]any{"kubevirt": ref}}}, "",
			`the image catalogue of ConfigMap catalyst-infra/machine-images has no image whose native reference is the image_ref "` + ref + `" of the facts, keys ["g03"]`},
		{"an entry that is no object", map[string]any{"g03": ref}, "", `keys ["g03"]`},
		{"no catalogue", nil, "", `of the facts, keys []`},
	} {
		catalogue := map[string]any{}
		if row.images != nil {
			catalogue["machine_images"] = row.images
		}
		got, err := infG03Image(catalogue, ref)
		if got != row.want || (err == nil) != (row.err == "") || (err != nil && !strings.HasSuffix(err.Error(), row.err)) {
			t.Errorf("%s: %q, %v; want %q, %q", row.name, got, err, row.want, row.err)
		}
	}
}

// TestINFG03Render holds the file the writer commits from the template of a
// pack, and every template and file the writer refuses.
func TestINFG03Render(t *testing.T) {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", "huawei", "workspaces", "virtualmachine.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	m := infG03Machine{provider: "huawei", name: "g03-1", flavor: "m7n.xlarge.8", image: "g03", template: string(b)}
	out, err := m.render(infG03Stopped, "C1")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := bornLocalYAML([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": "g03-1", "namespace": "catalyst-infra",
			"labels": map[string]any{"app.kubernetes.io/managed-by": "flux"}, "annotations": map[string]any{"catalyst.openova.io/change-id": "C1"}},
		"spec": map[string]any{"powerState": "Stopped", "flavor": "m7n.xlarge.8", "image": "g03", "zone": "", "rootDisk": map[string]any{"sizeGiB": "40"},
			"dataDisks": []any{map[string]any{"name": "data", "sizeGiB": "10"}}, "network": map[string]any{"privateAddress": "", "ingress": []any{}}}}
	if string(g04JSON(t, tree)) != string(g04JSON(t, want)) {
		t.Errorf("the file is\n%s\nwant\n%s", g04JSON(t, tree), g04JSON(t, want))
	}
	const refuses = "the template of the pack huawei makes a file the writer refuses: "
	for _, row := range []struct{ name, old, new, want string }{
		{"a second spec", "\nspec:\n", "\nspec:\n  zone: \"\"\nspec:\n", `the template of the pack huawei has 2 lines "spec:", want 1`},
		{"a second metadata", "\nmetadata:\n", "\nmetadata:\n  name: x\nmetadata:\n", `the template of the pack huawei has 2 lines "metadata:", want 1`},
		{"no empty list of data disks", "dataDisks: []", "dataDisks: [ ]", `the template of the pack huawei has 0 lines "dataDisks: []", want 1`},
		{"a placeholder the writer does not know", "__ZONE__", "__REGION__", "the template of the pack huawei holds __REGION__, which the writer does not replace"},
		{"a variable of the substitution", "namespace: catalyst-infra", "namespace: ${NS}", "the template of the pack huawei holds ${NS}, which the writer does not replace"},
		{"another kind", "kind: VirtualMachine", "kind: NodePool", refuses + `it is a "NodePool" of "compose.openova.io/v1alpha1", not a VirtualMachine of compose.openova.io/v1alpha1`},
		{"another namespace", "namespace: catalyst-infra", "namespace: acme", refuses + `it names the machine "g03-1" in "acme", not g03-1 in catalyst-infra`},
		{"a fixed flavor", `"__FLAVOR__"`, `"s6.large.2"`, refuses + `it gives flavor "s6.large.2", image "g03" and powerState "Stopped", not "m7n.xlarge.8", "g03" and Stopped`},
		{"a powerState of its own", "\nspec:\n", "\nspec:\n  powerState: Running\n", refuses + "it is not one YAML document the writer reads ("},
	} {
		if !strings.Contains(m.template, row.old) {
			t.Fatalf("%s: the template has no %q", row.name, row.old)
		}
		bad := m
		bad.template = strings.Replace(m.template, row.old, row.new, 1)
		if _, err := bad.render(infG03Stopped, "C1"); err == nil || !strings.HasPrefix(err.Error(), row.want) {
			t.Errorf("%s: %v; want %s", row.name, err, row.want)
		}
	}
	// The file as the API server would take it.
	for _, row := range []struct{ name, old, new, machine, power, change, want string }{
		{"the file written", "", "", "g03-1", infG03Stopped, "C1", ""},
		{"another change", "", "", "g03-1", infG03Stopped, "C2", `it gives the change "C1" and the manager "flux", not C2 and flux`},
		{"another manager", "managed-by: flux", "managed-by: helm", "g03-1", infG03Stopped, "C1", `it gives the change "C1" and the manager "helm", not C1 and flux`},
		{"another power", "", "", "g03-1", infG03Running, "C1", `it gives flavor "m7n.xlarge.8", image "g03" and powerState "Stopped", not "m7n.xlarge.8", "g03" and Running`},
		{"another image", `image: "g03"`, `image: "g04"`, "g03-1", infG03Stopped, "C1", `it gives flavor "m7n.xlarge.8", image "g04" and powerState "Stopped"`},
		{"another machine", "", "", "g03-2", infG03Stopped, "C1", `it names the machine "g03-1" in "catalyst-infra", not g03-2 in catalyst-infra`},
		{"another version", "compose.openova.io/v1alpha1", "compose.openova.io/v1alpha2", "g03-1", infG03Stopped, "C1", `it is a "VirtualMachine" of "compose.openova.io/v1alpha2"`},
		{"a disk of 20 GiB", "sizeGiB: 10", "sizeGiB: 20", "g03-1", infG03Stopped, "C1", `it gives the data disks [map[name:data sizeGiB:20]], not the one disk data of 10 GiB`},
		{"a disk of another name", "- name: data", "- name: logs", "g03-1", infG03Stopped, "C1", `it gives the data disks [map[name:logs sizeGiB:10]]`},
		{"two disks", "      sizeGiB: 10\n", "      sizeGiB: 10\n    - name: logs\n      sizeGiB: 10\n", "g03-1", infG03Stopped, "C1", `it gives the data disks [map[name:data sizeGiB:10] map[name:logs sizeGiB:10]]`},
		{"no disk", "  dataDisks:\n    - name: data\n      sizeGiB: 10\n", "  dataDisks: []\n", "g03-1", infG03Stopped, "C1", `it gives the data disks [], not the one disk`},
	} {
		if !strings.Contains(out, row.old) {
			t.Fatalf("%s: the file has no %q", row.name, row.old)
		}
		file := out
		if row.old != "" {
			file = strings.Replace(out, row.old, row.new, 1)
		}
		machine := m
		machine.name = row.machine
		err := machine.check(file, row.power, row.change)
		if (err == nil) != (row.want == "") || (err != nil && !strings.HasPrefix(err.Error(), row.want)) {
			t.Errorf("%s: %v; want %q", row.name, err, row.want)
		}
	}
}

// TestINFG03Composition holds what the walk does not read of the two
// Compositions virtualmachine-native: the Workspace each makes of a
// VirtualMachine, its variable files, that every field of the machine reaches
// the module variable of its name, that every variable the module requires
// has a value, that the fields of a data disk and of an ingress rule are the
// attributes of the module's objects, and that the start-up data reaches the
// module's sensitive user_data only from the Secret the machine names, as a
// variable file: never inline, and no file without a reference. It holds the
// two templates too.
func TestINFG03Composition(t *testing.T) {
	images := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "machine-images", "key": "machine-images.auto.tfvars.json"}}
	facts := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "infrastructure-facts", "key": "facts.auto.tfvars.json"}}
	secret := map[string]any{"source": "SecretKey", "format": "JSON", "secretKeyRef": map[string]any{"name": "sovereign-base-secret-inputs", "key": "secret.auto.tfvars.json"}}
	inputs := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "sovereign-base-inputs", "key": "inputs.auto.tfvars.json"}}
	toJSON := []any{map[string]any{"type": "string", "string": map[string]any{"type": "Convert", "convert": "ToJson"}}}
	toString := []any{map[string]any{"type": "convert", "convert": map[string]any{"toType": "string"}}}
	disks := []any{toJSON[0], map[string]any{"type": "string", "string": map[string]any{"type": "Replace", "replace": map[string]any{"search": `"sizeGiB":`, "replace": `"size_gib":`}}}}
	// The field of the machine each module variable takes, its value before
	// the patch, and the transform of the patch; no field: no patch.
	fields := map[string]struct {
		from, initial string
		transforms    []any
	}{
		"machine_name":      {from: "metadata.name"},
		"machine_namespace": {from: "metadata.namespace"},
		"flavor":            {from: "spec.flavor"},
		"image":             {from: "spec.image"},
		"stateless":         {from: "spec.stateless", initial: "false", transforms: toString},
		"power_state":       {from: "spec.powerState", initial: "Running"},
		"zone":              {from: "spec.zone"},
		"root_disk_gib":     {from: "spec.rootDisk.sizeGiB", transforms: toString},
		"data_disks":        {from: "spec.dataDisks", initial: "[]", transforms: disks},
		"private_address":   {from: "spec.network.privateAddress"},
		"ingress":           {from: "spec.network.ingress", initial: "[]", transforms: toJSON},
		"implementation":    {initial: "native"},
	}
	outputs := map[string]string{"cloud_id": "status.cloudId", "provider_id": "status.providerId", "private_address": "status.privateAddress", "power_state": "status.powerState"}
	// The variables the variable files give, by pack.
	fromFiles := map[string][]string{
		"local":  {"machine_images", "region_code", "network_ids_json", "name_prefix"},
		"huawei": {"machine_images", "region_code", "subnet_ids_json", "security_group_ids_json", "name_prefix", "regions", "huawei_access_key", "huawei_secret_key", "huawei_project_id"},
	}
	same := func(a, b any) bool { return string(g04JSON(t, a)) == string(g04JSON(t, b)) }
	variableRE := regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)" \{\n((?:.*\n)*?)\}\n`)
	outputRE := regexp.MustCompile(`(?m)^output "([a-z0-9_]+)"`)
	defaultRE := regexp.MustCompile(`(?m)^  default +=`)
	typeRE := regexp.MustCompile(`(?s)\A  type = list\(object\(\{\n(.*?\n)  \}\)\)\n`)
	attrRE := regexp.MustCompile(`(?m)^    ([a-z_]+) += `)
	// The properties of the items of a list field of the definition, as the
	// module's attributes: the Composition renames sizeGiB alone.
	xrd, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "platform", "crossplane-claims", "chart", "templates", "xrds", "virtualmachine.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	items := func(field string) []string {
		at := regexp.MustCompile(`(?m)^( +)`+field+`:\n`).FindAllStringSubmatchIndex(string(xrd), -1)
		if len(at) != 1 {
			t.Fatalf("the definition has %d fields %s; want 1", len(at), field)
		}
		indent := at[0][3] - at[0][2]
		block := string(xrd)[at[0][1]:]
		if end := regexp.MustCompile(fmt.Sprintf(`(?m)^ {0,%d}[^ \n]`, indent)).FindStringIndex(block); end != nil {
			block = block[:end[0]]
		}
		keys := []string{}
		for _, k := range regexp.MustCompile(fmt.Sprintf(`(?m)^ {%d}([a-zA-Z]+):\n {%d}type: `, indent+6, indent+8)).FindAllStringSubmatch(block, -1) {
			key := k[1]
			if key == "sizeGiB" {
				key = "size_gib"
			}
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return keys
	}
	lists := map[string][]string{"data_disks": items("dataDisks"), "ingress": items("ingress")}
	if !same(lists, map[string][]string{"data_disks": {"name", "size_gib"}, "ingress": {"from", "port", "protocol"}}) {
		t.Errorf("the items of the definition's lists are %v", lists)
	}
	for pack, files := range map[string][]any{"local": {images, facts, inputs}, "huawei": {images, facts, secret, inputs}} {
		t.Run(pack, func(t *testing.T) {
			file := filepath.Join(cldG04Repo, "clusters", "_template", "providers", pack, "compositions", "virtualmachine-native.yaml")
			b, err := os.ReadFile(filepath.Clean(file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "NodePort") {
				t.Errorf("%s names a NodePort", file)
			}
			tree, err := bornLocalYAML(b)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			o := kube.Object(tree.(map[string]any))
			dir := filepath.Join(cldG04Repo, "infra", "providers", pack, "day2", "virtualmachine")
			tf, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "variables.tf")))
			if err != nil {
				t.Fatal(err)
			}
			variables, required := map[string]string{}, []string{}
			for _, m := range variableRE.FindAllStringSubmatch(string(tf), -1) {
				variables[m[1]] = m[2]
				if !defaultRE.MatchString(m[2]) {
					required = append(required, m[1])
				}
			}
			out, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "outputs.tf")))
			if err != nil {
				t.Fatal(err)
			}
			module := map[string]bool{}
			for _, m := range outputRE.FindAllStringSubmatch(string(out), -1) {
				module[m[1]] = true
			}
			for _, c := range []struct {
				path []string
				want string
			}{
				{[]string{"apiVersion"}, "apiextensions.crossplane.io/v1"},
				{[]string{"kind"}, "Composition"},
				{[]string{"metadata", "name"}, "virtualmachine-native"},
				{[]string{"metadata", "labels", "compose.openova.io/contract"}, "virtualmachine"},
				{[]string{"metadata", "labels", "compose.openova.io/implementation"}, "native"},
				{[]string{"spec", "compositeTypeRef", "apiVersion"}, "compose.openova.io/v1alpha1"},
				{[]string{"spec", "compositeTypeRef", "kind"}, "VirtualMachine"},
				{[]string{"spec", "mode"}, "Pipeline"},
			} {
				if got := o.Str(c.path...); got != c.want {
					t.Errorf("%s is %q; want %q", strings.Join(c.path, "."), got, c.want)
				}
			}
			steps := o.Objects("spec", "pipeline")
			if len(steps) != 1 || steps[0].Str("functionRef", "name") != "function-patch-and-transform" || steps[0].Str("input", "kind") != "Resources" || steps[0].Str("input", "apiVersion") != "pt.fn.crossplane.io/v1beta1" {
				t.Fatalf("the pipeline is not one step of function-patch-and-transform: %s", g04JSON(t, o.Get("spec", "pipeline")))
			}
			resources := steps[0].Objects("input", "resources")
			if len(resources) != 1 {
				t.Fatalf("the Composition makes %d resources; want the Workspace", len(resources))
			}
			base := kube.Object(resources[0].Get("base").(map[string]any))
			fp, _ := base.Get("spec", "forProvider").(map[string]any)
			keys := []string{}
			for k := range fp {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if base.Str("apiVersion") != "opentofu.m.upbound.io/v1beta1" || base.Str("kind") != "Workspace" ||
				!same(base.Get("metadata"), map[string]any{"labels": map[string]any{"compose.openova.io/workspace-class": "unit"}}) ||
				!same(base.Get("spec", "providerConfigRef"), map[string]any{"kind": "ClusterProviderConfig", "name": "cloud"}) ||
				!same(keys, []string{"module", "source", "varFiles", "vars"}) || base.Str("spec", "forProvider", "source") != "Remote" {
				t.Errorf("the base is not a unit Workspace of the provider config cloud with source, module, vars and varFiles alone: %s", g04JSON(t, base))
			}
			if got, want := base.Str("spec", "forProvider", "module"), "git::${GITOPS_REPO_URL}//infra/providers/"+pack+"/day2/virtualmachine?ref=${GITOPS_REVISION}"; got != want {
				t.Errorf("module %q; want %q", got, want)
			}
			if !same(base.Get("spec", "forProvider", "varFiles"), files) {
				t.Errorf("varFiles %s; want %s", g04JSON(t, base.Get("spec", "forProvider", "varFiles")), g04JSON(t, files))
			}
			vars := base.Objects("spec", "forProvider", "vars")
			if len(vars) != len(fields) {
				t.Errorf("%d vars; want %d", len(vars), len(fields))
			}
			for i, v := range vars {
				f, ok := fields[v.Str("key")]
				_, declared := variables[v.Str("key")]
				if !ok || !declared || v.Str("value") != f.initial || slices.IndexFunc(vars, func(x kube.Object) bool { return x.Str("key") == v.Str("key") }) != i {
					t.Errorf("vars[%d] is %s: no machine field's variable of the module, a second, or not of value %q", i, g04JSON(t, v), f.initial)
				}
			}
			// The start-up data: only from the Secret the machine names, as the
			// one environment variable TF_VAR_user_data read by key (the
			// provider's env[].secretKeyRef); no reference, no environment entry.
			for _, v := range vars {
				if v.Str("key") == "user_data" {
					t.Errorf("the Workspace carries the start-up data inline: %s", g04JSON(t, v))
				}
			}
			userData := "spec.forProvider.env[0]"
			match := func(result string) []any {
				return []any{map[string]any{"type": "match", "match": map[string]any{"patterns": []any{map[string]any{"type": "regexp", "regexp": ".+", "result": result}}}}}
			}
			userDataPatches := map[string]map[string]any{
				"user-data secretKeyRef": {"type": "FromCompositeFieldPath", "fromFieldPath": "spec.userDataSecretRef", "toFieldPath": userData + ".secretKeyRef"},
				"user-data env name":     {"type": "FromCompositeFieldPath", "fromFieldPath": "spec.userDataSecretRef.name", "toFieldPath": userData + ".name", "transforms": match("TF_VAR_user_data")},
			}
			if !regexp.MustCompile(`(?m)^  sensitive += true$`).MatchString(variables["user_data"]) {
				t.Errorf("the module's user_data is not sensitive")
			}
			if strings.Contains(string(out), "user_data") {
				t.Errorf("an output of the module reads user_data")
			}
			// Every variable the module requires has a value, from the
			// Composition or from a variable file.
			given := slices.Clone(fromFiles[pack])
			for _, v := range vars {
				given = append(given, v.Str("key"))
			}
			for _, k := range fromFiles[pack] {
				if _, ok := variables[k]; !ok {
					t.Errorf("the variable files give %s, which the module does not declare", k)
				}
			}
			for _, k := range required {
				if !slices.Contains(given, k) {
					t.Errorf("the module requires %s, which neither the Composition nor a variable file gives", k)
				}
			}
			// The objects of the two lists are the items of the definition.
			for k, want := range lists {
				m := typeRE.FindStringSubmatch(variables[k])
				attrs := []string{}
				if m != nil {
					for _, a := range attrRE.FindAllStringSubmatch(m[1], -1) {
						attrs = append(attrs, a[1])
					}
				}
				slices.Sort(attrs)
				if !slices.Equal(attrs, want) {
					t.Errorf("the module's %s takes objects of %q; the definition's items have %q", k, attrs, want)
				}
			}
			seen := map[string]int{}
			index := regexp.MustCompile(`^spec\.forProvider\.vars\[(\d+)\]\.value$`)
			for i, p := range resources[0].Objects("patches") {
				from, to := p.Str("fromFieldPath"), p.Str("toFieldPath")
				hit := ""
				for k, w := range userDataPatches {
					if same(p, w) {
						hit = k
					}
				}
				if hit != "" {
					seen[hit]++
					continue
				}
				if strings.HasPrefix(from, "spec.userData") || strings.HasPrefix(to, "spec.forProvider.varFiles") || strings.HasPrefix(to, "spec.forProvider.env") {
					t.Errorf("patch %d writes the start-up data other than as the one environment variable TF_VAR_user_data from the machine's Secret: %s", i, g04JSON(t, p))
					continue
				}
				switch m := index.FindStringSubmatch(to); {
				case p.Str("type") == "FromCompositeFieldPath" && m != nil:
					n, _ := strconv.Atoi(m[1])
					key := ""
					if n < len(vars) {
						key = vars[n].Str("key")
					}
					f, ok := fields[key]
					if !ok || f.from == "" || f.from != from || !same(p.Get("transforms"), f.transforms) {
						t.Errorf("patch %d writes %s, the variable %q, from %s with transforms %s; want from %q with %s", i, to, key, from, g04JSON(t, p.Get("transforms")), f.from, g04JSON(t, f.transforms))
					}
					seen[key]++
				case p.Str("type") == "FromCompositeFieldPath" && from == "metadata.name" && to == "metadata.name" && p.Get("transforms") == nil:
					seen["name"]++
				case p.Str("type") == "CombineFromComposite" && to == "metadata.annotations[crossplane.io/external-name]" &&
					same(p.Get("combine"), map[string]any{"variables": []any{map[string]any{"fromFieldPath": "metadata.namespace"}, map[string]any{"fromFieldPath": "metadata.name"}}, "strategy": "string", "string": map[string]any{"fmt": "%s-%s"}}):
					seen["external-name"]++
				case p.Str("type") == "ToCompositeFieldPath" && strings.HasPrefix(from, "status.atProvider.outputs.") && outputs[strings.TrimPrefix(from, "status.atProvider.outputs.")] == to &&
					module[strings.TrimPrefix(from, "status.atProvider.outputs.")]:
					seen[from]++
				default:
					t.Errorf("patch %d is none the Composition wants: %s", i, g04JSON(t, p))
				}
			}
			want := []string{"name", "external-name", "user-data secretKeyRef", "user-data env name"}
			for k, f := range fields {
				if f.from != "" {
					want = append(want, k)
				}
			}
			for k := range outputs {
				want = append(want, "status.atProvider.outputs."+k)
			}
			for _, k := range want {
				if seen[k] != 1 {
					t.Errorf("%d patches of %s; want 1", seen[k], k)
				}
			}
			if seen["implementation"] != 0 {
				t.Errorf("%d patches of implementation; want none", seen["implementation"])
			}
			// The template of the pack: a VirtualMachine with no field but these.
			tb, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "workspaces", "virtualmachine.yaml")))
			if err != nil {
				t.Fatal(err)
			}
			filled := strings.NewReplacer("__NAME__", "m", "__FLAVOR__", "f", "__IMAGE__", "i", "__ZONE__", "").Replace(string(tb))
			machine, err := bornLocalYAML([]byte(filled))
			if err != nil {
				t.Fatalf("the %s template: %v", pack, err)
			}
			wantVM := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "metadata": map[string]any{"name": "m", "namespace": "catalyst-infra"},
				"spec": map[string]any{"flavor": "f", "image": "i", "zone": "", "rootDisk": map[string]any{"sizeGiB": "40"}, "dataDisks": []any{}, "network": map[string]any{"privateAddress": "", "ingress": []any{}}}}
			if !same(machine, wantVM) {
				t.Errorf("the %s template fills to %s; want %s", pack, g04JSON(t, machine), g04JSON(t, wantVM))
			}
		})
	}
}

// TestINFG03Free holds the machine names the writer refuses: the reserved
// names, before any read, a VirtualMachine or a Workspace of the name, and a
// read that fails.
func TestINFG03Free(t *testing.T) {
	for _, name := range cldG04Reserved {
		c := infG03Check{kubectl: func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) {
			t.Errorf("the reserved name %s is read", name)
			return nil, nil
		}}
		want := "the machine name " + name + " is reserved: the bootstrap writes the Workspace catalyst-infra/" + name + ", and a machine's Workspace takes the machine's name"
		if err := c.free(context.Background(), kube.Region{}, name); err == nil || err.Error() != want {
			t.Errorf("%s: %v; want %s", name, err, want)
		}
	}
	for _, row := range []struct {
		name     string
		vm, ws   string
		fail     string
		want     string
		resource []string
	}{
		{"free", "", "", "", "", []string{"virtualmachines.compose.openova.io", "workspaces.opentofu.m.upbound.io"}},
		{"a VirtualMachine", `{"kind":"VirtualMachine"}`, "", "", "a VirtualMachine catalyst-infra/m1 exists: the walk writes a machine of a name no VirtualMachine or Workspace of the namespace has", []string{"virtualmachines.compose.openova.io"}},
		{"a Workspace", "", `{"kind":"Workspace"}`, "", "a Workspace catalyst-infra/m1 exists: the walk writes a machine of a name no VirtualMachine or Workspace of the namespace has", []string{"virtualmachines.compose.openova.io", "workspaces.opentofu.m.upbound.io"}},
		{"a read that fails", "", "", "virtualmachines.compose.openova.io", "boom", []string{"virtualmachines.compose.openova.io"}},
	} {
		read := []string{}
		c := infG03Check{kubectl: func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			read = append(read, args[1])
			if want := []string{"get", args[1], "m1", "-n", "catalyst-infra", "--ignore-not-found", "-o", "json"}; !slices.Equal(args, want) {
				t.Errorf("%s: kubectl %q; want %q", row.name, args, want)
			}
			switch args[1] {
			case row.fail:
				return nil, errors.New("boom")
			case "virtualmachines.compose.openova.io":
				return []byte(row.vm), nil
			}
			return []byte(row.ws), nil
		}}
		err := c.free(context.Background(), kube.Region{}, "m1")
		if (err == nil) != (row.want == "") || (err != nil && err.Error() != row.want) || !slices.Equal(read, row.resource) {
			t.Errorf("%s: %v after reading %q; want %q after %q", row.name, err, read, row.want, row.resource)
		}
	}
}

// TestINFG03NoCheckout holds that a run with no checkout of the tree fails
// before any read or write.
func TestINFG03NoCheckout(t *testing.T) {
	c := infG03Check{kubectl: func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) {
		t.Error("a run with no checkout reads the cluster")
		return nil, nil
	}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	if err := c.Run(context.Background(), cc, nil); err == nil || err.Error() != "the run has no checkout of the tree to read the virtual machine template from" {
		t.Errorf("without a checkout: %v", err)
	}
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

// TestINFG03StartUpData runs OpenTofu on the start-up data exactly as each
// pack's Composition hands it to the Workspace, with a Secret whose content
// tries to set every variable of the machine: it may set user_data and
// nothing else, and a composed variable always wins over an environment
// variable of the same name.
//
// The provider (upbound/provider-opentofu v1.1.11, the pin of
// clusters/_template/infrastructure/providers/base/provider-opentofu.yaml)
// reads an env[].secretKeyRef entry from the Secret of the Workspace's own
// namespace by key and sets the raw value as that environment variable
// (internal/controller/namespaced/workspace/workspace.go:332-362), and passes
// every vars entry as -var before every varFiles entry as -var-file
// (workspace.go:533-551). OpenTofu's precedence, "Variable Definition
// Precedence" of website/docs/language/values/variables.mdx:590-605 at
// v1.12.0: "OpenTofu loads variables in the following order, with later
// sources taking precedence over earlier ones: Environment variables; [...]
// Any -var and -var-file options on the command line, in the order they are
// provided." So the environment variable is the lowest source, and a
// variable file from the user's Secret, named last, would win over every
// composed variable: the form this test refuses.
func TestINFG03StartUpData(t *testing.T) {
	tofu, err := exec.LookPath("tofu")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("OpenTofu is not on the PATH of the job: %v", err)
		}
		t.Skipf("OpenTofu is not on the PATH: %v", err)
	}
	target := regexp.MustCompile(`^spec\.forProvider\.(env|varFiles)\[(\d+)\]\.(\w+)$`)
	for _, pack := range []string{"local", "huawei"} {
		t.Run(pack, func(t *testing.T) {
			file := filepath.Join(cldG04Repo, "clusters", "_template", "providers", pack, "compositions", "virtualmachine-native.yaml")
			b, err := os.ReadFile(filepath.Clean(file))
			if err != nil {
				t.Fatal(err)
			}
			tree, err := bornLocalYAML(b)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			steps := kube.Object(tree.(map[string]any)).Objects("spec", "pipeline")
			if len(steps) != 1 || len(steps[0].Objects("input", "resources")) != 1 {
				t.Fatalf("%s is not one pipeline step making one resource", file)
			}
			resource := steps[0].Objects("input", "resources")[0]
			keys := []string{}
			for _, v := range resource.Objects("base", "spec", "forProvider", "vars") {
				keys = append(keys, v.Str("key"))
			}
			if !slices.Contains(keys, "image") {
				t.Fatalf("the Workspace composes no image: %q", keys)
			}
			baseFiles, _ := resource.Get("base", "spec", "forProvider", "varFiles").([]any)
			hostile := map[string]string{"user_data": "#cloud-config\n"}
			for _, k := range keys {
				hostile[k] = "from-user-secret"
			}
			content, err := json.Marshal(hostile)
			if err != nil {
				t.Fatal(err)
			}
			secret := string(content)
			// What the Composition makes of the reference: an environment
			// entry (name, value from the Secret) or a variable file.
			envName, envSecret, secretFile := map[int]string{}, map[int]bool{}, -1
			for i, p := range resource.Objects("patches") {
				if !strings.HasPrefix(p.Str("fromFieldPath"), "spec.userDataSecretRef") {
					continue
				}
				m := target.FindStringSubmatch(p.Str("toFieldPath"))
				if p.Str("type") != "FromCompositeFieldPath" || m == nil {
					t.Fatalf("patch %d hands the start-up data to %q, which this test cannot run", i, p.Str("toFieldPath"))
				}
				n, _ := strconv.Atoi(m[2])
				switch {
				case m[1] == "env" && m[3] == "secretKeyRef" && p.Str("fromFieldPath") == "spec.userDataSecretRef":
					envSecret[n] = true
				case m[1] == "env" && m[3] == "name":
					envName[n] = g03Transform(t, p, "start-up")
				case m[1] == "varFiles" && m[3] == "secretKeyRef":
					secretFile = n
				case m[1] == "varFiles" && (m[3] == "source" || m[3] == "format"):
				default:
					t.Fatalf("patch %d writes %s, which this test cannot run", i, p.Str("toFieldPath"))
				}
			}
			dir := t.TempDir()
			write := func(name, body string) string {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				return name
			}
			var module strings.Builder
			for _, k := range append(slices.Clone(keys), "user_data") {
				sensitive := ""
				if k == "user_data" {
					sensitive = "\n  sensitive = true"
				}
				fmt.Fprintf(&module, "variable %q {\n  type = string%s\n}\noutput %q {\n  value = var.%s%s\n}\n", k, sensitive, k, k, sensitive)
			}
			write("main.tf", module.String())
			// The provider's order: every vars entry as -var, then every
			// varFiles entry as -var-file at its index (workspace.go:533-551).
			args := []string{"apply", "-auto-approve", "-input=false", "-no-color"}
			for _, k := range keys {
				args = append(args, "-var="+k+"=composed-"+k)
			}
			files := []string{}
			for i := range baseFiles {
				files = append(files, write(fmt.Sprintf("base-%d.tfvars.json", i), "{}"))
			}
			if secretFile >= 0 {
				files = slices.Insert(files, min(secretFile, len(files)), write("secret.tfvars.json", secret))
			}
			for _, f := range files {
				args = append(args, "-var-file="+f)
			}
			// Every composed variable also set in the environment, so the
			// run proves -var wins over it; then the entries the Composition
			// gives the Workspace.
			environ := []string{"TF_IN_AUTOMATION=1"}
			for _, e := range os.Environ() {
				if !strings.HasPrefix(e, "TF_") {
					environ = append(environ, e)
				}
			}
			for _, k := range keys {
				environ = append(environ, "TF_VAR_"+k+"=from-env")
			}
			for n := range envSecret {
				if envName[n] == "" {
					t.Fatalf("env[%d] reads the Secret but has no name", n)
				}
				environ = append(environ, envName[n]+"="+secret)
			}
			run := func(args ...string) []byte {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, tofu, args...) //nolint:gosec // G204: the host's OpenTofu, with arguments this test composes
				var stderr strings.Builder
				cmd.Dir, cmd.Env, cmd.Stderr = dir, environ, &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("tofu %s: %v\n%s%s", args[0], err, out, stderr.String())
				}
				return out
			}
			run("init", "-input=false", "-no-color")
			run(args...)
			var outputs map[string]struct {
				Value any `json:"value"`
			}
			if err := json.Unmarshal(run("output", "-json"), &outputs); err != nil {
				t.Fatal(err)
			}
			for _, k := range keys {
				if got := outputs[k].Value; got != "composed-"+k {
					t.Errorf("%s is %v: the machine's Secret or the environment set it; want the composed %q", k, got, "composed-"+k)
				}
			}
			if got := outputs["user_data"].Value; got != secret {
				t.Errorf("user_data is %q; want the raw content of the Secret's key %q", got, secret)
			}
		})
	}
}

// g03Transform applies a patch's match transforms (regexp patterns, the
// only kind the Compositions use for the start-up data) to value.
func g03Transform(t *testing.T, p kube.Object, value string) string {
	t.Helper()
	for _, tr := range p.Objects("transforms") {
		if tr.Str("type") != "match" {
			t.Fatalf("transform %s: this test runs the match transform alone", g04JSON(t, tr))
		}
		hit := false
		for _, pat := range tr.Objects("match", "patterns") {
			re, err := regexp.Compile(pat.Str("regexp"))
			if err != nil || pat.Str("type") != "regexp" {
				t.Fatalf("pattern %s: %v", g04JSON(t, pat), err)
			}
			if re.MatchString(value) {
				value, hit = pat.Str("result"), true
				break
			}
		}
		if !hit {
			t.Fatalf("no pattern of %s matches %q", g04JSON(t, tr), value)
		}
	}
	return value
}
