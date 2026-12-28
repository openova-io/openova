package v1alpha1

import (
	"fmt"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The target kinds of this version.
const (
	// KindPod is a set of pods entered through the Kubernetes API.
	KindPod = "pod"
	// KindSSH is a machine entered over SSH with a short-lived certificate
	// that the OpenBao SSH engine signs for each session (ACC-131).
	KindSSH = "ssh"
	// KindDatabase is a database entered with a command-line client; the
	// session's own sidecar holds a dynamic user that the OpenBao database
	// engine issues for the session's mode (ACC-132).
	KindDatabase = "database"
	// KindRDP is a Windows machine entered over RDP as a directory account
	// that the OpenBao LDAP engine checks out of the target's library for the
	// session alone (ACC-222).
	KindRDP = "rdp"
	// KindWeb is a web application opened in a browser that runs in the
	// session's pod, keeps no profile, reaches only the target's allowed hosts
	// and is shown and recorded over VNC (ACC-211).
	KindWeb = "web"
)

// The database engines and the modes of a target of kind database.
const (
	EnginePostgreSQL = "postgresql"
	ModeReadOnly     = "ro"
	ModeReadWrite    = "rw"
)

// DatabaseMaxDuration is the longest window and session a target of kind
// database allows: a session's sidecar reads the dynamic user once, under a
// login to OpenBao that lives one hour, so the session ends before that login does.
const DatabaseMaxDuration = 55 * time.Minute

// RDPMaxDuration is the longest window and session a target of kind rdp
// allows: a session's pod checks its account out once, for 55 minutes, under a
// login to OpenBao of 55 minutes, so the session ends before the check-out does.
const RDPMaxDuration = 55 * time.Minute

// Condition types of an AccessTarget.
const (
	ConditionReady               = "Ready"
	ConditionServiceAccountReady = "ServiceAccountReady"
	// ConditionRoleReady: the OpenBao role that issues the target's
	// credentials is written (kind ssh), or its account library (kind rdp).
	ConditionRoleReady = "CredentialRoleReady"
	// ConditionMachineResolved: the Machine an SSH target names in
	// ssh.machineRef is read and gives an address (status.machine).
	ConditionMachineResolved = "MachineResolved"
)

// Phases of an AccessGrant, and the reasons of phase Invalid.
const (
	PhasePending   = "Pending"
	PhaseScheduled = "Scheduled"
	PhaseActive    = "Active"
	PhaseExpired   = "Expired"
	PhaseSuspended = "Suspended"
	PhaseInvalid   = "Invalid"

	ReasonTargetNotFound    = "TargetNotFound"
	ReasonAccountNotAllowed = "AccountNotAllowed"
	ReasonWindowTooLong     = "WindowTooLong"
	ReasonSelfApproval      = "SelfApproval"
	ReasonDuplicateApprover = "DuplicateApprover"
)

// AccessTarget says what a person may reach in a session, and under which rules.
type AccessTarget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AccessTargetSpec   `json:"spec"`
	Status AccessTargetStatus `json:"status,omitempty"`
}

// AccessTargetSpec is the desired state of a target.
type AccessTargetSpec struct {
	Kind        string `json:"kind"`
	DisplayName string `json:"displayName,omitempty"`
	// Region is the region whose cluster runs what the target reaches; only
	// that region's controller opens its sessions. Empty: every region.
	Region   string          `json:"region,omitempty"`
	Pod      *PodTarget      `json:"pod,omitempty"`
	SSH      *SSHTarget      `json:"ssh,omitempty"`
	Database *DatabaseTarget `json:"database,omitempty"`
	RDP      *RDPTarget      `json:"rdp,omitempty"`
	Web      *WebTarget      `json:"web,omitempty"`
	Policy   TargetPolicy    `json:"policy,omitempty"`
}

// WebTarget names the page a session opens and the hosts its browser may
// reach. The page is an https address on one of the allowed hosts, and the
// session's pod reaches those hosts on port 443 and no other host.
type WebTarget struct {
	URL          string     `json:"url"`
	AllowedHosts []string   `json:"allowedHosts"`
	SignIn       *WebSignIn `json:"signIn,omitempty"`
}

