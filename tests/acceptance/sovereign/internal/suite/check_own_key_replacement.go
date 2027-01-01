package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G20, the Sovereign replaces its own cloud key (decision record
// 0060). It runs against a Sovereign that was created with a cloud user of its
// own, one key and cloudCredentialShared: false; the run says so by giving the
// list of that user's keys (ownKeyListEnv).
//
//  1. The status ConfigMap of the first region says that the key serves this
//     Sovereign alone, shows no notice, and records the time at which every
//     reader ran on the new key (cloudKey.replacedAt).
//  2. In every region whose etcd snapshots sign with the cloud key, every
//     control-plane node loaded the key pair that region asks for, and that is
//     no way back to the first key.
//  3. The recorded times keep the two waits: the first key was switched off no
//     earlier than the quiet time after replacedAt, and deleted no earlier than
//     the days after that. The settings of the Sovereign can only make a wait
//     longer; the floors are the check's own.
//  4. The cloud's list of the user's keys agrees with the record, and once both
//     waits are over the cloud refuses the first key: it is switched off or
//     gone. ownKeyLate after that it must be gone.
//
// The end can be true at the earliest eight days after the replacement (the two
// floors), so it is judged on a standing environment. Before that time a run
// that found nothing wrong ends in SKIP with the words "not due" and the time
// from which it is judged: neither passed nor failed. A fault that needs no
// waiting, such as a key that was ended too early, is red at any age.
//
// A first key that something else uses, or that has no mark, is never ended by
// the Sovereign. The check then ends in SKIP and says that the key is kept: it
// is no proof of an end. It is red when the record or the list shows that such a
// key was ended all the same. SOV-G21 judges it where no replacement was made.
//
// The list comes from the run (ownKeyListEnv), as every reading of a cloud
// account does: the suite holds no cloud key. A run without a list never passes:
// the Sovereign's own record can still show a fault, such as a first key that
// was not switched off when both waits were over, and that is red; else the
// result is SKIP and says what was not proven. The check refuses a list that was
// signed with the first key, because such a call starts the quiet time again.
// The check changes nothing and ends no key.
const ownKeyReplacementID = "SOV-G20"

const (
	// ownKeyListEnv names the file with the readings of the user's keys.
	ownKeyListEnv = "ACCEPT_CLOUD_KEY_LIST"
	// ownKeyQuietFloor and ownKeyDisabledFloor are the floors of
	// CLOUD_KEY_QUIET_HOURS and CLOUD_KEY_DISABLED_DAYS.
	ownKeyQuietFloor    = 24
	ownKeyDisabledFloor = 7
	// ownKeyLate is what the deletion may take on top of the two waits: the cloud
	// reports a use late, and the switch-off also waits for whole backups in every
	// region. The switch-off itself has the seven days for that.
	ownKeyLate = 48 * time.Hour
	// ownKeyListAge is how old the last reading may be.
	ownKeyListAge = time.Hour
)

const (
	ownKeyState       = "cloudKey.state"
	ownKeyShared      = "cloudKey.shared"
	ownKeyNoticeKey   = "cloudKey.notice"
	ownKeyReplacedAt  = "cloudKey.replacedAt"
	ownKeyDisabledAt  = "cloudKey.firstKeyDisabledAt"
	ownKeyEndedAt     = "cloudKey.firstKeyEndedAt"
	ownKeyPrints      = "cloudKey.fingerprints"
	ownKeyControl     = "node-role.kubernetes.io/control-plane"
	ownKeySnapshot    = "etcd-snapshot-key"
	ownKeySnapshotNS  = "catalyst-infra"
	ownKeySnapshotSet = "catalyst.openova.io/etcd-snapshot-key"
	// ownKeyLeft is the reason of a notice that names a key something else uses.
	ownKeyLeft = "shared-key"
)

// ownKeyFate is what the record says of the first key.
type ownKeyFate int

const (
	ownKeyEnds     ownKeyFate = iota // it was replaced, and the Sovereign ends it
	ownKeyKept                       // it is not replaced: it is shared or has no mark
	ownKeyLeftOver                   // it was replaced and is left, something else uses it
	ownKeyUnasked                    // no replacement is recorded, and the run gave no list
)

// ownKeyEntry is one key of the cloud's list.
type ownKeyEntry struct {
	KeyID  string `json:"keyId"`
	Active *bool  `json:"active"`
}

// ownKeyReading is the list at one time.
type ownKeyReading struct {
	At string `json:"at"`
	// SignedWith is the id of the key that signed the call.
	SignedWith string        `json:"signedWith"`
	Keys       []ownKeyEntry `json:"keys"`

	at time.Time
}

// ownKeyList is the file that ownKeyListEnv names.
type ownKeyList struct {
	// DeploymentID is the installation whose cloud user the readings are of.
	DeploymentID string `json:"deploymentId"`
	// FirstKeyID is the id of the key the Sovereign was created with.
	FirstKeyID string          `json:"firstKeyId"`
	Readings   []ownKeyReading `json:"readings"`
}

type ownKeyCheck struct {
	get  func(kube.Region, context.Context, string, string, ...string) ([]kube.Object, error)
	now  func() time.Time
	env  func(string) string
	read func(string) ([]byte, error)
}

type ownKeyReplacementCheck struct{ ownKeyCheck }

func wiredOwnKey() ownKeyCheck {
	return ownKeyCheck{get: kube.Region.GetList, now: time.Now, env: os.Getenv, read: os.ReadFile}
}

func init() { RegisterCheck(ownKeyReplacementCheck{wiredOwnKey()}) }

func (ownKeyReplacementCheck) ID() string { return ownKeyReplacementID }

func (c ownKeyReplacementCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the Sovereign has no region")
	}
	first := cc.Regions[0]
	const ends = "the cloud refuses the first key"
	listed := strings.TrimSpace(c.env(ownKeyListEnv)) != ""
	var status map[string]any
	var fate ownKeyFate
	if !checkStep(rec, ownKeyReplacementID, 1, "region "+first.ID+" records what became of the first cloud key", func(ev Evidence) error {
		var err error
		if status, err = c.data(ctx, first, credentialRotationNamespace, credentialRotationStatus); err != nil {
			return err
		}
		if fate = ownKeyUnasked; listed || ownKeyText(status, ownKeyReplacedAt)+ownKeyText(status, ownKeyDisabledAt)+ownKeyText(status, ownKeyEndedAt) != "" ||
			ownKeyText(status, ownKeyShared) == "true" {
			fate, err = ownKeyFirst(status, ev)
		}
		return err
	}) {
		return nil
	}
	if fate == ownKeyUnasked {
		rec.Skip(ownKeyReplacementID+".2", ends, "not judged: this run gave no list of the user's keys ("+ownKeyListEnv+"), and the Sovereign records no replacement of its first key; "+credentialRotationID+" judges whether one should have been made")
		return nil
	}
	if fate == ownKeyKept {
		rec.Skip(ownKeyReplacementID+".2", ends, "the first key is kept: something else uses it, or nobody said that nothing else does, so the Sovereign neither replaces nor ends it; "+sharedKeyKeptID+" judges that it is unchanged")
		return nil
	}
	good := checkStep(rec, ownKeyReplacementID, 2, "every control-plane node takes its etcd snapshots with the new key", func(ev Evidence) error {
		return c.snapshots(ctx, cc.Regions, ev)
	})
	if fate == ownKeyLeftOver {
		read := "this run gave no list of the user's keys"
		if listed {
			read = "the cloud lists it as switched on"
			good = checkStep(rec, ownKeyReplacementID, 3, "the cloud's list of the user's keys still holds the first key", func(ev Evidence) error {
				list, err := c.list(cc)
				if err != nil {
					return err
				}
				return ownKeyUntouched(list, c.now(), ev)
			}) && good
		}
		if good {
			rec.Skip(ownKeyReplacementID+".4", ends, "the first key is kept: every reader runs on the new key, and something else uses the first one, so the Sovereign does not end it; "+read)
		}
		return nil
	}
	var due time.Time
	good = checkStep(rec, ownKeyReplacementID, 3, "the first key kept its two waits", func(ev Evidence) error {
		vars, err := c.data(ctx, first, "flux-system", "sovereign-variables")
		if err != nil {
			return err
		}
		due, err = ownKeyWaits(status, vars, ev)
		return err
	}) && good
	young := c.now().Before(due)
	if !listed && !young && good {
		good = checkStep(rec, ownKeyReplacementID, 4, "the Sovereign records that it ended the first key", func(Evidence) error {
			if ownKeyText(status, ownKeyDisabledAt) == "" {
				return fmt.Errorf("both waits were over at %s and the Sovereign records no switch-off of the first key", due.UTC().Format(time.RFC3339))
			}
			return nil
		})
	}
	if listed {
		good = checkStep(rec, ownKeyReplacementID, 4, "the cloud's list of the user's keys agrees", func(ev Evidence) error {
			if due.IsZero() {
				return errors.New("the two waits are not known")
			}
			list, err := c.list(cc)
			if err != nil {
				return err
			}
			return ownKeyListed(list, status, c.now(), due, ev)
		}) && good
	}
	if young && good {
		why := fmt.Sprintf("not due: judged from %s on, when both waits after the replacement of %s are over; until then neither passed nor failed",
			due.UTC().Format(time.RFC3339), ownKeyText(status, ownKeyReplacedAt))
		if n := ownKeyText(status, ownKeyNoticeKey); n != "" {
			why += "; the Sovereign waits: " + n
		}
		rec.Skip(ownKeyReplacementID+".5", ends, why)
	} else if n := ownKeyText(status, ownKeyNoticeKey); n != "" && good {
		checkStep(rec, ownKeyReplacementID, 5, "no notice stands", func(Evidence) error {
			return fmt.Errorf("the Sovereign waits for its owner: %s", n)
		})
	} else if !listed && good {
		rec.Skip(ownKeyReplacementID+".5", ends, "not proven: the Sovereign records that it switched the first key off, and this run gave no list of the user's keys ("+ownKeyListEnv+") that shows it")
	}
	return nil
}

