package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// MIG-G02: on the local pack a machine reaches Landed through a landing
// Workspace at stage server, rollback leaves no Workspace, claim or
// PersistentVolume, a second run reaches Accepted with its machine still
// answering, and a Workspace with another module address is refused in the
// namespace.
//
// The journey shares the fixture of MIG-G01: the release, the migration pool,
// the image provider, its maps and the cold plan of a published cloud image.
// A Migration with its cutover time now lands the machine; the run reads the
// one landing Workspace, its stage and the machine's SSH port. A rollback of
// that Migration must remove the Workspace and every claim and volume the
// machine recorded. A second Migration lands and is accepted: the Workspace is
// let go and the machine keeps answering. At the end of the run that accepted
// machine is destroyed: a Workspace of the landing module adopts the server
// the Migration recorded, and deleting it destroys the machine. Last, a
// Workspace naming a module other than the landing module must be refused by
// the namespace's admission policy.
const migrationLandID = "MIG-G02"

// migrationForeignModule is a module address the landing policy must refuse.
const migrationForeignModule = "git::https://example.invalid/foreign.git"

// migrationAdoptVar is the variable of the landing module that adopts a server
// by its id instead of creating one.
const migrationAdoptVar = "adopt_cloud_id"

func init() { RegisterCheck(migrationLandCheck{env: migrationLive()}) }

type migrationLandCheck struct{ env migrationEnv }

func (migrationLandCheck) ID() string { return migrationLandID }

// landedMachine is what a landed Migration recorded of its machine, and the
// landing Workspace that made it.
type landedMachine struct {
	address   string
	disks     []map[string]string
	serverID  string
	workspace kube.Object
}

func (c migrationLandCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	e := c.env
	f, ok := e.prepare(ctx, cc, rec, migrationLandID)
	if !ok {
		return nil
	}
	r := f.region
	first := e.migrationName("land")
	var machine landedMachine
	if checkStep(rec, migrationLandID, 3, "a Migration with its cutover time now lands the machine through one landing Workspace at stage server, and the machine answers on port 22", func(ev Evidence) error {
		var err error
		machine, err = e.land(ctx, r, first, ev)
		return err
	}) {
		checkStep(rec, migrationLandID, 4, "rollback leaves no Workspace, claim or PersistentVolume of the machine", func(ev Evidence) error {
			return e.rollback(ctx, r, first, machine, ev)
		})
		checkStep(rec, migrationLandID, 5, "a second Migration lands, is accepted, keeps no Workspace, and its machine still answers on port 22", func(ev Evidence) error {
			return e.accept(ctx, r, e.migrationName("accept"), ev)
		})
	}
	checkStep(rec, migrationLandID, 6, "a Workspace with another module address is refused in "+migrationNS, func(ev Evidence) error {
		return e.refuseForeign(ctx, r, ev)
	})
	return nil
}

// land starts a Migration with its cutover time now and checks the landed
// machine.
func (e migrationEnv) land(ctx context.Context, r kube.Region, name string, ev Evidence) (landedMachine, error) {
	ev["migration"] = name
	if err := e.startMigration(ctx, r, name, true); err != nil {
		return landedMachine{}, err
	}
	e.atEnd(migrationLandID, "Migration "+name+" of this run is removed", r, migrationNS, resMigration, name)
	m, err := e.waitPhase(ctx, r, name, "Landed", migrationLandWait)
	if err != nil {
		return landedMachine{}, err
	}
	workspaces, err := e.list(ctx, r, migrationNS, resWorkspace, "-l", migrationLabel+"="+name)
	if err != nil {
		return landedMachine{}, err
	}
	ev["workspaces"] = names(workspaces)
	if len(workspaces) != 1 {
		return landedMachine{}, fmt.Errorf("the landed Migration has %d Workspaces, want one", len(workspaces))
	}
	w := workspaces[0]
	ready, state := condition(w, "Ready")
	ev["workspace_ready"] = state
	if !ready {
		return landedMachine{}, fmt.Errorf("the Workspace %s is not Ready: %s", w.Name(), state)
	}
	stage := ""
	for _, v := range w.Objects("spec", "forProvider", "vars") {
		if v.Str("key") == "landing_stage" {
			stage = v.Str("value")
		}
	}
	ev["landing_stage"] = stage
	if stage != "server" {
		return landedMachine{}, fmt.Errorf("the Workspace %s is at landing stage %q, want server", w.Name(), stage)
	}
	machine := landedMachine{disks: migrationDisks(m), workspace: w}
	if vms := m.Objects("status", "vms"); len(vms) > 0 {
		machine.serverID = vms[0].Str("serverId")
		if ip := vms[0].Str("port", "ip"); ip != "" {
			machine.address = net.JoinHostPort(ip, "22")
		}
	}
	ev["address"], ev["disks"], ev["server_id"] = machine.address, machine.disks, machine.serverID
	if machine.address == "" {
		return machine, errors.New("the landed machine records no port address")
	}
	return machine, e.answers(ctx, machine.address)
}

