// capabilities.go — the optional capability interfaces of a provider.
//
// An adapter implements only those it needs. A caller reaches one with
// As[T](name): ok is false when the adapter does not implement T. An area
// that needs a new capability adds its interface here, with its reader;
// the registry needs no change.

package providers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// Preflighter runs before `tofu plan`. Replaces VPCQuotaHook and VPCReclaimHook.
type Preflighter interface {
	Preflight(ctx context.Context, in PreflightInput) (PreflightResult, error)
}

// PreflightInput is the input of Preflighter.Preflight.
type PreflightInput struct {
	Spec         ProvisionSpec
	ProtectedIDs map[string]struct{} // 8-character deployment-id prefixes that must not be touched
	// InState holds the resource instance addresses that the deployment's
	// OpenTofu state already holds; empty on a new install. An adapter
	// creates no object for an address in it: the state owns that one.
	InState  map[string]bool
	Progress func(msg string)
}

// PreflightResult is the result of Preflighter.Preflight.
type PreflightResult struct {
	// Imports are the objects the adapter created in the cloud before the
	// plan, for resources of the module to own. The engine imports each
	// into the state before `tofu plan`, so the plan uses the object instead
	// of creating its own, and the state knows every object of the install.
	Imports []StateImport
}

// StateImport is one object for `tofu import`.
type StateImport struct {
	Address string `json:"address"` // the module's resource instance address
	ID      string `json:"id"`      // the cloud's id of the object
	Label   string `json:"label"`   // what the object is (an IP address, a name), never a secret
}

// TenantChecker reads whether a cloud account holds what an installation
// document names, before anything is created there. It changes nothing.
// Reader: the command cloud-tenant-check.
type TenantChecker interface {
	// CheckTenant reads the region that creds name against profile, the pack's
	// profile with the installation document merged. An error is a key or a
	// document the check cannot begin with.
	CheckTenant(ctx context.Context, profile *cloudprofile.Profile, creds ProviderCreds) (TenantReport, error)
}

// TenantReport is one line for each thing that was looked for.
type TenantReport struct {
	Found   []string
	Missing []string
	// Unread is what the cloud did not tell. It is never taken for there.
	Unread []string
}

// Complete reports whether everything was read and is there.
func (r TenantReport) Complete() bool {
	return len(r.Found) > 0 && len(r.Missing) == 0 && len(r.Unread) == 0
}

// PostApplier runs after a successful `tofu apply`. Replaces NATEIPPreflightHook.
// An object that a PostApply step creates or replaces in the cloud is not in
// the state; such a step must return ReapplyNeeded instead, or the object
// must be made before the plan (PreflightResult.Imports).
type PostApplier interface {
	PostApply(ctx context.Context, in PostApplyInput) (PostApplyResult, error)
}

// PostApplyInput is the input of PostApplier.PostApply.
type PostApplyInput struct {
	Spec     ProvisionSpec
	Outputs  map[string]any // contract outputs, decoded JSON
	Progress func(msg string)
}

// PostApplyResult is the result of PostApplier.PostApply.
type PostApplyResult struct {
	ReapplyNeeded bool // true = the engine runs one more `tofu apply`
}

// ApplyErrorClassifier turns tofu error text into a decision. Replaces the
// provider string match of the provisioning engine.
type ApplyErrorClassifier interface {
	ClassifyApplyError(stderr string) ApplyErrorClass
}

// ApplyErrorClass is the decision of ApplyErrorClassifier.
type ApplyErrorClass struct {
	Retryable bool
	Reason    string // shown to the user; "" = use the engine's text
	// Addresses are the resource addresses the failure names. Across
	// consecutive retryable failures the engine counts the failures of each
	// address; an address that a failure does not name starts again at 0.
	Addresses []string
	// StopOnRepeat stops the retries when an address of this failure has now
	// failed three consecutive times: more attempts cannot help.
	StopOnRepeat bool
}