// WebSignIn fills the sign-in form of the page before the user attaches: the
// session's agent sets the field of UsernameSelector and the field of
// PasswordSelector to the username and password of the OpenBao entry at
// CredentialPath, presses SubmitSelector and waits until SuccessSelector
// appears or, when SuccessSelector is unset, until the password field is
// gone. The browser never holds the credential: the values pass from the
// agent's own mount into the page. CredentialPath is an entry of the
// target's namespace that the session's account may read:
// mounted/data/<namespace>/shared/... or
// mounted/data/<namespace>/sa/access-session/..., holding the keys username
// and password.
type WebSignIn struct {
	UsernameSelector string `json:"usernameSelector"`
	PasswordSelector string `json:"passwordSelector"`
	SubmitSelector   string `json:"submitSelector"`
	SuccessSelector  string `json:"successSelector,omitempty"`
	CredentialPath   string `json:"credentialPath"`
}

// RDPTarget names a Windows machine, its directory domain and the directory
// accounts the target's library holds. A session checks one free account out
// of the library, for itself alone, and the account is checked in, its
// password changed, when the session's login to OpenBao is revoked.
type RDPTarget struct {
	Host    string   `json:"host"`
	Port    int32    `json:"port,omitempty"`
	Domain  string   `json:"domain"`
	Library []string `json:"library"`
}

// DefaultRDPPort is the port the definition gives rdp.port when it is absent.
const DefaultRDPPort = 3389

// RDPPort returns the target's port, or DefaultRDPPort when it is absent.
func (r *RDPTarget) RDPPort() int32 {
	if r.Port == 0 {
		return DefaultRDPPort
	}
	return r.Port
}

// DatabaseTarget names a database of a CloudNativePG cluster in the target's
// own namespace and the modes a grant may name: ro or rw, each the dynamic
// user the database engine issues for (service account access-session, this
// database, that mode).
type DatabaseTarget struct {
	Engine   string   `json:"engine,omitempty"`
	Cluster  string   `json:"cluster"`
	Database string   `json:"database"`
	Modes    []string `json:"modes"`
	// Tools names the session's tool, at most one: ToolPsql (the default) or
	// ToolDesktop (ACC-213).
	Tools []string `json:"tools,omitempty"`
}

// The tools of a target of kind database: psql in a terminal, or a graphical
// client in a browser on the session pod's loopback.
const (
	ToolPsql    = "psql"
	ToolDesktop = "desktop"
)

// Allows reports whether account is one of the target's modes.
func (d *DatabaseTarget) Allows(account string) bool {
	return account != "" && slices.Contains(d.Modes, account)
}

// Tool returns the target's tool: the first of Tools, or ToolPsql when none is
// named.
func (d *DatabaseTarget) Tool() string {
	if len(d.Tools) == 0 {
		return ToolPsql
	}
	return d.Tools[0]
}

// PodTarget names the pods of the target's own namespace that may be entered.
type PodTarget struct {
	Selector map[string]string `json:"selector"`
}

// SSHTarget names a machine and the accounts on it a grant may name. The
// machine trusts the OpenBao SSH engine's certificate authority for user
// certificates; a session's certificate names one of the principals and lives
// five minutes. The machine is named by exactly one of Host and MachineRef.
type SSHTarget struct {
	Host string `json:"host,omitempty"`
	// MachineRef names a Machine (machines.openova.io) of the target's own
	// namespace; the session connects to the address the target reconciler
	// reads from it into status.machine, and nothing is written to it.
	MachineRef *LocalRef `json:"machineRef,omitempty"`
	// Node marks the host as a node of the cluster itself. Such a target lives
	// in the access controller's own namespace alone and names its node by
	// host; the session reaches it as a cluster entity (Cilium's host and
	// remote-node), and its certificate names the scoped principal
	// (kinds.SSHPrincipal), the one a node's principals file holds.
	Node       bool     `json:"node,omitempty"`
	Port       int32    `json:"port,omitempty"`
	Principals []string `json:"principals"`
	// HostKey is the machine's key as a known_hosts line; empty, guacd
	// accepts the key the machine presents.
	HostKey string `json:"hostKey,omitempty"`
}

// DefaultSSHPort is the port the definition gives ssh.port when it is absent.
const DefaultSSHPort = 22

// SSHPort returns the target's port, or DefaultSSHPort when it is absent.
func (s *SSHTarget) SSHPort() int32 {
	if s.Port == 0 {
		return DefaultSSHPort
	}
	return s.Port
}

// Allows reports whether account is one of the target's principals.
func (s *SSHTarget) Allows(account string) bool {
	return account != "" && slices.Contains(s.Principals, account)
}

