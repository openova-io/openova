package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// The publisher of the controller is a Publisher.
var _ Publisher = (*natsbus.Publisher)(nil)

// counting records every envelope it is given and fails when err is set.
type counting struct {
	sent []natsbus.CloudEvent
	err  error
}

func (c *counting) SendCloudEvent(_ context.Context, ce natsbus.CloudEvent) error {
	if c.err != nil {
		return c.err
	}
	c.sent = append(c.sent, ce)
	return nil
}

var origin = Origin{SovereignFQDN: "sov.example.test", WriterRegion: "region-a", Organization: "acme"}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func landed(t *testing.T) PhaseEvent {
	return PhaseEvent{
		Origin:    origin,
		Migration: "app-tier-1-run1",
		Plan:      "app-tier-1",
		VMID:      "vm-4711",
		VMName:    "app01",
		From:      v1alpha1.MachinePhaseValidating,
		To:        v1alpha1.MachinePhaseLanded,
		At:        at(t, "2026-12-05T21:14:09Z").In(time.FixedZone("Muscat", 4*3600)),
		Downtime:  742*time.Second + 600*time.Millisecond,
		ServerID:  "srv-0f3a",
	}
}

func overdue(t *testing.T) AlertEvent {
	return AlertEvent{
		Origin: origin,
		Kind:   AlertSyncLagging,
		Object: ObjectRef{Kind: "Migration", Name: "app-tier-1-run1"},
		VMID:   "vm-4711",
		Since:  at(t, "2026-12-05T18:00:00Z"),
		Detail: "newest good cycle is 97 minutes old; limit 90",
	}
}

// only returns the one envelope c holds.
func only(t *testing.T, c *counting) natsbus.CloudEvent {
	t.Helper()
	if len(c.sent) != 1 {
		t.Fatalf("published %d envelopes, want 1", len(c.sent))
	}
	return c.sent[0]
}

func checkEnvelope(t *testing.T, ce natsbus.CloudEvent, subject string) {
	t.Helper()
	if ce.SpecVersion != "1.0" || ce.Type != "io.openova."+subject || ce.DataContentType != "application/json" {
		t.Errorf("envelope = %s %s %s, want 1.0 io.openova.%s application/json", ce.SpecVersion, ce.Type, ce.DataContentType, subject)
	}
	if ce.Source != "vm-migration-controller/sov.example.test/region-a" {
		t.Errorf("source = %q", ce.Source)
	}
	if ce.Subject != "acme" {
		t.Errorf("subject = %q, want the Organization acme", ce.Subject)
	}
	if len(ce.ID) != 26 || ce.Time.IsZero() {
		t.Errorf("id %q and time %s: want a ULID and a time", ce.ID, ce.Time)
	}
}

func TestPhaseChangedPublishesTheLandedExample(t *testing.T) {
	c := &counting{}
	if err := PhaseChanged(context.Background(), c, landed(t)); err != nil {
		t.Fatal(err)
	}
	ce := only(t, c)
	// The subject is written out: it is the name C3 registers, not whatever
	// the constant holds.
	checkEnvelope(t, ce, "catalyst.migration.vm_phase_changed.v1")
	want := `{"migration":"app-tier-1-run1","plan":"app-tier-1","vmId":"vm-4711","vmName":"app01","from":"Validating","to":"Landed","at":"2026-12-05T21:14:09Z","rehearsal":false,"downtimeSeconds":742,"serverId":"srv-0f3a"}`
	if string(ce.Data) != want {
		t.Errorf("data =\n%s\nwant\n%s", ce.Data, want)
	}
}

