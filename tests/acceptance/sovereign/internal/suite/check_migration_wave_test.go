package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// waveCluster is the fake migration cluster that also serves MigrationWave and
// plays the controller's gate on the Migrations of a wave, each of which moves
// its own machine. Its knobs are the faults of the scenarios.
type waveCluster struct {
	*migrationCluster
	noWaveCRD    bool // the cluster does not serve MigrationWave
	waveNotReady bool // the wave stays not Ready
	early        bool // the controller ignores the window, the order and the limit in flight
	beganEarly   bool // the second of the order records its downtime an hour before its fence
	noDowntime   bool // the second of the order records no downtime
	failFirst    bool // the machine of the first of the order fails at its fence
	refuseSecond bool // the cluster refuses the second Migration of the wave
}

// waveInFlight are the phases of a machine in flight.
var waveInFlight = map[string]bool{"Fencing": true, "FinalSync": true, "Converting": true, "Landing": true, "Validating": true}

func newWaveCluster() *waveCluster { return &waveCluster{migrationCluster: newMigrationCluster()} }

func (c *waveCluster) env() migrationEnv {
	e := c.migrationCluster.env()
	e.kubectl = c.kubectl
	return e
}

func (c *waveCluster) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	ns, rest := "", args
	if len(rest) > 1 && rest[0] == "-n" {
		ns, rest = rest[1], rest[2:]
	}
	if c.broken != "" || c.fault != nil {
		return c.migrationCluster.kubectl(r, ctx, stdin, args...)
	}
	switch {
	case len(rest) == 3 && rest[0] == "create" && rest[1] == "-f" && rest[2] == "-":
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if refused, served := c.create(raw); served {
			c.calls = append(c.calls, strings.Join(args, " "))
			if refused != "" {
				return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, strings.Join(rest, " "), refused)
			}
			return []byte("created"), nil
		}
		return c.migrationCluster.kubectl(r, ctx, bytes.NewReader(raw), args...)
	case len(rest) == 5 && rest[0] == "get" && rest[3] == "-o":
		out, served, err := c.read(ns, rest[1], rest[2])
		if served {
			c.calls = append(c.calls, strings.Join(args, " "))
			return out, err
		}
	}
	return c.migrationCluster.kubectl(r, ctx, stdin, args...)
}

// create takes a MigrationWave, or refuses the second Migration of a wave. It
// says whether it served the document, with the refusal when it refused it.
func (c *waveCluster) create(raw []byte) (string, bool) {
	var o, copied obj
	if json.Unmarshal(raw, &o) != nil || json.Unmarshal(raw, &copied) != nil {
		return "", false
	}
	m := kube.Object(o)
	switch {
	case m.Str("kind") == "MigrationWave" && !c.noWaveCRD:
		key := migrationKey(resWave, m.Namespace(), m.Name())
		c.created[key], c.objects[key] = copied, o
		return "", true
	case m.Str("kind") == "Migration" && c.refuseSecond && len(c.members(m.Str("spec", "wave"))) == 1:
		return `admission webhook "validate.kyverno.svc-fail" denied the request: the wave is full`, true
	}
	return "", false
}

// read is a wave with its status, or a Migration of a wave after one step of
// the controller. It says whether it served the read.
func (c *waveCluster) read(ns, resource, name string) ([]byte, bool, error) {
	o, ok := c.objects[migrationKey(resource, ns, name)]
	switch {
	case !ok:
		return nil, false, nil
	case resource == resWave:
		c.waveStatus(o)
	case resource == resMigration && kube.Object(o).Str("spec", "wave") != "":
		c.step(o)
	default:
		return nil, false, nil
	}
	out, err := json.Marshal(o)
	return out, true, err
}

// members are the Migrations of a wave by name.
func (c *waveCluster) members(wave string) map[string]obj {
	out := map[string]obj{}
	for k, o := range c.objects {
		if strings.HasPrefix(k, resMigration+"|") && wave != "" && kube.Object(o).Str("spec", "wave") == wave {
			out[kube.Object(o).Name()] = o
		}
	}
	return out
}

