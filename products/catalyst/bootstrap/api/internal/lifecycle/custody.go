// The parent side of the release (SOV-430).
//
// A child Sovereign that holds its own OpenTofu state releases its parent: it
// calls POST /api/v1/handover/finalise/{id} with its release token. The parent
// purges every place where it holds something of the child, scans every place
// again and answers with what it found after the purge, the custody report.
// GET /api/v1/deployments/{id}/custody answers the same scan at any time.
//
// The places, read on every scan, never from a flag:
//
//	place             where                                       Finalise
//	tofuWorkdir       <Tofu>/<id>/, and <Tofu>/<id>~r<n>/ of      removes each directory
//	                  each further cloud of the child
//	stateFile         terraform.tfstate in any of them            (with it)
//	variablesFile     tofu.auto.tfvars.json in any of them        (with it)
//	kubeconfigs       <id>.yaml, <id>-<region>.yaml in each       removes each file
//	                  kubeconfig directory
//	peerTokens        <id>.peer, <id>-<region>.peer in each one   removes each file
//	otherFiles        every other file of the child there (node   removes each file
//	                  address, cloud-init log, temporary file),
//	                  and a temporary file of its record
//	clusterClients    the cluster cache's clients <id>, <id>-*     drops them (after the files)
//	cacheSnapshots    <Snapshots>/<id>-<kind>.json and            removes each file
//	                  <id>-<region>-<kind>.json
//	jobRecords        the files under <Jobs>/<id>/                removes the directory
//	cloudCredential   the request held in memory and the record   the redaction marker
//	                  on disk: a secret value of the credentials  in place of each value
//	                  map or of a further cloud's entry, an
//	                  Object Storage key
//	standingLoops     the parent's loops (Loops) and helm         cancels them, wakes the
//	                  watchers of the child                       loops
//	releaseToken      the SHA-256 of each valid one on the        dropped with the record
//	                  record
//	deploymentRecord  <Records>/<id>.json and the record in       the tombstone
//	                  memory: full or tombstone
//
// A place that is not configured, or whose directory or file cannot be read,
// is not known: the report names it, says nothing is held only when every
// place was read, and a release with a place not known is not complete.
//
// The child's cloud key. The parent holds no copy of it for the child after
// the purge, but it may use the same key for itself or know it from another
// deployment. It compares before the first purge, which removes what is
// compared, saves the result on the record, and gives that saved result in
// every report from then on (operatorCredentialSame, credentialKnownElsewhere).
//
// The release token. The parent mints it (MintReleaseToken) when it begins to
// send the child its OpenTofu archive, at the hand-over, at every re-mint and
// after a restart that finds the archive not confirmed, puts only its SHA-256 on
// the record (saved before the send) and sends it in the archive; the child
// seals it with the archive. It authorises one call, POST
// /api/v1/handover/finalise/{id} of that deployment, and nothing else. It is
// valid from that send until the child confirms a later one or a release
// completes. A send that was not confirmed replaces no token: the child may have
// refused it and hold the token before it, or have taken it and its answer was
// lost. Once the child has released itself no new token reaches it, so the one it
// holds must stay valid. After the release
// the tombstone holds no hash, so a second use is refused (401). After a
// release that is not complete the token is kept, so the child calls again and
// the purge converges; a hold found only by the scan after the tombstone is
// saved is answered 500 held-after-release, the token is used by then, and the
// custody report names the hold. It is compared in constant time and appears
// in no log line, no error text and, in clear, on no record.
//
// What is left to remove. The tombstone carries a note of what the parent still
// has to remove (store.Custody.ToRemove): its own holds, until the scan after
// the tombstone finds none, and the right of a child with an own mail service
// to send notices here, until the notification service has ended it. Note and
// tombstone are one save, so a parent that stops after it finds at its start
// what to finish (Resume, custody_finish.go).
//
// Released is final. A released child keeps a tombstone: its id, names, owner,
// times, name servers and the custody fields. That record (GET
// /api/v1/deployments/{id}) and the custody report stay readable; every route
// that acts on the child's cloud resources or clusters answers 409
// (RefuseReleased). One thing on the tombstone still changes, once: the report
// that the child was decommissioned takes the fingerprint of its cloud key off
// (Decommissioned).
package lifecycle

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The custody states of a child, the deployment status of a released one, the
// accounts a child lives in and the two shapes of its record.
const (
	CustodyHeld       = "held"
	CustodyHandedOver = "handed-over"
	CustodyReleased   = "released"

	StatusReleased = store.StatusReleased

	AccountParentAdministered = "parent-administered"
	AccountOwnerHeld          = "owner-held"
	accountNotRecorded        = "not-recorded"

	RecordFull      = "full"
	RecordTombstone = "tombstone"
	recordNotKnown  = "not-known"
)

// ReleasedMessage is the sentence of the 409 a released child answers.
const ReleasedMessage = "This Sovereign has been released by its parent. The parent keeps no copy of its credentials, OpenTofu state or kubeconfigs, so it can neither change nor destroy its cloud resources. The deployment record and the custody report stay readable; the owner decommissions the Sovereign with the owner's own cloud credential."

