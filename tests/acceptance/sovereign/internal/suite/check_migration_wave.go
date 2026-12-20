package suite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// MIG-G10: two Migrations in one wave with maxInFlight 1 cut over one after
// the other in the declared order.
//
// The journey shares the fixture of MIG-G01: the release, the migration pool,
// the image provider and its maps. It creates a plan of two machines of the
// published cloud image and a wave whose window is open now, with one machine
// in flight and an order that names the Migration of the second machine
// first, against the order of the names. Both Migrations are created in the
// wave with their cutover time now. The run reads both until they are Landed:
// the Migration second in the order must not begin its cutover while the
// machine of the first has not landed, and the time its downtime began must
// not be before the time the first machine landed. Last, every Migration of
// the wave this run created is rolled back, so no landed machine is left.
const migrationWaveID = "MIG-G10"

// resWave is the resource of a wave of Migrations.
const resWave = "migrationwave.migration.openova.io"

const (
	// waveLead opens the window this long before now, so a clock of the
	// cluster that runs behind still finds it open.
	waveLead = 5 * time.Minute
	// waveWindow is how long the window stays open after now.
	waveWindow = 3 * time.Hour
)

// waveBegun are the phases of a machine that has begun its cutover.
var waveBegun = map[string]bool{
	"Fencing": true, "FinalSync": true, "Converting": true, "Landing": true, "Validating": true,
	"Landed": true, "Accepted": true, "RolledBack": true,
}

func init() { RegisterCheck(migrationWaveCheck{env: migrationLive()}) }

type migrationWaveCheck struct{ env migrationEnv }

func (migrationWaveCheck) ID() string { return migrationWaveID }

// waveRun is what the journey created: the plan, the wave, its two Migrations
// in the declared order, and how many of them the cluster took.
type waveRun struct {
	plan, wave string
	members    [2]waveMember
	created    int
}

// waveMember is a Migration of the wave and the machine it moves.
type waveMember struct{ name, vm string }

func (c migrationWaveCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	e := c.env
	f, ok := e.prepare(ctx, cc, rec, migrationWaveID)
	if !ok {
		return nil
	}
	r := f.region
	w := &waveRun{
		plan: e.migrationName("wave-plan"),
		wave: e.migrationName("wave"),
		// The first of the order sorts after the second by name, so only the
		// order can put it first.
		members: [2]waveMember{
			{e.migrationName("wave-b"), migrationVM + "-b"},
			{e.migrationName("wave-a"), migrationVM + "-a"},
		},
	}
	if checkStep(rec, migrationWaveID, 3, "a plan of two machines and a wave of one machine in flight that orders them are Ready, and both Migrations are created in the wave with their cutover time now", func(ev Evidence) error {
		return e.waveStart(ctx, f, w, ev)
	}) {
		checkStep(rec, migrationWaveID, 4, "the second Migration of the order begins its cutover only after the machine of the first has landed", func(ev Evidence) error {
			return e.waveInOrder(ctx, r, w, ev)
		})
	}
	if w.created > 0 {
		checkStep(rec, migrationWaveID, 5, "every Migration of the wave this run created rolls back", func(ev Evidence) error {
			return e.waveRollback(ctx, r, w, ev)
		})
	}
	return nil
}

// waveStart creates the plan and the wave, waits for both to be Ready and
// creates the two Migrations in the wave.
func (e migrationEnv) waveStart(ctx context.Context, f *migrationFixture, w *waveRun, ev Evidence) error {
	r := f.region
	now := e.now().UTC()
	order := []string{w.members[0].name, w.members[1].name}
	ev["plan"], ev["wave"], ev["order"] = w.plan, w.wave, order
	var vms []string
	for _, m := range w.members {
		vms = append(vms, fmt.Sprintf(`{"id": %q, "name": %q, "flavor": "small", "disks": [{"url": %q, "sha256": %q}]}`,
			m.vm, m.vm, migrationDiskURL, migrationDiskSHA256))
	}
	plan := fmt.Sprintf(`{"provider": %q, "type": "cold",
	  "target": {"route": "cloud-server", "region": %q, "organization": "acceptance"},
	  "map": {"network": %q, "storage": %q}, "vms": [%s]}`,
		migrationProvider, f.writerRegion, migrationNetworkMap, migrationStorageMap, strings.Join(vms, ", "))
	if err := e.waveCreate(ctx, r, "MigrationPlan", resPlan, w.plan, plan); err != nil {
		return err
	}
	wave := fmt.Sprintf(`{"window": {"notBefore": %q, "notAfter": %q}, "maxInFlight": 1, "order": [%q, %q]}`,
		now.Add(-waveLead).Format(time.RFC3339), now.Add(waveWindow).Format(time.RFC3339), order[0], order[1])
	if err := e.waveCreate(ctx, r, "MigrationWave", resWave, w.wave, wave); err != nil {
		return err
	}
	if _, err := e.waveReady(ctx, r, resPlan, w.plan); err != nil {
		return err
	}
	cutover := now.Format(time.RFC3339)
	for _, m := range w.members {
		spec := fmt.Sprintf(`{"plan": %q, "vms": [%q], "cutover": %q, "wave": %q}`, w.plan, m.vm, cutover, w.wave)
		if err := e.waveCreate(ctx, r, "Migration", resMigration, m.name, spec); err != nil {
			return err
		}
		w.created++
	}
	o, err := e.waveReady(ctx, r, resWave, w.wave)
	ev["counts"] = o.Get("status", "counts")
	return err
}

