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
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g03World is the region of gate check CLD-G04's fake with a machine in place
// of a pool: the definition, the Composition, the ConfigMaps (with the image
// catalogue machine-images) and the lag of reads are g04World's; the console
// of the Sovereign, the VirtualMachine, its Workspace, the dial Pods and the
// container engine are this world's. An install, edit or delete the console
// accepts is applied after g04World's lag of reads, as Flux, Helm and
// Crossplane would.
type g03World struct {
	*g04World

	vmNotReady     bool   // the VirtualMachine is Ready=False
	vmStays        bool   // the VirtualMachine stays after the Application is deleted
	stuck          bool   // an edit is never applied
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
	vmDeleteFails  bool   // the walk's own delete of the VirtualMachine fails
	keepStays      bool   // the keep annotation stays after the edit to deletionProtection false
	containerStays bool   // the engine keeps the machine's containers after the delete
	volumeStays    bool   // the engine keeps the data disk's volume after the delete
	engineDown     bool   // the container engine does not answer

	installStatus                        int    // the console's answer to the install; 0 for the right one
	editStatus, moveStatus, deleteStatus int    // the console's answer to an edit, a move, a delete; 0 for the right one
	moveCode                             string // the code of the console's refusal of a move, "" for placement-immutable
	moveField                            string // the field of the console's refusal of a move, "" for placement
	orgDeleteStatus                      int    // the console's answer to the Organization's delete; 0 for 204
	noHeader                             bool   // the console's answer to an edit names no change

	mu                     sync.Mutex // the console answers on a goroutine of its own
	org                    string     // the Organization the console made
	orgMade, orgGone       bool
	orgWithMachine         bool     // the Organization's delete was asked while its VirtualMachine or Workspace existed
	installed              bool     // the Application is installed
	wantPower, specPower   string   // the powerState of the last edit accepted; of the VirtualMachine's spec
	wantKeep, keep         bool     // deletionProtection of the last edit accepted; the keep annotation
	pendingDelete, deleted bool     // the Application is deleted; the walk deleted the VirtualMachine itself
	edits                  int      // the edits that passed the configSchema
	wrongEdits             []string // the edits whose whole body is not the one the walk must send
	wrongMoves             []string // the moves whose whole body is not the one the walk must send
	stale                  int      // the reads that saw a change the console accepted not applied yet

	vm              bool   // the VirtualMachine exists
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
	t.Cleanup(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, wrong := range append(w.wrongEdits, w.wrongMoves...) {
			t.Error(wrong)
		}
	})
	return w
}

func (w *g03World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.ID != "region-a" {
		w.t.Errorf("asked region %s; the check runs in the first region", r.ID)
	}
	joined := strings.Join(args, " ")
	switch {
	case len(args) == 8 && args[0] == "get" && (args[1] == infG03Machines || args[1] == cldG04Workspaces) && strings.Join(args[3:], " ") == "-n "+w.org+" --ignore-not-found -o json":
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
	case len(args) == 7 && args[0] == "delete" && args[1] == infG03Machines && args[2] == w.named && strings.Join(args[3:], " ") == "-n "+w.org+" --ignore-not-found --wait=false":
		w.deleted = true
		if w.vmDeleteFails {
			return nil, errors.New("kubectl: Error from server (Forbidden): virtualmachines.compose.openova.io is forbidden")
		}
		w.keep = false
		w.gone()
		return []byte("virtualmachine deleted\n"), nil
	}
	return w.g04World.kubectl(r, ctx, stdin, args...)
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

// g03ID is the identifier of the n-th container or server, 64 hexadecimal
// digits as the engine's.
func g03ID(n int) string { return fmt.Sprintf("%064x", n) }

// readG03 is g04World.read with the machine's apply: after the install, the
// first failing reads get no answer.
func (w *g03World) readG03(r kube.Region, joined string) error {
	if w.installed && w.failing > 0 {
		w.failing--
		return fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, joined, g04TLS)
	}
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.applyG03()
	} else if w.pending {
		w.stale++
	}
	return nil
}

// accept records a change the console answered with status: one it committed
// to Git without applying it (202, products/catalyst/bootstrap/api/internal/
// intent/applications.go line 560, Answer) is applied a lag later than one it
// applied itself.
func (w *g03World) accept(status int) {
	w.pending, w.reads = true, 0
	if status == http.StatusAccepted {
		w.reads = -w.lag
	}
}

// applyG03 applies the last change the console accepted, as Flux, Helm and
// Crossplane would: the local pack replaces the container on each change of
// power, a server keeps its identity.
func (w *g03World) applyG03() {
	if w.pendingDelete {
		if !w.keep {
			w.gone()
		}
		return
	}
	if w.vm && w.stuck && w.edits > 0 {
		return
	}
	running := w.wantPower == infG03Running
	switch {
	case !w.vm:
		w.machine = infG03Instance(g03Prefix, w.org, w.named)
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
	w.vm, w.workspace, w.volume = true, true, true
	w.specPower, w.keep, w.running = w.wantPower, w.wantKeep || (w.keepStays && w.keep), running
}

// gone removes the VirtualMachine and its Workspace, unless they stay.
func (w *g03World) gone() {
	w.vm, w.workspace = w.vm && w.vmStays, w.workspace && w.wsStays
	if w.vm || w.workspace {
		return
	}
	w.running, w.volume = false, w.volumeStays
	if !w.containerStays {
		w.containers = nil
	}
}

// vmJSON is the VirtualMachine: Crossplane copies the Workspace's outputs to
// its status. Only the machine of the Application exists.
func (w *g03World) vmJSON(name string) []byte {
	if !w.vm || name != w.named {
		return nil // --ignore-not-found prints nothing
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
	meta := map[string]any{"name": name, "namespace": w.org}
	if w.keep {
		meta["annotations"] = map[string]any{infG03Keep: "keep"}
	}
	return g04JSON(w.t, map[string]any{"metadata": meta, "spec": map[string]any{"powerState": w.specPower},
		"status": map[string]any{"conditions": []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), ready},
			"powerState": cmp.Or(w.power, power), "cloudId": cloudID, "providerId": cmp.Or(w.providerPrefix, w.provider) + ":" + cloudID, "privateAddress": address}})
}

