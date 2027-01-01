package pivot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// The replacement of the cloud key by the Sovereign itself: a saga of eleven
// steps whose state is in the store, so that a run of the CronJob
// cloud-key-replacement carries it on from its last recorded step.
//
//	 1  shared check   nothing in the cloud is touched for a key something else uses
//	 2  inspect        the user of the key and its keys, read only
//	 3  intent         what will be made is recorded before it is made
//	 4  make           the new key, signed with the first one
//	 5  probe          until the cloud accepts the new key
//	 6  move           the store, then every reader in every region
//	 7  carried        every reader runs on the new key and the base plan passes
//	 8  quiet          the cloud reports no use of the first key, and backups are whole
//	 9  switch off     the first key, read back as switched off
//	10  delete         after days without a reader that missed it
//	11  tidy up        the records of the first key leave the store
//
// Steps 4 to 7 have a compensation: the first key back everywhere, then the new
// key deleted. Step 9 has one: the first key switched on. Step 10 has none, so
// it is reached only through every check above it.
//
// A failure at any point leaves a key in use that the cloud accepts.

// ckSeams are the parts of the world only the replacement talks to.
type ckSeams struct {
	// roll replaces what the storage driver mounted with the old key, node by
	// node; it returns the command's exit code and its last lines.
	roll func(ctx context.Context, args []string) (int, string, error)
	// bucket reads a region's object storage.
	bucket func(endpoint, region, name, accessKey, secretKey string) bucket.Reader
	rand   func() float64
}

func ckWired() ckSeams {
	return ckSeams{
		roll: func(ctx context.Context, args []string) (int, string, error) {
			self, err := os.Executable()
			if err != nil {
				return 0, "", err
			}
			out, err := exec.CommandContext(ctx, self, args...).CombinedOutput() // #nosec G204 -- this binary with its own flags
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() > 0 {
				return exit.ExitCode(), lastLines(out), nil
			}
			return 0, lastLines(out), err
		},
		bucket: openBucket,
		rand:   rand.Float64, // #nosec G404 -- spreads retries, protects nothing
	}
}

// Who ends the first key once every reader has left it.
const (
	ckBySovereign = "sovereign"
	ckByOwner     = "owner"  // the Sovereign cannot, or it is another user's key
	ckByNobody    = "nobody" // something else uses it
)