// RegionLabeler states the region label the provider's module derives, which
// every module of a deployment of more than one provider is told.
type RegionLabeler interface {
	// RegionLabel is the label of the region of code and cloudRegion, "" when
	// the part it is made of is empty.
	RegionLabel(code, cloudRegion string) string
}

// MachineTyper names the resource types of the provider's modules that are, or
// create, machines.
type MachineTyper interface {
	MachineTypes() []string
}

// MachineTypes are the machine resource types of every registered adapter.
func MachineTypes() []string {
	var out []string
	for _, name := range Names() {
		if t, ok, _ := As[MachineTyper](name); ok {
			out = append(out, t.MachineTypes()...)
		}
	}
	return out
}

// RegionLabelOf is the label <prefix>-<word>-rtz-prod, "" for an empty word.
func RegionLabelOf(prefix, word string) string {
	if strings.TrimSpace(word) == "" {
		return ""
	}
	return prefix + "-" + word + "-rtz-prod"
}

// OrphanSweeper replaces the five SweepOrphan* methods.
type OrphanSweeper interface {
	SweepKinds() []string // stable kind names, for logs and reports
	SweepOrphans(ctx context.Context, in SweepInput) (SweepResult, error)
}

// SweepInput is the input of OrphanSweeper.SweepOrphans.
type SweepInput struct {
	Creds        ProviderCreds
	CloudRegion  string
	ProtectedIDs map[string]struct{}
	// Ended are the installations of this provider whose record says that they
	// were wiped. An adapter whose mark names one installation removes only what
	// carries the mark of one of these.
	Ended       []EndedInstallation
	Destructive bool
	Progress    func(msg string)
}

// EndedInstallation is an installation that no longer exists.
type EndedInstallation struct {
	ID   string
	FQDN string
	// FQDNIsOwn is false when an installation that has not ended has the same
	// domain, or could have it. An adapter whose mark is the domain then reports
	// what it finds and removes nothing.
	FQDNIsOwn bool
	// EndedAt is when the wipe ended, zero when that is not known. A later
	// installation may have the same domain, also one that no record names: an
	// adapter whose mark is the domain removes only what was made before it.
	EndedAt      time.Time
	CloudRegions []string
}

// SweepResult is the result of OrphanSweeper.SweepOrphans.
type SweepResult struct {
	// Deleted is the count of each kind; without SweepInput.Destructive the
	// count of what would have been deleted.
	Deleted map[string]int
	// Remaining is what is still there of each installation of
	// SweepInput.Ended: its id -> the items.
	Remaining map[string][]string
	// NotSearched is why nobody looked for an installation of SweepInput.Ended:
	// its id -> the reason. An adapter names here each one it passes over.
	NotSearched map[string]string
}

// namedPerLine is the most items one progress line of a sweep names.
const namedPerLine = 20

// NotTouched is the progress line of a sweep for the items of one kind that it
// leaves alone: their count, why, and at most namedPerLine of them.
func NotTouched(kind, why string, items []string) string {
	named, more := slices.Sorted(slices.Values(items)), ""
	if len(named) > namedPerLine {
		named, more = named[:namedPerLine], fmt.Sprintf(" and %d more", len(items)-namedPerLine)
	}
	return fmt.Sprintf("%d %s %s, not touched: %s%s", len(items), kind, why, strings.Join(named, ", "), more)
}

// WithoutMark is the why of NotTouched for what no installation marked.
const WithoutMark = "without the mark of an installation"

// OfAnother is the why of NotTouched for what another installation marked.
const OfAnother = "of an installation that has not ended or is not known here"

// LivenessProber replaces HasServersByNamePrefix and the janitor's
// provider-name branch. It answers "does this deployment still own cloud
// resources".
type LivenessProber interface {
	HasLiveInfrastructure(ctx context.Context, deploymentID, sovereignFQDN string, creds ProviderCreds) (bool, error)
}