// console answers the console API as catalyst-api does for the walk: the
// Organization, its Environment, the install, the edits, the move and the
// removal of the Application. A question it does not know fails the test.
func (w *g03World) console(rw http.ResponseWriter, req *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		w.t.Errorf("the console could not read %s %s: %v", req.Method, req.URL.Path, err)
	}
	body := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			w.t.Errorf("the body of %s %s is not JSON: %v", req.Method, req.URL.Path, err)
		}
	}
	reply := func(status int, change string, v any) {
		rw.Header().Set("Content-Type", "application/json")
		if change != "" {
			rw.Header().Set(infG03ChangeHeader, change)
		}
		rw.WriteHeader(status)
		if status != http.StatusNoContent {
			_ = json.NewEncoder(rw).Encode(v)
		}
	}
	const apps = "/api/v1/sovereigns/dep-1/applications"
	path, method := req.URL.Path, req.Method
	switch {
	case method == http.MethodGet && path == "/api/v1/organizations":
		items := []any{}
		if w.orgMade && !w.orgGone {
			items = append(items, map[string]any{"org_tenant_id": "id-1", "subdomain": w.org, "state": "done"})
		}
		reply(http.StatusOK, "", map[string]any{"items": items})
	case method == http.MethodPost && path == "/api/v1/organizations":
		w.org, _ = body["subdomain"].(string)
		w.orgMade = true
		reply(http.StatusAccepted, "", map[string]any{"org_tenant_id": "id-1", "state": "done"})
	case method == http.MethodDelete && path == "/api/v1/organizations/id-1":
		w.orgWithMachine = w.orgWithMachine || w.vm || w.workspace
		if w.orgDeleteStatus != 0 {
			reply(w.orgDeleteStatus, "", map[string]any{"error": "boom"})
			return
		}
		w.orgGone = true
		reply(http.StatusNoContent, "", nil)
	case method == http.MethodGet && strings.HasPrefix(path, "/api/v1/organizations/"):
		if w.orgGone || !w.orgMade {
			reply(http.StatusNotFound, "", map[string]any{"error": "org-tenant-not-found"})
			return
		}
		reply(http.StatusOK, "", map[string]any{})
	case method == http.MethodGet && w.org != "" && path == "/api/v1/refs/organizations/"+w.org+"/environments":
		reply(http.StatusOK, "", map[string]any{"environments": []any{map[string]any{"name": w.org + "-prod"}}})
	case method == http.MethodPost && path == "/catalyst/v1/apps/instances":
		want := map[string]any{"blueprint": infG03Blueprint, "org": w.org, "environment": w.org + "-prod", "name": body["name"],
			"topology": "singleton", "placement": map[string]any{"regions": []string{"region-a"}},
			"values": map[string]any{"dataDisks": []any{map[string]any{"name": infG03Disk, "sizeGiB": infG03DiskGiB}},
				"deletionProtection": false, "flavor": "m7n.xlarge.8", "image": "g03", "powerState": infG03Running}}
		if got, want := string(g04JSON(w.t, body)), string(g04JSON(w.t, want)); got != want {
			w.t.Errorf("the install asks\n%s\nwant\n%s", got, want)
		}
		if w.installStatus != 0 {
			reply(w.installStatus, "", map[string]any{"error": "boom"})
			return
		}
		w.named, _ = body["name"].(string)
		w.wantPower, w.wantKeep, w.installed, w.pending, w.reads = infG03Running, false, true, true, 0
		reply(http.StatusCreated, "", map[string]any{})
	case method == http.MethodGet && path == apps:
		reply(http.StatusOK, "", map[string]any{"items": []any{}})
	case strings.HasPrefix(path, apps+"/"):
		name := strings.TrimPrefix(path, apps+"/")
		if w.named == "" || name != w.named || req.URL.Query().Get("namespace") != w.org {
			reply(http.StatusNotFound, "", map[string]any{})
			return
		}
		params, edit := body["parameters"].(map[string]any)
		switch {
		case method == http.MethodGet:
			reply(http.StatusOK, "", map[string]any{"name": name, "namespace": w.org,
				"conditions": []any{g04Condition("Ready", "True", "Available", "")}})
		case method == http.MethodPut && edit:
			// The edit route checks an edit's parameters against the
			// Blueprint's configSchema and writes nothing when they fail it
			// (products/catalyst/bootstrap/api/internal/handler/
			// applications_update.go lines 537-570): an edit of only the two
			// fields it changes lacks the required flavor and image and is
			// refused with 400.
			for _, required := range []string{"flavor", "image"} {
				if params[required] == nil {
					reply(http.StatusBadRequest, "", map[string]any{"error": "invalid-parameters", "applied": false,
						"detail": "parameters do not satisfy Blueprint.spec.configSchema", "errors": []string{"missing property '" + required + "'"}})
					return
				}
			}
			status := cmp.Or(w.editStatus, http.StatusOK)
			w.edits++
			// The edit route replaces the parameters wholesale: each edit
			// sends them all, the first to stop and keep the machine, the
			// second to start it.
			power, protect := infG03Stopped, true
			if w.edits > 1 {
				power, protect = infG03Running, false
			}
			want := map[string]any{"parameters": map[string]any{"dataDisks": []any{map[string]any{"name": infG03Disk, "sizeGiB": infG03DiskGiB}},
				"deletionProtection": protect, "flavor": "m7n.xlarge.8", "image": "g03", "powerState": power}}
			// An edit the route accepts can still be one the walk must not
			// send (an optional value left out resets to its default): it is
			// recorded, and each recorded one fails the test at its end.
			if got, want := string(g04JSON(w.t, body)), string(g04JSON(w.t, want)); w.edits > 2 || got != want {
				w.wrongEdits = append(w.wrongEdits, fmt.Sprintf("edit %d asks\n%s\nwant\n%s", w.edits, got, want))
			}
			change := ""
			if !w.noHeader {
				change = "chg-" + strconv.Itoa(w.edits)
			}
			if status < 300 {
				w.wantPower, _ = params["powerState"].(string)
				w.wantKeep, _ = params["deletionProtection"].(bool)
				w.accept(status)
			}
			reply(status, change, map[string]any{})
		case method == http.MethodPut:
			// A placement without a mode is refused before the region is
			// read (applications_update.go line 1101); a body naming the
			// region the Application already runs in changes nothing and is
			// accepted (regionpin.go lines 149-157, ChangeNone); only a body
			// naming another region is refused with 422 placement-immutable.
			placement, _ := body["placement"].(map[string]any)
			if mode, _ := placement["mode"].(string); mode == "" {
				reply(http.StatusBadRequest, "", map[string]any{"error": "placement.mode is required when placement is set"})
				return
			}
			if regions, _ := placement["regions"].([]any); len(regions) == 1 && regions[0] == "region-a" {
				reply(http.StatusOK, "", map[string]any{})
				return
			}
			// The walk's move is exactly a singleton in the one other region:
			// a body with another mode or another list of regions is refused
			// and recorded, and each recorded one fails the test at its end.
			want := map[string]any{"placement": map[string]any{"mode": "singleton", "regions": []any{"region-b"}}}
			if got, want := string(g04JSON(w.t, body)), string(g04JSON(w.t, want)); got != want {
				w.wrongMoves = append(w.wrongMoves, fmt.Sprintf("the move asks\n%s\nwant\n%s", got, want))
				reply(http.StatusBadRequest, "", map[string]any{"error": "not the walk's move"})
				return
			}
			reply(cmp.Or(w.moveStatus, http.StatusUnprocessableEntity), "", map[string]any{"code": cmp.Or(w.moveCode, infG03Pinned), "field": cmp.Or(w.moveField, "placement")})
		case method == http.MethodDelete:
			status := cmp.Or(w.deleteStatus, http.StatusOK)
			if status < 300 {
				w.pendingDelete = true
				w.accept(status)
			}
			reply(status, "", map[string]any{})
		default:
			w.t.Errorf("the console was asked %s %s", method, path)
			reply(http.StatusNotFound, "", map[string]any{})
		}
	default:
		w.t.Errorf("the console was asked %s %s", method, path)
		reply(http.StatusNotFound, "", map[string]any{})
	}
}

func TestINFG03Registered(t *testing.T) {
	c, ok := registry[infG03ID].(infG03Check)
	if !ok || infG03ID != "INF-G03" {
		t.Fatalf("the registry must hold the check INF-G03")
	}
	if c.kubectl == nil || c.engine == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second {
		t.Errorf("the registered check waits %s every %s (kubectl set: %t, engine set: %t); want 30m0s every 15s", c.wait, c.interval, c.kubectl != nil, c.engine != nil)
	}
}