// ckLeft is a key that a replacement left to its owner.
type ckLeft struct {
	Reason      string `json:"reason"`
	KeyIDEnd    string `json:"keyIdEnd"`
	Since       string `json:"since"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// ckSaga is the record of one replacement, at mintedPath.
type ckSaga struct {
	State            string            `json:"state"`
	Step             int               `json:"step"` // the last step that is done
	RequestID        string            `json:"requestId"`
	IntentAt         string            `json:"intentAt"`
	FirstKeyID       string            `json:"firstKeyId"`
	FirstFingerprint string            `json:"firstFingerprint"`
	FirstKeyUsedAt   string            `json:"firstKeyUsedAt,omitempty"` // the last call this product signed with it
	MakeAt           string            `json:"makeAt,omitempty"`
	Credentials      map[string]string `json:"credentials,omitempty"`
	KeyID            string            `json:"keyId,omitempty"`
	Fingerprint      string            `json:"fingerprint,omitempty"`
	Origin           string            `json:"origin,omitempty"`
	Shared           bool              `json:"shared"`
	Owner            bool              `json:"owner,omitempty"` // the owner made the new key: never deleted here
	EndBy            string            `json:"endBy"`
	Back             string            `json:"back,omitempty"` // why the first key goes back
	NoBack           bool              `json:"noBack,omitempty"`
	Moving           bool              `json:"moving,omitempty"`
	MovedAt          string            `json:"movedAt,omitempty"`
	SnapWay          string            `json:"snapWay,omitempty"` // which way the etcd snapshots' pair was last asked for
	SnapAt           string            `json:"snapAt,omitempty"`  // and since when
	SnapTry          int               `json:"snapTry,omitempty"`
	CarriedAt        string            `json:"carriedAt,omitempty"`
	ReplacedAt       string            `json:"replacedAt,omitempty"`
	CountFrom        string            `json:"countFrom,omitempty"` // the quiet time counts from here at the earliest
	DisableIntentAt  string            `json:"disableIntentAt,omitempty"`
	HealthyAt        string            `json:"healthyAt,omitempty"`
	DeleteIntentAt   string            `json:"deleteIntentAt,omitempty"`
	DeletedAt        string            `json:"deletedAt,omitempty"`
	EndedAt          string            `json:"endedAt,omitempty"`
	Fails            int               `json:"fails,omitempty"`
	Rest             bool              `json:"rest,omitempty"`
	Backups          map[string]string `json:"backups,omitempty"`
	Refused          *ckLeft           `json:"refused,omitempty"` // an entered key that was not used; the replacement went on
	Left             []ckLeft          `json:"left,omitempty"`
}

// ckUndone is the state of a record whose replacement was taken back; it only
// still names the keys left to their owner.
const ckUndone = "undone"

// off tells whether the first key may be switched off in the cloud: from the
// record before the call that does it until the cloud refuses the key for good.
func (s *ckSaga) off() bool {
	return s != nil && s.EndedAt == "" && (s.DisableIntentAt != "" || s.Step == 9)
}

// over tells whether every reader runs on the new key and the first one is not
// the Sovereign's to end: such a replacement only still names that key.
func (s *ckSaga) over() bool { return s.ReplacedAt != "" && s.EndBy != ckBySovereign && !s.off() }

func when(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ckRun is one run of the replacement in mode supplied.
type ckRun struct {
	*rotationRun
	saga    *ckSaga
	version int  // the store's version of the record, 0 for none
	waiting *key // a key the owner entered that no replacement uses yet
	left    []ckLeft
	pack    ckPack
	fields  []string // the credential fields of the pack, by name
	storage map[string]string
	dir     string
	ev      []string
	end     string // the state a run without a record leaves
	quietIn bool   // step 8 was proven in this process
}

func (c *ckRun) now() time.Time { return c.d.now() }

func (c *ckRun) stamp() string { return c.now().UTC().Format(time.RFC3339) }

func (c *ckRun) vs() versionedStore { return c.kv.(versionedStore) }

// ckManual begins the name of the Job the console's "Check now" makes from the
// CronJob: it runs also where a scheduled run ends at once.
const ckManual = "cloud-key-replacement-manual-"

func (c *ckRun) manual() bool { return c.o.first && strings.HasPrefix(c.o.requestID, ckManual) }

func (c *ckRun) run(ctx context.Context) (evidence []string, err error) {
	if why := c.gateClosed(); why != "" {
		return c.closed(ctx, why)
	}
	if err := c.open(ctx); err != nil {
		return nil, c.recordRotation(ctx, err)
	}
	if why := c.early(); why != "" {
		return []string{why}, nil
	}
	if err := c.lock(ctx); err != nil {
		if c.o.first && errors.Is(err, errLeaseHeld) {
			return []string{err.Error()}, nil
		}
		return nil, err
	}
	defer func() {
		if msg := c.unlock(ctx); msg != "" {
			evidence = append(evidence, msg)
		}
	}()
	// Another run may have moved on while this one waited for the Lease.
	if c.status, err = c.d.cluster.configMap(ctx, c.cfg.statusNS, c.cfg.statusName); err != nil {
		return nil, fmt.Errorf("read the status ConfigMap %s/%s: %w", c.cfg.statusNS, c.cfg.statusName, err)
	}
	if c.gateClosed() != "" {
		return nil, ops.Transient(errors.New("the gate of the rotation closed while the run waited for the Lease"))
	}
	if err := c.load(ctx); err != nil {
		return nil, c.outcome(ctx, err)
	}
	if why := c.early(); why != "" {
		return []string{why}, nil
	}
	err = c.prepare(ctx)
	if err == nil {
		err = c.carry(ctx)
	}
	return c.finishRun(ctx, err)
}

func (c *ckRun) finishRun(ctx context.Context, err error) ([]string, error) {
	err = c.outcome(ctx, err)
	return c.ev, err
}

// open logs in to the store and reads the record.
func (c *ckRun) open(ctx context.Context) error {
	if err := c.logIn(ctx); err != nil {
		return err
	}
	if _, ok := c.kv.(versionedStore); !ok {
		return errors.New("the store writes no versions, so the lists of the cloud keys could lose an entry")
	}
	return c.load(ctx)
}

// load reads the record of the replacement and the key the owner entered.
func (c *ckRun) load(ctx context.Context) error {
	c.saga, c.waiting = nil, nil
	rec, version, err := c.vs().getVersion(ctx, c.mintedPath())
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, c.mintedPath(), err)
	}
	c.version = version
	if state := rec["state"]; state == ckReplacing || state == ckUndone {
		raw, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		s := &ckSaga{}
		if err := json.Unmarshal(raw, s); err != nil {
			return fmt.Errorf("the record at %s/%s cannot be read: %w", kvMount, c.mintedPath(), err)
		}
		c.left = s.Left
		if state == ckReplacing {
			if s.IntentAt == "" || s.FirstFingerprint == "" || s.Step < 3 || s.Step > 10 {
				return fmt.Errorf("the record at %s/%s names no key or no step; no key is touched", kvMount, c.mintedPath())
			}
			c.saga = s
			c.red.add(values(s.Credentials)...)
		}
	} else {
		shared, err := c.kv.get(ctx, c.sharedPath())
		if err == nil {
			c.left, err = leftIn(shared)
		}
		if err != nil {
			return fmt.Errorf("read %s/%s: %w", kvMount, c.sharedPath(), err)
		}
	}
	next, err := c.readKey(ctx, c.nextPath())
	if err != nil {
		return err
	}
	if next.creds != nil && (c.saga == nil || c.print(next.creds) != c.saga.Fingerprint) {
		c.waiting = &next
	}
	return nil
}

// save writes the record over the version this run read or wrote last. A run
// that outlived its Lease finds another version there and stops before its next
// step: the record is the fencing token of the replacement.
func (c *ckRun) save(ctx context.Context) error {
	c.saga.State, c.saga.Left = ckReplacing, c.left
	raw, err := json.Marshal(c.saga)
	if err != nil {
		return err
	}
	rec := map[string]interface{}{}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return err
	}
	return c.write(ctx, rec)
}

func (c *ckRun) write(ctx context.Context, rec map[string]interface{}) error {
	err := c.vs().putVersion(ctx, c.mintedPath(), rec, c.version)
	if errors.Is(err, errVersion) {
		err = ops.Transient(err)
	}
	if err != nil {
		return fmt.Errorf("record the replacement at %s/%s: %w", kvMount, c.mintedPath(), err)
	}
	c.version++
	return nil
}

// drop ends the record with all its versions, because they hold a key. The notes
// of the keys left to their owner outlive it: they are kept beside the lasting
// lists before the removal, where load finds them when the run ends right after.
// The write before the removal, which has no version, stops a run that another
// one overtook.
func (c *ckRun) drop(ctx context.Context) error {
	if err := c.save(ctx); err != nil {
		return err
	}
	if err := c.keepLeft(ctx); err != nil {
		return err
	}
	if err := c.vs().remove(ctx, c.mintedPath()); err != nil {
		return fmt.Errorf("remove %s/%s: %w", kvMount, c.mintedPath(), err)
	}
	c.saga, c.version = nil, 0
	if len(c.left) == 0 {
		return nil
	}
	return c.write(ctx, map[string]interface{}{"state": ckUndone, "left": leftNotes(c.left)})
}

// early tells why a scheduled run has nothing to do now, "" when it has.
func (c *ckRun) early() string {
	if !c.o.first || c.manual() || c.waiting != nil || c.saga.off() {
		return ""
	}
	state := c.status[ckKeyState]
	if c.saga != nil && c.saga.Rest || c.saga == nil && (state == ckSettled || state == ckNoticed) {
		return "the replacement of the cloud key rests (cloudKey.state is " + state + "); nothing to do"
	}
	if next := when(c.status[ckKeyNext]); c.now().Before(next) {
		return "the next attempt is due at " + next.UTC().Format(time.RFC3339)
	}
	return ""
}

// closed is a run behind a closed gate. It changes nothing, with one exception:
// a first key that is switched off, or may be, is switched on again.
func (c *ckRun) closed(ctx context.Context, why string) ([]string, error) {
	err := c.open(ctx)
	if err != nil && len(c.status) > 0 && c.status[ckKeyDisabledAt] == "" {
		return []string{why + "; the store was not read: " + err.Error()}, nil
	}
	if err != nil {
		return nil, ops.Transient(err)
	}
	if !c.saga.off() || c.saga.DeletedAt != "" {
		return []string{why}, nil
	}
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer c.unlock(ctx)
	if err := c.load(ctx); err != nil {
		return nil, ops.Transient(err)
	}
	if !c.saga.off() || c.saga.DeletedAt != "" {
		return []string{why}, nil
	}
	err = c.switchOn(ctx)
	if ckCode(err) == codeNoKey {
		return []string{why + "; the old key does not exist any more"}, nil
	}
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("%s; switching the old key on again failed: %w", why, err))
	}
	return []string{why + "; the old key was switched off and is switched on again"}, nil
}

// prepare reads what every step needs of the pack and the base Workspace.
func (c *ckRun) prepare(ctx context.Context) error {
	if c.status[subKey(stepBaseCommit)] != "done" {
		return ops.Transient(errors.New("the ownership pivot has not committed the base Workspace yet; a rotation replaces the key it installed"))
	}
	if _, err := c.d.lookPath(c.d.identityBin); err != nil {
		return fmt.Errorf("the binary %s (--provider-identity) is not on PATH: %w", c.d.identityBin, err)
	}
	if err := c.describe(ctx); err != nil {
		return err
	}
	plain, err := c.d.cluster.configMap(ctx, baseNamespace, inputsName)
	if err != nil {
		return fmt.Errorf("read ConfigMap %s/%s: %w", baseNamespace, inputsName, err)
	}
	if c.plain = []byte(plain[plainInputsKey]); len(c.plain) == 0 {
		return fmt.Errorf("ConfigMap %s/%s has no value %s", baseNamespace, inputsName, plainInputsKey)
	}
	return nil
}

// describe reads the description of the pack. While the first key is switched off
// nothing can look after its readers without it, so a description that cannot be
// read turns the key on again. A Git that does not answer may be a short fault: it
// does so once the readers were not looked at for ckGap.
func (c *ckRun) describe(ctx context.Context) error {
	dir, err := c.fetchTree(ctx)
	seen := time.Time{}
	if err != nil && c.saga != nil {
		seen = when(c.saga.HealthyAt)
	}
	if err == nil {
		err = c.readPack(dir)
	}
	if err == nil || !c.saga.off() || c.saga.DeletedAt != "" || !seen.IsZero() && c.now().Sub(seen) <= ckGap {
		return err
	}
	switch serr := c.switchOn(ctx); {
	case ckCode(serr) == codeNoKey:
		return fmt.Errorf("%w; the old key does not exist any more", err)
	case serr != nil:
		return fmt.Errorf("%w; switching the old key on again failed: %v", err, serr)
	}
	return fmt.Errorf("%w; the old key was switched off and is switched on again", err)
}

func (c *ckRun) readPack(dir string) error {
	c.dir = dir
	var err error
	if c.pack, err = readOwnKey(dir); err != nil {
		return err
	}
	fields, err := profileFields(dir)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for f := range fields {
		names[f] = ""
	}
	c.fields = sortedKeys(names)
	c.storage, err = packObjectStorageFields(dir, c.kit.provider)
	return err
}

// carry starts a replacement where one is due and carries the running one on
// as far as this run can. A run that is not the CronJob's only starts one.
func (c *ckRun) carry(ctx context.Context) error {
	if !c.o.first {
		return c.ask(ctx)
	}
	for {
		if c.saga == nil {
			if err := c.begin(ctx); err != nil {
				return err
			}
		}
		if err := c.advance(ctx); err != nil {
			return err
		}
		if c.waiting == nil {
			return nil
		}
	}
}

// ask is a run of the monthly CronJob or of a changed nonce.
func (c *ckRun) ask(ctx context.Context) error {
	done, err := c.finished(ctx, c.o.requestID)
	if err != nil {
		return err
	}
	if done {
		return nothing("rotation %s finished before; nothing to do", c.o.requestID)
	}
	state := c.status[ckKeyState]
	if c.saga != nil && !c.saga.over() || c.saga == nil && (state == ckReplacing || state == ckDisabled) {
		if c.saga != nil && c.saga.ReplacedAt != "" {
			if why, _ := c.unmeasured(ctx, c.saga.Credentials); why != "" {
				return nothing("a replacement of the cloud key is under way: every reader runs on the new key, and the old one stays valid: %s", why)
			}
		}
		return nothing("a replacement of the cloud key is under way; the CronJob cloud-key-replacement carries it on")
	}
	cur, err := c.inUse(ctx)
	if err != nil {
		return err
	}
	if c.waiting == nil {
		if c.pack.API != ckAPICaller {
			return nothing("the pack %s has no call with which a key replaces itself; nothing to do", c.kit.provider)
		}
		if m, why := c.mark(ctx, cur.creds); m != ckAlone {
			return nothing("the cloud key counts as shared (%s); it is not touched", why)
		}
		// A new key every month would leave one more valid key each time.
		if why, _ := c.unmeasured(ctx, cur.creds); why != "" {
			return nothing("the cloud key is not replaced, because the old one could not be ended afterwards: %s", why)
		}
	}
	if c.saga != nil {
		if err := c.leave(ctx); err != nil {
			return err
		}
		c.saga = nil
	}
	if c.waiting != nil {
		err = c.enter(ctx, cur)
	} else {
		err = c.fresh(ctx, cur)
	}
	if err != nil {
		return err
	}
	if err := c.kv.put(ctx, c.requestPath(c.o.requestID), map[string]interface{}{"state": "done", "finishedAt": c.stamp()}); err != nil {
		return fmt.Errorf("record the request %s at %s/%s: %w", c.o.requestID, kvMount, c.requestPath(c.o.requestID), err)
	}
	return &ckPause{until: c.now(), detail: "the replacement is recorded; the CronJob cloud-key-replacement carries it on"}
}

func (c *ckRun) inUse(ctx context.Context) (key, error) {
	cur, err := c.readKey(ctx, c.ownKeyPath())
	if err == nil && cur.creds == nil {
		err = fmt.Errorf("%s/%s holds no own key to replace", kvMount, c.ownKeyPath())
	}
	return cur, err
}

// begin decides whether a replacement starts, and with which key.
func (c *ckRun) begin(ctx context.Context) error {
	cur, err := c.inUse(ctx)
	if err != nil {
		return err
	}
	if c.waiting != nil {
		return c.enter(ctx, cur)
	}
	switch state := c.status[ckKeyState]; state {
	case "", ckFirst:
		return c.fresh(ctx, cur)
	case ckReplacing:
		return c.adopt(ctx, cur)
	case ckSettled:
		return nothing("the cloud key was replaced and the old one is deleted; nothing to do")
	case ckDisabled:
		if c.status[ckKeyEndedAt] == "" {
			return fmt.Errorf("cloudKey.state is %s and the store holds no record of the replacement at %s/%s; no key is touched", state, kvMount, c.mintedPath())
		}
		if err := c.tell(ctx, map[string]string{ckKeyState: ckSettled}); err != nil {
			return err
		}
		return nothing("the old key is deleted and its records are removed")
	default:
		if c.status[ckKeyReplacedAt] == "" {
			return c.fresh(ctx, cur)
		}
		return nothing("the readers run on the new key and the old one is its owner's to end; nothing to do")
	}
}

// blocked turns the cloud's answer that nothing was changed into a rest where
// only the owner can change it; every other failure stays one.
func (c *ckRun) blocked(err error, keyID string) error {
	reason := map[int]string{codeRight: whyRight, codeLimit: whyLimit, codeIdentity: whyIdentity, codeUnsupported: whyNoAPI}[ckCode(err)]
	if reason == "" {
		return err
	}
	return &ckRest{reason: reason, keyID: keyID, detail: err.Error()}
}

// judge reads the marks of the key in use before anything else, and records one
// that counts as shared for good. A mark that cannot be read records nothing.
func (c *ckRun) judge(ctx context.Context, k key) (ckMark, string, error) {
	m, why := c.mark(ctx, k.creds)
	if m == ckShared {
		if err := c.addTo(ctx, ckListShared, c.print(k.creds)); err != nil {
			return m, why, err
		}
	}
	return m, why, nil
}

// fresh is steps 1 to 3 of a replacement with a key the Sovereign makes.
func (c *ckRun) fresh(ctx context.Context, cur key) error {
	id := c.keyID(cur.creds)
	m, why, err := c.judge(ctx, cur)
	if err != nil {
		return err
	}
	if err := c.tell(ctx, map[string]string{ckKeyShared: fmt.Sprint(m != ckAlone), ckKeyFingerprints: c.prints(c.print(cur.creds), "")}); err != nil {
		return err
	}
	switch {
	case m != ckAlone:
		return &ckRest{reason: whyShared, keyID: id, detail: why}
	case c.pack.API != ckAPICaller:
		return &ckRest{reason: whyNoAPI, keyID: id, detail: "the cloud has no call with which a key replaces itself"}
	case id == "":
		return errors.New("the key in use has no key id, so its end could not be proven")
	}
	i, err := c.inspect(ctx, cur.creds)
	if err != nil {
		return c.blocked(err, id)
	}
	if err := c.only(i, id); err != nil {
		return err
	}
	return c.start(ctx, &ckSaga{Step: 3, FirstKeyID: id, FirstFingerprint: c.print(cur.creds), Origin: ckReplaced, EndBy: ckBySovereign})
}

// only holds a user to the one key first.
func (c *ckRun) only(i ckIdentity, first string) error {
	if _, ok := i.key(first); !ok {
		return ops.Transient(errors.New("the cloud's list of the user's keys lacks the key that signed the call"))
	}
	for _, k := range i.Keys {
		if k.KeyID == first {
			continue
		}
		if c.isLeft(whyShared, k.KeyID) {
			return &ckRest{reason: whyLimit, keyID: k.KeyID, detail: "the user has a second key, which something else uses, so this Sovereign makes no further one"}
		}
		reason, detail := whyUnconfirmed, "the user has a second key that this Sovereign did not record; it is not touched"
		if len(i.Keys) >= c.pack.KeysPerIdentity && (c.saga == nil || c.saga.MakeAt == "") {
			reason, detail = whyLimit, "the user has as many keys as the cloud allows"
		}
		if k.CreatedAt != "" {
			detail += "; made at " + k.CreatedAt
		}
		return &ckRest{reason: reason, keyID: k.KeyID, detail: detail}
	}
	return nil
}

// start records a new replacement.
func (c *ckRun) start(ctx context.Context, s *ckSaga) error {
	s.RequestID, s.IntentAt = c.o.requestID, c.stamp()
	c.saga = s
	if err := c.save(ctx); err != nil {
		c.saga = nil
		return err
	}
	return c.tell(ctx, map[string]string{ckKeyState: ckReplacing, ckKeyReplacedAt: "", ckKeyDisabledAt: "", ckKeyEndedAt: "",
		ckKeyFingerprints: c.prints(s.FirstFingerprint, "")})
}

func (c *ckRun) prints(current, old string) string {
	raw, _ := json.Marshal(struct {
		Current string `json:"current"`
		Old     string `json:"old,omitempty"`
	}{current, old})
	return string(raw)
}

// endBy is who ends the key k once its readers have left it.
func (c *ckRun) endBy(ctx context.Context, k key) (string, error) {
	m, _, err := c.judge(ctx, k)
	switch {
	case err != nil:
		return "", err
	case m != ckAlone:
		return ckByNobody, nil
	case c.pack.API != ckAPICaller || c.keyID(k.creds) == "":
		return ckByOwner, nil
	}
	return ckBySovereign, nil
}

// entered puts an entered key that something else uses on the lasting list
// before anything is judged or written for it: what its owner said once stands
// also when the key is refused, or another one overtakes it.
func (c *ckRun) entered(ctx context.Context) error {
	fp := c.print(c.waiting.creds)
	if !c.waiting.shared || fp == "" {
		return nil
	}
	return c.addTo(ctx, ckListShared, fp)
}

// enter is steps 1 to 4 of a replacement with the key the owner entered.
func (c *ckRun) enter(ctx context.Context, cur key) error {
	if err := c.entered(ctx); err != nil {
		return err
	}
	next := *c.waiting
	fp := c.print(next.creds)
	why, err := c.unfit(ctx, cur)
	if err != nil {
		return err
	}
	if why != "" {
		return c.refuse(ctx, fp, c.keyID(next.creds), why)
	}
	by, err := c.endBy(ctx, cur)
	if err != nil {
		return err
	}
	shared, err := c.isShared(ctx, fp, next.shared)
	if err != nil {
		return err
	}
	err = c.start(ctx, &ckSaga{Step: 4, FirstKeyID: c.keyID(cur.creds), FirstFingerprint: c.print(cur.creds), Credentials: next.creds,
		KeyID: c.keyID(next.creds), Fingerprint: fp, Origin: ckOwner, Shared: shared, Owner: true, EndBy: by})
	if err == nil {
		c.waiting = nil
	}
	return err
}

// unfit tells, without a call to the cloud, why the entered key cannot follow
// the keys in use, "" when it can.
func (c *ckRun) unfit(ctx context.Context, inUse ...key) (string, error) {
	creds := c.waiting.creds
	fp, id := c.print(creds), c.keyID(creds)
	for _, k := range inUse {
		if k.creds == nil {
			continue // Not made yet.
		}
		c.old = k
		if why := c.whole(creds); why != "" {
			return why, nil
		}
		if fp == "" || fp == c.print(k.creds) || id != "" && id == c.keyID(k.creds) {
			return "it is a key in use", nil
		}
	}
	rec, err := c.kv.get(ctx, c.sharedPath())
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, c.sharedPath(), err)
	}
	ended, err := list(rec, ckListReplaced)
	if err == nil && holds(ended, fp) {
		return "this Sovereign ended that key before", nil
	}
	return "", err
}

// usable judges and probes the entered key before a key in use is touched for
// it. One that cannot be used is taken out of the store and its owner is told;
// the running replacement goes on with the key it has.
func (c *ckRun) usable(ctx context.Context) (bool, error) {
	if err := c.entered(ctx); err != nil {
		return false, err
	}
	keys := []key{c.newKey()}
	if !c.saga.over() {
		first, err := c.firstKey(ctx)
		if err != nil {
			return false, err
		}
		keys = append(keys, first)
	}
	why, err := c.unfit(ctx, keys...)
	if err != nil {
		return false, err
	}
	creds := c.waiting.creds
	if why == "" {
		ok, err := c.accepted(ctx, creds)
		if err != nil || ok {
			return ok, err
		}
		why = "the cloud refuses it"
	}
	if err := c.takeNext(ctx, c.print(creds)); err != nil {
		return false, err
	}
	c.waiting = nil
	c.saga.Refused = &ckLeft{Reason: whyRefused, KeyIDEnd: keyEnd(c.keyID(creds)), Since: c.stamp()}
	c.ev = append(c.ev, "the entered key is not used: "+why+"; the running replacement goes on")
	return false, c.save(ctx)
}

// refuse takes an entered key back out of the store and tells the owner.
func (c *ckRun) refuse(ctx context.Context, fp, id, why string) error {
	if err := c.takeNext(ctx, fp); err != nil {
		return err
	}
	c.waiting = nil
	return &ckRest{reason: whyRefused, keyID: id, detail: "the entered key is not used: " + why}
}

// takeNext empties the place of an entered key, if it still holds the key fp.
func (c *ckRun) takeNext(ctx context.Context, fp string) error {
	rec, version, err := c.vs().getVersion(ctx, c.nextPath())
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, c.nextPath(), err)
	}
	k, err := c.recordKey(rec, c.nextPath())
	if err != nil || k.creds == nil || c.print(k.creds) != fp {
		return err
	}
	err = c.vs().putVersion(ctx, c.nextPath(), map[string]interface{}{"consumedBy": c.o.requestID}, version)
	if errors.Is(err, errVersion) {
		return nil // The owner entered another key; it stays.
	}
	if err == nil {
		err = c.vs().remove(ctx, c.nextPath())
	}
	if err != nil {
		return fmt.Errorf("empty %s/%s: %w", kvMount, c.nextPath(), err)
	}
	return nil
}

// adopt carries on from step 6 what the cutover began: the key it was created
// with and another key in use, both accepted by the cloud.
func (c *ckRun) adopt(ctx context.Context, cur key) error {
	boot, err := c.readKey(ctx, BootRecordPath(c.kit.provider))
	if err != nil {
		return err
	}
	if boot.creds == nil || c.print(boot.creds) == c.print(cur.creds) || c.keyID(cur.creds) != "" && c.keyID(boot.creds) == c.keyID(cur.creds) {
		return c.fresh(ctx, cur)
	}
	by, err := c.endBy(ctx, boot)
	if err != nil {
		return err
	}
	shared, err := c.isShared(ctx, c.print(cur.creds), cur.shared)
	if err != nil {
		return err
	}
	return c.start(ctx, &ckSaga{Step: 5, FirstKeyID: c.keyID(boot.creds), FirstFingerprint: c.print(boot.creds), Credentials: cur.creds,
		KeyID: c.keyID(cur.creds), Fingerprint: c.print(cur.creds), Origin: cur.origin, Shared: shared, Owner: true, EndBy: by})
}

// firstKey finds the first key in the store by the record's fingerprint.
func (c *ckRun) firstKey(ctx context.Context) (key, error) {
	for _, path := range []string{c.ownKeyPath(), c.prevPath(), BootRecordPath(c.kit.provider)} {
		k, err := c.readKey(ctx, path)
		if err != nil {
			return key{}, err
		}
		if k.creds != nil && c.print(k.creds) == c.saga.FirstFingerprint {
			if k.unsaid {
				k.shared = c.saga.EndBy == ckByNobody
			}
			return k, nil
		}
	}
	return key{}, errors.New("the store does not hold the first key any more; no key is touched")
}

func (c *ckRun) newKey() key {
	return key{creds: c.saga.Credentials, id: c.saga.KeyID, origin: c.saga.Origin, shared: c.saga.Shared}
}

// leave notes the first key as one left to its owner.
func (c *ckRun) leave(ctx context.Context) error {
	return c.leaveKey(ctx, c.saga.FirstKeyID, c.saga.FirstFingerprint, c.saga.EndBy == ckByNobody)
}

// isShared tells whether something else uses the key fp. said is what one record
// holds of it, and a "yes" of any other place wins over it: the lasting list, the
// Sovereign's variables, or the note of a key that was left for that reason.
func (c *ckRun) isShared(ctx context.Context, fp string, said bool) (bool, error) {
	if said || fp != "" && slices.ContainsFunc(c.left, func(l ckLeft) bool { return l.Reason == whyShared && l.Fingerprint == fp }) {
		return true, nil
	}
	return c.marked(ctx, fp)
}

// leaveKey notes a key as left to its owner. said is what the record of the
// replacement holds of it: whether something else uses it.
func (c *ckRun) leaveKey(ctx context.Context, id, fp string, said bool) error {
	shared, err := c.isShared(ctx, fp, said)
	if err != nil {
		return err
	}
	reason := whyStillValid
	if shared {
		reason = whyShared
	}
	note := ckLeft{Reason: reason, KeyIDEnd: keyEnd(id), Since: c.stamp(), Fingerprint: fp}
	// A key that is left again has one note, the last one.
	if i := slices.IndexFunc(c.left, func(l ckLeft) bool {
		return l.Reason == reason && l.KeyIDEnd == note.KeyIDEnd && (l.Fingerprint == fp || l.Fingerprint == "")
	}); i >= 0 {
		note.Since = c.left[i].Since
		c.left = slices.Delete(slices.Clone(c.left), i, i+1)
	}
	c.left = append(c.left, note)
	return nil
}

func (c *ckRun) isLeft(reason, id string) bool {
	for _, l := range c.left {
		if l.Reason == reason && l.KeyIDEnd == keyEnd(id) {
			return true
		}
	}
	return false
}

// advance carries the replacement on. It returns nil when the replacement is
// over and its record is gone.
func (c *ckRun) advance(ctx context.Context) error {
	s := c.saga
	s.Rest = false
	if c.waiting != nil && s.Back == "" && !s.off() && s.Step < 10 {
		ok, err := c.usable(ctx)
		if err != nil {
			return err
		}
		switch {
		case !ok:
		case s.over():
			// Nothing is written back; the notice goes on naming the old key.
			if err := c.leave(ctx); err != nil {
				return err
			}
			return c.drop(ctx)
		case !s.NoBack:
			s.Back, s.Refused = "the owner entered another key", nil
			if err := c.save(ctx); err != nil {
				return err
			}
		default:
			// The first key was refused. Where the new one works, the entered key
			// follows it; where it does not, the entered one is the only one.
			if ok, err := c.accepted(ctx, s.Credentials); err != nil {
				return err
			} else if !ok {
				return c.drop(ctx)
			}
		}
	}
	if s.Back != "" {
		if err := c.goBack(ctx); !errors.Is(err, errTurned) {
			return err
		}
	}
	steps := map[int]func(context.Context) error{3: c.make, 4: c.probeNew, 5: c.move, 6: c.carried, 7: c.quiet, 8: c.switchOff, 9: c.delete}
	for s.Step < 10 {
		if err := c.renew(ctx); err != nil {
			return err
		}
		if err := steps[s.Step](ctx); err != nil {
			return err
		}
		if s.Back != "" {
			if err := c.goBack(ctx); !errors.Is(err, errTurned) {
				return err
			}
			continue
		}
		s.Step++
		s.Fails = 0
		if err := c.save(ctx); err != nil {
			return err
		}
		c.ev = append(c.ev, fmt.Sprintf("step %d done", s.Step))
	}
	return c.tidy(ctx)
}

// wrong counts a failure that may be the new key's. The third in a row takes
// the replacement back.
func (c *ckRun) wrong(ctx context.Context, err error) error {
	if c.saga.Fails++; c.saga.Fails >= 3 && !c.saga.NoBack {
		c.saga.Back = c.red.clean(err.Error())
	}
	if serr := c.save(ctx); serr != nil {
		return serr
	}
	if c.saga.Back != "" {
		return nil
	}
	return err
}

// make is step 4. What it made is recorded before it is used; what it cannot
// record it deletes itself, in this process.
func (c *ckRun) make(ctx context.Context) error {
	s := c.saga
	if s.KeyID != "" {
		return nil // Made and recorded by a run that ended right after.
	}
	first, err := c.firstKey(ctx)
	if err != nil {
		return err
	}
	// The cloud's list may lag a call whose answer was lost.
	if at := when(s.MakeAt); s.MakeAt != "" && c.now().Before(at.Add(ckBackoffMin)) {
		return &ckPause{until: at.Add(ckBackoffMin), detail: "the answer of the call that makes the new key was lost; the user's keys are read again later"}
	}
	i, err := c.inspect(ctx, first.creds)
	if err != nil {
		return c.blocked(err, s.FirstKeyID)
	}
	if err := c.only(i, s.FirstKeyID); err != nil {
		return err
	}
	s.MakeAt = c.stamp()
	if err := c.save(ctx); err != nil {
		return err
	}
	var made struct {
		KeyID       string            `json:"keyId"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := c.call(ctx, "own-key-make", first.creds, "", &made); err != nil {
		if ckCode(err) >= codeUnsupported {
			s.MakeAt = "" // The cloud made nothing.
			if serr := c.save(ctx); serr != nil {
				return serr
			}
		}
		return c.blocked(err, s.FirstKeyID)
	}
	c.red.add(values(made.Credentials)...)
	c.old = first
	if made.KeyID == "" || made.KeyID == s.FirstKeyID {
		return errors.New("the cloud's answer to the call that makes a key names no new key")
	}
	why := c.whole(made.Credentials)
	if why == "" && c.keyID(made.Credentials) != made.KeyID {
		why = "its credentials are of another key id"
	}
	if why == "" {
		s.KeyID, s.Credentials, s.Fingerprint, s.FirstKeyUsedAt = made.KeyID, made.Credentials, c.print(made.Credentials), s.MakeAt
		if err = c.save(ctx); err == nil {
			return nil
		}
	} else {
		err = errors.New("the cloud answered no usable key: " + why)
	}
	// Only this process knows the key it just made: it deletes it itself.
	s.KeyID, s.Credentials, s.Fingerprint = "", nil, ""
	if derr := c.call(context.WithoutCancel(ctx), "own-key-delete", first.creds, made.KeyID, nil); derr != nil && ckCode(derr) != codeNoKey {
		return ops.Transient(fmt.Errorf("%w; and the key it just made, ending in %s, could not be deleted: %v", err, keyEnd(made.KeyID), derr))
	}
	return ops.Transient(fmt.Errorf("%w; the key just made is deleted", err))
}