// data reads the data of one ConfigMap.
func (c ownKeyCheck) data(ctx context.Context, r kube.Region, ns, name string) (map[string]any, error) {
	list, err := c.get(r, ctx, "configmaps", ns)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(o kube.Object) bool { return o.Name() == name })
	if i < 0 {
		return nil, fmt.Errorf("region %s: the ConfigMap %s/%s does not exist", r.ID, ns, name)
	}
	data, _ := list[i].Get("data").(map[string]any)
	return data, nil
}

func ownKeyText(data map[string]any, key string) string {
	s, _ := data[key].(string)
	return s
}

// ownKeyTime reads a recorded time; the zero time is an empty value.
func ownKeyTime(data map[string]any, key string) (time.Time, error) {
	s := ownKeyText(data, key)
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("%s is not a time: %q", key, s)
	}
	return t, nil
}

// ownKeyReplaced asserts that the last replacement brought every reader to its
// new key, and that no notice stands (SOV-G13 asks for both).
func ownKeyReplaced(status map[string]any, ev Evidence) error {
	for _, k := range []string{ownKeyState, ownKeyShared, ownKeyReplacedAt} {
		ev[k] = ownKeyText(status, k)
	}
	if ev[ownKeyShared] != "false" {
		return fmt.Errorf("%s is %q; this check needs a key that serves this Sovereign alone", ownKeyShared, ev[ownKeyShared])
	}
	if n := ownKeyText(status, ownKeyNoticeKey); n != "" {
		return fmt.Errorf("the Sovereign waits for its owner: %s", n)
	}
	at, err := ownKeyTime(status, ownKeyReplacedAt)
	if err != nil {
		return err
	}
	if at.IsZero() {
		return fmt.Errorf("%s is missing: a reader is still on the old key", ownKeyReplacedAt)
	}
	var prints struct{ Current, Old string }
	if err := json.Unmarshal([]byte(ownKeyText(status, ownKeyPrints)), &prints); err != nil || prints.Current == "" {
		return fmt.Errorf("%s names no key in use", ownKeyPrints)
	}
	if prints.Current == prints.Old {
		return fmt.Errorf("%s names the old key as the one in use", ownKeyPrints)
	}
	return nil
}