// KeptVariables marks an adapter whose provision-time variables file is kept
// at destroy when the request has no regions: its credentials come from the
// credential files, not from that file. RegionVariable names the variable
// that held the one cloud region before module contract version 1; a kept
// file's regions entries without cloud_region take its value. An empty name
// means that no file is kept.
type KeptVariables interface {
	RegionVariable() string
}

// KeptVolumes marks an adapter whose cluster stands on a machine that belongs
// to somebody else: its volumes are that owner's and a wipe leaves them where
// they are. The engine then deletes nothing inside the cluster before the
// adapter's Wipe, neither a volume claim nor a Service: the drain is there to
// make a cloud give back disks, balancers and addresses, and here is none. An
// adapter without it is drained before its destroy (providergroup.Wipe).
type KeptVolumes interface {
	VolumesStay()
}

// AddressNamer marks an adapter that connects to an address which the caller
// names in a credential field, and to no API of a cloud. The route that tries
// credentials asks for a signed-in session before it lets such an adapter
// connect (providers/tryroute), and the adapter opens every connection through
// providers/outbound.
type AddressNamer interface {
	AddressFields() []string
}

// MachineNamer marks an adapter whose deployment stands on one given machine.
// MachineFields are the credential fields that say which one. A call for an
// existing deployment that gives another value than its record is refused
// before anything is touched (providergroup.CallCredentials).
type MachineNamer interface {
	MachineFields() []string
}

// ShortNamer gives the short name of the cloud that its error texts and its
// operators use. The engine puts it in a message that sends a person to that
// cloud's quotas; without it the message says "the cloud".
type ShortNamer interface {
	ShortName() string
}

// FrontDoorReconciler replaces the gateway and console load-balancer member
// reconcilers. It is called by the in-Sovereign cloud controller, not by
// handlers.
type FrontDoorReconciler interface {
	ReconcileFrontDoor(ctx context.Context, in FrontDoorInput) (changed int, err error)
}

// ErrNoFrontDoor is wrapped by the error of ReconcileFrontDoor when the cloud
// holds no load balancer for the door: nothing was called, and a retry cannot
// help until the load balancer exists.
var ErrNoFrontDoor = errors.New("the cloud holds no load balancer for this front door")

// FrontDoorInput is the input of FrontDoorReconciler.ReconcileFrontDoor.
type FrontDoorInput struct {
	Creds         ProviderCreds
	CloudRegion   string
	SovereignFQDN string
	// DeploymentID, RegionKey and PrimaryRegionKey name the door exactly:
	// the deployment id is part of every resource name, and the region key
	// of the caller's region and of the primary region ("hw-<code>-rtz-prod",
	// the kit's SOVEREIGN_REGION_KEY and SOVEREIGN_PRIMARY_REGION) pick the
	// region's load balancer.
	DeploymentID     string
	RegionKey        string
	PrimaryRegionKey string
	Door             string // "gateway" | "console"
	PrimaryIPs       []string
	// PeerIPs are members the sweep keeps besides PrimaryIPs. Empty (not
	// nil): the pools hold exactly PrimaryIPs. nil: the caller does not know
	// them, and the adapter keeps every member that is not in the network of
	// the load balancer.
	PeerIPs []string
	// OwnNetwork, with PeerIPs nil, is the caller region's node network, a
	// CIDR: the sweep leaves every member whose address is outside it (a
	// member of another region) and removes a stale member inside it. Empty:
	// the adapter tells the other regions' members by its own rule (above).
	// It is ignored when PeerIPs is not nil.
	OwnNetwork string
	HTTPSPort  int
	HTTPPort   int
	// DNSPort is the host port of the door's name-server pools (dnsdist, 53
	// on the gateway); 0 leaves those pools alone (the console has none).
	DNSPort    int
	SweepStale bool
	Progress   func(msg string)
}