// probeNew is step 5.
func (c *ckRun) probeNew(ctx context.Context) error {
	s := c.saga
	if ok, err := c.accepted(ctx, s.Credentials); err != nil || ok {
		return err
	}
	if !s.Owner {
		return c.wrong(ctx, ops.Transient(errors.New("the cloud does not accept the new key yet; no reader has it")))
	}
	fp, id := s.Fingerprint, s.KeyID
	if err := c.takeNext(ctx, fp); err != nil {
		return err
	}
	if err := c.drop(ctx); err != nil {
		return err
	}
	return &ckRest{reason: whyRefused, keyID: id, detail: "the cloud refuses the entered key; nothing was changed"}
}

// accepted asks for two minutes whether the cloud accepts a key: a key just made
// may not be known everywhere yet.
func (c *ckRun) accepted(ctx context.Context, creds map[string]string) (bool, error) {
	for end := c.now().Add(2 * time.Minute); ; {
		ok, err := c.accepts(ctx, creds)
		if err != nil || ok || !c.now().Before(end) {
			return ok, err
		}
		if err := c.o.clock.Sleep(ctx, 15*time.Second); err != nil {
			return false, ops.Transient(err)
		}
	}
}

// record is a key as the store holds it. The mark is judged anew for the
// fingerprint it is written beside. A key whose record had no mark gets none: a
// reading is not written down as a finding.
func (c *ckRun) record(ctx context.Context, k key) (map[string]interface{}, error) {
	fp := c.print(k.creds)
	shared, err := c.isShared(ctx, fp, k.shared)
	if err != nil {
		return nil, err
	}
	rec := map[string]interface{}{"credentials": k.creds, "keyId": k.id, "mode": c.kit.mode, "storedAt": c.stamp(),
		"origin": k.origin, "shared": shared, "fingerprint": fp}
	if k.unsaid {
		delete(rec, "shared")
	}
	return rec, nil
}

