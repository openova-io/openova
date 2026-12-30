// Package events builds and sends the two events the migration controller
// publishes on the stream CATALYST_ORG (contract C3,
// docs/contracts/C3-event-subjects.yaml): a machine of a migration changed
// phase, and an alert about a migration is raised.
//
// Both use the CloudEvents envelope. The source attribute is
// vm-migration-controller/<sovereign-fqdn>/<writer-region> and the subject
// attribute is the slug of the Organization that owns the plan.
package events

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// The two subjects of the migration controller.
const (
	SubjectPhaseChanged = "catalyst.migration.vm_phase_changed.v1"
	SubjectAlert        = "catalyst.migration.alert.v1"
)

// The kinds of an alert.
const (
	AlertSyncLagging        = "SyncLagging"
	AlertExtensionOverdue   = "ExtensionOverdue"
	AlertTunnelDown         = "TunnelDown"
	AlertSnapshotLeftBehind = "SnapshotLeftBehind"
)

// MaxDetail is the length limit of an alert's detail, in characters.
const MaxDetail = 300

// Publisher sends one envelope and returns after the stream acknowledged it.
// *natsbus.Publisher is the Publisher of the controller.
type Publisher interface {
	SendCloudEvent(ctx context.Context, ce natsbus.CloudEvent) error
}

// Origin says where an event comes from: the Sovereign and the region of the
// controller that writes it, and the Organization that owns the plan.
type Origin struct {
	SovereignFQDN string
	WriterRegion  string
	Organization  string
}

// PhaseEvent is a machine of a migration that changed phase. From is empty
// the first time a machine gets a phase. Downtime counts only when To is
// Landed or RolledBack and is sent in whole seconds; ServerID counts only
// when To is Landed and Reason only when To is Failed, and each is required
// there.
type PhaseEvent struct {
	Origin    Origin
	Migration string
	Plan      string
	VMID      string
	VMName    string
	From      v1alpha1.MachinePhase
	To        v1alpha1.MachinePhase
	At        time.Time
	Rehearsal bool
	Downtime  time.Duration
	ServerID  string
	Reason    string
}

// PhaseData is the data of SubjectPhaseChanged. At is RFC 3339 in UTC.
type PhaseData struct {
	Migration       string `json:"migration"`
	Plan            string `json:"plan"`
	VMID            string `json:"vmId"`
	VMName          string `json:"vmName"`
	From            string `json:"from"`
	To              string `json:"to"`
	At              string `json:"at"`
	Rehearsal       bool   `json:"rehearsal"`
	DowntimeSeconds *int64 `json:"downtimeSeconds,omitempty"`
	ServerID        string `json:"serverId,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// AlertEvent is an alert about one object of the migration product. VMID may
// be empty. A Detail longer than MaxDetail characters is cut to that length,
// so that a long text never stops an alert.
type AlertEvent struct {
	Origin Origin
	Kind   string
	Object ObjectRef
	VMID   string
	Since  time.Time
	Detail string
}

// ObjectRef names the object an alert is about.
type ObjectRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// AlertData is the data of SubjectAlert. Since is RFC 3339 in UTC.
type AlertData struct {
	Kind   string    `json:"kind"`
	Object ObjectRef `json:"object"`
	VMID   string    `json:"vmId,omitempty"`
	Since  string    `json:"since"`
	Detail string    `json:"detail"`
}

// PhaseChanged publishes e on SubjectPhaseChanged.
func PhaseChanged(ctx context.Context, p Publisher, e PhaseEvent) error {
	d, err := phaseData(e)
	if err != nil {
		return err
	}
	return send(ctx, p, SubjectPhaseChanged, e.Origin, d)
}

// Alert publishes a on SubjectAlert.
func Alert(ctx context.Context, p Publisher, a AlertEvent) error {
	d, err := alertData(a)
	if err != nil {
		return err
	}
	return send(ctx, p, SubjectAlert, a.Origin, d)
}

// Source is the source attribute of every envelope of the controller:
// vm-migration-controller/<sovereign-fqdn>/<writer-region>.
func Source(sovereignFQDN, writerRegion string) (string, error) {
	if sovereignFQDN == "" || writerRegion == "" {
		return "", errors.New("events: the source needs the Sovereign FQDN and the writer region")
	}
	return "vm-migration-controller/" + sovereignFQDN + "/" + writerRegion, nil
}

// Time formats t as RFC 3339 in UTC, to the second.
func Time(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func phaseData(e PhaseEvent) (PhaseData, error) {
	switch {
	case e.Migration == "" || e.Plan == "" || e.VMID == "" || e.VMName == "":
		return PhaseData{}, errors.New("events: a phase change needs the migration, the plan, the machine identifier and the machine name")
	case e.To == "":
		return PhaseData{}, errors.New("events: a phase change needs the new phase")
	case e.At.IsZero():
		return PhaseData{}, errors.New("events: a phase change needs its time")
	}
	d := PhaseData{
		Migration: e.Migration,
		Plan:      e.Plan,
		VMID:      e.VMID,
		VMName:    e.VMName,
		From:      string(e.From),
		To:        string(e.To),
		At:        Time(e.At),
		Rehearsal: e.Rehearsal,
	}
	switch e.To {
	case v1alpha1.MachinePhaseLanded, v1alpha1.MachinePhaseRolledBack:
		if e.Downtime < 0 {
			return PhaseData{}, fmt.Errorf("events: downtime %s is negative", e.Downtime)
		}
		seconds := int64(e.Downtime / time.Second)
		d.DowntimeSeconds = &seconds
	case v1alpha1.MachinePhaseFailed:
		if e.Reason == "" {
			return PhaseData{}, errors.New("events: a change to Failed needs a reason")
		}
		d.Reason = e.Reason
	}
	if e.To == v1alpha1.MachinePhaseLanded {
		if e.ServerID == "" {
			return PhaseData{}, errors.New("events: a change to Landed needs the server identifier")
		}
		d.ServerID = e.ServerID
	}
	return d, nil
}

func alertData(a AlertEvent) (AlertData, error) {
	switch a.Kind {
	case AlertSyncLagging, AlertExtensionOverdue, AlertTunnelDown, AlertSnapshotLeftBehind:
	default:
		return AlertData{}, fmt.Errorf("events: alert kind %q is unknown", a.Kind)
	}
	switch {
	case a.Object.Kind == "" || a.Object.Name == "":
		return AlertData{}, errors.New("events: an alert needs the kind and the name of its object")
	case a.Since.IsZero():
		return AlertData{}, errors.New("events: an alert needs the time it holds since")
	case a.Detail == "":
		return AlertData{}, errors.New("events: an alert needs a detail")
	}
	return AlertData{
		Kind:   a.Kind,
		Object: a.Object,
		VMID:   a.VMID,
		Since:  Time(a.Since),
		Detail: cut(a.Detail, MaxDetail),
	}, nil
}

func send(ctx context.Context, p Publisher, subject string, o Origin, data any) error {
	if o.Organization == "" {
		return errors.New("events: an event needs the Organization that owns the plan")
	}
	source, err := Source(o.SovereignFQDN, o.WriterRegion)
	if err != nil {
		return err
	}
	ce, err := natsbus.NewCloudEvent(subject, source, o.Organization, data)
	if err != nil {
		return err
	}
	return p.SendCloudEvent(ctx, ce)
}

// cut returns s with at most n characters.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