// TargetPolicy holds the rules of a target that this version reads.
type TargetPolicy struct {
	Approval    ApprovalPolicy `json:"approval,omitempty"`
	MaxDuration string         `json:"maxDuration,omitempty"`

	// Read by the request route of the Catalyst API (ACC-121).
	Requesters TierPolicy `json:"requesters,omitempty"`

	// Read by the broker, which copies them into a session (ACC-107).
	Recording  RecordingPolicy  `json:"recording,omitempty"`
	Controls   ControlsPolicy   `json:"controls,omitempty"`
	BreakGlass BreakGlassPolicy `json:"breakGlass,omitempty"`

	// Read by the broker, which reviews the session's commands (ACC-202).
	Review ReviewPolicy `json:"review,omitempty"`
}

// ReviewPolicy says how a session on the target is reviewed: not at all
// (off), with findings only (advisory, the default), or with the actions the
// rules name (enforce), which needs the key strokes recorded.
type ReviewPolicy struct {
	Mode string `json:"mode,omitempty"`
}

// The modes of a target's review.
const (
	ReviewOff      = "off"
	ReviewAdvisory = "advisory"
	ReviewEnforce  = "enforce"
)

// Reviewed reports whether a session on the target is reviewed: its mode is
// not off. An absent mode is the definition's default, advisory.
func (t *AccessTarget) Reviewed() bool { return t.Spec.Policy.Review.Mode != ReviewOff }

// RecordingPolicy says whether key strokes are recorded (default false), how
// many days a recording is kept locked (default 365) and which groups review
// it (default sovereign-admins).
type RecordingPolicy struct {
	Keystrokes     bool     `json:"keystrokes,omitempty"`
	RetentionDays  int32    `json:"retentionDays,omitempty"`
	ReviewerGroups []string `json:"reviewerGroups,omitempty"`
}

// The defaults of RecordingPolicy, as the definition's schema writes them.
const DefaultRetentionDays = 365

// DefaultReviewerGroups are the reviewers of a recording whose target names none.
func DefaultReviewerGroups() []string { return []string{"sovereign-admins"} }

// ControlsPolicy says whether text may be copied out of (default false) or
// pasted into (default true) a session.
type ControlsPolicy struct {
	ClipboardCopy  *bool `json:"clipboardCopy,omitempty"`
	ClipboardPaste *bool `json:"clipboardPaste,omitempty"`
}

// BreakGlassPolicy says whether a session may open without a grant (default true).
type BreakGlassPolicy struct {
	Allowed *bool `json:"allowed,omitempty"`
}

// ApprovalPolicy says whether a grant needs approvals, how many, and of whom.
type ApprovalPolicy struct {
	Required *bool `json:"required,omitempty"`
	Count    int32 `json:"count,omitempty"`

	// Read by the approval routes of the Catalyst API (ACC-121).
	Approvers TierPolicy `json:"approvers,omitempty"`
}

// TierPolicy names the lowest tier of the five (viewer, developer, operator,
// admin, owner) that may do something; the definition's default is admin.
type TierPolicy struct {
	MinTier string `json:"minTier,omitempty"`
}

// DefaultMinTier is the tier the definition gives policy.requesters.minTier
// and policy.approval.approvers.minTier when they are absent.
const DefaultMinTier = "admin"

// AnnotationApprovalForced on a grant: it needs the target's approvals even
// when the target requires none. The Catalyst API sets it on a grant it
// suspends, and on a request after a suspension within 30 days (ACC-121).
const AnnotationApprovalForced = "access.openova.io/approval-forced"