// install makes k the key in use, unless it is.
func (c *ckRun) install(ctx context.Context, k key) error {
	if k.shared && !k.unsaid {
		if err := c.addTo(ctx, ckListShared, c.print(k.creds)); err != nil {
			return err
		}
	}
	cur, err := c.readKey(ctx, c.ownKeyPath())
	if err != nil {
		return err
	}
	if cur.creds == nil || c.print(cur.creds) != c.print(k.creds) {
		rec, err := c.record(ctx, k)
		if err != nil {
			return err
		}
		if err := c.kv.put(ctx, c.ownKeyPath(), rec); err != nil {
			return fmt.Errorf("store the key in use at %s/%s: %w", kvMount, c.ownKeyPath(), err)
		}
	}
	return nil
}

// move is step 6. Every write in it is one that may be done twice.
func (c *ckRun) move(ctx context.Context) error {
	s, next := c.saga, c.newKey()
	first, err := c.firstKey(ctx)
	if err != nil {
		return err
	}
	if f := plainHolds(c.plain, first.creds, next.creds); f != "" {
		return fmt.Errorf("the plain inputs in ConfigMap %s/%s hold the credential %s; a rotation does not write a key into a ConfigMap", baseNamespace, inputsName, f)
	}
	if s.EndBy == ckBySovereign && s.FirstKeyUsedAt == "" {
		// One read signed with the first key: a last use the cloud reports later
		// can be held against its time.
		at := c.stamp()
		if _, err := c.accepts(ctx, first.creds); err != nil {
			return err
		}
		s.FirstKeyUsedAt = at
	}
	s.Moving = true
	if err := c.save(ctx); err != nil {
		return err
	}
	rec, err := c.record(ctx, first)
	if err != nil {
		return err
	}
	rec["state"], rec["requestId"] = "stored", s.RequestID
	if err := c.kv.put(ctx, c.prevPath(), rec); err != nil {
		return fmt.Errorf("keep the first key at %s/%s: %w", kvMount, c.prevPath(), err)
	}
	if err := c.install(ctx, next); err != nil {
		return err
	}
	if err := c.takeNext(ctx, s.Fingerprint); err != nil {
		return err
	}
	shared, err := c.isShared(ctx, s.Fingerprint, s.Shared)
	if err != nil {
		return err
	}
	if err := c.tell(ctx, map[string]string{ckKeyShared: fmt.Sprint(shared), ckKeyFingerprints: c.prints(s.Fingerprint, s.FirstFingerprint)}); err != nil {
		return err
	}
	if err := c.give(ctx, first, next, false); err != nil {
		return err
	}
	s.MovedAt = c.stamp()
	return nil
}