// RefuseReleased answers 409 {"error":"released","message":ReleasedMessage}
// and returns true when status is the status of a released child.
func RefuseReleased(w http.ResponseWriter, status string) bool {
	if status != StatusReleased {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": "released", "message": ReleasedMessage})
	return true
}

// CloudAccount says which account a child lives in, from whether the parent's
// operator credentials filled any key of its request. It is written once, at
// creation, and never names a credential.
func CloudAccount(operatorFilled bool) string {
	if operatorFilled {
		return AccountParentAdministered
	}
	return AccountOwnerHeld
}

// MintReleaseToken returns a new release token, 32 random bytes in hex, and
// the SHA-256 (hex) of it that the parent keeps.
func MintReleaseToken() (token, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("read random bytes: %w", err)
	}
	token = hex.EncodeToString(b)
	return token, tokenHash(token), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// releases reports whether token is one of those that release the child.
func releases(custody store.Custody, token string) bool {
	match := false
	for _, hash := range custody.ReleaseTokenHashes() {
		match = tokenMatches(hash, token) || match
	}
	return match
}

// tokenMatches compares the hash of token with hash in constant time. An
// empty hash or token never matches.
func tokenMatches(hash, token string) bool {
	if hash == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tokenHash(token)), []byte(hash)) == 1
}

var mintLocks, releaseLocks sync.Map

func lockOf(m *sync.Map, id string) func() {
	v, _ := m.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// LockMint orders the sends of a child's archive: the sender holds it from
// the mint of the token to the end of the send, so the token the child holds
// last is the one whose hash the parent saved last. It returns the unlock.
func LockMint(id string) func() { return lockOf(&mintLocks, id) }

// LockRelease is held by a release for its whole run and by a sender from its
// check that the child is not released to the save of the new hash, so no
// token is minted for a released child. A strike of the note and the scan of a
// custody report hold it too: a save has a temporary file for a moment, which a
// scan beside it would report as a hold. It returns the unlock.
func LockRelease(id string) func() { return lockOf(&releaseLocks, id) }

// CredentialHeld reports whether a request holds the child's cloud
// credential: a value of the credentials map, or of the entry of a further
// cloud, that the cloud profile does not mark as not secret, an Object Storage
// key or the kubeconfig bearer token, set and not the redaction marker. The
// keys are those store.Redact keeps.
func CredentialHeld(req provisioner.Request) bool {
	secret := func(provider string, creds map[string]string) bool {
		plain := provisioner.StoredCredentialKeys(provider)
		for k, v := range creds {
			if isSet(v) && !plain[k] {
				return true
			}
		}
		return false
	}
	if secret(provisioner.ResolveProvider(&req), req.Credentials) {
		return true
	}
	for provider, creds := range req.CredentialsByProvider {
		if secret(provider, creds) {
			return true
		}
	}
	return isSet(req.ObjectStorageAccessKey) || isSet(req.ObjectStorageSecretKey) || isSet(req.KubeconfigBearerToken)
}

func isSet(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != provisioner.RedactedMarker
}

// Tombstone is what the parent keeps of a released child: the id, the
// names, the owner, the times, the hand-over times, the name servers, the
// Organization pool domains, the mark and the fingerprint of the cloud key and
// the custody fields, with status released.
// The tombstone of a tombstone is itself.
func Tombstone(rec store.Record, releasedAt time.Time, serial int64, lineage string) store.Record {
	at := releasedAt.UTC()
	adopted := rec.AdoptedAt
	if adopted == nil {
		adopted = &at
	}
	var res *provisioner.Result
	if r := rec.Result; r != nil && (r.Phase1FinishedAt != nil || r.HandoverFiredAt != nil || r.HandoverCompletedAt != nil || len(r.NameServers) > 0) {
		res = &provisioner.Result{Phase1FinishedAt: r.Phase1FinishedAt, HandoverFiredAt: r.HandoverFiredAt,
			HandoverCompletedAt: r.HandoverCompletedAt, NameServers: slices.Clone(r.NameServers)}
	}
	pools := slices.DeleteFunc(slices.Clone(rec.Request.ParentDomains), func(pd provisioner.ParentDomain) bool {
		return pd.Role != provisioner.ParentDomainRoleOrgPool
	})
	return store.Record{
		ID:     rec.ID,
		Status: StatusReleased,
		Request: store.RedactedRequest{OrgName: rec.Request.OrgName, OrgEmail: rec.Request.OrgEmail,
			SovereignFQDN: rec.Request.SovereignFQDN, OrgNames: rec.Request.OrgNames, ParentDomains: pools,
			CloudCredentialShared: rec.Request.CloudCredentialShared, CloudCredentialFingerprint: rec.Request.CloudCredentialFingerprint},
		Result:     res,
		StartedAt:  rec.StartedAt,
		FinishedAt: rec.FinishedAt,
		AdoptedAt:  adopted,
		OwnerEmail: rec.OwnerEmail,
		KeysSealed: rec.KeysSealed, // names an entry of the secret store until its removal is confirmed
		Custody: store.Custody{CloudAccount: rec.Custody.CloudAccount, ReleasedAt: &at,
			StateSerial: &serial, StateLineage: lineage, MailService: rec.Custody.MailService,
			OperatorCredentialSame: rec.Custody.OperatorCredentialSame, CredentialKnownElsewhere: rec.Custody.CredentialKnownElsewhere,
			CredentialAdopted: rec.Custody.CredentialAdopted, CredentialFreedAt: rec.Custody.CredentialFreedAt,
			ToRemove: slices.Clone(rec.Custody.ToRemove)},
	}
}

// IsTombstone reports whether rec holds nothing beyond its tombstone.
func IsTombstone(rec store.Record) bool {
	c := rec.Custody
	if c.ReleasedAt == nil || c.StateSerial == nil {
		return false
	}
	a, errA := json.Marshal(rec)
	b, errB := json.Marshal(Tombstone(rec, *c.ReleasedAt, *c.StateSerial, c.StateLineage))
	return errA == nil && errB == nil && string(a) == string(b)
}

// Places are the directories of the parent's stores. An empty one is not
// configured, and what it would hold is not known.
type Places struct {
	Tofu        string   // the OpenTofu work directories, <Tofu>/<id>/ and <Tofu>/<id>~r<n>/
	Kubeconfigs []string // the kubeconfig directories
	Snapshots   string   // the cluster cache's snapshot directory
	Jobs        string   // the job records, <Jobs>/<id>/
	Records     string   // the deployment records, <Records>/<id>.json
}

// SnapshotDir is the cluster cache's snapshot directory, as
// k8scache.FactoryFromEnv reads it.
func SnapshotDir() string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_K8SCACHE_SNAPSHOT_DIR")); v != "" {
		return v
	}
	return "/var/cache/sov-cache"
}