func TestPhaseChangedFieldsFollowTheNewPhase(t *testing.T) {
	cases := []struct {
		name string
		edit func(e *PhaseEvent)
		want string
	}{
		{"first phase of a rehearsal", func(e *PhaseEvent) {
			e.From, e.To, e.Rehearsal = "", v1alpha1.MachinePhaseValidating, true
		}, `{"migration":"app-tier-1-run1","plan":"app-tier-1","vmId":"vm-4711","vmName":"app01","from":"","to":"Validating","at":"2026-12-05T21:14:09Z","rehearsal":true}`},
		{"rolled back with no downtime", func(e *PhaseEvent) {
			e.From, e.To, e.Downtime = v1alpha1.MachinePhaseLanded, v1alpha1.MachinePhaseRolledBack, 0
		}, `{"migration":"app-tier-1-run1","plan":"app-tier-1","vmId":"vm-4711","vmName":"app01","from":"Landed","to":"RolledBack","at":"2026-12-05T21:14:09Z","rehearsal":false,"downtimeSeconds":0}`},
		{"failed", func(e *PhaseEvent) {
			e.To, e.Reason = v1alpha1.MachinePhaseFailed, "the copy of disk 0 failed"
		}, `{"migration":"app-tier-1-run1","plan":"app-tier-1","vmId":"vm-4711","vmName":"app01","from":"Validating","to":"Failed","at":"2026-12-05T21:14:09Z","rehearsal":false,"reason":"the copy of disk 0 failed"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := landed(t)
			tc.edit(&e)
			c := &counting{}
			if err := PhaseChanged(context.Background(), c, e); err != nil {
				t.Fatal(err)
			}
			if got := string(only(t, c).Data); got != tc.want {
				t.Errorf("data =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

func TestPhaseChangedRefusesAnIncompleteChange(t *testing.T) {
	cases := map[string]func(e *PhaseEvent){
		"no migration":           func(e *PhaseEvent) { e.Migration = "" },
		"no plan":                func(e *PhaseEvent) { e.Plan = "" },
		"no machine identifier":  func(e *PhaseEvent) { e.VMID = "" },
		"no machine name":        func(e *PhaseEvent) { e.VMName = "" },
		"no new phase":           func(e *PhaseEvent) { e.To = "" },
		"no time":                func(e *PhaseEvent) { e.At = time.Time{} },
		"landed with no server":  func(e *PhaseEvent) { e.ServerID = "" },
		"negative downtime":      func(e *PhaseEvent) { e.Downtime = -time.Second },
		"failed with no reason":  func(e *PhaseEvent) { e.To = v1alpha1.MachinePhaseFailed },
		"no Organization":        func(e *PhaseEvent) { e.Origin.Organization = "" },
		"no Sovereign FQDN":      func(e *PhaseEvent) { e.Origin.SovereignFQDN = "" },
		"no writer region":       func(e *PhaseEvent) { e.Origin.WriterRegion = "" },
		"rolled back, negative":  func(e *PhaseEvent) { e.To, e.Downtime = v1alpha1.MachinePhaseRolledBack, -time.Second },
		"failed, empty reason":   func(e *PhaseEvent) { e.To, e.Reason = v1alpha1.MachinePhaseFailed, "" },
		"landed, only a reason":  func(e *PhaseEvent) { e.ServerID, e.Reason = "", "done" },
		"no machine at all":      func(e *PhaseEvent) { e.VMID, e.VMName = "", "" },
		"empty origin":           func(e *PhaseEvent) { e.Origin = Origin{} },
		"zero time in a rollout": func(e *PhaseEvent) { e.To, e.At = v1alpha1.MachinePhaseRolledBack, time.Time{} },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			e := landed(t)
			edit(&e)
			c := &counting{}
			if err := PhaseChanged(context.Background(), c, e); err == nil {
				t.Fatal("no error")
			}
			if len(c.sent) != 0 {
				t.Errorf("published %d envelopes, want none", len(c.sent))
			}
		})
	}
}

func TestAlertPublishesTheSyncLaggingExample(t *testing.T) {
	c := &counting{}
	if err := Alert(context.Background(), c, overdue(t)); err != nil {
		t.Fatal(err)
	}
	ce := only(t, c)
	checkEnvelope(t, ce, "catalyst.migration.alert.v1")
	want := `{"kind":"SyncLagging","object":{"kind":"Migration","name":"app-tier-1-run1"},"vmId":"vm-4711","since":"2026-12-05T18:00:00Z","detail":"newest good cycle is 97 minutes old; limit 90"}`
	if string(ce.Data) != want {
		t.Errorf("data =\n%s\nwant\n%s", ce.Data, want)
	}
}

func TestAlertLeavesOutAnEmptyMachineAndCutsALongDetail(t *testing.T) {
	a := overdue(t)
	a.Kind, a.VMID = AlertTunnelDown, ""
	a.Detail = strings.Repeat("é", MaxDetail+20)
	c := &counting{}
	if err := Alert(context.Background(), c, a); err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"TunnelDown","object":{"kind":"Migration","name":"app-tier-1-run1"},"since":"2026-12-05T18:00:00Z","detail":"` + strings.Repeat("é", MaxDetail) + `"}`
	if got := string(only(t, c).Data); got != want {
		t.Errorf("data =\n%s\nwant\n%s", got, want)
	}
}

func TestAlertKeepsADetailOfExactlyTheLimit(t *testing.T) {
	a := overdue(t)
	a.Detail = strings.Repeat("x", MaxDetail)
	if d, err := alertData(a); err != nil || d.Detail != a.Detail {
		t.Fatalf("detail of %d characters became %d characters (%v)", MaxDetail, len(d.Detail), err)
	}
}

func TestAlertAcceptsEveryKind(t *testing.T) {
	for _, kind := range []string{AlertSyncLagging, AlertExtensionOverdue, AlertTunnelDown, AlertSnapshotLeftBehind} {
		a := overdue(t)
		a.Kind = kind
		if _, err := alertData(a); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestAlertRefusesAnIncompleteAlert(t *testing.T) {
	cases := map[string]func(a *AlertEvent){
		"unknown kind":    func(a *AlertEvent) { a.Kind = "DiskFull" },
		"no object kind":  func(a *AlertEvent) { a.Object.Kind = "" },
		"no object name":  func(a *AlertEvent) { a.Object.Name = "" },
		"no since":        func(a *AlertEvent) { a.Since = time.Time{} },
		"no detail":       func(a *AlertEvent) { a.Detail = "" },
		"no Organization": func(a *AlertEvent) { a.Origin.Organization = "" },
		"no region":       func(a *AlertEvent) { a.Origin.WriterRegion = "" },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			a := overdue(t)
			edit(&a)
			c := &counting{}
			if err := Alert(context.Background(), c, a); err == nil {
				t.Fatal("no error")
			}
			if len(c.sent) != 0 {
				t.Errorf("published %d envelopes, want none", len(c.sent))
			}
		})
	}
}

func TestAPublisherErrorIsReturned(t *testing.T) {
	boom := errors.New("no acknowledgement")
	c := &counting{err: boom}
	if err := PhaseChanged(context.Background(), c, landed(t)); !errors.Is(err, boom) {
		t.Errorf("phase change: %v, want %v", err, boom)
	}
	if err := Alert(context.Background(), c, overdue(t)); !errors.Is(err, boom) {
		t.Errorf("alert: %v, want %v", err, boom)
	}
}

func TestSourceNeedsBothParts(t *testing.T) {
	if s, err := Source("sov.example.test", "region-b"); err != nil || s != "vm-migration-controller/sov.example.test/region-b" {
		t.Errorf("Source = %q, %v", s, err)
	}
	for _, p := range [][2]string{{"", "region-b"}, {"sov.example.test", ""}} {
		if _, err := Source(p[0], p[1]); err == nil {
			t.Errorf("Source(%q, %q): no error", p[0], p[1])
		}
	}
}