// tidy is step 11. The record goes last: until then the step is open.
func (c *ckRun) tidy(ctx context.Context) error {
	s := c.saga
	if err := c.tell(ctx, map[string]string{ckKeyEndedAt: s.EndedAt}); err != nil {
		return err
	}
	if err := c.addTo(ctx, ckListReplaced, s.FirstFingerprint); err != nil {
		return err
	}
	for _, path := range []string{c.prevPath(), BootRecordPath(c.kit.provider)} {
		if err := c.vs().remove(ctx, path); err != nil {
			return fmt.Errorf("remove %s/%s: %w", kvMount, path, err)
		}
	}
	if err := c.takeNext(ctx, s.Fingerprint); err != nil {
		return err
	}
	fp := s.Fingerprint
	// An ended key is not one that is left to its owner.
	c.left = slices.DeleteFunc(slices.Clone(c.left), func(l ckLeft) bool { return l.Fingerprint != "" && l.Fingerprint == s.FirstFingerprint })
	if err := c.drop(ctx); err != nil {
		return err
	}
	c.end = ckSettled
	c.ev = append(c.ev, "step 11 done: the first key is ended and its records are removed")
	return c.tell(ctx, map[string]string{ckKeyState: ckSettled, ckKeyFingerprints: c.prints(fp, "")})
}