// ObjectStorageValidator replaces the second registry of package
// objectstorage. Same two methods, same signatures.
type ObjectStorageValidator interface {
	ObjectStorageEndpoint(region string) string
	ValidateObjectStorage(ctx context.Context, region, accessKey, secretKey string) (bool, error)
}

// KeyProber reports whether the cloud still accepts a credential. Every
// adapter implements it; the command provider-identity runs it as its verb
// probe.
type KeyProber interface {
	// ProbeKey asks the cloud once. (true, nil): the cloud accepts creds.
	// (false, nil): the cloud answered that it does not, the only answer
	// on which a caller may treat the key as dead. A non-nil error: the
	// state of the key is not known (no answer, a timeout, a rate limit, a
	// 5xx, an answer the adapter cannot read); the caller treats the key
	// neither as live nor as dead. The error text never holds a value of
	// creds.
	ProbeKey(ctx context.Context, creds ProviderCreds) (accepted bool, err error)
}

// AccountMatcher compares the account that a credential opens with the one an
// installation was made in. Every adapter implements it (the conformance test
// holds them to it); package providergroup asks it before a wipe or the janitor
// removes anything.
type AccountMatcher interface {
	// MatchAccount only reads. nil: creds open the account that made names. A
	// *FieldError: they do not, or the records do not tell; Field is the
	// credential's own key and Message what does not fit. Any other error: the
	// cloud did not tell, and the caller goes on with nothing. No text holds a
	// value of creds, of made.Access or an account's id.
	MatchAccount(ctx context.Context, creds ProviderCreds, made Made) error
}

// ErrAccountNotRecorded is joined to MatchAccount's refusal when nothing that
// the platform kept tells the account any more: no credential can be proved to
// be the right one, and no wipe can be allowed. A recorded credential that
// differs, one the cloud refuses, and a cloud that does not answer are not it.
var ErrAccountNotRecorded = errors.New("nothing that was kept tells the account of the installation")

// Made is what the platform kept of the making of one provider group.
type Made struct {
	// Resources are the managed resources of the group's OpenTofu state, or,
	// when a destroy emptied it, of the state before that destroy.
	Resources []MadeResource
	// Access holds the credentials of the group's variables file: those of its
	// create, or of the last wipe that was accepted.
	Access map[string]string
	// Prints holds AccessPrint of each part of the cloud's key the group was
	// last run with (ADR-0080).
	Prints map[string]string
}

// AccessPrint tells two values of the credential field apart without holding
// one: the HMAC-SHA256 of the field's name, keyed with the value. It is "" for
// no value.
func AccessPrint(field, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(value))
	mac.Write([]byte("openova cloud access print v1\n" + field))
	return hex.EncodeToString(mac.Sum(nil))
}

// Kept reports whether the platform kept credential key, or its print.
func (m Made) Kept(key string) bool {
	return strings.TrimSpace(m.Access[key]) != "" || m.Prints[key] != ""
}

// MadeResource is one instance of a managed resource.
type MadeResource struct {
	Type       string
	Attributes map[string]any
}

// Attribute returns the text attribute name of r, or "".
func (r MadeResource) Attribute(name string) string {
	s, _ := r.Attributes[name].(string)
	return strings.TrimSpace(s)
}

// SameAccess reports whether creds hold the kept value of credential key. A key
// that was not kept is never the same.
func (m Made) SameAccess(creds ProviderCreds, key string) bool {
	given := strings.TrimSpace(creds.Get(key))
	if print := m.Prints[key]; print != "" {
		return print == AccessPrint(key, given)
	}
	return given != "" && given == strings.TrimSpace(m.Access[key])
}