// Child is what the parent holds of a child in memory, read now.
type Child struct {
	Record          store.Record // the record as the parent would save it now
	CloudCredential bool         // the request in memory holds the cloud credential
	StandingLoops   []string     // the loops and watchers that run now for the child
	ClusterClients  []string     // the cluster cache's clients of the child
}

// CustodyStore is the parent's side of a child, in memory.
type CustodyStore interface {
	// Child reads the child id now; false for an unknown id.
	Child(id string) (Child, bool)
	// Places are the directories of the parent's stores.
	Places() Places
	// CompareKeys compares the child's cloud keys with the parent's own and
	// with those of the other deployments, and saves the result on the record.
	// A result that is already saved stays: a purge may have removed what the
	// comparison needs.
	CompareKeys(id string) error
	// Unwatch cancels the child's watchers and wakes its standing loops.
	Unwatch(id string)
	// Forget drops the cluster cache's clients of the child and puts the
	// redaction marker in place of its credential in memory.
	Forget(id string)
	// Release saves tomb as the child's record and holds it in memory in
	// place of the full record. It then calls EndCaller.
	// The tombstone of a released child is replaced only by the same one with
	// its cloud key freed (Decommissioned); the store refuses any other.
	Release(id string, tomb store.Record) error
	// EndCaller starts to end the right of a child with an own mail service to
	// send notices here, returns at once and strikes store.RemoveCaller when the
	// right has ended, under LockRelease. Any other child keeps its right.
	EndCaller(id, mailService string)
	// Strike takes done off the note of the released child (store.Strike), on
	// disk and in memory. It never writes a removed record again.
	Strike(id, done string) error
}

// Holds says what the parent holds of the child at each place. A pointer is
// nil, written null, when its place is not known.
type Holds struct {
	TofuWorkdir      *bool  `json:"tofuWorkdir"`
	StateFile        *bool  `json:"stateFile"`
	VariablesFile    *bool  `json:"variablesFile"`
	Kubeconfigs      *int   `json:"kubeconfigs"`
	PeerTokens       *int   `json:"peerTokens"`
	OtherFiles       *int   `json:"otherFiles"`
	ClusterClients   int    `json:"clusterClients"`
	CacheSnapshots   *int   `json:"cacheSnapshots"`
	JobRecords       *int   `json:"jobRecords"`
	CloudCredential  *bool  `json:"cloudCredential"`
	StandingLoops    int    `json:"standingLoops"`
	ReleaseToken     bool   `json:"releaseToken"`
	DeploymentRecord string `json:"deploymentRecord"`
}