// waveOrder is the order of a wave.
func waveOrder(w obj) []string {
	list, _ := kube.Object(w).Get("spec", "order").([]any)
	var out []string
	for _, x := range list {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// waveStatus is Ready while every entry of the order names a Migration of the
// wave, with the count of its Migrations.
func (c *waveCluster) waveStatus(w obj) {
	members := c.members(kube.Object(w).Name())
	status, reason := "True", "Ordered"
	for _, name := range waveOrder(w) {
		if _, ok := members[name]; !ok {
			status, reason = "False", "OrderUnknown"
		}
	}
	if c.waveNotReady {
		status, reason = "False", "OrderUnknown"
	}
	w["status"] = obj{
		"conditions": []any{obj{"type": "Ready", "status": status, "reason": reason, "message": "the order of the wave"}},
		"counts":     obj{"total": len(members)},
	}
}

// open says whether the machine of a Migration of the wave may begin its
// cutover now: the window is open, every earlier Migration of the order has
// begun and fewer machines than the limit are in flight.
func (c *waveCluster) open(name, wave string) bool {
	w, ok := c.objects[migrationKey(resWave, migrationNS, wave)]
	if !ok {
		return false
	}
	notBefore, errBefore := time.Parse(time.RFC3339, kube.Object(w).Str("spec", "window", "notBefore"))
	notAfter, errAfter := time.Parse(time.RFC3339, kube.Object(w).Str("spec", "window", "notAfter"))
	if errBefore != nil || errAfter != nil || c.now.Before(notBefore) || !c.now.Before(notAfter) {
		return false
	}
	members := c.members(wave)
	inFlight := 0
	for _, m := range members {
		if waveInFlight[waveMachinePhase(kube.Object(m))] {
			inFlight++
		}
	}
	if inFlight >= kube.Object(w).Int("spec", "maxInFlight") {
		return false
	}
	for _, earlier := range waveOrder(w) {
		if earlier == name {
			break
		}
		if m, ok := members[earlier]; ok && !waveBegun[waveMachinePhase(kube.Object(m))] {
			return false
		}
	}
	return true
}

// step plays one step of the controller on a Migration of a wave.
func (c *waveCluster) step(m obj) {
	o := kube.Object(m)
	name, wave := o.Name(), o.Str("spec", "wave")
	now := c.now.UTC().Format(time.RFC3339)
	status, _ := m["status"].(obj)
	if status == nil {
		vms, _ := o.Get("spec", "vms").([]any)
		vm, _ := vms[0].(string)
		m["status"] = obj{"phase": "AwaitingCutover", "vms": []any{obj{"id": vm, "phase": "AwaitingCutover", "phaseSince": now}}}
		return
	}
	machine := status["vms"].([]any)[0].(obj)
	set := func(migration, phase string) {
		status["phase"], machine["phase"], machine["phaseSince"] = migration, phase, now
	}
	order := waveOrder(c.objects[migrationKey(resWave, o.Namespace(), wave)])
	second := len(order) > 1 && order[1] == name
	rollback := o.Get("spec", "rollback", "requested") == true
	switch machine["phase"] {
	case "AwaitingCutover":
		switch {
		case rollback:
			set("Canceled", "Canceled")
		case !c.early && !c.open(name, wave):
			// the gate holds the machine
		case c.failFirst && len(order) > 0 && order[0] == name:
			set("Failed", "Failed")
			machine["error"] = obj{"reason": "FenceFailed", "message": "the source machine did not power off"}
		default:
			set("CuttingOver", "Fencing")
			started := now
			if second && c.beganEarly {
				started = c.now.Add(-time.Hour).UTC().Format(time.RFC3339)
			}
			if !second || !c.noDowntime {
				machine["downtime"] = obj{"startedAt": started}
			}
		}
	case "Fencing":
		set("CuttingOver", "Landing")
	case "Landing":
		set("Landed", "Landed")
	case "Landed":
		if rollback {
			set("RolledBack", "RolledBack")
		}
	}
}

// waveRollbacks counts the calls that asked for a rollback.
func (c *waveCluster) waveRollbacks() int {
	n := 0
	for _, call := range c.calls {
		if strings.HasPrefix(call, "-n "+migrationNS+" patch "+resMigration+" ") && strings.Contains(call, `"rollback": {"requested": true`) {
			n++
		}
	}
	return n
}

func TestMigrationWave_TwoMigrationsCutOverOneAfterTheOtherInTheOrder(t *testing.T) {
	c := newWaveCluster()
	start := c.now
	r := runMigration(t, migrationWaveCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G10.1", "MIG-G10.2", "MIG-G10.3", "MIG-G10.4", "MIG-G10.5", "MIG-G10.end-pool", "MIG-G10.end-" + migrationRelease} {
		if got[id] != string(Pass) {
			t.Errorf("step %s: %q", id, got[id])
		}
	}
	if left := c.leftBehind(); len(left) != 0 {
		t.Errorf("the run left behind %v", left)
	}
	waves := c.createdOf(resWave)
	if len(waves) != 1 {
		t.Fatalf("created %d waves, want one", len(waves))
	}
	w := waves[0]
	order := waveOrder(obj(w))
	if w.Int("spec", "maxInFlight") != 1 || len(order) != 2 || !strings.HasPrefix(order[0], "wave-b-") || !strings.HasPrefix(order[1], "wave-a-") {
		t.Errorf("the wave %s does not hold one machine in flight with wave-b first, against the order of the names: %v", w.Name(), w.Get("spec"))
	}
	notBefore, _ := time.Parse(time.RFC3339, w.Str("spec", "window", "notBefore"))
	notAfter, _ := time.Parse(time.RFC3339, w.Str("spec", "window", "notAfter"))
	if notBefore.After(start) || !c.now.Before(notAfter) {
		t.Errorf("the window of the wave is not open from the start of the run (%s) to its end (%s): %v", start, c.now, w.Get("spec", "window"))
	}
	migrations := c.createdOf(resMigration)
	var inWave []string
	for _, m := range migrations {
		if m.Str("spec", "wave") == w.Name() && m.Str("spec", "cutover") != "" {
			inWave = append(inWave, m.Name())
		}
	}
	if len(inWave) != 2 {
		t.Errorf("created %d Migrations in the wave with a cutover time, want two: %v", len(inWave), migrations)
	}
	var plans []kube.Object
	for _, p := range c.createdOf(resPlan) {
		if strings.HasPrefix(p.Name(), "wave-plan-") {
			plans = append(plans, p)
		}
	}
	if len(plans) != 1 || len(plans[0].Objects("spec", "vms")) != 2 {
		t.Errorf("the wave plans are %v, want one plan of two machines", plans)
	}
	if n := c.waveRollbacks(); n != 2 {
		t.Errorf("asked for %d rollbacks, want one for each Migration of the wave", n)
	}
}

func TestMigrationWave_AFaultFailsItsStepAndLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name      string
		set       func(c *waveCluster)
		step      string
		want      string
		rollback  string // the status of step 5, "" when it does not run
		rollbacks int
	}{
		{"the cluster serves no wave", func(c *waveCluster) { c.noWaveCRD = true },
			"MIG-G10.3", "create MigrationWave", "", 0},
		{"the wave stays not Ready", func(c *waveCluster) { c.waveNotReady = true },
			"MIG-G10.3", "Ready: not reached within", string(Pass), 2},
		{"the second Migration is refused", func(c *waveCluster) { c.refuseSecond = true },
			"MIG-G10.3", "create Migration wave-a-", string(Pass), 1},
		{"the controller ignores the order", func(c *waveCluster) { c.early = true },
			"MIG-G10.4", "second in the order, is at Fencing while the machine of wave-b-", string(Pass), 2},
		{"the second records its downtime before the first landed", func(c *waveCluster) { c.beganEarly = true },
			"MIG-G10.4", ", before the machine of wave-b-", string(Pass), 2},
		{"the second records no downtime", func(c *waveCluster) { c.noDowntime = true },
			"MIG-G10.4", "records no downtime.startedAt", string(Pass), 2},
		{"the machine of the first fails", func(c *waveCluster) { c.failFirst = true },
			"MIG-G10.4", "ended: phase=Failed", "FAIL: Migration wave-b-", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newWaveCluster()
			tc.set(c)
			r := runMigration(t, migrationWaveCheck{env: c.env()}, migrationRepo)
			got := migrationSteps(r)
			if !strings.HasPrefix(got[tc.step], "FAIL") || !strings.Contains(got[tc.step], tc.want) {
				t.Errorf("step %s: %q, want a failure with %q", tc.step, got[tc.step], tc.want)
			}
			if tc.step == "MIG-G10.3" && got["MIG-G10.4"] != "" {
				t.Errorf("step MIG-G10.4 ran after a failed start: %q", got["MIG-G10.4"])
			}
			if !strings.HasPrefix(got["MIG-G10.5"], tc.rollback) || (tc.rollback == "") != (got["MIG-G10.5"] == "") {
				t.Errorf("step MIG-G10.5: %q, want %q", got["MIG-G10.5"], tc.rollback)
			}
			if n := c.waveRollbacks(); n != tc.rollbacks {
				t.Errorf("asked for %d rollbacks, want %d", n, tc.rollbacks)
			}
			if left := c.leftBehind(); len(left) != 0 {
				t.Errorf("the run left behind %v", left)
			}
		})
	}
}

func TestMigrationWave_ItsID(t *testing.T) {
	if id := (migrationWaveCheck{}).ID(); id != "MIG-G10" {
		t.Errorf("ID() = %q", id)
	}
}