// TestINFG03Walk runs the walk against the console and the region of the fake:
// each fault of the console, of Crossplane, of the machine, of the dial Pod and
// of the container engine fails the step that meets it and no other step but
// step 6, which fails by design whenever the deletionProtection true of step 3
// may still be in force, and the walk removes what it made: the Organization
// only once the machine is gone, never before.
func TestINFG03Walk(t *testing.T) {
	saved := fixtureWaits
	t.Cleanup(func() { fixtureWaits = saved })
	fixtureWaits.org, fixtureWaits.app, fixtureWaits.gone, fixtureWaits.every = 300*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond, time.Millisecond
	const (
		timedOut = `timed out after 100ms; last observed: the VirtualMachine of spec powerState "`
		kept     = `deletionProtection true may still be in force (step 5 did not pass), so the walk deletes the VirtualMachine gate-g03-`
		keeps    = `the walk keeps the Organization gate-g03-`
		notOff   = `the edit to powerState Running with deletionProtection false is not applied yet`
	)
	module := func(pack string) string {
		return "git::" + g04Gitea + "//infra/providers/" + pack + "/day2/virtualmachine?ref=v0.1.7"
	}
	rows := []struct {
		name, pack  string
		world       func(w *g03World)
		oneRegion   bool
		want        string   // the status of steps 1 to 8
		errs        []string // a part of the error of each failed step, in order
		failedReads int      // the reads of step 2 that failed
		stale       int      // the reads that saw an accepted change not applied yet; 0 for any
	}{
		// The install, two edits and the delete, each applied after a lag of
		// 2 reads: 8 reads see a change not applied yet; a change the
		// console commits without applying (202) takes a lag more each.
		{name: "a local machine is made, stopped, kept, started and removed", pack: "local", want: "PPPPPPPP", stale: 8},
		{name: "a Huawei machine is made, stopped, kept, started and removed", pack: "huawei", want: "PPPPPPSP"},
		{name: "reads that fail do not end the wait", pack: "huawei", want: "PPPPPPSP", failedReads: 2, world: func(w *g03World) { w.failing = 2 }},
		{name: "one region: no move is asked", pack: "local", want: "PPPSPPPP", oneRegion: true},
		{name: "the console accepts the edits and the delete to apply later", pack: "local", want: "PPPPPPPP", stale: 14,
			world: func(w *g03World) { w.editStatus, w.deleteStatus = http.StatusAccepted, http.StatusAccepted }},

		{name: "the Workspace is not Synced", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.notSynced = true },
			errs: []string{timedOut, `the Workspace is Synced=False (ReconcileError: cannot run plan: boom)`}},
		{name: "the Workspace is not Ready", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.wsNotReady = true },
			errs: []string{timedOut, `the Workspace is Synced=True (ReconcileSuccess: ), Ready=False (Creating: )`}},
		{name: "the VirtualMachine is not Ready", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.vmNotReady = true },
			errs: []string{timedOut, `Ready=False (Creating: ), status powerState "Running"`}},
		{name: "the Workspace is another machine's", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.composite = "g03-other" },
			errs: []string{timedOut, `composed by "g03-other"`}},
		{name: "the machine does not run", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.power = infG03Stopped },
			errs: []string{timedOut, `status powerState "Stopped"`}},
		{name: "the providerId names another pack", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.providerPrefix = "docker" },
			errs: []string{timedOut, `providerId "docker:` + g03ID(1)}},
		{name: "no cloudId", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.noCloudID = true },
			errs: []string{timedOut, `cloudId "", providerId "huawei:"`}},
		{name: "no cloudId on the local pack", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.noCloudID = true },
			errs: []string{timedOut, `cloudId "", providerId "local:"`}},
		{name: "the console refuses the install", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.installStatus = http.StatusInternalServerError },
			errs: []string{`POST /catalyst/v1/apps/instances g03-`, `HTTP 500 (want 201 or 202)`}},
		{name: "no private address", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.noAddress = true },
			errs: []string{timedOut, `privateAddress ""`}},
		{name: "TCP 22 refuses", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.refused = true },
			errs: []string{timedOut, `TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused`}},
		{name: "the dial Pod reaches no cluster DNS", pack: "local", want: "PFSSSPPP", world: func(w *g03World) { w.noControl = true },
			errs: []string{timedOut, `(the control dial to the cluster DNS: timed-out)`}},
		{name: "the dial Pod is never Ready", pack: "huawei", want: "PFSSSPSP", world: func(w *g03World) { w.podNotReady = true },
			errs: []string{`the dial Pod catalyst-infra/pol-dial-g03-`, `is not Ready`}},

		{name: "the edit is never applied", pack: "local", want: "PPFSSFSP", world: func(w *g03World) { w.stuck = true },
			errs: []string{timedOut, `the edit to powerState Stopped with deletionProtection true is not applied yet`, kept}},
		{name: "the machine does not stop", pack: "huawei", want: "PPFSSFSP", world: func(w *g03World) { w.power = infG03Running },
			errs: []string{timedOut, `status powerState "Running"`, kept}},
		{name: "the console refuses the edit", pack: "local", want: "PPFSSFSP", world: func(w *g03World) { w.editStatus = http.StatusInternalServerError },
			errs: []string{`HTTP 500 (want 200 or 202)`, kept}},
		{name: "the edit names no change", pack: "huawei", want: "PPFSSFSP", world: func(w *g03World) { w.noHeader = true },
			errs: []string{`without the header Catalyst-Change-Id`, kept}},

		{name: "the console moves the Application", pack: "local", want: "PPPFSFSP", world: func(w *g03World) { w.moveStatus = http.StatusOK },
			errs: []string{`HTTP 200 code "placement-immutable" field "placement" (want 422 placement-immutable on placement)`, kept}},
		{name: "the console refuses the move for another reason", pack: "huawei", want: "PPPFSFSP", world: func(w *g03World) { w.moveCode = "other" },
			errs: []string{`code "other"`, kept}},
		{name: "the console refuses the move on another field", pack: "local", want: "PPPFSFSP", world: func(w *g03World) { w.moveField = "regions" },
			errs: []string{`code "placement-immutable" field "regions"`, kept}},

		{name: "a local machine answers no more after a stop", pack: "local", want: "PPPPFFSP", world: func(w *g03World) { w.sshOnce = true },
			errs: []string{`TCP 22 of 10.0.9.3 from a Pod of catalyst-infra: refused`, kept}},
		{name: "a server answers no more after a stop", pack: "huawei", want: "PPPPFFSP", world: func(w *g03World) { w.sshOnce = true },
			errs: []string{`TCP 22 of 10.0.9.1 from a Pod of catalyst-infra: refused`, kept}},

		{name: "the dial Pod cannot be deleted", pack: "huawei", want: "PPPPPFSP", world: func(w *g03World) { w.deleteFails = true },
			errs: []string{`delete the dial Pod catalyst-infra/pol-dial-g03-`}},
		{name: "the Workspace stays", pack: "local", want: "PPPPPFSP", world: func(w *g03World) { w.wsStays = true },
			errs: []string{`last observed: the VirtualMachine does not exist; the Workspace is Synced=True`, keeps}},
		{name: "the VirtualMachine stays", pack: "huawei", want: "PPPPPFSP", world: func(w *g03World) { w.vmStays = true },
			errs: []string{`; the Workspace does not exist`, keeps}},
		{name: "the console refuses the delete", pack: "local", want: "PPPPPFSP", world: func(w *g03World) { w.deleteStatus = http.StatusInternalServerError },
			errs: []string{`HTTP 500 (want 200, 202 or 404)`, keeps}},
		{name: "deletionProtection true on removal: the walk deletes the machine, waits until it is gone, then removes the Organization", pack: "huawei", want: "PPPPFFSP",
			world: func(w *g03World) { w.keepStays = true }, errs: []string{notOff, kept}},
		{name: "the walk cannot delete the kept machine", pack: "local", want: "PPPPFFSP", world: func(w *g03World) { w.keepStays, w.vmDeleteFails = true, true },
			errs: []string{notOff, kept, `virtualmachines.compose.openova.io is forbidden`, keeps}},
		{name: "the kept machine never goes", pack: "huawei", want: "PPPPFFSP", world: func(w *g03World) { w.keepStays, w.vmStays = true, true },
			errs: []string{notOff, kept, `; the Workspace does not exist`, keeps}},
		{name: "the console refuses the Organization's delete", pack: "huawei", want: "PPPPPFSP", world: func(w *g03World) { w.orgDeleteStatus = http.StatusInternalServerError },
			errs: []string{`DELETE /api/v1/organizations/id-1 (gate-g03-`, `HTTP 500`}},

		{name: "the engine keeps the containers", pack: "local", want: "PPPPPPFP", world: func(w *g03World) { w.containerStays = true },
			errs: []string{`after the VirtualMachine is gone the container engine still answers for the machine catalyst-t42-0123abcd-vm-gate-g03-`, `/json answers 200`}},
		{name: "the engine keeps the volume", pack: "local", want: "PPPPPPFP", world: func(w *g03World) { w.volumeStays = true },
			errs: []string{`after the VirtualMachine is gone the container engine still answers for the machine catalyst-t42-0123abcd-vm-gate-g03-`, `-data answers 200`}},
		{name: "the engine does not answer", pack: "local", want: "PPPPPPFP", world: func(w *g03World) { w.engineDown = true },
			errs: []string{`the container engine at unix:///var/run/docker.sock does not answer GET /containers/catalyst-t42-0123abcd-vm-gate-g03-`}},

		{name: "the machine joins the cluster", pack: "local", want: "PPPPPPPF", world: func(w *g03World) { w.joins = true },
			errs: []string{`gone [], added ["catalyst-t42-0123abcd-vm-gate-g03-`}},
		{name: "a node goes", pack: "huawei", want: "PPPPPPSF", world: func(w *g03World) { w.nodeGoes = true },
			errs: []string{`gone ["sov-cp-0"], added []`}},

		{name: "no PROVIDER", pack: "", want: "FSSSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is ""`}},
		{name: "no SOVEREIGN_FQDN", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { w.vars["SOVEREIGN_FQDN"] = "t42" },
			errs: []string{`SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is "t42", not a domain name`}},
		{name: "no facts", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { w.noConfigMap = "infrastructure-facts" }, errs: []string{`infrastructure-facts`}},
		{name: "facts without region_code", pack: "local", want: "FSSSSSSS", world: func(w *g03World) { delete(w.facts, "region_code") },
			errs: []string{`the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code`}},
		{name: "facts without image_ref", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { delete(w.facts, "image_ref") },
			errs: []string{`the facts of ConfigMap catalyst-infra/infrastructure-facts have no image_ref`}},
		{name: "a name_prefix that is no prefix", pack: "local", want: "FSSSSSSS", world: func(w *g03World) { w.facts["name_prefix"] = "Bad_" },
			errs: []string{`give name_prefix "Bad_", not a prefix of resource names`}},
		{name: "no image catalogue", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { w.noConfigMap = "machine-images" }, errs: []string{`machine-images`}},
		{name: "an image_ref the catalogue lacks", pack: "local", want: "FSSSSSSS", world: func(w *g03World) { w.facts["image_ref"] = "harbor.openova.io/openova/other:1" },
			errs: []string{`has no image whose native reference is the image_ref "harbor.openova.io/openova/other:1" of the facts, keys ["base" "g03"]`}},
		{name: "a worker flavor a VirtualMachine does not take", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) {
			w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": "M7N_bad"}}
		}, errs: []string{`"M7N_bad"`}},
		{name: "a worker flavor of 64 characters", pack: "local", want: "FSSSSSSS", world: func(w *g03World) {
			w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": strings.Repeat("m", 64)}}
		}, errs: []string{`is not a flavor a VirtualMachine takes (`, `at most 63 characters)`}},
		{name: "the definition names no default Composition", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { w.defaultComp = "" },
			errs: []string{`virtualmachines.compose.openova.io`}},
		{name: "the default Composition is not installed", pack: "local", want: "FSSSSSSS", world: func(w *g03World) { w.defaultComp = "virtualmachine-other" },
			errs: []string{`not found`}},
		{name: "the Composition of another pack", pack: "huawei", want: "FSSSSSSS", world: func(w *g03World) { w.compPack = "local" },
			errs: []string{`/infra/providers/local/day2/virtualmachine?ref=v0.1.7`}},
		{name: "the Composition as committed", pack: "local", want: "FSSSSSSS", world: func(w *g03World) { w.raw = true },
			errs: []string{`${GITOPS_REPO_URL}`}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := newG03World(t, row.pack)
			if row.pack == "" {
				delete(w.vars, "PROVIDER")
			}
			if row.world != nil {
				row.world(w)
			}
			srv := httptest.NewServer(http.HandlerFunc(w.console))
			defer srv.Close()
			engine := func(ctx context.Context, p string) (int, error) {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.engine(ctx, p)
			}
			c := infG03Check{kubectl: w.kubectl, engine: engine, wait: 100 * time.Millisecond, interval: time.Millisecond}
			regions := fakeRegions(t)
			if row.oneRegion {
				regions = regions[:1]
			}
			cc := &CheckContext{API: api.New(srv.URL, "s"), Deploy: &DeploymentInfo{ID: "dep-1"}, Regions: regions}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			w.mu.Lock()
			defer w.mu.Unlock()
			got, skips := g04Statuses(r)
			failed := failedSteps(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failed, skips)
			}
			if len(row.errs) > 0 {
				joined, at := strings.Join(failed, "\n"), 0
				for _, part := range row.errs {
					i := strings.Index(joined[at:], part)
					if i < 0 {
						t.Errorf("failed steps %q; want %q after offset %d", failed, part, at)
						break
					}
					at += i + len(part)
				}
			} else if len(failed) > 0 {
				t.Errorf("failed steps %q; the row names none", failed)
			}
			// A skipped step names why: one region, a pack of a cloud, or the
			// last step before it that ran.
			wantSkips, ran := []string{}, 0
			for i, letter := range row.want {
				switch {
				case letter != 'S':
					ran = i + 1
				case i == 3 && row.oneRegion:
					wantSkips = append(wantSkips, "INF-G03.4: the run has one region: an edit that moves the Application to another region needs a second")
				case i == 6 && row.want[5] == 'P':
					wantSkips = append(wantSkips, "INF-G03.7: the suite reads the machines of the local pack's container engine only; it lists no servers of the cloud of the pack "+row.pack)
				default:
					wantSkips = append(wantSkips, fmt.Sprintf("INF-G03.%d: step %d must pass first", i+1, ran))
				}
			}
			if strings.Join(skips, "|") != strings.Join(wantSkips, "|") {
				t.Errorf("skipped %q; want %q", skips, wantSkips)
			}
			if len(w.pods) != 0 && !w.deleteFails {
				t.Errorf("dial Pods left: %q", w.pods)
			}
			if row.pack != "local" && len(w.asked) != 0 {
				t.Errorf("the engine was asked %q on the pack %q", w.asked, row.pack)
			}
			if row.want[0] == 'F' {
				if len(w.created)+len(w.dials) != 0 || w.orgMade {
					t.Errorf("step 1 failed, yet Pods %q, dials %q, an Organization made: %t", w.created, w.dials, w.orgMade)
				}
				return
			}
			ev := r.run.Steps[0].Evidence
			if got, want := fmt.Sprint(ev["composition"], " ", ev["module"], " ", ev["image"], " ", ev["image_ref"], " ", ev["flavor"], " ", ev["nodes"]),
				"virtualmachine-native "+module(row.pack)+" g03 "+g03Image+" m7n.xlarge.8 3"; got != want {
				t.Errorf("step 1 read %q; want %q", got, want)
			}
			if got := r.run.Steps[1].Evidence["failed_reads"]; row.want[1] == 'P' && got != row.failedReads {
				t.Errorf("step 2 counted %v failed reads; want %d", got, row.failedReads)
			}
			// Each edit that passes names the console's answer and its change;
			// a move asks the second region; the delete names the answer.
			for _, s := range []struct {
				step   int
				change string
			}{{2, "chg-1"}, {4, "chg-2"}} {
				ev := r.run.Steps[s.step].Evidence
				if row.want[s.step] == 'P' && (ev["edit_status"] != cmp.Or(w.editStatus, http.StatusOK) || ev["change_id"] != s.change) {
					t.Errorf("step %d answered %v naming the change %v; want %d naming %s", s.step+1, ev["edit_status"], ev["change_id"], cmp.Or(w.editStatus, http.StatusOK), s.change)
				}
			}
			if to := r.run.Steps[3].Evidence["to"]; row.want[3] != 'S' && to != "region-b" {
				t.Errorf("step 4 moved to %v; want region-b", to)
			}
			if ev := r.run.Steps[3].Evidence; row.want[3] == 'P' && (ev["edit_status"] != http.StatusUnprocessableEntity || ev["code"] != infG03Pinned || ev["field"] != "placement") {
				t.Errorf("step 4 passed on HTTP %v code %v field %v; want 422 %s on placement", ev["edit_status"], ev["code"], ev["field"], infG03Pinned)
			}
			// A change the console committed without applying it (202) is
			// waited for: the walk reads it not applied yet a lag longer.
			if row.stale != 0 && w.stale != row.stale {
				t.Errorf("the walk read a change accepted and not applied yet %d times; want %d", w.stale, row.stale)
			}
			if got := r.run.Steps[5].Evidence["delete_status"]; w.installStatus == 0 && got != cmp.Or(w.deleteStatus, http.StatusOK) {
				t.Errorf("step 6 deleted with HTTP %v; want %d", got, cmp.Or(w.deleteStatus, http.StatusOK))
			}
			// The Organization's namespace holds the machine's inputs: the walk
			// removes it only once the machine is gone, and never before.
			machineGone := !w.vm && !w.workspace
			if want := w.orgDeleteStatus == 0 && machineGone; w.orgGone != want || w.orgWithMachine {
				t.Errorf("the Organization %s is removed: %t (asked while the machine existed: %t); want %t: the machine is gone: %t, the console answers its delete %d",
					w.org, w.orgGone, w.orgWithMachine, want, machineGone, cmp.Or(w.orgDeleteStatus, http.StatusNoContent))
			}
			if got := r.run.Steps[5].Evidence["machine_gone"]; got != machineGone {
				t.Errorf("step 6 recorded machine_gone %v; want %t", got, machineGone)
			}
			// The walk deletes the VirtualMachine itself only when the
			// deletionProtection of step 3 may be in force.
			if want := row.want[2] != 'S' && row.want[4] != 'P'; w.deleted != want {
				t.Errorf("the walk deleted the VirtualMachine itself: %t; want %t", w.deleted, want)
			}
			if row.want[1] == 'P' && row.want[4] == 'P' {
				want := map[string]string{"local": "10.0.9.1 10.0.9.3", "huawei": "10.0.9.1 10.0.9.1"}[row.pack]
				if got := strings.Join(w.dials, " "); got != want {
					t.Errorf("dialed %q; want %q", got, want)
				}
			}
			switch {
			case w.engineDown:
				if want := []string{"/containers/" + w.machine + "/json"}; !slices.Equal(w.asked, want) {
					t.Errorf("the engine was asked %q; want %q", w.asked, want)
				}
			case row.want[6] != 'S':
				want := []string{"/containers/" + w.machine + "/json"}
				for n := 1; n <= w.made && !w.noCloudID; n++ {
					want = append(want, "/containers/"+g03ID(n)+"/json")
				}
				want = append(want, "/volumes/"+w.machine+"-data")
				if !slices.Equal(w.asked, want) {
					t.Errorf("the engine was asked %q; want %q", w.asked, want)
				}
			}
			g03Evidence(t, w, r, row.pack, row.want)
		})
	}
}