// ownKeyFirst tells what becomes of the first key, and asserts for one that is
// to end that every reader runs on the new key.
func ownKeyFirst(status map[string]any, ev Evidence) (ownKeyFate, error) {
	replaced := ownKeyText(status, ownKeyReplacedAt) != ""
	// The Sovereign writes "true" for a key without a mark too. After a
	// replacement the mark speaks of the new key, so only without one does it
	// tell that the first key is kept.
	if ownKeyText(status, ownKeyShared) == "true" && !replaced {
		ev[ownKeyState], ev[ownKeyShared] = ownKeyText(status, ownKeyState), "true"
		return ownKeyKept, ownKeyNotEnded(status)
	}
	readers := maps.Clone(status)
	if replaced {
		// A notice that stands after the replacement speaks of the end of the
		// first key, which is judged when it is due.
		ev[ownKeyNoticeKey] = ownKeyText(status, ownKeyNoticeKey)
		delete(readers, ownKeyNoticeKey)
	}
	if err := ownKeyReplaced(readers, ev); err != nil {
		return ownKeyEnds, err
	}
	// A notice can also speak of a key that was left at an earlier replacement.
	var prints struct{ Old string }
	var notice struct{ Reason, Fingerprint string }
	if json.Unmarshal([]byte(ownKeyText(status, ownKeyPrints)), &prints) == nil && prints.Old != "" &&
		json.Unmarshal([]byte(ownKeyText(status, ownKeyNoticeKey)), &notice) == nil &&
		notice.Reason == ownKeyLeft && notice.Fingerprint == prints.Old {
		return ownKeyLeftOver, ownKeyNotEnded(status)
	}
	return ownKeyEnds, nil
}