// Report is the custody report: what the parent holds of the child, found by
// a scan over every place. Found names each place that holds something,
// NotKnown each place that could not be read; NothingHeld is true only when
// both are empty. Failed names each place a release could not purge.
type Report struct {
	DeploymentID        string   `json:"deploymentId"`
	SovereignFQDN       string   `json:"sovereignFQDN"`
	State               string   `json:"state"`
	Holds               Holds    `json:"holds"`
	CloudAccount        string   `json:"cloudAccount"`
	HandoverCompletedAt string   `json:"handoverCompletedAt,omitempty"`
	ReleasedAt          string   `json:"releasedAt,omitempty"`
	CredentialFreedAt   string   `json:"credentialFreedAt,omitempty"`
	GeneratedAt         string   `json:"generatedAt"`
	Found               []string `json:"found"`
	NotKnown            []string `json:"notKnown"`
	// Unreadable gives, for each place not known, the sentence of its read.
	Unreadable map[string]string `json:"unreadable,omitempty"`
	// OperatorCredentialSame says for each cloud of the child whether the
	// parent's own operator credential is the child's key, so that the parent
	// goes on knowing it; CredentialKnownElsewhere whether another deployment
	// here has it. Absent until the child asked for its release.
	OperatorCredentialSame   map[string]bool `json:"operatorCredentialSame,omitempty"`
	CredentialKnownElsewhere map[string]bool `json:"credentialKnownElsewhere,omitempty"`

	// ToRemove is what the parent still has to remove of a released child, as
	// its note says (store.Custody.ToRemove). Only GET .../custody gives it.
	ToRemove []string `json:"toRemove,omitempty"`

	NothingHeld bool     `json:"nothingHeld"`
	Failed      []string `json:"failed,omitempty"`
	Error       string   `json:"error,omitempty"`
	Detail      string   `json:"detail,omitempty"`
}

var errNotConfigured = errors.New("its directory is not configured")

// Custody serves the release, the custody report and the report of a
// decommission.
type Custody struct {
	Store CustodyStore
	Log   *slog.Logger
	Now   func() time.Time  // nil: time.Now
	Audit func() *audit.Bus // the bus of Decommissioned; nil, or a nil bus, records nothing (a test)
	// remove removes one path; nil: os.RemoveAll. A test fails it.
	remove func(string) error
}

func (c *Custody) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

func (c *Custody) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Custody) rm(path string) error {
	if c.remove != nil {
		return c.remove(path)
	}
	return os.RemoveAll(path)
}

// rmWorkdir is rm for a work folder: the key of its state goes with the last one.
func (c *Custody) rmWorkdir(path string) error {
	if c.remove != nil {
		return c.remove(path)
	}
	return provisioner.RemoveWorkdir(path)
}

func stateOf(rec store.Record) string {
	switch {
	case rec.Status == StatusReleased:
		return CustodyReleased
	case rec.Result != nil && rec.Result.HandoverCompletedAt != nil:
		return CustodyHandedOver
	default:
		return CustodyHeld
	}
}

// ofChild reports whether a file name is one of deployment id: <id>.<...> or
// <id>-<...>, or a hidden temporary file of one. A deployment id is 16 hex
// digits, so no other id matches.
func ofChild(name, id string) bool {
	n := strings.TrimPrefix(name, ".")
	return strings.HasPrefix(n, id+".") || strings.HasPrefix(n, id+"-")
}