// IdentityManager mints and retires the cloud identity of one Sovereign and
// the keys of that identity. It backs the verbs mint, rotate and revoke of
// the command provider-identity. An adapter whose cloud cannot mint
// identities implements KeyProber alone.
//
// None of the three is atomic in the cloud, so the rotation of a key runs as
// separate calls in this order: RotateKey makes the new key, the caller hands
// it out and checks it with ProbeKey, and only then RevokeKey retires the old
// one. A failure at any point leaves the old key live, so the safe failure is
// two live keys; no method removes a key that a caller holds, except
// RevokeKey of that key.
//
// MintIdentity and RotateKey are idempotent by IdentityInput.RequestID: a
// repeat of a request id replaces the key that request made, whose secret
// cannot be told twice, and never makes another one. A caller repeats a
// request id only when it does not hold the answer. RevokeKey of a key that
// is already gone succeeds. Every error text is free of credential values.
type IdentityManager interface {
	KeyProber
	// MintIdentity makes the identity of one Sovereign (DeploymentID,
	// SovereignFQDN) and its first key, signed with the account credential
	// in Creds. It refuses when the identity already holds a key of another
	// request.
	MintIdentity(ctx context.Context, in IdentityInput) (IdentityOutput, error)
	// RotateKey makes a second key of the identity, signed with a key of it
	// in Creds. It refuses when the identity already holds two keys.
	RotateKey(ctx context.Context, in IdentityInput) (IdentityOutput, error)
	// RevokeKey deletes the key KeyID of the identity of the key in Creds.
	RevokeKey(ctx context.Context, in IdentityInput) error
}

// IdentityInput is the input of the methods of IdentityManager.
type IdentityInput struct {
	Creds         ProviderCreds // the credential that signs the call
	DeploymentID  string        // MintIdentity and RotateKey
	SovereignFQDN string        // MintIdentity and RotateKey
	KeyID         string        // RevokeKey only: the key to delete
	RequestID     string        // MintIdentity and RotateKey: the idempotency key of the call
}

// IdentityOutput is the new key of MintIdentity and RotateKey.
type IdentityOutput struct {
	Identity string        // the cloud's name of the identity
	KeyID    string        // identifier of the new key
	Creds    ProviderCreds // the new key, under the credential keys of the pack
}

// OwnKeyManager works on the keys of the identity a supplied key belongs to,
// signed with a key of that identity. It backs the own-key verbs of the command
// provider-identity. An adapter implements it exactly when its pack's profile
// says spec.identity.ownKey.api: caller. It mints no identity, so the pack's
// identity mode stays supplied.
//
// No method decides whether a key may be ended: the caller does, from what it
// recorded and from the answer of InspectOwnKeys. An error that wraps an
// *OwnKeyError is an answer of the cloud and says what it answered; after any
// other error of MakeOwnKey the cloud may have made a key, and after any other
// error of the three that change a key its state is not known and is read from
// InspectOwnKeys. No error text holds a value of a credential.
type OwnKeyManager interface {
	KeyProber
	// IdentityAddress is the address of the identity service that the own-key
	// calls go to with creds: https, a lower-case host, no slash at the end. The
	// record of a measurement names it, so that a Sovereign tells whether its own
	// cloud was measured. It is read from creds and the pack, without a call.
	IdentityAddress(creds ProviderCreds) (string, error)
	// AnswerToCall is AnswerToKey with one read-only call of a kind that a
	// Sovereign's key is used for: CallIdentity, CallMachines or CallStorage. A
	// cloud may report the use of a key at each of its services after another
	// time, so the measurement asks for each. Another kind is an error.
	AnswerToCall(ctx context.Context, creds ProviderCreds, call string) (accepted bool, answer string, err error)
	// AnswerToKey makes the call of ProbeKey and returns the cloud's answer to
	// creds in its own words, "<status> <error code>", or the status alone where
	// the answer holds no code. It judges nothing: which answer means that a key
	// is refused stands in the pack's profile, as it was measured. No answer is
	// an error.
	AnswerToKey(ctx context.Context, creds ProviderCreds) (accepted bool, answer string, err error)
	// InspectOwnKeys reads whose key signs the call and every key of that
	// identity. It changes nothing.
	InspectOwnKeys(ctx context.Context, creds ProviderCreds) (OwnKeys, error)
	// MakeOwnKey makes one more key of the identity. It is not idempotent:
	// nothing in the cloud names the request, so it is never repeated on an
	// error that is no answer.
	MakeOwnKey(ctx context.Context, creds ProviderCreds) (IdentityOutput, error)
	// DisableOwnKey switches the key keyID of the identity off and
	// EnableOwnKey on again. DeleteOwnKey deletes it, which cannot be undone.
	// DisableOwnKey and DeleteOwnKey refuse the key that signs the call.
	DisableOwnKey(ctx context.Context, creds ProviderCreds, keyID string) error
	EnableOwnKey(ctx context.Context, creds ProviderCreds, keyID string) error
	DeleteOwnKey(ctx context.Context, creds ProviderCreds, keyID string) error
}