// ownKeyNotEnded asserts that the record shows no end of a first key that
// something else uses.
func ownKeyNotEnded(status map[string]any) error {
	for _, k := range []string{ownKeyDisabledAt, ownKeyEndedAt} {
		if at := ownKeyText(status, k); at != "" {
			return fmt.Errorf("the first key must be kept, because something else may use it, and %s is %s", k, at)
		}
	}
	return nil
}

// snapshots asserts clause 2.
func (c ownKeyCheck) snapshots(ctx context.Context, regions []kube.Region, ev Evidence) error {
	for _, r := range regions {
		maps, err := c.get(r, ctx, "configmaps", ownKeySnapshotNS)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(maps, func(o kube.Object) bool { return o.Name() == ownKeySnapshot })
		if i < 0 {
			ev[r.ID] = "the etcd snapshots do not sign with the cloud key"
			continue
		}
		version := maps[i].Str("data", "version")
		part := strings.Split(version, "-")
		if len(part) != 3 || part[0] == "" || part[2] != "to" {
			return fmt.Errorf("region %s asks for the etcd snapshot key %q, which is no new key", r.ID, version)
		}
		nodes, err := c.get(r, ctx, "nodes", "", "-l", ownKeyControl)
		if err != nil {
			return err
		}
		if len(nodes) == 0 {
			return fmt.Errorf("region %s lists no control-plane node", r.ID)
		}
		for _, n := range nodes {
			if got := n.Str("metadata", "annotations", ownKeySnapshotSet); !strings.HasPrefix(got, part[0]) {
				return fmt.Errorf("region %s: the node %s is not on the new key (%s is %q)", r.ID, n.Name(), ownKeySnapshotSet, got)
			}
		}
		ev[r.ID] = fmt.Sprintf("%d control-plane nodes on the new key", len(nodes))
	}
	return nil
}

// ownKeySetting is a wait of the Sovereign, never below its floor.
func ownKeySetting(vars map[string]any, name string, floor int) time.Duration {
	n, err := strconv.Atoi(ownKeyText(vars, name))
	if err != nil || n < floor {
		n = floor
	}
	return time.Duration(n) * time.Hour
}

