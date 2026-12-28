// Package events holds the payloads of the grant subjects that the access
// controller publishes on the stream CATALYST_ORG (contract C3,
// docs/contracts/C3-event-subjects.yaml; ADR-0033 decision A16), and builds
// their CloudEvents envelope.
package events

import (
	"context"
	"errors"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// The two subjects of the grant life cycle.
const (
	SubjectGrantActivated = "catalyst.access.grant_activated.v1"
	SubjectGrantEnded     = "catalyst.access.grant_ended.v1"
)

// The reasons of SubjectGrantEnded. A grant that leaves Active for another
// phase gives that phase in lower case; a deleted grant gives ReasonDeleted.
const (
	ReasonExpired   = "expired"
	ReasonSuspended = "suspended"
	ReasonDeleted   = "deleted"
)

// GrantActivated is the data of SubjectGrantActivated: a grant became Active.
// Account and Ticket may be empty; Approvers is a list, empty when the target
// needs no approval. NotBefore and NotAfter are RFC 3339 in UTC.
type GrantActivated struct {
	Namespace string   `json:"namespace"`
	Grant     string   `json:"grant"`
	Target    string   `json:"target"`
	Subject   string   `json:"subject"`
	Account   string   `json:"account"`
	Reason    string   `json:"reason"`
	Ticket    string   `json:"ticket"`
	NotBefore string   `json:"notBefore"`
	NotAfter  string   `json:"notAfter"`
	Approvers []string `json:"approvers"`
}

// GrantEnded is the data of SubjectGrantEnded: an Active grant left that phase.
type GrantEnded struct {
	Namespace string `json:"namespace"`
	Grant     string `json:"grant"`
	Subject   string `json:"subject"`
	Reason    string `json:"reason"`
}

// Sender sends one envelope and returns after the stream acknowledged it.
// *natsbus.Publisher is the Sender of the controller.
type Sender interface {
	SendCloudEvent(ctx context.Context, ce natsbus.CloudEvent) error
}

// Source is the source attribute of every envelope of the controller:
// access-controller/<sovereign-fqdn>/<region-id>.
func Source(sovereignFQDN, regionID string) (string, error) {
	if sovereignFQDN == "" || regionID == "" {
		return "", errors.New("events: the source needs the Sovereign's FQDN and the region id")
	}
	return "access-controller/" + sovereignFQDN + "/" + regionID, nil
}

// Envelope builds the CloudEvent of one subject. The envelope carries no
// Organization: the data names the namespace.
func Envelope(subject, source string, data any) (natsbus.CloudEvent, error) {
	return natsbus.NewCloudEvent(subject, source, "", data)
}

// Time formats a time of the data.
func Time(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// The subjects of a session (ACC-107), each written ahead: the broker creates
// a session only once the stream acknowledged session_opened (and
// break_glass_used); the reconciler records Closed or Failed only once it
// acknowledged session_closed.
const (
	SubjectSessionOpened  = "catalyst.access.session_opened.v1"
	SubjectSessionClosed  = "catalyst.access.session_closed.v1"
	SubjectBreakGlassUsed = "catalyst.access.break_glass_used.v1"
)

// SessionOpened is the data of SubjectSessionOpened. OpeningID is the envelope
// id, also in the session's annotation access.openova.io/opening-id; Grant is
// empty for break-glass.
type SessionOpened struct {
	OpeningID     string `json:"openingID"`
	Namespace     string `json:"namespace"`
	Target        string `json:"target"`
	Kind          string `json:"kind"`
	Grant         string `json:"grant"`
	Subject       string `json:"subject"`
	Account       string `json:"account"`
	ClientAddress string `json:"clientAddress"`
	BreakGlass    bool   `json:"breakGlass"`
	NotAfter      string `json:"notAfter"`
}

// SessionClosed is the data of SubjectSessionClosed. SessionUID and Session
// are empty when the session could not be created; StartedAt when it never
// became Active; ManifestSHA256 when no recording was sealed.
type SessionClosed struct {
	OpeningID      string `json:"openingID"`
	SessionUID     string `json:"sessionUID"`
	Namespace      string `json:"namespace"`
	Session        string `json:"session"`
	Subject        string `json:"subject"`
	StartedAt      string `json:"startedAt"`
	EndedAt        string `json:"endedAt"`
	EndReason      string `json:"endReason"`
	ManifestSHA256 string `json:"manifestSHA256"`
}

// BreakGlassUsed is the data of SubjectBreakGlassUsed: who, on which target, why, from where.
type BreakGlassUsed struct {
	OpeningID     string `json:"openingID"`
	Namespace     string `json:"namespace"`
	Target        string `json:"target"`
	Subject       string `json:"subject"`
	Reason        string `json:"reason"`
	ClientAddress string `json:"clientAddress"`
}

// SubjectRecordingSealed: a session's recording is sealed (ACC-111). The
// reconciler sends it, acknowledged, before it records the seal, and before
// session_closed, which carries the same digest.
const SubjectRecordingSealed = "catalyst.access.recording_sealed.v1"

// RecordingSealed is the data of SubjectRecordingSealed: where the recording
// is, the SHA-256 of its manifest, the manifest's transit signature, and
// until when the store keeps it locked. EndMissing says that the recorder never
// stated the end of the recording, so its last seconds may be missing.
// Unconfirmed is how many of its last chunks were in no count of the
// controller, over all streams.
type RecordingSealed struct {
	OpeningID      string `json:"openingID"`
	SessionUID     string `json:"sessionUID"`
	Namespace      string `json:"namespace"`
	Session        string `json:"session"`
	Prefix         string `json:"prefix"`
	ManifestSHA256 string `json:"manifestSHA256"`
	Signature      string `json:"signature"`
	SealedAt       string `json:"sealedAt"`
	RetainUntil    string `json:"retainUntil"`
	EndMissing     bool   `json:"endMissing,omitempty"`
	Unconfirmed    int64  `json:"unconfirmed,omitempty"`
}

// SubjectRecordingRemoved: a recording was removed after its keeping time
// (ACC-643). The Remover sends it, acknowledged, once the store holds nothing
// of the recording and its entry is written, and again with the same id after
// a restart in between.
const SubjectRecordingRemoved = "catalyst.access.recording_removed.v1"

// RecordingRemoved is the data of SubjectRecordingRemoved: which recording,
// until when it was kept, and who removed it, when and why. It names nobody
// who was recorded.
type RecordingRemoved struct {
	SessionUID  string `json:"sessionUID"`
	Namespace   string `json:"namespace"`
	Session     string `json:"session"`
	Prefix      string `json:"prefix"`
	RetainUntil string `json:"retainUntil"`
	RemovedAt   string `json:"removedAt"`
	RemovedBy   string `json:"removedBy"`
	Reason      string `json:"reason"`
}

// SubjectRecordingReplayed: a reviewer read a stream of a sealed recording
// (ACC-112). The broker sends it, acknowledged, before the first byte of the
// stream; a replay it cannot record is refused.
const SubjectRecordingReplayed = "catalyst.access.recording_replayed.v1"

// RecordingReplayed is the data of SubjectRecordingReplayed: the recording,
// the stream read, who read it and from where.
type RecordingReplayed struct {
	SessionUID    string `json:"sessionUID"`
	Namespace     string `json:"namespace"`
	Session       string `json:"session"`
	Prefix        string `json:"prefix"`
	Stream        string `json:"stream"`
	By            string `json:"by"`
	ClientAddress string `json:"clientAddress"`
	Live          bool   `json:"live"` // the stream of a session still recording, followed as it is stored (ACC-230)
}

// SubjectSessionFinding: a review rule matched what a session typed or what
// its terminal printed (ACC-202). The reconciler sends it, acknowledged,
// before it records the finding in the session's status; its id is the
// session's UID and the finding's id, so a retry sends the same id.
const SubjectSessionFinding = "catalyst.access.session_finding.v1"

// SessionFinding is the data of SubjectSessionFinding: the session, its
// subject and the finding as its status records it. A finding whose action is
// hold asks catalyst-api to suspend the subject's grants in the namespace
// (ACC-204).
type SessionFinding struct {
	SessionUID string  `json:"sessionUID"`
	Namespace  string  `json:"namespace"`
	Session    string  `json:"session"`
	Subject    string  `json:"subject"`
	Finding    Finding `json:"finding"`
}

// Finding is one finding of SessionFinding. Clock names the start its offset
// counts from (session or recording); Excerpt is the matched line with every
// redaction of the rule file applied.
type Finding struct {
	ID            string `json:"id"`
	RuleID        string `json:"ruleId"`
	Severity      string `json:"severity"`
	OffsetSeconds int64  `json:"offsetSeconds"`
	Clock         string `json:"clock"`
	Evidence      string `json:"evidence"`
	Source        string `json:"source"`
	Action        string `json:"action"`
	Excerpt       string `json:"excerpt"`
}

// SubjectFindingDisposed: a reviewer confirmed or dismissed a finding
// (ACC-204). The broker sends it, acknowledged, before it records the
// disposition in the session's status.
const SubjectFindingDisposed = "catalyst.access.finding_disposed.v1"

// FindingDisposed is the data of SubjectFindingDisposed: the finding, who
// disposed of it and the decision, confirmed or dismissed.
type FindingDisposed struct {
	SessionUID string `json:"sessionUID"`
	Namespace  string `json:"namespace"`
	Session    string `json:"session"`
	FindingID  string `json:"findingId"`
	By         string `json:"by"`
	Decision   string `json:"decision"`
}