// goBack is the compensation of steps 4 to 8: the first key back at every
// reader in every region, read back there, and only then the new key deleted,
// unless the owner made it or marked it as one that something else uses. It ends
// in errTurned where the cloud refuses the first key.
func (c *ckRun) goBack(ctx context.Context) error {
	s := c.saga
	first, err := c.firstKey(ctx)
	if err != nil {
		return err
	}
	if s.Moving {
		ok, err := c.accepts(ctx, first.creds)
		if err != nil {
			return err
		}
		if !ok {
			return c.turnRound(ctx)
		}
		if err := c.install(ctx, first); err != nil {
			return err
		}
		shared, err := c.isShared(ctx, s.FirstFingerprint, first.shared)
		if err != nil {
			return err
		}
		if err := c.tell(ctx, map[string]string{ckKeyReplacedAt: "", ckKeyShared: fmt.Sprint(shared),
			ckKeyFingerprints: c.prints(s.FirstFingerprint, "")}); err != nil {
			return err
		}
		if err := c.give(ctx, c.newKey(), first, true); err != nil {
			return err
		}
		// A driver that still reports the refused key lags: nothing else is left.
		if err := c.reach(ctx, s.MovedAt); errors.Is(err, rotation.ErrRefused) {
			return c.slow(s.MovedAt, err.Error())
		} else if err != nil {
			return err
		}
		if err := c.unloaded(ctx); err != nil {
			return err
		}
	}
	if len(s.Credentials) > 0 {
		// The readers may have taken hours. From here on the record's copy of the
		// new key goes away, so the first key must work now.
		if ok, err := c.accepts(ctx, first.creds); err != nil {
			return err
		} else if !ok {
			return c.turnRound(ctx)
		}
	}
	if !s.Owner && s.KeyID != "" {
		err := c.change(ctx, "own-key-delete", first.creds, s.KeyID)
		if errors.Is(err, errKept) {
			err = c.leaveKey(ctx, s.KeyID, s.Fingerprint, true)
		}
		if err != nil && ckCode(err) != codeNoKey {
			return err
		}
	}
	if s.Moving {
		if err := c.vs().remove(ctx, c.prevPath()); err != nil {
			return fmt.Errorf("remove %s/%s: %w", kvMount, c.prevPath(), err)
		}
	}
	why, owner, id := s.Back, s.Owner, s.KeyID
	if owner && c.waiting != nil {
		if err := c.leaveKey(ctx, id, s.Fingerprint, s.Shared); err != nil {
			return err
		}
	}
	if err := c.drop(ctx); err != nil {
		return err
	}
	c.end = ckFirst
	switch {
	case c.waiting != nil:
		return nil
	case owner:
		return &ckRest{reason: whyRefused, keyID: id, detail: "the first key is back at every reader: " + why}
	}
	return ops.Transient(fmt.Errorf("the replacement was taken back and the first key is in use everywhere: %s", why))
}