// ownKeyWaits asserts clause 3 and returns the time at which both waits are
// over: from then on the cloud must refuse the first key.
func ownKeyWaits(status, vars map[string]any, ev Evidence) (time.Time, error) {
	quiet := ownKeySetting(vars, "CLOUD_KEY_QUIET_HOURS", ownKeyQuietFloor)
	days := 24 * ownKeySetting(vars, "CLOUD_KEY_DISABLED_DAYS", ownKeyDisabledFloor)
	var at [3]time.Time
	for i, k := range []string{ownKeyReplacedAt, ownKeyDisabledAt, ownKeyEndedAt} {
		var err error
		if at[i], err = ownKeyTime(status, k); err != nil {
			return time.Time{}, err
		}
		ev[k] = ownKeyText(status, k)
	}
	replaced, disabled, ended := at[0], at[1], at[2]
	due := replaced.Add(quiet + days)
	ev["judgedFrom"] = due.UTC().Format(time.RFC3339)
	switch {
	case !disabled.IsZero() && disabled.Before(replaced.Add(quiet)):
		return due, fmt.Errorf("the first key was switched off at %s, less than %s after the readers left it", ev[ownKeyDisabledAt], quiet)
	case !ended.IsZero() && disabled.IsZero():
		return due, errors.New("the first key was deleted and no time records that it was switched off")
	case !ended.IsZero() && ended.Before(disabled.Add(days)):
		return due, fmt.Errorf("the first key was deleted at %s, less than %s after it was switched off", ev[ownKeyEndedAt], days)
	}
	return due, nil
}

// list reads the file with the readings, the oldest first. It must be the list
// of the installation under test: another one's keys may be in the best order
// and say nothing of this one's. And it must have seen that installation's first
// key: both checks compare what became of it.
func (c ownKeyCheck) list(cc *CheckContext) (*ownKeyList, error) {
	at := strings.TrimSpace(c.env(ownKeyListEnv))
	if at == "" {
		return nil, fmt.Errorf("%s names no file with the cloud's list of the user's keys", ownKeyListEnv)
	}
	raw, err := c.read(at)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ownKeyListEnv, err)
	}
	var l ownKeyList
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", ownKeyListEnv, err)
	}
	switch {
	case cc.Deploy == nil || cc.Deploy.ID == "":
		return nil, errors.New("the run does not know which installation it judges, so no list of keys is its own")
	case l.DeploymentID == "":
		return nil, fmt.Errorf("%s does not name its installation (deploymentId)", ownKeyListEnv)
	case l.DeploymentID != cc.Deploy.ID:
		return nil, fmt.Errorf("%s is the list of the installation %q, and this run judges %q", ownKeyListEnv, l.DeploymentID, cc.Deploy.ID)
	}
	if len(l.Readings) == 0 {
		return nil, fmt.Errorf("%s holds no reading", ownKeyListEnv)
	}
	for i := range l.Readings {
		r := &l.Readings[i]
		if r.at, err = time.Parse(time.RFC3339, r.At); err != nil {
			return nil, fmt.Errorf("%s: reading %d has no time", ownKeyListEnv, i+1)
		}
		if r.SignedWith == "" {
			return nil, fmt.Errorf("%s: the reading of %s does not say which key signed it", ownKeyListEnv, r.At)
		}
		if len(r.Keys) == 0 {
			return nil, fmt.Errorf("%s: the reading of %s lists no key", ownKeyListEnv, r.At)
		}
		for _, k := range r.Keys {
			if k.KeyID == "" || k.Active == nil {
				return nil, fmt.Errorf("%s: the reading of %s has a key without its id or its state", ownKeyListEnv, r.At)
			}
		}
	}
	// A first key that no reading ever showed is not missing now because it was
	// ended, and not unchanged either: the id is wrong, or nobody looked at the
	// keys while the Sovereign was created.
	if l.FirstKeyID == "" {
		return nil, fmt.Errorf("%s does not name the first key", ownKeyListEnv)
	}
	if !slices.ContainsFunc(l.Readings, func(r ownKeyReading) bool {
		return slices.ContainsFunc(r.Keys, func(k ownKeyEntry) bool { return k.KeyID == l.FirstKeyID })
	}) {
		return nil, fmt.Errorf("no reading of %s ever listed the first key, so its absence shows no end", ownKeyListEnv)
	}
	slices.SortStableFunc(l.Readings, func(a, b ownKeyReading) int { return a.at.Compare(b.at) })
	return &l, nil
}

