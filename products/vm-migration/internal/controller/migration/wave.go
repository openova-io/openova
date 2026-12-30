package migration

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// defaultMaxInFlight is the limit of a wave that names none.
const defaultMaxInFlight = 5

// waveSlots is what the wave of a Migration lets its cutover begin in one
// pass. A Migration without a wave is open; a wave that is closed, or whose
// turn has not come for this Migration, holds every group.
type waveSlots struct {
	open, hold bool
	// retry is when to look again at a held or refused group; zero is never.
	retry time.Duration
	max   int
	free  int
}

// take admits a group of n machines and counts them in flight. A group larger
// than the limit goes alone, when nothing else of the wave is in flight.
func (s *waveSlots) take(n int) bool {
	switch {
	case s.open:
		return true
	case s.hold:
		return false
	case n > s.free && s.free != s.max:
		s.retry = waitPoll
		return false
	}
	s.free -= n
	return true
}

// slots reads the wave of the Migration and the other Migrations of it.
func (p *pass) slots(ctx context.Context) (*waveSlots, error) {
	name := p.mig.Spec.Wave
	if name == "" {
		return &waveSlots{open: true}, nil
	}
	w := &migrationv1alpha1.MigrationWave{}
	if err := p.r.Reader.Get(ctx, types.NamespacedName{Namespace: p.mig.Namespace, Name: name}, w); err != nil {
		if notFound(err) {
			return &waveSlots{hold: true, retry: waitPoll}, nil
		}
		return nil, fmt.Errorf("reading the wave %s: %w", name, err)
	}
	switch {
	case w.DeletionTimestamp != nil:
		return &waveSlots{hold: true, retry: waitPoll}, nil
	case p.now.Before(&w.Spec.Window.NotBefore):
		return &waveSlots{hold: true, retry: w.Spec.Window.NotBefore.Sub(p.now.Time)}, nil
	case !p.now.Before(&w.Spec.Window.NotAfter):
		// The window is missed; the wave reports it and a new window lets
		// the cutover begin again.
		return &waveSlots{hold: true}, nil
	}
	list := &migrationv1alpha1.MigrationList{}
	if err := p.r.Reader.List(ctx, list, client.InNamespace(p.mig.Namespace)); err != nil {
		return nil, fmt.Errorf("listing the migrations of the wave %s: %w", name, err)
	}
	inFlight := flying(p.mig)
	self := rank(w, p.mig.Name)
	for i := range list.Items {
		o := &list.Items[i]
		if o.Name == p.mig.Name || o.Spec.Wave != name || o.DeletionTimestamp != nil {
			continue
		}
		inFlight += flying(o)
		if before(rank(w, o.Name), o.Name, self, p.mig.Name) && unbegun(o) {
			return &waveSlots{hold: true, retry: waitPoll}, nil
		}
	}
	limit := int(w.Spec.MaxInFlight)
	if limit < 1 {
		limit = defaultMaxInFlight
	}
	return &waveSlots{max: limit, free: limit - inFlight}, nil
}

// flying counts the machines of a Migration that are cutting over.
func flying(mig *migrationv1alpha1.Migration) int {
	n := 0
	for i := range mig.Status.VMs {
		if cuttingOver(mig.Status.VMs[i].Phase) {
			n++
		}
	}
	return n
}

// unbegun says a Migration still has a machine waiting for its cutover: one
// it never reported, or one whose source was never fenced and stays in its
// plan. A rehearsal or a Migration that no longer moves holds no one.
func unbegun(mig *migrationv1alpha1.Migration) bool {
	if mig.Spec.Rehearsal || !stillActive(mig) {
		return false
	}
	if len(mig.Status.VMs) == 0 {
		return true
	}
	return slices.ContainsFunc(mig.Status.VMs, func(m migrationv1alpha1.MachineStatus) bool {
		return beforeFence(m.Phase) && !toCancel(mig, &m)
	})
}

// rank is the place of a Migration in the order of its wave; one the order
// does not name goes after every named one.
func rank(w *migrationv1alpha1.MigrationWave, name string) int {
	if i := slices.Index(w.Spec.Order, migrationv1alpha1.WaveMember(name)); i >= 0 {
		return i
	}
	return len(w.Spec.Order)
}

// before says the first Migration goes before the second; the name breaks a
// tie.
func before(rankA int, nameA string, rankB int, nameB string) bool {
	if rankA != rankB {
		return rankA < rankB
	}
	return nameA < nameB
}

// migrationsOfWave maps a MigrationWave to the Migrations that join it.
func (r *MigrationReconciler) migrationsOfWave(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &migrationv1alpha1.MigrationList{}
	if err := r.Client.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing the migrations of a wave", "wave", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for _, m := range list.Items {
		if m.Spec.Wave == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: m.Namespace, Name: m.Name}})
		}
	}
	return requests
}