// waveCreate creates one object of the migration group in the namespace and
// registers its removal at the end of the run.
func (e migrationEnv) waveCreate(ctx context.Context, r kube.Region, kind, resource, name, spec string) error {
	doc := fmt.Sprintf(`{"apiVersion": "migration.openova.io/v1alpha1", "kind": %q,
	  "metadata": {"name": %q, "namespace": %q}, "spec": %s}`, kind, name, migrationNS, spec)
	if _, err := e.run(ctx, r, doc, "", "create", "-f", "-"); err != nil {
		return fmt.Errorf("create %s %s: %w", kind, name, err)
	}
	e.atEnd(migrationWaveID, kind+" "+name+" of this run is removed", r, migrationNS, resource, name)
	return nil
}

// waveReady waits for an object of the namespace to be Ready and returns what
// it read last.
func (e migrationEnv) waveReady(ctx context.Context, r kube.Region, resource, name string) (kube.Object, error) {
	var last kube.Object
	err := e.waitFor(ctx, migrationReadyWait, resource+" "+name+" Ready", func() (bool, string, error) {
		o, ok, err := e.get(ctx, r, migrationNS, resource, name)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "absent", nil
		}
		last = o
		ready, state := condition(o, "Ready")
		return ready, state, nil
	})
	return last, err
}

// waveInOrder reads both Migrations until they are Landed and fails as soon as
// the machine of the second has begun while the machine of the first has not
// landed. Then the downtime of the second must not begin before the first
// landed.
func (e migrationEnv) waveInOrder(ctx context.Context, r kube.Region, w *waveRun, ev Evidence) error {
	first, second := w.members[0].name, w.members[1].name
	var got [2]kube.Object
	err := e.waitFor(ctx, 2*migrationLandWait, "the Migrations of wave "+w.wave+" Landed one after the other", func() (bool, string, error) {
		var phases, states [2]string
		for i, m := range w.members {
			o, ok, err := e.get(ctx, r, migrationNS, resMigration, m.name)
			if err != nil {
				return false, "", err
			}
			if !ok {
				return false, "", fmt.Errorf("the Migration %s is gone", m.name)
			}
			got[i] = o
			phases[i], states[i] = migrationPhase(o)
			if migrationEnded(phases[i]) {
				return false, "", fmt.Errorf("the Migration %s ended: %s", m.name, states[i])
			}
		}
		state := first + ": " + states[0] + "; " + second + ": " + states[1]
		if a, b := waveMachinePhase(got[0]), waveMachinePhase(got[1]); waveBegun[b] && a != "Landed" {
			return false, state, fmt.Errorf("the machine of %s, second in the order, is at %s while the machine of %s, first in the order, is at %s",
				second, b, first, nonEmpty(a, "no phase"))
		}
		return phases[0] == "Landed" && phases[1] == "Landed", state, nil
	})
	if err != nil {
		return err
	}
	landed, err := waveTime(got[0], "phaseSince")
	if err != nil {
		return err
	}
	begun, err := waveTime(got[1], "downtime", "startedAt")
	if err != nil {
		return err
	}
	ev["first_landed_at"], ev["second_began_at"] = landed.Format(time.RFC3339), begun.Format(time.RFC3339)
	if begun.Before(landed) {
		return fmt.Errorf("the machine of %s began its cutover at %s, before the machine of %s landed at %s",
			second, begun.Format(time.RFC3339), first, landed.Format(time.RFC3339))
	}
	return nil
}

// waveMachinePhase is the phase of the one machine of a Migration.
func waveMachinePhase(m kube.Object) string {
	if vms := m.Objects("status", "vms"); len(vms) > 0 {
		return vms[0].Str("phase")
	}
	return ""
}

// waveTime is a time the one machine of a Migration records at path.
func waveTime(m kube.Object, path ...string) (time.Time, error) {
	vms := m.Objects("status", "vms")
	if len(vms) == 0 {
		return time.Time{}, fmt.Errorf("the Migration %s records no machine", m.Name())
	}
	field := strings.Join(path, ".")
	s := vms[0].Str(path...)
	if s == "" {
		return time.Time{}, fmt.Errorf("the machine of %s records no %s", m.Name(), field)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("the machine of %s records %s %q: %w", m.Name(), field, s, err)
	}
	return t, nil
}

// waveRollback asks for the rollback of every Migration the run created and
// waits for each to end RolledBack, or Canceled when its machine never
// began its cutover.
func (e migrationEnv) waveRollback(ctx context.Context, r kube.Region, w *waveRun, ev Evidence) error {
	patch := `{"spec": {"rollback": {"requested": true, "reason": "acceptance MIG-G10 rolls the machines of the wave back"}}}`
	ended := map[string]string{}
	ev["ended"] = ended
	var errs []error
	for _, m := range w.members[:w.created] {
		if _, err := e.run(ctx, r, "", migrationNS, "patch", resMigration, m.name, "--type", "merge", "-p", patch); err != nil {
			errs = append(errs, err)
			continue
		}
		err := e.waitFor(ctx, migrationLandWait, "Migration "+m.name+" RolledBack or Canceled", func() (bool, string, error) {
			o, ok, err := e.get(ctx, r, migrationNS, resMigration, m.name)
			if err != nil {
				return false, "", err
			}
			if !ok {
				return false, "absent", nil
			}
			phase, state := migrationPhase(o)
			ended[m.name] = phase
			switch {
			case phase == "RolledBack" || phase == "Canceled":
				return true, state, nil
			case migrationEnded(phase):
				return false, state, errors.New(state)
			}
			return false, state, nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
