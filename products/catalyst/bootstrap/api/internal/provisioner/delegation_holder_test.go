package provisioner

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// holderRun is a delegation under test: whether its deployment is being
// installed, whether its name servers answer, and what the run left behind.
type holderRun struct {
	installing, answers atomic.Bool
	mu                  sync.Mutex
	reasons, events     []string
	kept                []string
}

// newHolderRun sets a short deadline and a probe that fails until r.answers.
func newHolderRun(t *testing.T, deadline time.Duration) *holderRun {
	t.Helper()
	r := &holderRun{}
	probe, limit, every := DelegationProbe, DelegationDeadline, DelegationEvery
	DelegationDeadline, DelegationEvery = deadline, 5*time.Millisecond
	DelegationProbe = func(context.Context, string, string, string) error {
		if r.answers.Load() {
			return nil
		}
		return errors.New("no answer")
	}
	t.Cleanup(func() { DelegationProbe, DelegationDeadline, DelegationEvery = probe, limit, every })
	return r
}

func (r *holderRun) add(to *[]string, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*to = append(*to, text)
}

func (r *holderRun) got() (reasons, events, kept []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.reasons...), append([]string{}, r.events...), append([]string{}, r.kept...)
}

func (r *holderRun) holder() DelegationHolder {
	return DelegationHolder{Installing: r.installing.Load, Reason: func(zone, text string) { r.add(&r.reasons, zone+"="+text) }}
}

func (r *holderRun) emit(ev Event)       { r.add(&r.events, ev.Level+": "+ev.Message) }
func (r *holderRun) written(zone string) { r.add(&r.kept, zone) }

// start starts the delegation of the Sovereign's zone, or of one pool zone.
func (r *holderRun) start(pool bool) string {
	if pool {
		StartPoolZoneDelegation(&fakeRegistrar{}, OrgNames{Local: true, PoolZones: []string{"omani.homes"}}, poolDomains(),
			&Result{SovereignFQDN: "sov.zone.test", NameServers: startServers()}, r.holder(), r.emit, r.written)
		return "omani.homes"
	}
	StartDelegation(&fakeZones{hosted: map[string]bool{"zone.test.": true}}, delegate,
		&Result{SovereignFQDN: "sov.zone.test", NameServers: startServers()}, r.holder(), r.emit, r.written)
	return "sov.zone.test"
}

// While the deployment is being installed its delegation goes on past the
// deadline, and is written when the name servers answer at last.
func TestADelegationGoesOnWhileItsDeploymentIsBeingInstalled(t *testing.T) {
	for name, pool := range map[string]bool{"the zone": false, "a pool zone": true} {
		t.Run(name, func(t *testing.T) {
			r := newHolderRun(t, 60*time.Millisecond)
			r.installing.Store(true)
			zone := r.start(pool)
			time.Sleep(400 * time.Millisecond)
			r.answers.Store(true)
			waitForNoRun(t, zone)
			reasons, events, kept := r.got()
			if len(kept) != 1 {
				t.Fatalf("written %q, events %q; want the write once the name servers answered", kept, events)
			}
			for _, reason := range reasons {
				if !strings.HasSuffix(reason, "=") {
					t.Errorf("a written delegation left the reason %q", reason)
				}
			}
		})
	}
}

// Once the deployment is no longer being installed the run stops after the
// deadline and leaves one plain reason, on the deployment and in an event.
func TestADelegationThatStopsLeavesItsReason(t *testing.T) {
	for name, pool := range map[string]bool{"the zone": false, "a pool zone": true} {
		t.Run(name, func(t *testing.T) {
			r := newHolderRun(t, 60*time.Millisecond)
			zone := r.start(pool)
			waitForNoRun(t, zone)
			reasons, events, kept := r.got()
			if len(kept) != 0 || len(reasons) != 1 || len(events) == 0 {
				t.Fatalf("written %q, reasons %q, events %q; want one reason", kept, reasons, events)
			}
			for _, want := range []string{"the delegation of " + zone, "was not written before the deadline", "no answer", "the parent has stopped trying", "a retry of the deployment"} {
				if !strings.Contains(reasons[0], want) {
					t.Errorf("the reason %q does not say %q", reasons[0], want)
				}
			}
			if last := events[len(events)-1]; !strings.HasPrefix(last, "error: ") || !strings.HasSuffix(reasons[0], strings.TrimPrefix(last, "error: ")) {
				t.Errorf("last event %q, reason %q; want the same text", last, reasons[0])
			}
		})
	}
}

// A run that is stopped on purpose (a wipe) did not give up: no reason, no error.
func TestAStoppedDelegationLeavesNoReason(t *testing.T) {
	r := newHolderRun(t, time.Minute)
	zone := r.start(false)
	time.Sleep(50 * time.Millisecond)
	StopDelegation(zone)
	waitForNoRun(t, zone)
	reasons, events, _ := r.got()
	if len(reasons) != 0 || strings.Contains(strings.Join(events, "|"), "error: ") {
		t.Fatalf("reasons %q, events %q; want neither a reason nor an error", reasons, events)
	}
}

// An error of the parent's PowerDNS says nothing about the zone: it is asked again.
func TestADelegationAsksTheParentsPowerDNSAgainAfterAnError(t *testing.T) {
	r := newHolderRun(t, time.Minute)
	r.answers.Store(true)
	z := &fakeZones{hosted: map[string]bool{"zone.test.": true}, existErr: []error{errors.New("status 503"), errors.New("status 503")}}
	StartDelegation(z, delegate, &Result{SovereignFQDN: "sov.zone.test", NameServers: startServers()}, r.holder(), r.emit, r.written)
	waitForNoRun(t, "sov.zone.test")
	_, events, kept := r.got()
	if !reflect.DeepEqual(kept, []string{"zone.test."}) || !strings.Contains(strings.Join(events, "|"), "waits for the parent's PowerDNS") {
		t.Fatalf("written %q, events %q; want the write after the two errors, which are said", kept, events)
	}
}

func TestWithDelegationReasonKeepsOneReasonPerZoneAndEveryOtherText(t *testing.T) {
	a, a2, b := "the delegation of a.test was not written: x", "the delegation of a.test. waits: y", "the delegation of sub.a.test was not written: z"
	for _, c := range []struct{ have, zone, text, want string }{
		{"", "a.test", a, a},
		{"the watch failed", "a.test.", a, "the watch failed | " + a},
		{"the watch failed | " + a + " | " + b, "a.test", a2, "the watch failed | " + b + " | " + a2},
		{"the watch failed | " + a2, "a.test", "", "the watch failed"},
		{b, "a.test", "", b},
	} {
		if got := WithDelegationReason(c.have, c.zone, c.text); got != c.want {
			t.Errorf("WithDelegationReason(%q, %q, %q) = %q, want %q", c.have, c.zone, c.text, got, c.want)
		}
	}
}
