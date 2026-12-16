package operations

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// The reasons of the condition Ready of a MaintenanceWindow.
const (
	ReasonValid = "Valid"
)

// windowHorizon is how far NextChange looks ahead. A window whose state does not change
// in that time has no next change.
const windowHorizon = 400 * 24 * time.Hour

// weekdays maps the day names of a span to the days of Go.
var weekdays = map[string]time.Weekday{
	"mo": time.Monday, "tu": time.Tuesday, "we": time.Wednesday, "th": time.Thursday,
	"fr": time.Friday, "sa": time.Saturday, "su": time.Sunday,
}

// span is one span of a window, read.
type span struct {
	days         [7]bool
	hour, minute int
	length       time.Duration
}

// window is a MaintenanceWindow, read: its location, spans and freezes.
type window struct {
	loc     *time.Location
	spans   []span
	freezes []v1alpha1.Freeze
}

// interval is one opening of a span: [from, to).
type interval struct{ from, to time.Time }

// readWindow reads a MaintenanceWindow. It fails on a time zone the host does not know
// and on a span the definition would refuse.
func readWindow(w *v1alpha1.MaintenanceWindow) (*window, error) {
	loc, err := time.LoadLocation(w.Spec.TimeZone)
	if err != nil || w.Spec.TimeZone == "" || w.Spec.TimeZone == "Local" {
		return nil, fmt.Errorf("the time zone %q is not known", w.Spec.TimeZone)
	}
	if len(w.Spec.Spans) == 0 {
		return nil, errors.New("the window has no span")
	}
	out := &window{loc: loc, freezes: w.Spec.Freezes}
	for i, s := range w.Spec.Spans {
		var r span
		for _, d := range s.Days {
			wd, ok := weekdays[d]
			if !ok {
				return nil, fmt.Errorf("span %d: the day %q is not known", i, d)
			}
			r.days[wd] = true
		}
		if len(s.Start) != 5 || s.Start[2] != ':' {
			return nil, fmt.Errorf("span %d: the start %q is not HH:MM", i, s.Start)
		}
		h, herr := strconv.Atoi(s.Start[:2])
		m, merr := strconv.Atoi(s.Start[3:])
		if herr != nil || merr != nil || h > 23 || m > 59 || h < 0 || m < 0 {
			return nil, fmt.Errorf("span %d: the start %q is not HH:MM", i, s.Start)
		}
		r.hour, r.minute = h, m
		d, err := time.ParseDuration(s.Duration)
		if err != nil || d < 30*time.Minute || d > 24*time.Hour {
			return nil, fmt.Errorf("span %d: the duration %q is not from 30m to 24h", i, s.Duration)
		}
		r.length = d
		out.spans = append(out.spans, r)
	}
	return out, nil
}

// CheckWindow is what makes a MaintenanceWindow invalid to the window and
// patch controllers: the error readWindow returns, nil when they can read it.
// A route that accepts a window calls it, so the rule has one implementation.
func CheckWindow(w *v1alpha1.MaintenanceWindow) error {
	_, err := readWindow(w)
	return err
}

// opening is the instant span s opens on the local day of noon: the local start, or, when
// a change to daylight-saving time skips it, the instant of the change.
func (w *window) opening(s span, noon time.Time) time.Time {
	y, mo, d := noon.Date()
	at := time.Date(y, mo, d, s.hour, s.minute, 0, 0, w.loc)
	want := time.Date(y, mo, d, s.hour, s.minute, 0, 0, time.UTC)
	got := time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	switch from, to := at.ZoneBounds(); {
	case got.After(want) && !from.IsZero():
		return from
	case got.Before(want) && !to.IsZero():
		return to
	}
	return at
}

// openings are the openings of all spans that open on the local days from first to last
// days after the local day of t, sorted by start.
func (w *window) openings(t time.Time, first, last int) []interval {
	y, mo, d := t.In(w.loc).Date()
	var out []interval
	for off := first; off <= last; off++ {
		noon := time.Date(y, mo, d+off, 12, 0, 0, 0, w.loc)
		for _, s := range w.spans {
			if s.days[noon.Weekday()] {
				from := w.opening(s, noon)
				out = append(out, interval{from, from.Add(s.length)})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].from.Before(out[j].from) })
	return out
}

// frozen is the end of the latest freeze that holds at t, chained through freezes that
// overlap; zero when no freeze holds at t.
func (w *window) frozen(t time.Time) time.Time {
	var end time.Time
	for at := t; ; {
		moved := false
		for _, f := range w.freezes {
			if !at.Before(f.From.Time) && at.Before(f.To.Time) && f.To.After(end) {
				end, moved = f.To.Time, true
			}
		}
		if !moved {
			return end
		}
		at = end
	}
}

// spanOpen reports whether a span is open at t. A span lasts at most a day, so it opened
// on the local day of t or on one of the two days before.
func (w *window) spanOpen(t time.Time) bool {
	for _, o := range w.openings(t, -2, 0) {
		if !t.Before(o.from) && t.Before(o.to) {
			return true
		}
	}
	return false
}

func (w *window) open(t time.Time) bool { return w.spanOpen(t) && w.frozen(t).IsZero() }