// AccessTargetStatus is written by the target reconciler.
type AccessTargetStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// OpenbaoRole is the OpenBao SSH role that signs the target's
	// certificates (kind ssh), or the library set that checks its accounts
	// out (kind rdp), once written.
	OpenbaoRole string `json:"openbaoRole,omitempty"`
	// Machine is the Machine an SSH target names in ssh.machineRef and the
	// address read from it, once read; a session connects to that address.
	Machine    *ResolvedMachine   `json:"machine,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ResolvedMachine is a Machine of the target's namespace and its address.
type ResolvedMachine struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// The definition defaults policy.approval.required to true, policy.approval.count
// to 1 and policy.maxDuration to 1h, and the API server writes them into every
// object it stores. These three methods read the field and return that same
// default when it is absent, for an object built in memory.

// ApprovalRequired reports whether a grant on the target needs approvals.
func (t *AccessTarget) ApprovalRequired() bool {
	return t.Spec.Policy.Approval.Required == nil || *t.Spec.Policy.Approval.Required
}

// ApprovalCount is the number of approvals a grant on the target needs.
func (t *AccessTarget) ApprovalCount() int {
	if t.Spec.Policy.Approval.Count == 0 {
		return 1
	}
	return int(t.Spec.Policy.Approval.Count)
}

// RequesterMinTier is the lowest tier that may request a grant on the target.
func (t *AccessTarget) RequesterMinTier() string {
	if v := t.Spec.Policy.Requesters.MinTier; v != "" {
		return v
	}
	return DefaultMinTier
}

// ApproverMinTier is the lowest tier that may approve, reject, suspend or
// resume a grant on the target.
func (t *AccessTarget) ApproverMinTier() string {
	if v := t.Spec.Policy.Approval.Approvers.MinTier; v != "" {
		return v
	}
	return DefaultMinTier
}

// MaxDuration is the longest window a grant on the target may have.
func (t *AccessTarget) MaxDuration() (time.Duration, error) {
	if t.Spec.Policy.MaxDuration == "" {
		return time.Hour, nil
	}
	d, err := time.ParseDuration(t.Spec.Policy.MaxDuration)
	if err != nil {
		return 0, fmt.Errorf("target %s/%s: policy.maxDuration: %w", t.Namespace, t.Name, err)
	}
	return d, nil
}

// SessionControls are the controls of a session on the target, by the
// definition's defaults; break-glass always records key strokes.
func (t *AccessTarget) SessionControls(breakGlass bool) SessionControls {
	p := t.Spec.Policy.Controls
	return SessionControls{Keystrokes: breakGlass || t.Spec.Policy.Recording.Keystrokes,
		ClipboardCopy: p.ClipboardCopy != nil && *p.ClipboardCopy, ClipboardPaste: p.ClipboardPaste == nil || *p.ClipboardPaste}
}

// Retention is the days a session's recording is kept and the groups that
// review it, by the definition's defaults; the broker copies them into a session.
func (t *AccessTarget) Retention() (int32, []string) {
	days, groups := t.Spec.Policy.Recording.RetentionDays, slices.Clone(t.Spec.Policy.Recording.ReviewerGroups)
	if days == 0 {
		days = DefaultRetentionDays
	}
	if len(groups) == 0 {
		groups = DefaultReviewerGroups()
	}
	return days, groups
}

// BreakGlassAllowed reports whether a session may open on the target without a grant.
func (t *AccessTarget) BreakGlassAllowed() bool {
	return t.Spec.Policy.BreakGlass.Allowed == nil || *t.Spec.Policy.BreakGlass.Allowed
}

// OffersAccount reports whether a grant or a session may name account on the
// target: a target of kind pod offers no account, nor does one of kind rdp,
// whose session is given whichever account of its library is free, nor one of
// kind web, whose page signs no one in; one of kind ssh offers its principals
// and one of kind database its modes, and a grant or session on either names
// one of them; a kind this version does not know offers nothing.
func (t *AccessTarget) OffersAccount(account string) bool {
	switch t.Spec.Kind {
	case KindPod, KindRDP, KindWeb:
		return account == ""
	case KindSSH:
		return t.Spec.SSH != nil && t.Spec.SSH.Allows(account)
	case KindDatabase:
		return t.Spec.Database != nil && t.Spec.Database.Allows(account)
	}
	return false
}

// AccessTargetList is a list of targets.
type AccessTargetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AccessTarget `json:"items"`
}

// AccessGrant is one person's request for a target, and once approved their
// time-bound right to it. It lives in the namespace of its target.
type AccessGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AccessGrantSpec   `json:"spec"`
	Status AccessGrantStatus `json:"status,omitempty"`
}

// AccessGrantSpec is the desired state of a grant.
type AccessGrantSpec struct {
	TargetRef     LocalRef   `json:"targetRef"`
	Subject       Subject    `json:"subject"`
	Account       string     `json:"account,omitempty"`
	Reason        string     `json:"reason"`
	Ticket        string     `json:"ticket,omitempty"`
	Window        Window     `json:"window"`
	Approvals     []Approval `json:"approvals,omitempty"`
	Suspended     bool       `json:"suspended,omitempty"`
	SuspendReason string     `json:"suspendReason,omitempty"`
}

// LocalRef names an object in the same namespace.
type LocalRef struct {
	Name string `json:"name"`
}

// Subject is the identity the gate presents.
type Subject struct {
	Email string `json:"email"`
}

// Window is the time in which a grant may be used.
type Window struct {
	NotBefore metav1.Time `json:"notBefore"`
	NotAfter  metav1.Time `json:"notAfter"`
}

// Approval is one approver's entry.
type Approval struct {
	By string      `json:"by"`
	At metav1.Time `json:"at"`
}

// AccessGrantStatus is written by the grant reconciler.
type AccessGrantStatus struct {
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	Phase              string       `json:"phase,omitempty"`
	Reason             string       `json:"reason,omitempty"`
	ActivatedAt        *metav1.Time `json:"activatedAt,omitempty"`
	EndedAt            *metav1.Time `json:"endedAt,omitempty"`
}

// ApprovalForced reports whether the grant carries AnnotationApprovalForced "true".
func (g *AccessGrant) ApprovalForced() bool {
	return g.Annotations[AnnotationApprovalForced] == "true"
}

// ApprovalsNeeded is the approvals the grant needs to be Active: the target's
// count when the target or the grant's mark requires approval, else none.
func (g *AccessGrant) ApprovalsNeeded(t *AccessTarget) int {
	if t.ApprovalRequired() || g.ApprovalForced() {
		return t.ApprovalCount()
	}
	return 0
}

// AccessGrantList is a list of grants.
type AccessGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AccessGrant `json:"items"`
}

// DeepCopyInto copies the target into out.
func (in *AccessTarget) DeepCopyInto(out *AccessTarget) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	if in.Spec.Pod != nil {
		p := *in.Spec.Pod
		p.Selector = maps.Clone(p.Selector)
		out.Spec.Pod = &p
	}
	if in.Spec.SSH != nil {
		s := *in.Spec.SSH
		s.Principals = slices.Clone(s.Principals)
		if s.MachineRef != nil {
			r := *s.MachineRef
			s.MachineRef = &r
		}
		out.Spec.SSH = &s
	}
	if in.Spec.Database != nil {
		d := *in.Spec.Database
		d.Modes = slices.Clone(d.Modes)
		d.Tools = slices.Clone(d.Tools)
		out.Spec.Database = &d
	}
	if in.Spec.RDP != nil {
		r := *in.Spec.RDP
		r.Library = slices.Clone(r.Library)
		out.Spec.RDP = &r
	}
	if in.Spec.Web != nil {
		w := *in.Spec.Web
		w.AllowedHosts = slices.Clone(w.AllowedHosts)
		if w.SignIn != nil {
			f := *w.SignIn
			w.SignIn = &f
		}
		out.Spec.Web = &w
	}
	if r := in.Spec.Policy.Approval.Required; r != nil {
		v := *r
		out.Spec.Policy.Approval.Required = &v
	}
	for _, b := range []**bool{&out.Spec.Policy.Controls.ClipboardCopy, &out.Spec.Policy.Controls.ClipboardPaste, &out.Spec.Policy.BreakGlass.Allowed} {
		if *b != nil {
			v := **b
			*b = &v
		}
	}
	out.Spec.Policy.Recording.ReviewerGroups = slices.Clone(in.Spec.Policy.Recording.ReviewerGroups)
	if in.Status.Machine != nil {
		m := *in.Status.Machine
		out.Status.Machine = &m
	}
	out.Status.Conditions = slices.Clone(in.Status.Conditions)
}

// DeepCopy returns a copy of the target.
func (in *AccessTarget) DeepCopy() *AccessTarget {
	if in == nil {
		return nil
	}
	out := new(AccessTarget)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *AccessTarget) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyInto copies the grant into out.
func (in *AccessGrant) DeepCopyInto(out *AccessGrant) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.Approvals = slices.Clone(in.Spec.Approvals)
	out.Status.ActivatedAt, out.Status.EndedAt = in.Status.ActivatedAt.DeepCopy(), in.Status.EndedAt.DeepCopy()
}

// DeepCopy returns a copy of the grant.
func (in *AccessGrant) DeepCopy() *AccessGrant {
	if in == nil {
		return nil
	}
	out := new(AccessGrant)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *AccessGrant) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyInto copies the list into out.
func (in *AccessTargetList) DeepCopyInto(out *AccessTargetList) {
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = copyItems(in.Items, (*AccessTarget).DeepCopyInto)
}

// DeepCopyObject implements runtime.Object.
func (in *AccessTargetList) DeepCopyObject() runtime.Object {
	out := new(AccessTargetList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the list into out.
func (in *AccessGrantList) DeepCopyInto(out *AccessGrantList) {
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = copyItems(in.Items, (*AccessGrant).DeepCopyInto)
}

// DeepCopyObject implements runtime.Object.
func (in *AccessGrantList) DeepCopyObject() runtime.Object {
	out := new(AccessGrantList)
	in.DeepCopyInto(out)
	return out
}

func copyItems[T any](in []T, copyInto func(*T, *T)) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	for i := range in {
		copyInto(&in[i], &out[i])
	}
	return out
}

// Phases of an AccessSession beside Pending and Active, its end reasons and
// its condition CredentialIssued.
const (
	PhaseStarting = "Starting"
	PhaseClosing  = "Closing"
	PhaseClosed   = "Closed"
	PhaseFailed   = "Failed"

	EndExpired        = "expired"
	EndGrantSuspended = "grant-suspended"
	EndGrantDeleted   = "grant-deleted"
	EndOperator       = "operator"
	EndStartFailed    = "start-failed"
	EndPodFailed      = "pod-failed"
	// EndRecordingFailed: the store refused the session's chunks too long.
	EndRecordingFailed = "recording-failed"

	EndTargetDeleted, EndBreakGlassWithdrawn, EndNotInGrant = "target-deleted", "break-glass-withdrawn", "not-in-grant"
	// EndPoolerEnded, EndToolEnded: the agent of a session of kind database
	// saw its container db-proxy, or its container tool, end.
	EndPoolerEnded, EndToolEnded = "pooler-ended", "tool-ended"
	// EndBrowserEnded: the agent of a session of kind web saw its display
	// stop answering, the browser's process having ended (ACC-211).
	EndBrowserEnded = "browser-ended"
	// EndSignInFailed: the agent of a session of kind web with signIn could
	// not fill the sign-in form, or the browser stayed open to the protocol
	// after it (ACC-212); the session was never ready.
	EndSignInFailed = "sign-in-failed"

	ConditionIssued = "CredentialIssued"
)

// EndReasons are the values of status.endReason.
var EndReasons = []string{"user", "idle", "expired", "grant-suspended", "grant-deleted", "operator", "review",
	"recording-failed", "recording-volume-full", "start-failed", "pod-failed", "credential-expired",
	"target-deleted", "break-glass-withdrawn", "not-in-grant", "pooler-ended", "tool-ended", "browser-ended", "sign-in-failed"}

// AccessSession is one person's session on a target, under a grant. It lives
// in the namespace of its target; only the access controller writes it.
type AccessSession struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AccessSessionSpec   `json:"spec"`
	Status AccessSessionStatus `json:"status,omitempty"`
}

// AccessSessionSpec is immutable.
type AccessSessionSpec struct {
	TargetRef LocalRef        `json:"targetRef"`
	GrantRef  *LocalRef       `json:"grantRef,omitempty"`
	Subject   Subject         `json:"subject"`
	Account   string          `json:"account,omitempty"`
	NotAfter  metav1.Time     `json:"notAfter"`
	Controls  SessionControls `json:"controls"`
	// BreakGlass is set, GrantRef absent, on a session without a grant (ACC-107).
	BreakGlass *BreakGlass `json:"breakGlass,omitempty"`
	// ClientAddress is the browser's address as the gate passed it (ACC-107).
	ClientAddress string `json:"clientAddress,omitempty"`
	// RetentionDays and ReviewerGroups are the target's, copied by the broker
	// at creation (ACC-111); a session of an older broker has neither.
	RetentionDays  int32    `json:"retentionDays,omitempty"`
	ReviewerGroups []string `json:"reviewerGroups,omitempty"`
}

// Retention is the days the session's recording is kept and the groups that
// review it: the copied values, else the definition's defaults.
func (s *AccessSession) Retention() (int32, []string) {
	t := AccessTarget{Spec: AccessTargetSpec{Policy: TargetPolicy{Recording: RecordingPolicy{RetentionDays: s.Spec.RetentionDays, ReviewerGroups: s.Spec.ReviewerGroups}}}}
	return t.Retention()
}

// The states of a session's recording, and the condition that says whether
// its chunks are being stored.
const (
	RecordingStreaming        = "streaming"
	RecordingSealed           = "sealed"
	RecordingFailed           = "failed"
	ConditionRecordingHealthy = "RecordingHealthy"
	// RecordingEndStated: the recorder said what it wrote and that no more
	// follows. RecordingEndMissing: the recording was sealed without that, so
	// its last seconds may be missing.
	RecordingEndStated  = "stated"
	RecordingEndMissing = "missing"
	// ConditionRevoked is True once the OpenBao token of a database or rdp
	// session (status.tokenAccessor) is revoked at its close (ACC-132, ACC-222).
	ConditionRevoked = "Revoked"
)

// RecordingStatus is where a session's recording is kept and how far it got (ACC-111).
type RecordingStatus struct {
	State   string            `json:"state"`
	Prefix  string            `json:"prefix,omitempty"`
	Streams []RecordingStream `json:"streams,omitempty"`
	// End says whether the recorder stated the end of the recording: stated,
	// or missing once it is sealed without; empty until one of them is known.
	End string `json:"end,omitempty"`
	// ManifestSHA256 is recorded before the manifest is written to the store,
	// so a seal that resumes signs only the manifest it built; it names a sealed
	// manifest only once State is sealed.
	ManifestSHA256 string       `json:"manifestSHA256,omitempty"`
	SealedAt       *metav1.Time `json:"sealedAt,omitempty"`
	RetainUntil    *metav1.Time `json:"retainUntil,omitempty"`
	// LockedUntil is when the object locks of the manifest and its signature
	// have ended: RetainUntil, or later for a recording sealed after its keeping
	// time or shortly before the end of it (ACC-651).
	LockedUntil *metav1.Time `json:"lockedUntil,omitempty"`
}

// RecordingStream is one stream of a recording: its chunks, their bytes and
// the chain value of the last chunk stored, in hex.
type RecordingStream struct {
	Name   string `json:"name"`
	Chunks int64  `json:"chunks"`
	Bytes  int64  `json:"bytes"`
	Chain  string `json:"chain"`
	// Unconfirmed is how many of the last chunks were found in the store at the
	// seal and in no count of the controller: the answer of one was lost, or the
	// controller restarted before its status, which is written every few
	// seconds, had them. Their chain runs on from the chunks before them.
	Unconfirmed int64 `json:"unconfirmed,omitempty"`
}

// BreakGlass is the stated reason of a session opened without a grant.
type BreakGlass struct {
	Reason string `json:"reason"`
}

// SessionControls are the target's controls, copied at creation.
type SessionControls struct {
	Keystrokes     bool `json:"keystrokes"`
	ClipboardCopy  bool `json:"clipboardCopy"`
	ClipboardPaste bool `json:"clipboardPaste"`
}

// PodRef names the session pod.
type PodRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

// TargetPod is the pod of the target a session of kind pod enters, and its
// container: chosen once, before any object of the session exists.
type TargetPod struct {
	Name      string `json:"name"`
	Container string `json:"container"`
}

// AccessSessionStatus is written by the session reconciler only.
type AccessSessionStatus struct {
	Phase        string     `json:"phase,omitempty"`
	TargetPod    *TargetPod `json:"targetPod,omitempty"`
	PodRef       *PodRef    `json:"podRef,omitempty"`
	PodIP        string     `json:"podIP,omitempty"`
	CredentialID string     `json:"credentialID,omitempty"`
	// TokenAccessor names the OpenBao token of a database or rdp session's pod
	// (ACC-132, ACC-222): revoked at close, it takes the session's database
	// user along, or checks the session's directory account back in.
	TokenAccessor string             `json:"tokenAccessor,omitempty"`
	StartedAt     *metav1.Time       `json:"startedAt,omitempty"`
	EndedAt       *metav1.Time       `json:"endedAt,omitempty"`
	EndReason     string             `json:"endReason,omitempty"`
	Connections   int32              `json:"connections,omitempty"`
	Conditions    []metav1.Condition `json:"conditions,omitempty"`
	Recording     *RecordingStatus   `json:"recording,omitempty"`
	// Review holds the findings on the session's commands (ACC-202); it is
	// absent until the first finding.
	Review *ReviewStatus `json:"review,omitempty"`
}

// ReviewStatus is the review of a session: its state, the highest severity
// among its findings, a summary and the findings themselves.
type ReviewStatus struct {
	State    string          `json:"state"`
	Verdict  string          `json:"verdict,omitempty"`
	Summary  string          `json:"summary,omitempty"`
	Findings []ReviewFinding `json:"findings,omitempty"`
}

// The states of a session's review, and the most findings a session keeps.
const (
	ReviewStateOff      = "off"
	ReviewStatePending  = "pending"
	ReviewStateReviewed = "reviewed"
	MaxFindings         = 50
)

// Severities are the severities of a finding, lowest first; a review's verdict
// is one of them, or none.
var Severities = []string{"low", "medium", "high", "critical"}

// The clocks a finding's offset counts on. The two differ by the time from
// status.startedAt to the recording's first stored chunk, which no field
// records, so an offset is read only together with its clock.
const (
	// ClockSession counts from status.startedAt, on the broker ingest's clock;
	// the findings of the review rules carry it.
	ClockSession = "session"
	// ClockRecording counts from the recording's first byte, the base of the
	// offsets the text tool returns; the findings a model adds carry it.
	ClockRecording = "recording"
)

// ReviewFinding is one thing a rule (or a model) found in a session: where in
// the session, from which stream, the redacted text and what was done.
type ReviewFinding struct {
	ID       string `json:"id"`
	RuleID   string `json:"ruleId"`
	Severity string `json:"severity"`
	// OffsetSeconds counts from the start Clock names: status.startedAt for
	// ClockSession, the recording's first byte for ClockRecording.
	OffsetSeconds int64 `json:"offsetSeconds"`
	// Clock is ClockSession or ClockRecording; offsets on different clocks are
	// never compared or ordered as they stand.
	Clock       string              `json:"clock"`
	Evidence    string              `json:"evidence"`
	Source      string              `json:"source"`
	Excerpt     string              `json:"excerpt,omitempty"`
	Action      string              `json:"action"`
	Disposition *FindingDisposition `json:"disposition,omitempty"`
}

// FindingDisposition is a reviewer's decision on a finding.
type FindingDisposition struct {
	By       string      `json:"by"`
	At       metav1.Time `json:"at"`
	Decision string      `json:"decision"`
	Comment  string      `json:"comment,omitempty"`
}

// Verdict is the highest severity among the findings, or none.
func Verdict(fs []ReviewFinding) string {
	v := -1
	for _, f := range fs {
		v = max(v, slices.Index(Severities, f.Severity))
	}
	if v < 0 {
		return "none"
	}
	return Severities[v]
}

// AccessSessionList is a list of sessions.
type AccessSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AccessSession `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &AccessSession{}, &AccessSessionList{})
		return nil
	})
}