// The kinds of call of AnswerToCall. CallIdentity is the call of AnswerToKey.
const (
	CallIdentity = "identity"
	CallMachines = "machines"
	CallStorage  = "storage"
)

// OwnKeys is the answer of InspectOwnKeys.
type OwnKeys struct {
	// User is the cloud's name of the identity.
	User string
	Keys []OwnKey
}

// OwnKeyCandidate has the calls of an OwnKeyManager as the vendor documents
// them, for a cloud on which nobody ran them. Its pack says ownKey.api: none,
// and only the measurement of the cloud uses them, on two keys made for it.
type OwnKeyCandidate interface {
	// OwnKeysPublished asks with one read whether the identity address of the
	// cloud publishes the calls on a caller's keys. An answer that says neither
	// is an error.
	OwnKeysPublished(ctx context.Context, creds ProviderCreds) (published bool, answer string, err error)
	OwnKeyCandidate() OwnKeyManager
}

// NoUseReported is OwnKey.LastUsedUnread where the cloud was read and answered
// that it knows no use of the key. Every other reason is a failed reading.
const NoUseReported = "the cloud reports no use of the key"

// OwnKey is one key of an identity.
type OwnKey struct {
	ID string
	// Active is the state the cloud lists: true switched on, false switched
	// off. A state the adapter does not know is an error, not a value.
	Active    bool
	CreatedAt time.Time
	// LastUsedAt is when the cloud last saw a use of the key, as it reports it.
	// How late and how coarsely it does stands in the pack's profile.
	// The zero time is no reading, for the reason in LastUsedUnread. Only the
	// reason NoUseReported is the cloud's word that it knows no use of the key.
	LastUsedAt     time.Time
	LastUsedUnread string
}

// OwnKeyErrorKind is what the cloud answered to a call of OwnKeyManager.
type OwnKeyErrorKind string

// The kinds. Each says that the call changed nothing.
const (
	// OwnKeyRightMissing: the identity may not make the call.
	OwnKeyRightMissing OwnKeyErrorKind = "right-missing"
	// OwnKeyLimitReached: the identity holds as many keys as the cloud allows.
	OwnKeyLimitReached OwnKeyErrorKind = "limit-reached"
	// OwnKeyUnsuitable: the caller is no user with keys of its own (the root of
	// the account, or a session of a role).
	OwnKeyUnsuitable OwnKeyErrorKind = "unsuitable-identity"
	// OwnKeyRefused: the cloud does not accept the key that signs the call.
	OwnKeyRefused OwnKeyErrorKind = "key-refused"
	// OwnKeyGone: the identity holds no key of that id.
	OwnKeyGone OwnKeyErrorKind = "key-gone"
	// OwnKeyNothingDone: any other refusal, a rate limit included.
	OwnKeyNothingDone OwnKeyErrorKind = "nothing-done"
)

// OwnKeyError is an answer of the cloud that says nothing was changed.
type OwnKeyError struct {
	Kind OwnKeyErrorKind
	// Said is the answer, without a value of a credential.
	Said string
}

func (e *OwnKeyError) Error() string { return string(e.Kind) + ": " + e.Said }