// next is the first boundary after t at which the state of the window may change: the
// start or the end of an opening, or the start or the end of a freeze.
func (w *window) next(t time.Time) time.Time {
	var best time.Time
	take := func(c time.Time) {
		if c.After(t) && (best.IsZero() || c.Before(best)) {
			best = c
		}
	}
	for _, o := range w.openings(t, -2, 8) {
		take(o.from)
		take(o.to)
	}
	for _, f := range w.freezes {
		take(f.From.Time)
		take(f.To.Time)
	}
	return best
}

// IsOpen reports whether the window is open at t: a span is open in the window's time
// zone and no freeze holds. A freeze holds from its from until before its to. A window
// that cannot be read, such as one with a time zone the host does not know, is closed.
func IsOpen(w *v1alpha1.MaintenanceWindow, t time.Time) bool {
	r, err := readWindow(w)
	return err == nil && r.open(t)
}

// NextChange is the first instant after t at which IsOpen gives the other answer. It is
// zero when the window cannot be read or its state does not change in the next 400
// days.
func NextChange(w *v1alpha1.MaintenanceWindow, t time.Time) time.Time {
	r, err := readWindow(w)
	if err != nil {
		return time.Time{}
	}
	state, limit := r.open(t), t.Add(windowHorizon)
	for at := t; at.Before(limit); {
		if !state {
			if end := r.frozen(at); !end.IsZero() && end.After(at) {
				if r.open(end) {
					return end
				}
				at = end
				continue
			}
		}
		c := r.next(at)
		if c.IsZero() {
			return time.Time{}
		}
		if r.open(c) != state {
			return c
		}
		at = c
	}
	return time.Time{}
}

// OpenedAt is the instant the window last opened before or at t: the start of the open
// stretch that holds t. Zero when the window is closed at t or cannot be read.
func OpenedAt(w *v1alpha1.MaintenanceWindow, t time.Time) time.Time {
	r, err := readWindow(w)
	if err != nil || !r.open(t) {
		return time.Time{}
	}
	var marks []time.Time
	for _, o := range r.openings(t, -3, 0) {
		marks = append(marks, o.from, o.to)
	}
	for _, f := range r.freezes {
		marks = append(marks, f.From.Time, f.To.Time)
	}
	sort.Slice(marks, func(i, j int) bool { return marks[i].After(marks[j]) })
	var last time.Time
	for _, c := range marks {
		if c.After(t) {
			continue
		}
		last = c
		if !r.open(c.Add(-time.Nanosecond)) {
			return c
		}
	}
	return last
}

// MaintenanceWindowReconciler keeps the status of each MaintenanceWindow: whether it is
// open and when it changes next. It arms one timer per window, at NextChange; the patch
// controllers watch the window and act when the status changes.
type MaintenanceWindowReconciler struct {
	Client client.Client
	Now    func() time.Time
}

// SetupWithManager registers the reconciler with the manager.
func (r *MaintenanceWindowReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("maintenance-window").
		For(newObject(v1alpha1.MaintenanceWindowKind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

func (r *MaintenanceWindowReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile writes the status of one window and requeues at its next change, or after a
// day when there is none.
func (r *MaintenanceWindowReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MaintenanceWindowKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	w, err := v1alpha1.MaintenanceWindowFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := r.now()
	before := w.Status
	before.Conditions = append([]metav1.Condition(nil), w.Status.Conditions...)
	cond := metav1.Condition{Type: ConditionReady, Status: metav1.ConditionTrue, Reason: ReasonValid, Message: "the window is read", ObservedGeneration: w.Generation}
	w.Status.Open, w.Status.NextOpen, w.Status.NextClose = false, nil, nil
	if _, rerr := readWindow(w); rerr != nil {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, ReasonInvalidSpec, rerr.Error()
	} else {
		w.Status.Open = IsOpen(w, now)
		if c := NextChange(w, now); !c.IsZero() {
			mt := metav1.NewTime(c.UTC().Truncate(time.Second))
			if w.Status.Open {
				w.Status.NextClose = &mt
			} else {
				w.Status.NextOpen = &mt
			}
		}
	}
	meta.SetStatusCondition(&w.Status.Conditions, cond)
	if !reflect.DeepEqual(before, w.Status) {
		out, err := v1alpha1.MaintenanceWindowToUnstructured(w)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Status().Update(ctx, out); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: untilChange(w, now)}, nil
}

// untilChange is the time from now until the window's next change, at least a second, or
// a day when there is none.
func untilChange(w *v1alpha1.MaintenanceWindow, now time.Time) time.Duration {
	c := NextChange(w, now)
	if c.IsZero() {
		return 24 * time.Hour
	}
	return max(c.Sub(now), time.Second)
}

// windowOf reads the MaintenanceWindow name in namespace ns; nil when it does not exist.
func windowOf(ctx context.Context, c client.Reader, ns, name string) (*v1alpha1.MaintenanceWindow, error) {
	u := newObject(v1alpha1.MaintenanceWindowKind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return v1alpha1.MaintenanceWindowFromUnstructured(u)
}