// answers waits for the machine to accept a TCP connection.
func (e migrationEnv) answers(ctx context.Context, address string) error {
	return e.waitFor(ctx, migrationGoneWait, "the machine answers on "+address, func() (bool, string, error) {
		if err := e.dial(ctx, address); err != nil {
			return false, err.Error(), nil
		}
		return true, "connected", nil
	})
}

// rollback asks for the rollback of a landed Migration and waits until its
// Workspace, claims and volumes are gone.
func (e migrationEnv) rollback(ctx context.Context, r kube.Region, name string, machine landedMachine, ev Evidence) error {
	patch := `{"spec": {"rollback": {"requested": true, "reason": "acceptance MIG-G02 rolls the landed machine back"}}}`
	if _, err := e.run(ctx, r, "", migrationNS, "patch", resMigration, name, "--type", "merge", "-p", patch); err != nil {
		return err
	}
	if _, err := e.waitPhase(ctx, r, name, "RolledBack", migrationLandWait); err != nil {
		return err
	}
	type left struct{ ns, resource, name string }
	var watched []left
	for _, d := range machine.disks {
		if d["claim"] != "" {
			watched = append(watched, left{migrationNS, "persistentvolumeclaim", d["claim"]})
		}
		if d["volume"] != "" {
			watched = append(watched, left{"", "persistentvolume", d["volume"]})
		}
	}
	ev["watched"] = len(watched)
	if len(watched) == 0 {
		return errors.New("the landed machine recorded no claim or volume to see removed")
	}
	return e.waitFor(ctx, migrationGoneWait, "the Workspace, claims and volumes of "+name+" are gone", func() (bool, string, error) {
		var still []string
		workspaces, err := e.list(ctx, r, migrationNS, resWorkspace, "-l", migrationLabel+"="+name)
		if err != nil {
			return false, "", err
		}
		for _, w := range workspaces {
			still = append(still, "workspace/"+w.Name())
		}
		for _, l := range watched {
			_, found, err := e.get(ctx, r, l.ns, l.resource, l.name)
			if err != nil {
				return false, "", err
			}
			if found {
				still = append(still, l.resource+"/"+l.name)
			}
		}
		ev["left"] = still
		return len(still) == 0, "still present: " + strings.Join(still, ", "), nil
	})
}

// accept lands a second Migration, accepts it, and checks that the Workspace
// is let go while the machine keeps answering.
func (e migrationEnv) accept(ctx context.Context, r kube.Region, name string, ev Evidence) error {
	machine, err := e.land(ctx, r, name, ev)
	if err != nil {
		return err
	}
	if _, err := e.run(ctx, r, "", migrationNS, "patch", resMigration, name, "--type", "merge", "-p", `{"spec": {"accept": true}}`); err != nil {
		return err
	}
	if _, err := e.waitPhase(ctx, r, name, "Accepted", migrationLandWait); err != nil {
		return err
	}
	// The accepted Migration lets its Workspace go and keeps the machine, so
	// removing the Migration at the end of the run leaves the machine running.
	e.destroyAtEnd(r, name, machine)
	workspaces, err := e.list(ctx, r, migrationNS, resWorkspace, "-l", migrationLabel+"="+name)
	if err != nil {
		return err
	}
	ev["accepted_workspaces"] = names(workspaces)
	if len(workspaces) != 0 {
		return fmt.Errorf("the accepted Migration keeps Workspaces %v", names(workspaces))
	}
	if err := e.dial(ctx, machine.address); err != nil {
		return fmt.Errorf("the accepted machine no longer answers on %s: %w", machine.address, err)
	}
	return nil
}

// destroyAtEnd registers the run-end step that destroys the machine the
// accepted Migration migration kept.
func (e migrationEnv) destroyAtEnd(r kube.Region, migration string, machine landedMachine) {
	name := e.migrationName("adopt")
	AtEnd(migrationLandID, func(ctx context.Context, rec StepRecorder) {
		rec.Step(migrationLandID+".end-"+name, "the machine the accepted Migration "+migration+" kept is destroyed through a Workspace that adopts its server", func(ev Evidence) error {
			return e.destroy(ctx, r, name, machine, ev)
		})
	})
}