// g03Evidence checks the names of the walk, the machine step 2 saw and the
// dial Pods step 6 removed.
func g03Evidence(t *testing.T, w *g03World, r *runner, pack, want string) {
	t.Helper()
	ev := r.run.Steps[0].Evidence
	name, _ := ev["workspace"].(string)
	if !regexp.MustCompile(`^g03-[0-9]{6}-[0-9a-f]{4}$`).MatchString(name) {
		t.Fatalf("the walk's name is %q", name)
	}
	// A refused install leaves no Application of the walk's name.
	wantNamed := name
	if w.installStatus != 0 {
		wantNamed = ""
	}
	if ev["organization"] != "gate-"+name || w.org != "gate-"+name || w.named != wantNamed {
		t.Errorf("the Organization %v (made %q) and Application %q; want gate-%s and %q", ev["organization"], w.org, w.named, name, wantNamed)
	}
	machine := infG03Instance(g03Prefix, "gate-"+name, name)
	if ev["machine"] != machine || (w.machine != "" && w.machine != machine) {
		t.Errorf("the machine %v (made %q); want %s", ev["machine"], w.machine, machine)
	}
	if want[1] == 'P' {
		s := r.run.Steps[1].Evidence
		if got, want := fmt.Sprint(s["power_state"], " ", s["cloud_id"], " ", s["provider_id"], " ", s["private_address"]), "Running "+g03ID(1)+" "+pack+":"+g03ID(1)+" 10.0.9.1"; got != want {
			t.Errorf("step 2 saw %q; want %q", got, want)
		}
	}
	wantPods := []string{}
	if len(w.dials) > 0 || w.podNotReady {
		wantPods = append(wantPods, "catalyst-infra/pol-dial-"+name+"-1")
	}
	pods, _ := r.run.Steps[5].Evidence["dial_pods"].([]string)
	if !slices.Equal(pods, wantPods) || !slices.Equal(w.created, wantPods) {
		t.Errorf("step 6 removed the dial Pods %q (made %q); want %q", pods, w.created, wantPods)
	}
}