// last is the newest reading, which must be of this run.
func (l *ownKeyList) last(now time.Time) (ownKeyReading, error) {
	r := l.Readings[len(l.Readings)-1]
	if age := now.Sub(r.at); age > ownKeyListAge || age < -5*time.Minute {
		return r, fmt.Errorf("the last reading of the keys is of %s, not of this run", r.At)
	}
	return r, nil
}

// ownKeyEnd is what the evidence says of a key id: its last four characters.
func ownKeyEnd(id string) string {
	if len(id) > 4 {
		id = id[len(id)-4:]
	}
	return "..." + id
}

// ownKeyShow is a reading as evidence.
func ownKeyShow(r ownKeyReading) string {
	out := []string{}
	for _, k := range r.Keys {
		state := "off"
		if *k.Active {
			state = "on"
		}
		out = append(out, ownKeyEnd(k.KeyID)+" "+state)
	}
	slices.Sort(out)
	return r.At + ": " + strings.Join(out, ", ")
}

// ownKeyUntouched asserts that a first key which is left is still switched on.
func ownKeyUntouched(l *ownKeyList, now time.Time, ev Evidence) error {
	r, err := l.last(now)
	if err != nil {
		return err
	}
	ev["keys"] = ownKeyShow(r)
	if !slices.ContainsFunc(r.Keys, func(k ownKeyEntry) bool { return k.KeyID == l.FirstKeyID && *k.Active }) {
		return errors.New("the first key must be kept, because something else uses it, and the cloud does not list it as switched on")
	}
	return nil
}

// ownKeyListed asserts clause 4.
func ownKeyListed(l *ownKeyList, status map[string]any, now, due time.Time, ev Evidence) error {
	replaced, _ := ownKeyTime(status, ownKeyReplacedAt)
	for _, r := range l.Readings {
		if r.SignedWith == l.FirstKeyID && !r.at.Before(replaced) {
			return fmt.Errorf("the reading of %s was signed with the first key: such a call starts its quiet time again", r.At)
		}
	}
	r, err := l.last(now)
	if err != nil {
		return err
	}
	ev["keys"] = ownKeyShow(r)
	i := slices.IndexFunc(r.Keys, func(k ownKeyEntry) bool { return k.KeyID == l.FirstKeyID })
	alive := slices.ContainsFunc(r.Keys, func(k ownKeyEntry) bool { return k.KeyID != l.FirstKeyID && *k.Active })
	off, gone := ownKeyText(status, ownKeyDisabledAt) != "", ownKeyText(status, ownKeyEndedAt) != ""
	switch {
	case !alive:
		return errors.New("the user has no new key that is switched on")
	case gone && i >= 0:
		return errors.New("the record says that the first key is deleted, and the cloud still lists it")
	case gone:
		return nil
	case i < 0:
		return errors.New("the first key is gone, and the record does not say that the Sovereign deleted it")
	case off && *r.Keys[i].Active:
		return errors.New("the record says that the first key is switched off, and the cloud lists it as switched on")
	case !off && !*r.Keys[i].Active:
		return errors.New("the first key is switched off, and the record does not say so")
	case !now.Before(due) && *r.Keys[i].Active:
		return fmt.Errorf("both waits were over at %s and the first key still works: the cloud lists it as switched on", due.UTC().Format(time.RFC3339))
	case now.After(due.Add(ownKeyLate)):
		return fmt.Errorf("both waits were over at %s and %s later the first key is still in the list of the user's keys", due.UTC().Format(time.RFC3339), ownKeyLate)
	}
	return nil
}