// destroy creates the Workspace name of the landing module that adopts the
// server of machine, waits until it is Ready, deletes it, and waits until it is
// gone: the provider deletes the Workspace only once the module's destroy, the
// adopted machine included, has run.
func (e migrationEnv) destroy(ctx context.Context, r kube.Region, name string, machine landedMachine, ev Evidence) error {
	ev["workspace"], ev["server_id"] = name, machine.serverID
	if machine.serverID == "" {
		return errors.New("the accepted Migration recorded no server id to adopt")
	}
	if _, err := e.run(ctx, r, adoptWorkspace(name, machine), "", "create", "-f", "-"); err != nil {
		return fmt.Errorf("create Workspace %s: %w", name, err)
	}
	adopted := e.waitFor(ctx, migrationLandWait, "the Workspace "+name+" adopts server "+machine.serverID, func() (bool, string, error) {
		w, _, err := e.get(ctx, r, migrationNS, resWorkspace, name)
		if err != nil {
			return false, "", err
		}
		ready, state := condition(w, "Ready") // an absent Workspace is not Ready either
		return ready, state, nil
	})
	// The Workspace is this run's object: it goes also when it never adopted.
	if err := e.remove(ctx, r, migrationNS, resWorkspace, name); err != nil {
		return errors.Join(adopted, fmt.Errorf("remove Workspace %s: %w", name, err))
	}
	if adopted != nil {
		return adopted
	}
	return e.waitFor(ctx, migrationGoneWait, "the Workspace "+name+" and the server it adopted are destroyed", func() (bool, string, error) {
		_, found, err := e.get(ctx, r, migrationNS, resWorkspace, name)
		if err != nil {
			return false, "", err
		}
		if found {
			return false, "workspace/" + name + " is being deleted", nil
		}
		return true, "removed", nil
	})
}

// adoptWorkspace writes the Workspace name: the module, source, variable files
// and provider configuration of the landing Workspace of machine, its
// variables with adopt_cloud_id set to the server id.
func adoptWorkspace(name string, machine landedMachine) string {
	w := machine.workspace
	vars := []any{}
	for _, v := range w.Objects("spec", "forProvider", "vars") {
		if v.Str("key") != migrationAdoptVar {
			vars = append(vars, map[string]any(v))
		}
	}
	vars = append(vars, map[string]any{"key": migrationAdoptVar, "value": machine.serverID})
	forProvider := map[string]any{
		"source": w.Str("spec", "forProvider", "source"),
		"module": w.Str("spec", "forProvider", "module"),
		"vars":   vars,
	}
	if files := w.Get("spec", "forProvider", "varFiles"); files != nil {
		forProvider["varFiles"] = files
	}
	spec := map[string]any{"forProvider": forProvider}
	if ref := w.Get("spec", "providerConfigRef"); ref != nil {
		spec["providerConfigRef"] = ref
	}
	// The values come from a decoded JSON object, so they always encode.
	doc, _ := json.Marshal(map[string]any{
		"apiVersion": "opentofu.m.upbound.io/v1beta1",
		"kind":       "Workspace",
		"metadata":   map[string]any{"name": name, "namespace": migrationNS},
		"spec":       spec,
	})
	return string(doc)
}

// refuseForeign asks for a Workspace with another module address and wants the
// namespace's landing policy to refuse it.
func (e migrationEnv) refuseForeign(ctx context.Context, r kube.Region, ev Evidence) error {
	name := e.migrationName("foreign")
	doc := fmt.Sprintf(`{"apiVersion": "opentofu.m.upbound.io/v1beta1", "kind": "Workspace",
	  "metadata": {"name": %q, "namespace": %q},
	  "spec": {"forProvider": {"source": "Remote", "module": %q}}}`, name, migrationNS, migrationForeignModule)
	_, err := e.run(ctx, r, doc, "", "create", "-f", "-")
	want := "module address not allowed in " + migrationNS
	if err == nil {
		ev["admitted"] = name
		if rmErr := e.remove(ctx, r, migrationNS, resWorkspace, name); rmErr != nil {
			return fmt.Errorf("a Workspace with module %s was admitted, and removing it failed: %w", migrationForeignModule, rmErr)
		}
		return fmt.Errorf("a Workspace with module %s was admitted in %s", migrationForeignModule, migrationNS)
	}
	ev["refusal"] = err.Error()
	if !strings.Contains(err.Error(), want) {
		return fmt.Errorf("the Workspace was refused for another reason than %q: %w", want, err)
	}
	return nil
}

func names(objects []kube.Object) []string {
	out := make([]string, 0, len(objects))
	for _, o := range objects {
		out = append(out, o.Name())
	}
	return out
}