// TestINFG03State holds the state the walk waits for to every combination of
// the VirtualMachine's spec, annotation, conditions and status and of its
// Workspace's conditions and composite.
func TestINFG03State(t *testing.T) {
	const name, pack = "g03-150405-ab12", "huawei"
	// The conditions of a resource: both True, Ready False, Synced False, or
	// none at all.
	conditions := func(kind string) []any {
		switch kind {
		case "ok":
			return []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), g04Condition("Ready", "True", "Available", "")}
		case "not ready":
			return []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), g04Condition("Ready", "False", "Creating", "")}
		case "not synced":
			return []any{g04Condition("Synced", "False", "ReconcileError", "boom"), g04Condition("Ready", "True", "Available", "")}
		}
		return nil
	}
	machine := func(spec string, keep bool, kind, power, cloud, provider, address string) kube.Object {
		meta := map[string]any{"name": name}
		if keep {
			meta["annotations"] = map[string]any{infG03Keep: "keep"}
		}
		return kube.Object{"metadata": meta, "spec": map[string]any{"powerState": spec},
			"status": map[string]any{"conditions": conditions(kind), "powerState": power, "cloudId": cloud, "providerId": provider, "privateAddress": address}}
	}
	workspace := func(kind, composite string) kube.Object {
		return kube.Object{"metadata": map[string]any{"labels": map[string]any{cldG04Composite: composite}}, "status": map[string]any{"conditions": conditions(kind)}}
	}
	other := map[string]string{infG03Running: infG03Stopped, infG03Stopped: infG03Running}
	n := 0
	for _, want := range []string{infG03Running, infG03Stopped} {
		for _, keep := range []bool{false, true} {
			for _, vmKind := range []string{"ok", "not ready", "not synced", "none"} {
				for _, wsKind := range []string{"ok", "not ready"} {
					for _, composite := range []string{name, "g03-other"} {
						for _, spec := range []string{want, other[want]} {
							for _, ann := range []bool{keep, !keep} {
								for _, power := range []string{want, other[want]} {
									for _, cloud := range []string{"id-1", ""} {
										// The pack's prefix on the machine's own cloud
										// id, on another cloud id, and another pack's.
										for _, provider := range []string{pack + ":" + cloud, pack + ":id-2", "docker:" + cloud} {
											for _, address := range []string{"10.0.9.1", "", "fd00::1", "10.0.9.256"} {
												n++
												out, detail, done := infG03State(name, pack, machine(spec, ann, vmKind, power, cloud, provider, address), workspace(wsKind, composite), want, keep)
												applied := spec == want && ann == keep
												wantDone := applied && vmKind == "ok" && wsKind == "ok" && composite == name && power == want && cloud != "" && provider == pack+":"+cloud &&
													(want == infG03Stopped || address == "10.0.9.1")
												suffix := fmt.Sprintf("; the edit to powerState %s with deletionProtection %t is not applied yet", want, keep)
												if done != wantDone || strings.HasSuffix(detail, suffix) == applied || out != (infG03Out{cloudID: cloud, providerID: provider, address: address, power: power}) {
													t.Errorf("want %s keep %t, VM %s spec %s keep %t power %s cloud %q provider %q address %q, Workspace %s of %s: %+v, %t, %q; want done %t",
														want, keep, vmKind, spec, ann, power, cloud, provider, address, wsKind, composite, out, done, detail, wantDone)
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
	}
	if n != 12288 {
		t.Errorf("%d combinations; want 12288", n)
	}
	vm := machine(infG03Running, true, "ok", infG03Running, "id-1", "huawei:id-1", "10.0.9.1")
	ws := workspace("ok", name)
	const none = "the VirtualMachine does not exist; the Workspace does not exist"
	for _, row := range []struct {
		vm, ws kube.Object
		want   string
		keep   bool
		done   bool
		detail string
	}{
		{nil, nil, "", false, true, none},
		{vm, nil, "", false, false, ""},
		{nil, ws, "", false, false, ""},
		{nil, nil, infG03Running, false, false, none + "; the edit to powerState Running with deletionProtection false is not applied yet"},
		{vm, ws, infG03Running, true, true, `the VirtualMachine of spec powerState "Running" and helm.sh/resource-policy "keep" is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), ` +
			`status powerState "Running", cloudId "id-1", providerId "huawei:id-1", privateAddress "10.0.9.1"; the Workspace is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), composed by "` + name + `"`},
	} {
		_, detail, done := infG03State(name, pack, row.vm, row.ws, row.want, row.keep)
		if done != row.done || (row.detail != "" && detail != row.detail) {
			t.Errorf("VM %t, Workspace %t, want %q keep %t: %t, %q; want %t, %q", row.vm != nil, row.ws != nil, row.want, row.keep, done, detail, row.done, row.detail)
		}
	}
}

// TestINFG03EditSendsEveryValue holds the edit route's whole-body check in the
// fake console: an edit of only the two fields that change lacks the required
// flavor and image and is refused with 400 invalid-parameters, nothing
// applied, as the real route refuses it; the walk's edit of every value is
// accepted and applied; an edit the route accepts but the walk must not send
// (dataDisks left out, so reset to [] and the data disk deleted) is recorded
// by the fake's whole-body comparison, which fails the test at its end.
func TestINFG03EditSendsEveryValue(t *testing.T) {
	const name = "g03-150405-ab12"
	w := newG03World(t, "local")
	w.org, w.named = "gate-"+name, name
	srv := httptest.NewServer(http.HandlerFunc(w.console))
	defer srv.Close()
	cc := &CheckContext{API: api.New(srv.URL, "s")}
	m := infG03Machine{flavor: "m7n.xlarge.8", image: "g03", org: w.org, name: name,
		app: "/api/v1/sovereigns/dep-1/applications/" + name + "?namespace=" + w.org}
	c := infG03Check{}
	ev := Evidence{}
	err := c.edit(context.Background(), cc, m, map[string]any{"parameters": map[string]any{"powerState": infG03Stopped, "deletionProtection": true}}, ev)
	w.mu.Lock()
	edits, pending := w.edits, w.pending
	w.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "HTTP 400 (want 200 or 202)") || !strings.Contains(err.Error(), "invalid-parameters") || edits != 0 || pending {
		t.Errorf("an edit of two fields: %v, %d edits applied, pending %t; want HTTP 400 invalid-parameters and nothing applied", err, edits, pending)
	}
	ev = Evidence{}
	err = c.edit(context.Background(), cc, m, map[string]any{"parameters": m.values(infG03Stopped, true)}, ev)
	w.mu.Lock()
	if err != nil || ev["change_id"] != "chg-1" || w.wantPower != infG03Stopped || !w.wantKeep || !w.pending {
		t.Errorf("an edit of every value: %v, change %v, powerState %s, deletionProtection %t, pending %t; want accepted as chg-1 to Stopped and kept",
			err, ev["change_id"], w.wantPower, w.wantKeep, w.pending)
	}
	w.mu.Unlock()
	partial := m.values(infG03Running, false)
	delete(partial, "dataDisks")
	err = c.edit(context.Background(), cc, m, map[string]any{"parameters": partial}, Evidence{})
	w.mu.Lock()
	defer w.mu.Unlock()
	if wrong := w.wrongEdits; err != nil || len(wrong) != 1 || !strings.Contains(wrong[0], "edit 2 asks") {
		t.Errorf("an edit without dataDisks: %v, recorded %q; want accepted, as the route accepts it, and recorded as not the walk's edit", err, wrong)
	}
	w.wrongEdits = nil
}

// TestINFG03MoveBody holds the fake console's whole-body comparison of the
// move: the walk's move, a singleton in region-b, gets the refusal of a
// region-pinned Blueprint; a move with another mode, or with a second region,
// is refused and recorded as not the walk's move.
func TestINFG03MoveBody(t *testing.T) {
	const name = "g03-150405-ab12"
	path := "/api/v1/sovereigns/dep-1/applications/" + name + "?namespace=gate-" + name
	for _, tc := range []struct {
		name      string
		placement map[string]any
		status    int
		recorded  bool
	}{
		{"the walk's move", map[string]any{"mode": "singleton", "regions": []string{"region-b"}}, http.StatusUnprocessableEntity, false},
		{"another mode", map[string]any{"mode": "active-active", "regions": []string{"region-b"}}, http.StatusBadRequest, true},
		{"a second region", map[string]any{"mode": "singleton", "regions": []string{"region-b", "region-a"}}, http.StatusBadRequest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newG03World(t, "local")
			w.org, w.named = "gate-"+name, name
			srv := httptest.NewServer(http.HandlerFunc(w.console))
			defer srv.Close()
			res, err := api.New(srv.URL, "s").Do(context.Background(), http.MethodPut, path, map[string]any{"placement": tc.placement})
			status := 0
			if res != nil {
				status = res.Status
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if err != nil || status != tc.status || (len(w.wrongMoves) == 1) != tc.recorded {
				t.Errorf("a move with %v: %v, HTTP %d, recorded %q; want HTTP %d and recorded %t", tc.placement, err, status, w.wrongMoves, tc.status, tc.recorded)
			}
			w.wrongMoves = nil
		})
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

// TestINFG03Composition holds what the walk does not read of the two
// Compositions virtualmachine-native: the Workspace each makes of a
// VirtualMachine, its variable files, that every field of the machine reaches
// the module variable of its name, that the image's entry reaches the module's
// machine_images from the machine's resolvedImage alone, that every variable
// the module requires has a value, that the fields of a data disk and of an
// ingress rule are the attributes of the module's objects, and that the
// start-up data reaches the module's sensitive user_data only from the Secret
// the machine names, as a variable file: never inline, and no file without a
// reference. It holds the two templates too.
func TestINFG03Composition(t *testing.T) {
	facts := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "infrastructure-facts", "key": "facts.auto.tfvars.json"}}
	secret := map[string]any{"source": "SecretKey", "format": "JSON", "secretKeyRef": map[string]any{"name": "sovereign-base-secret-inputs", "key": "secret.auto.tfvars.json"}}
	inputs := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "sovereign-base-inputs", "key": "inputs.auto.tfvars.json"}}
	access := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "machine-access", "key": "access.auto.tfvars.json"}}
	toJSON := []any{map[string]any{"type": "string", "string": map[string]any{"type": "Convert", "convert": "ToJson"}}}
	toString := []any{map[string]any{"type": "convert", "convert": map[string]any{"toType": "string"}}}
	disks := []any{toJSON[0], map[string]any{"type": "string", "string": map[string]any{"type": "Replace", "replace": map[string]any{"search": `"sizeGiB":`, "replace": `"size_gib":`}}}}
	// The machine's image entry as a one-entry catalogue, of the image's name
	// and its resolvedImage.
	fromField := func(paths ...string) []any {
		out := []any{}
		for _, p := range paths {
			out = append(out, map[string]any{"fromFieldPath": p})
		}
		return out
	}
	imageEntry := map[string]any{
		"variables": fromField("spec.image", "spec.resolvedImage.refs.native", "spec.resolvedImage.osFamily", "spec.resolvedImage.osVersion", "spec.resolvedImage.arch", "spec.resolvedImage.defaultUser"),
		"strategy":  "string",
		"string":    map[string]any{"fmt": `{"%s":{"refs":{"native":"%s"},"os_family":"%s","os_version":"%s","arch":"%s","default_user":"%s"}}`},
	}
	// The field of the machine each module variable takes (or the fields it
	// combines), its value before the patch, and the transform of the patch;
	// no field: no patch.
	fields := map[string]struct {
		from, initial string
		transforms    []any
		combine       map[string]any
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
		"machine_images":    {initial: "{}", combine: imageEntry},
		"adopt_cloud_id":    {from: "spec.adoptCloudId"},
	}
	// The Workspace's management policies: Observe alone while the machine
	// adopts a server and is only observed, every policy otherwise.
	policies := map[string]any{
		"type": "CombineFromComposite",
		"combine": map[string]any{
			"variables": fromField("spec.adoptCloudId", "spec.adoptObserveOnly"),
			"strategy":  "string",
			"string":    map[string]any{"fmt": "%s|%v"},
		},
		"toFieldPath": "spec.managementPolicies",
		"transforms": []any{map[string]any{"type": "match", "match": map[string]any{
			"patterns":      []any{map[string]any{"type": "regexp", "regexp": `^.+\|true$`, "result": []any{"Observe"}}},
			"fallbackValue": []any{"*"},
		}}},
	}
	outputs := map[string]string{"cloud_id": "status.cloudId", "provider_id": "status.providerId", "private_address": "status.privateAddress", "power_state": "status.powerState"}
	// The variables the variable files give, by pack.
	fromFiles := map[string][]string{
		"local":  {"region_code", "network_ids_json", "name_prefix", "ssh_ca_public_keys"},
		"huawei": {"region_code", "subnet_ids_json", "security_group_ids_json", "name_prefix", "regions", "huawei_access_key", "huawei_secret_key", "huawei_project_id", "ssh_ca_public_keys"},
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
	for pack, files := range map[string][]any{"local": {facts, inputs, access}, "huawei": {facts, secret, inputs, access}} {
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
			if !same(base.Get("spec", "managementPolicies"), []any{"*"}) {
				t.Errorf("the base's managementPolicies are %s; want every policy", g04JSON(t, base.Get("spec", "managementPolicies")))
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
				case p.Str("type") == "CombineFromComposite" && m != nil:
					n, _ := strconv.Atoi(m[1])
					key := ""
					if n < len(vars) {
						key = vars[n].Str("key")
					}
					f, ok := fields[key]
					if !ok || f.combine == nil || !same(p.Get("combine"), f.combine) || p.Get("transforms") != nil {
						t.Errorf("patch %d writes %s, the variable %q, from %s; want the combine %s", i, to, key, g04JSON(t, p.Get("combine")), g04JSON(t, f.combine))
					}
					seen[key]++
				case p.Str("type") == "FromCompositeFieldPath" && from == "metadata.name" && to == "metadata.name" && p.Get("transforms") == nil:
					seen["name"]++
				case p.Str("type") == "CombineFromComposite" && to == "metadata.annotations[crossplane.io/external-name]" &&
					same(p.Get("combine"), map[string]any{"variables": []any{map[string]any{"fromFieldPath": "metadata.namespace"}, map[string]any{"fromFieldPath": "metadata.name"}}, "strategy": "string", "string": map[string]any{"fmt": "%s-%s"}}):
					seen["external-name"]++
				case same(p, policies):
					seen["managementPolicies"]++
				case p.Str("type") == "ToCompositeFieldPath" && strings.HasPrefix(from, "status.atProvider.outputs.") && outputs[strings.TrimPrefix(from, "status.atProvider.outputs.")] == to &&
					module[strings.TrimPrefix(from, "status.atProvider.outputs.")]:
					seen[from]++
				default:
					t.Errorf("patch %d is none the Composition wants: %s", i, g04JSON(t, p))
				}
			}
			want := []string{"name", "external-name", "managementPolicies", "user-data secretKeyRef", "user-data env name"}
			for k, f := range fields {
				if f.from != "" || f.combine != nil {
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
			filled := strings.NewReplacer("__NAME__", "m", "__FLAVOR__", "f", "__IMAGE__", "i", "__ZONE__", "", "__IMAGE_REF__", "r",
				"__OS_FAMILY__", "o", "__OS_VERSION__", "v", "__ARCH__", "a", "__DEFAULT_USER__", "u").Replace(string(tb))
			machine, err := bornLocalYAML([]byte(filled))
			if err != nil {
				t.Fatalf("the %s template: %v", pack, err)
			}
			wantVM := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "metadata": map[string]any{"name": "m", "namespace": "catalyst-infra"},
				"spec": map[string]any{"flavor": "f", "image": "i", "zone": "", "rootDisk": map[string]any{"sizeGiB": "40"}, "dataDisks": []any{}, "network": map[string]any{"privateAddress": "", "ingress": []any{}},
					"resolvedImage": map[string]any{"refs": map[string]any{"native": "r"}, "osFamily": "o", "osVersion": "v", "arch": "a", "defaultUser": "u"}}}
			if !same(machine, wantVM) {
				t.Errorf("the %s template fills to %s; want %s", pack, g04JSON(t, machine), g04JSON(t, wantVM))
			}
		})
	}
}

// TestINFG03ImageFromSpec renders, for each pack, the module's machine_images
// of a machine in a namespace other than catalyst-infra: the image's entry
// comes from the machine's spec (its image name and resolvedImage), so the
// module finds the name and the reference of its implementation, and the
// Composition reads no image catalogue: no variable file and no patch names
// the ConfigMap machine-images. A machine without resolvedImage (the
// definition refuses one) leaves the base value, an empty catalogue, which the
// module refuses as an unknown image.
func TestINFG03ImageFromSpec(t *testing.T) {
	machine := func(resolved bool) kube.Object {
		spec := map[string]any{"flavor": "f", "image": "ubuntu-24", "rootDisk": map[string]any{"sizeGiB": 40}}
		if resolved {
			spec["resolvedImage"] = map[string]any{"refs": map[string]any{"native": "img-0001"}, "osFamily": "ubuntu", "osVersion": "24.04", "arch": "x86_64", "defaultUser": "cloud-admin"}
		}
		return kube.Object{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "metadata": map[string]any{"name": "m", "namespace": "shop"}, "spec": spec}
	}
	for _, pack := range []string{"huawei", "local"} {
		t.Run(pack, func(t *testing.T) {
			file := filepath.Join(cldG04Repo, "clusters", "_template", "providers", pack, "compositions", "virtualmachine-native.yaml")
			b, err := os.ReadFile(filepath.Clean(file))
			if err != nil {
				t.Fatal(err)
			}
			// The schema of the catalogue's entries may be named; the
			// ConfigMap may not.
			if strings.Contains(strings.ReplaceAll(string(b), "machine-images.schema.json", ""), "machine-images") {
				t.Errorf("%s names the ConfigMap machine-images", file)
			}
			tree, err := bornLocalYAML(b)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			steps := kube.Object(tree.(map[string]any)).Objects("spec", "pipeline")
			if len(steps) != 1 {
				t.Fatalf("%d pipeline steps; want 1", len(steps))
			}
			resources := steps[0].Objects("input", "resources")
			if len(resources) != 1 {
				t.Fatalf("%d resources; want 1", len(resources))
			}
			base := kube.Object(resources[0].Get("base").(map[string]any))
			for _, f := range base.Objects("spec", "forProvider", "varFiles") {
				if f.Str("configMapKeyRef", "name") == "machine-images" || f.Str("secretKeyRef", "name") == "machine-images" {
					t.Errorf("a variable file reads the image catalogue: %s", g04JSON(t, f))
				}
			}
			vars := base.Objects("spec", "forProvider", "vars")
			at, implementation := -1, ""
			for i, v := range vars {
				switch v.Str("key") {
				case "machine_images":
					at = i
				case "implementation":
					implementation = v.Str("value")
				}
			}
			if at < 0 || implementation == "" {
				t.Fatalf("the Workspace has no variable machine_images or implementation: %s", g04JSON(t, vars))
			}
			// render is the value of machine_images the Composition gives the
			// machine m: the base value, then each patch that writes it, a
			// combine skipped when a variable is absent.
			render := func(m kube.Object) string {
				value := vars[at].Str("value")
				for _, p := range resources[0].Objects("patches") {
					if p.Str("toFieldPath") != fmt.Sprintf("spec.forProvider.vars[%d].value", at) {
						continue
					}
					if p.Str("type") != "CombineFromComposite" || p.Str("combine", "strategy") != "string" || p.Get("transforms") != nil {
						t.Fatalf("machine_images is written by a patch other than a string combine: %s", g04JSON(t, p))
					}
					args := []any{}
					for _, v := range p.Objects("combine", "variables") {
						got := m.Get(strings.Split(v.Str("fromFieldPath"), ".")...)
						if got == nil {
							args = nil
							break
						}
						args = append(args, got)
					}
					if args != nil {
						value = fmt.Sprintf(p.Str("combine", "string", "fmt"), args...)
					}
				}
				return value
			}
			var catalogue map[string]struct {
				Refs        map[string]string `json:"refs"`
				OSFamily    string            `json:"os_family"`
				OSVersion   string            `json:"os_version"`
				Arch        string            `json:"arch"`
				DefaultUser string            `json:"default_user"`
			}
			got := render(machine(true))
			if err := json.Unmarshal([]byte(got), &catalogue); err != nil {
				t.Fatalf("machine_images %q is not JSON: %v", got, err)
			}
			entry, known := catalogue["ubuntu-24"]
			if len(catalogue) != 1 || !known || entry.Refs[implementation] != "img-0001" || entry.OSFamily != "ubuntu" || entry.OSVersion != "24.04" || entry.Arch != "x86_64" || entry.DefaultUser != "cloud-admin" {
				t.Errorf("machine_images of a machine in shop is %s; want the one entry ubuntu-24 of the machine's resolvedImage, the reference of %s img-0001", got, implementation)
			}
			if got := render(machine(false)); got != "{}" {
				t.Errorf("machine_images of a machine without resolvedImage is %s; want {}", got)
			}
		})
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
	// The walk's own machine name, 61 characters, is kept whole.
	if got := infG03Instance(g03Prefix, "gate-g03-150405-ab12", "g03-150405-ab12"); got != "catalyst-t42-0123abcd-vm-gate-g03-150405-ab12-g03-150405-ab12" {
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
	rows := []struct {
		cc   *CheckContext
		want string
	}{
		{&CheckContext{}, "the run has no region"},
		{&CheckContext{Regions: fakeRegions(t)}, "the run has no console session to install the machine's Application with"},
		{&CheckContext{Regions: fakeRegions(t), API: api.New("http://x", "s")}, "the run names no deployment, so the machine's Application cannot be read"},
	}
	for _, row := range rows {
		if err := (infG03Check{}).Run(context.Background(), row.cc, nil); err == nil || err.Error() != row.want {
			t.Errorf("the run fails with %v; want %q", err, row.want)
		}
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