// errTurned ends a way back whose first key the cloud refuses: the replacement
// goes on to the new key in the same run.
var errTurned = errors.New("the cloud refuses the first key, so the replacement is not taken back and goes on")

// turnRound leaves the way back. The steps that move the readers are done again,
// because the way back may have moved any of them to the first key.
func (c *ckRun) turnRound(ctx context.Context) error {
	s := c.saga
	ok, err := c.accepted(ctx, s.Credentials)
	if err != nil {
		return err
	}
	if !ok {
		// Neither key works, so nothing that works can be lost.
		if c.waiting != nil {
			if ok, err = c.usable(ctx); err != nil {
				return err
			}
			if ok {
				return c.drop(ctx)
			}
		}
		return &ckPause{until: c.now(), reason: whyNoKey, keyID: s.FirstKeyID, detail: "the cloud refuses the key in use and the new one; no reader can work before another key is entered"}
	}
	c.ev = append(c.ev, errTurned.Error()+"; it stopped at: "+s.Back)
	s.Back, s.NoBack = "", true
	if s.Step > 5 {
		s.Step, s.CarriedAt, s.ReplacedAt, s.CountFrom = 5, "", "", ""
	}
	if err := c.save(ctx); err != nil {
		return err
	}
	return errTurned
}

// snapVersion names a key pair of the etcd snapshots for the units that take
// it: which pair, for which attempt, and in which direction. The unit of one
// version repeats only until its deadline, so nodes that lack the pair after it
// are asked again under a new name.
func (c *ckRun) snapVersion(ctx context.Context, pairPrint string, back bool) (string, error) {
	s, way := c.saga, "to"
	if back {
		way = "back"
	}
	again := false
	if s.SnapWay == way && c.now().Sub(when(s.SnapAt)) > ckSnapTry {
		nodes, err := c.nodesWithout(ctx, bringup.SnapshotMark)
		if err != nil {
			return "", ops.Transient(err)
		}
		again = nodes != ""
	}
	if s.SnapWay != way || again {
		s.SnapWay, s.SnapAt = way, c.stamp()
		s.SnapTry++
		if err := c.save(ctx); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", s.RequestID, s.IntentAt, s.SnapTry)))
	return pairPrint[:16] + "-" + hex.EncodeToString(sum[:])[:8] + "-" + way, nil
}

// unloaded holds the end of a new key back while the K3s of a control-plane
// node still runs with it: the file of the node is back on the first pair, the
// process takes it at its next start.
func (c *ckRun) unloaded(ctx context.Context) error {
	if c.saga.Owner || c.saga.KeyID == "" {
		return nil
	}
	nodes, err := c.nodesWithout(ctx, bringup.SnapshotLoaded)
	if err != nil {
		return ops.Transient(err)
	}
	if nodes == "" {
		return nil
	}
	return &ckPause{until: c.now().Add(time.Hour), reason: whyReader, keyID: c.saga.KeyID,
		detail: "K3s of these control-plane nodes may still hold the new key, which is not deleted before; this ends by itself at the node's next restart: " + nodes}
}

// relink lets a run plan twice: initPack links the variables into the module.
func (c *ckRun) relink() error {
	err := os.Remove(filepath.Join(c.dir, "ownership-pivot.auto.tfvars.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