// DeepCopyInto copies the session into out.
func (in *AccessSession) DeepCopyInto(out *AccessSession) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.NotAfter.DeepCopyInto(&out.Spec.NotAfter)
	if in.Spec.GrantRef != nil {
		g := *in.Spec.GrantRef
		out.Spec.GrantRef = &g
	}
	if in.Spec.BreakGlass != nil {
		b := *in.Spec.BreakGlass
		out.Spec.BreakGlass = &b
	}
	if in.Status.PodRef != nil {
		p := *in.Status.PodRef
		out.Status.PodRef = &p
	}
	if in.Status.TargetPod != nil {
		p := *in.Status.TargetPod
		out.Status.TargetPod = &p
	}
	out.Status.StartedAt, out.Status.EndedAt = in.Status.StartedAt.DeepCopy(), in.Status.EndedAt.DeepCopy()
	out.Status.Conditions = slices.Clone(in.Status.Conditions)
	out.Spec.ReviewerGroups = slices.Clone(in.Spec.ReviewerGroups)
	if r := in.Status.Recording; r != nil {
		c := *r
		c.Streams, c.SealedAt = slices.Clone(r.Streams), r.SealedAt.DeepCopy()
		c.RetainUntil, c.LockedUntil = r.RetainUntil.DeepCopy(), r.LockedUntil.DeepCopy()
		out.Status.Recording = &c
	}
	if r := in.Status.Review; r != nil {
		c := *r
		c.Findings = slices.Clone(r.Findings)
		for i, f := range r.Findings {
			if f.Disposition != nil {
				d := *f.Disposition
				f.Disposition.At.DeepCopyInto(&d.At)
				c.Findings[i].Disposition = &d
			}
		}
		out.Status.Review = &c
	}
}

// DeepCopy returns a copy of the session.
func (in *AccessSession) DeepCopy() *AccessSession {
	out := new(AccessSession)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *AccessSession) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyInto copies the list into out.
func (in *AccessSessionList) DeepCopyInto(out *AccessSessionList) {
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = copyItems(in.Items, (*AccessSession).DeepCopyInto)
}

// DeepCopyObject implements runtime.Object.
func (in *AccessSessionList) DeepCopyObject() runtime.Object {
	out := new(AccessSessionList)
	in.DeepCopyInto(out)
	return out
}