// childNames returns the names of the child's files in dir. A directory that
// does not exist holds nothing; one that is not configured or cannot be read
// is an error.
func childNames(dir, id string) ([]string, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errNotConfigured
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if ofChild(e.Name(), id) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// kubeconfigDirs returns the configured kubeconfig directories, each once.
func kubeconfigDirs(p Places) []string {
	var out []string
	for _, d := range p.Kubeconfigs {
		if strings.TrimSpace(d) != "" && !slices.Contains(out, filepath.Clean(d)) {
			out = append(out, filepath.Clean(d))
		}
	}
	return out
}

// kubeconfigKinds are the kinds of file RemoveKubeconfigs may remove: what the
// cluster cache reads as a cluster (k8scache.LoadClustersFromDir), the peer
// credential and the node address of a region.
var kubeconfigKinds = []string{".yaml", ".yml", ".kubeconfig", ".peer", ".nodeip"}

// isKubeconfigFile reports whether the name is of one of kubeconfigKinds, or
// is the temporary file of one, .<name>.<random>.tmp, that a write which was
// cut off left with the credential in it.
func isKubeconfigFile(name string) bool {
	if n, ok := strings.CutSuffix(name, ".tmp"); ok && strings.HasPrefix(n, ".") {
		name = strings.TrimSuffix(n, filepath.Ext(n))
	}
	return slices.Contains(kubeconfigKinds, filepath.Ext(name))
}

// RemoveKubeconfigs removes the kubeconfigs of deployment id from the
// directories dirs: the document of each region, with its peer credential and
// its address. Every other file stays, above all the first-boot logs in the
// same directory: they are kept to be read after the record is gone, and can
// be all that tells why an install failed. A file or a directory that is not
// there is no error.
func RemoveKubeconfigs(id string, dirs ...string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("no deployment id: no kubeconfig is removed")
	}
	var errs []error
	for _, dir := range kubeconfigDirs(Places{Kubeconfigs: dirs}) {
		names, err := childNames(dir, id)
		errs = append(errs, err)
		for _, n := range names {
			if !isKubeconfigFile(n) {
				continue
			}
			if err := os.Remove(filepath.Join(dir, n)); !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func kindOf(name string) string {
	switch {
	case strings.HasSuffix(name, ".yaml"):
		return "kubeconfigs"
	case strings.HasSuffix(name, ".peer"):
		return "peerTokens"
	default:
		return "otherFiles"
	}
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func countFiles(dir string) (int, error) {
	n := 0
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return n, err
}

// readRecord reads <Records>/<id>.json. ok is false when the file does not
// exist.
func readRecord(dir, id string) (rec store.Record, ok bool, err error) {
	if strings.TrimSpace(dir) == "" {
		return rec, false, errNotConfigured
	}
	raw, err := fs.ReadFile(os.DirFS(dir), id+".json")
	if errors.Is(err, fs.ErrNotExist) {
		return rec, false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	return rec, err == nil, err
}

// scanner collects one scan.
type scanner struct {
	holds    Holds
	found    []string
	notKnown []string
	why      map[string]string
}

// unknown names place as not known, with the sentence of the failed read.
func (s *scanner) unknown(place string, err error) {
	if !slices.Contains(s.notKnown, place) {
		s.notKnown = append(s.notKnown, place)
	}
	if s.why == nil {
		s.why = map[string]string{}
	}
	if _, ok := s.why[place]; !ok {
		s.why[place] = place + " cannot be read: " + err.Error()
	}
}

func (s *scanner) flag(place string, read bool, err error) *bool {
	if err != nil {
		s.unknown(place, err)
		return nil
	}
	if read {
		s.found = append(s.found, place)
	}
	return &read
}

func (s *scanner) count(place string, n int, err error) *int {
	if err != nil {
		s.unknown(place, err)
		return nil
	}
	if n > 0 {
		s.found = append(s.found, place)
	}
	return &n
}

// workdirs lists the OpenTofu work directories of the child: one for each of
// its clouds, <id> for the first and <id>~r<n> for a further one. A child
// whose first cloud's directory alone was looked at would be called purged
// while the parent still held the state and the key of its second cloud.
func workdirs(tofu, id string) ([]string, error) {
	if strings.TrimSpace(tofu) == "" {
		return nil, errNotConfigured
	}
	entries, err := os.ReadDir(tofu)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if providergroup.DeploymentIDOfWorkdir(e.Name()) == id {
			out = append(out, filepath.Join(tofu, e.Name()))
		}
	}
	return out, err
}

// scan reads every place of the child now.
func (c *Custody) scan(id string, child Child) Report {
	p := c.Store.Places()
	var s scanner
	work, workErr := workdirs(p.Tofu, id)
	for _, f := range []struct {
		place string
		file  string
		into  **bool
	}{
		{"tofuWorkdir", "", &s.holds.TofuWorkdir},
		{"stateFile", "terraform.tfstate", &s.holds.StateFile},
		{"variablesFile", "tofu.auto.tfvars.json", &s.holds.VariablesFile},
	} {
		held, err := false, workErr
		for _, dir := range work {
			one, oneErr := exists(filepath.Join(dir, f.file))
			held, err = held || one, errors.Join(err, oneErr)
		}
		if held {
			err = nil // one found is enough to say that the place holds something
		}
		*f.into = s.flag(f.place, held, err)
	}

	kinds := map[string]int{}
	var kubeErr error
	dirs := kubeconfigDirs(p)
	if len(dirs) == 0 {
		kubeErr = errNotConfigured
	}
	for _, dir := range dirs {
		names, err := childNames(dir, id)
		if err != nil {
			kubeErr = err
		}
		for _, n := range names {
			kinds[kindOf(n)]++
		}
	}
	recordTemps, recordErr := childNames(p.Records, id)
	recordTemps = slices.DeleteFunc(recordTemps, func(n string) bool { return n == id+".json" })
	s.holds.Kubeconfigs = s.count("kubeconfigs", kinds["kubeconfigs"], kubeErr)
	s.holds.PeerTokens = s.count("peerTokens", kinds["peerTokens"], kubeErr)
	s.holds.OtherFiles = s.count("otherFiles", kinds["otherFiles"]+len(recordTemps), errors.Join(kubeErr, recordErr))

	s.holds.ClusterClients = len(child.ClusterClients)
	if s.holds.ClusterClients > 0 {
		s.found = append(s.found, "clusterClients")
	}
	snaps, err := childNames(p.Snapshots, id)
	s.holds.CacheSnapshots = s.count("cacheSnapshots", len(snaps), err)
	jobs, err := 0, errNotConfigured
	if strings.TrimSpace(p.Jobs) != "" {
		jobs, err = countFiles(filepath.Join(p.Jobs, id))
	}
	s.holds.JobRecords = s.count("jobRecords", jobs, err)

	disk, onDisk, diskErr := readRecord(p.Records, id)
	diskCred := onDisk && CredentialHeld(disk.Request.ToProvisionerRequest())
	if child.CloudCredential || diskCred {
		s.holds.CloudCredential = s.flag("cloudCredential", true, nil)
	} else {
		s.holds.CloudCredential = s.flag("cloudCredential", false, diskErr)
	}

	s.holds.StandingLoops = len(child.StandingLoops)
	if s.holds.StandingLoops > 0 {
		s.found = append(s.found, "standingLoops")
	}
	s.holds.ReleaseToken = len(child.Record.Custody.ReleaseTokenHashes()) > 0 || len(disk.Custody.ReleaseTokenHashes()) > 0
	if s.holds.ReleaseToken {
		s.found = append(s.found, "releaseToken")
	}
	switch {
	case !IsTombstone(child.Record) || (onDisk && !IsTombstone(disk)):
		s.holds.DeploymentRecord = RecordFull
		s.found = append(s.found, "deploymentRecord")
	case diskErr != nil:
		s.holds.DeploymentRecord = recordNotKnown
		s.unknown("deploymentRecord", diskErr)
	default:
		s.holds.DeploymentRecord = RecordTombstone
	}

	rec := child.Record
	rep := Report{
		DeploymentID:  id,
		SovereignFQDN: rec.Request.SovereignFQDN,
		State:         stateOf(rec),
		Holds:         s.holds,
		CloudAccount:  rec.Custody.CloudAccount,
		GeneratedAt:   c.now().Format(time.RFC3339),
		Found:         append([]string{}, s.found...),
		NotKnown:      append([]string{}, s.notKnown...),
		Unreadable:    s.why,

		OperatorCredentialSame: rec.Custody.OperatorCredentialSame, CredentialKnownElsewhere: rec.Custody.CredentialKnownElsewhere,
	}
	rep.NothingHeld = len(rep.Found) == 0 && len(rep.NotKnown) == 0
	if rep.CloudAccount == "" {
		rep.CloudAccount = accountNotRecorded
	}
	if rec.Result != nil && rec.Result.HandoverCompletedAt != nil {
		rep.HandoverCompletedAt = rec.Result.HandoverCompletedAt.UTC().Format(time.RFC3339)
	}
	if rec.Custody.ReleasedAt != nil {
		rep.ReleasedAt = rec.Custody.ReleasedAt.UTC().Format(time.RFC3339)
	}
	if rec.Custody.CredentialFreedAt != nil {
		rep.CredentialFreedAt = rec.Custody.CredentialFreedAt.UTC().Format(time.RFC3339)
	}
	return rep
}

// Report handles GET /api/v1/deployments/{id}/custody: the custody report of
// a child of the session's owner, 404 for an unknown id or another owner's.
func (c *Custody) Report(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	child, ok := c.child(id)
	if !ok || !owns(r, DeploymentRecord{OwnerEmail: child.Record.OwnerEmail}) {
		refuse(w, http.StatusNotFound, "unknown-deployment", "no deployment "+id+" of this session")
		return
	}
	defer LockRelease(id)()
	if child, ok = c.child(id); !ok {
		refuse(w, http.StatusNotFound, "unknown-deployment", "no deployment "+id+" of this session")
		return
	}
	rep := c.scan(id, child)
	if rep.State == CustodyReleased {
		rep.ToRemove = child.Record.Custody.Owed()
	}
	writeJSON(w, http.StatusOK, rep)
}

func (c *Custody) child(id string) (Child, bool) {
	if !deploymentID.MatchString(id) || c.Store == nil {
		return Child{}, false
	}
	return c.Store.Child(id)
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// The mail service a child chooses at its release (ADR-0044 N9). It travels as
// the query parameter mailService: a parent of an older release refuses an
// unknown field of the body, but reads past an unknown parameter.
//
// credential=adopted says in the same way that the child goes on with the key
// it was created with: no key was revoked, whatever cloudCredentialRevoked
// says, which a parent of an older release demands to be true.
const (
	CredentialParam   = "credential"
	CredentialAdopted = "adopted"
	MailServiceParam  = "mailService"
	MailServiceOwn    = store.MailServiceOwn
	MailServiceParent = "parent"
)

// finaliseBody is the body of a release: the serial and lineage of the
// OpenTofu state the child holds, and that the child revoked the parent's
// bootstrap access and cloud credential.
type finaliseBody struct {
	StateSerial            *int64  `json:"stateSerial"`
	StateLineage           *string `json:"stateLineage"`
	BootstrapAccessRevoked *bool   `json:"bootstrapAccessRevoked"`
	CloudCredentialRevoked *bool   `json:"cloudCredentialRevoked"`
}

func decodeFinalise(r io.Reader) (finaliseBody, error) {
	var b finaliseBody
	d := json.NewDecoder(io.LimitReader(r, 1<<16))
	d.DisallowUnknownFields()
	if err := d.Decode(&b); err != nil {
		return b, fmt.Errorf("the body is not the release body: %w", err)
	}
	switch {
	case b.StateSerial == nil || *b.StateSerial < 0:
		return b, errors.New("stateSerial must be an integer of 0 or more")
	case b.StateLineage == nil || !uuid.MatchString(*b.StateLineage):
		return b, errors.New("stateLineage must be a UUID")
	case b.BootstrapAccessRevoked == nil || b.CloudCredentialRevoked == nil:
		return b, errors.New("bootstrapAccessRevoked and cloudCredentialRevoked are required")
	}
	return b, nil
}

// stateRefusal compares the parent's OpenTofu state of the child, when it
// still holds one, with the state the child says it holds: the same lineage
// and a serial not lower. It returns the reason of a refusal, or "".
func stateRefusal(tofu, id string, serial int64, lineage string) string {
	if strings.TrimSpace(tofu) == "" {
		return ""
	}
	raw, err := fs.ReadFile(os.DirFS(tofu), id+"/terraform.tfstate")
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return notHeld(raw, err, serial, lineage)
}

// notHeld compares the state file raw of the parent, or the error of its read,
// with the serial and lineage the child names.
func notHeld(raw []byte, err error, serial int64, lineage string) string {
	var st struct {
		Serial  *int64 `json:"serial"`
		Lineage string `json:"lineage"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &st)
	}
	switch {
	case err != nil:
		return "the parent's OpenTofu state of the child cannot be read, so the parent cannot tell that the child holds it: " + err.Error()
	case st.Lineage != lineage:
		return "the child's state lineage is " + lineage + ", the parent's is " + st.Lineage + ": the child does not hold the state the parent handed over"
	case st.Serial != nil && serial < *st.Serial:
		return fmt.Sprintf("the child's state serial is %d, lower than the parent's %d: the child does not hold the latest state", serial, *st.Serial)
	}
	return ""
}

// Finalise handles POST /api/v1/handover/finalise/{id}, the release of a
// child by itself, authorised by its release token (Authorization: Bearer):
//
//	401 bad-token        an unknown id, an absent or wrong token, or a used one
//	409 not-handed-over  the hand-over of the child is not complete
//	400 bad-body         not {"stateSerial":int>=0,"stateLineage":"<uuid>",
//	                     "bootstrapAccessRevoked":bool,"cloudCredentialRevoked":bool}
//	400 bad-held-state   a heldState of the query is not
//	                     r<n>[/tofu-state/<unit>]:<serial>:<lineage>
//	400 bad-mail-service mailService is given and neither own nor parent; a
//	                     child of an older release does not give it
//	409 flag-not-true    a flag of the body is false (detail names it)
//	409 state-not-held   the parent's OpenTofu state of the child is not the
//	                     one the body names (lineage), or newer (serial);
//	                     or a state of a further cloud of the child is not
//	                     one a heldState of the query names; nothing was
//	                     purged
//	500 not-compared     the comparison of the child's cloud key could not be
//	                     saved; nothing was purged and the child keeps its token
//	500 the report       a place still holds something or is not known after
//	                     the purge; failed names each place not purged; the
//	                     child is NOT released and keeps its token
//	500 the report       held-after-release: the tombstone is saved, but the
//	                     scan after it still finds a hold; the custody report
//	                     names it (the token is used), and the next start of
//	                     the parent purges again (Resume)
//	200 the report       released: the record is the tombstone, nothing held
//
// A repeat after a not-released 500 purges again and converges.
func (c *Custody) Finalise(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		token = ""
	}
	// Only a known id takes the release lock: the route needs no session, so
	// a lock per id a caller makes up would grow releaseLocks without bound.
	if _, known := c.child(id); !known {
		refuse(w, http.StatusUnauthorized, "bad-token", "not the release token of this deployment")
		return
	}
	defer LockRelease(id)()
	child, ok := c.child(id)
	if !ok || !releases(child.Record.Custody, strings.TrimSpace(token)) {
		refuse(w, http.StatusUnauthorized, "bad-token", "not the release token of this deployment")
		return
	}
	if st := stateOf(child.Record); st != CustodyHandedOver {
		refuse(w, http.StatusConflict, "not-handed-over", "the child is "+st)
		return
	}
	body, err := decodeFinalise(r.Body)
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	held, err := decodeHeldStates(r.URL.Query()[HeldStateParam])
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-held-state", err.Error())
		return
	}
	mailService := r.URL.Query().Get(MailServiceParam)
	if mailService != "" && mailService != MailServiceOwn && mailService != MailServiceParent {
		refuse(w, http.StatusBadRequest, "bad-mail-service", MailServiceParam+" must be "+MailServiceOwn+" or "+MailServiceParent)
		return
	}
	for _, f := range []struct {
		name string
		val  bool
	}{{"bootstrapAccessRevoked", *body.BootstrapAccessRevoked}, {"cloudCredentialRevoked", *body.CloudCredentialRevoked}} {
		if !f.val {
			refuse(w, http.StatusConflict, "flag-not-true", f.name)
			return
		}
	}
	places := c.Store.Places()
	if why := stateRefusal(places.Tofu, id, *body.StateSerial, *body.StateLineage); why != "" {
		refuse(w, http.StatusConflict, "state-not-held", why)
		return
	}
	if why := furtherStateRefusal(places.Tofu, id, held); why != "" {
		refuse(w, http.StatusConflict, "state-not-held", why)
		return
	}

	// Write-ahead: the purge removes the key that is compared.
	if err := c.Store.CompareKeys(id); err != nil {
		c.log().Warn("custody: the release did not start: the comparison of the cloud key was not saved", "id", id, "err", err.Error())
		refuse(w, http.StatusInternalServerError, "not-compared", "nothing was purged: the comparison of the child's cloud key could not be saved: "+err.Error())
		return
	}
	failed := c.purge(id, places)
	child, _ = c.Store.Child(id)
	rep := c.scan(id, child)
	left := slices.DeleteFunc(slices.Clone(rep.Found), func(p string) bool { return p == "releaseToken" || p == "deploymentRecord" })
	if len(failed) > 0 || len(left) > 0 || len(rep.NotKnown) > 0 {
		c.incomplete(w, id, rep, failed, left)
		return
	}
	child.Record.Custody.MailService = mailService
	child.Record.Custody.CredentialAdopted = r.URL.Query().Get(CredentialParam) == CredentialAdopted
	child.Record.Custody.ToRemove = store.Custody{MailService: mailService}.Owed() // write-ahead: struck when done
	tomb := Tombstone(child.Record, c.now(), *body.StateSerial, *body.StateLineage)
	if err := c.Store.Release(id, tomb); err != nil {
		c.log().Warn("custody: the release is not complete: the tombstone was not saved", "id", id, "err", err.Error())
		rep.Error, rep.Detail = "not-released", "the record could not be replaced by the tombstone: "+err.Error()
		rep.Failed = []string{"deploymentRecord"}
		writeJSON(w, http.StatusInternalServerError, rep)
		return
	}
	child, _ = c.Store.Child(id)
	rep = c.scan(id, child)
	if !rep.NothingHeld || rep.State != CustodyReleased {
		c.log().Warn("custody: the release is not complete: the scan after the tombstone finds a hold",
			"id", id, "state", rep.State, "held", rep.Found, "notKnown", rep.NotKnown)
		rep.Error = "held-after-release"
		rep.Detail = fmt.Sprintf("the tombstone is saved, but the scan after it reads state %s, still held %v, not known %v; the custody report names them",
			rep.State, rep.Found, rep.NotKnown)
		writeJSON(w, http.StatusInternalServerError, rep)
		return
	}
	c.strikeHolds(id)
	c.log().Info("custody: the child is released; the parent keeps nothing of it", "id", id,
		"operatorCredentialSame", rep.OperatorCredentialSame, "credentialAdopted", child.Record.Custody.CredentialAdopted)
	writeJSON(w, http.StatusOK, rep)
}

func (c *Custody) incomplete(w http.ResponseWriter, id string, rep Report, failed, left []string) {
	rep.Failed = failed
	rep.Error = "not-released"
	rep.Detail = fmt.Sprintf("the child is not released: not purged %v, still held %v, not known %v", failed, left, rep.NotKnown)
	c.log().Warn("custody: the release is not complete", "id", id, "failed", failed, "held", left, "notKnown", rep.NotKnown)
	writeJSON(w, http.StatusInternalServerError, rep)
}

// purge removes what the parent holds of the child at every place, in order:
// the watchers and loops stop, the kubeconfig files go before the cluster
// cache's clients (its rescan reads them), then the snapshots, the job
// records, the OpenTofu work directories and the temporary files of the
// record. It returns each place it could not purge. It does not wait for the
// loops: one that still runs when the scan reads it leaves the release not
// complete, and the repeat finds it ended.
func (c *Custody) purge(id string, p Places) []string {
	var failed []string
	fail := func(place, path string, err error) {
		if err == nil {
			return
		}
		c.log().Warn("custody: a place of the child was not purged", "id", id, "place", place, "path", path, "err", err.Error())
		if !slices.Contains(failed, place) {
			failed = append(failed, place)
		}
	}
	c.Store.Unwatch(id)
	files := func(dir, dirPlace string, place func(string) string) {
		names, err := childNames(dir, id)
		fail(dirPlace, dir, err)
		for _, n := range names {
			fail(place(n), filepath.Join(dir, n), c.rm(filepath.Join(dir, n)))
		}
	}
	for _, dir := range kubeconfigDirs(p) {
		files(dir, "kubeconfigs", kindOf)
	}
	c.Store.Forget(id)
	files(p.Snapshots, "cacheSnapshots", func(string) string { return "cacheSnapshots" })
	if strings.TrimSpace(p.Jobs) != "" {
		fail("jobRecords", p.Jobs, c.rm(filepath.Join(p.Jobs, id)))
	}
	if strings.TrimSpace(p.Tofu) != "" {
		dirs, err := workdirs(p.Tofu, id)
		fail("tofuWorkdir", p.Tofu, err)
		for _, dir := range dirs {
			fail("tofuWorkdir", dir, c.rmWorkdir(dir))
		}
	}
	if names, err := childNames(p.Records, id); err == nil {
		for _, n := range names {
			if strings.HasPrefix(n, ".") {
				fail("otherFiles", filepath.Join(p.Records, n), c.rm(filepath.Join(p.Records, n)))
			}
		}
	}
	return failed
}
