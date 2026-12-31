package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// Steps 6 to 10 of the replacement of the cloud key (keysaga.go): the readers,
// and the end of the first key.

const (
	// snapReader is the reader path of the etcd snapshots' key pair in each
	// region's store, and snapObject the ConfigMap that says which pair the
	// control-plane nodes take, from which start on.
	snapReader                 = "kube-system/etcd-snapshot-key"
	snapNamespace, snapObject  = "catalyst-infra", "etcd-snapshot-key"
	snapVersionKey             = "version"
	keyQuietHours, keyDisabled = "CLOUD_KEY_QUIET_HOURS", "CLOUD_KEY_DISABLED_DAYS"
	quietFloor, disabledFloor  = 24, 7
	// settingMost is the highest value the contract admits for either.
	settingMost = 999
	// ckSlow is how long a reader may lag before the owner is told.
	ckSlow = time.Hour
	// ckSnapTry is longer than the unit that changes the etcd snapshots' pair on
	// the nodes repeats itself (six hours).
	ckSnapTry = 6*time.Hour + 30*time.Minute
	// ckGap is the longest time without a look at the readers that still counts
	// as days during which they were healthy.
	ckGap = 6 * time.Hour
	// ckLong is how long the first key may stay in use, or its use unreadable,
	// before the owner is told.
	ckLong = 7 * 24 * time.Hour
)

// unitsPath lists the Workspaces of the units that run after the hand-over.
var unitsPath = "/apis/opentofu.m.upbound.io/v1beta1/workspaces?" +
	url.Values{"labelSelector": {"compose.openova.io/workspace-class=unit"}}.Encode()

// ckAgain ends a run that a new Pod carries on at once.
type ckAgain struct{ why string }

func (e *ckAgain) Error() string { return e.why }

func (e *ckAgain) Unwrap() error { return ops.ErrTransient }

// setting reads a number of the Sovereign's variables that cannot be set below
// its floor. What cannot be read, or is no number, is the floor.
func (c *ckRun) setting(ctx context.Context, name string, floor int) int {
	vars, err := c.d.cluster.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return floor
	}
	// Atoi gives the nearest whole number for one out of its range.
	n, err := strconv.Atoi(strings.TrimSpace(vars[name]))
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return floor
	}
	return max(floor, min(n, settingMost))
}

// give writes the key to in place of the key from everywhere a reader takes it:
// the secret inputs, the cloud values, the bootstrap Secret, the object storage
// and the etcd snapshots, in every region of the provider. Writing what is in
// place already changes nothing.
func (c *ckRun) give(ctx context.Context, from, to key, back bool) error {
	c.old, c.next, c.bringUp = from, to, nil
	c.up.regs, c.up.storageRegs, c.up.storageNext, c.up.storageOld = nil, nil, nil, nil
	ev, err := c.writeInputs(ctx, from.creds, to.creds)
	if err != nil {
		return err
	}
	up, err := c.storeBringUp(ctx, c.dir)
	if err != nil {
		return err
	}
	storage, err := c.storeObjectStorage(ctx, c.dir)
	if err != nil {
		return err
	}
	c.ev = append(c.ev, ev, up, storage)
	pair := c.up.storageNext
	if pair == nil {
		return nil
	}
	self, err := c.self()
	if err != nil {
		return err
	}
	version, err := c.snapVersion(ctx, bringup.Fingerprint(pair), back)
	if err != nil {
		return err
	}
	for _, g := range c.up.storageRegs {
		s := c.kv
		if g.Name != self {
			if s, err = c.peerStore(ctx, self, g.Name); err != nil {
				return err
			}
		}
		// The pair is in the region's store before the version that asks for it.
		if err := putPair(ctx, s, pair); err != nil {
			return fmt.Errorf("region %s: %w", g.Name, err)
		}
		if err := putVersion(ctx, g.API, version); err != nil {
			return fmt.Errorf("region %s: %w", g.Name, err)
		}
	}
	return nil
}

func putPair(ctx context.Context, s store, pair map[string]string) error {
	path := cloudvalues.ReaderPath(snapReader)
	cur, err := s.get(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	next, same := map[string]interface{}{}, true
	for k, v := range pair {
		next[k] = v
		same = same && cur[k] == v
	}
	if same {
		return nil
	}
	if err := s.put(ctx, path, next); err != nil {
		return fmt.Errorf("write %s/%s: %w", kvMount, path, err)
	}
	return nil
}

// putVersion makes the ConfigMap of the etcd snapshots' key pair say version.
func putVersion(ctx context.Context, api bringup.API, version string) error {
	list := "/api/v1/namespaces/" + snapNamespace + "/configmaps"
	path := list + "/" + snapObject
	code, body, err := api.Get(ctx, path)
	if err != nil {
		return err
	}
	verb, send := http.MethodPut, api.Put
	obj := map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": snapObject, "namespace": snapNamespace}}
	if code == http.StatusNotFound {
		p, ok := api.(interface {
			Post(ctx context.Context, path string, body []byte) (int, []byte, error)
		})
		if !ok {
			return errors.New("the region's API takes no new object")
		}
		verb, path, send = http.MethodPost, list, p.Post
	} else {
		if err := status(http.MethodGet, path, code, body); err != nil {
			return err
		}
		if err := json.Unmarshal(body, &obj); err != nil {
			return ops.Transient(fmt.Errorf("GET %s: the answer is not a ConfigMap", path))
		}
	}
	data, _ := obj["data"].(map[string]interface{})
	if data == nil {
		data = map[string]interface{}{}
	}
	if data[snapVersionKey] == version {
		return nil
	}
	data[snapVersionKey] = version
	obj["data"] = data
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	if code, body, err = send(ctx, path, raw); err != nil {
		return err
	}
	if code == http.StatusConflict {
		return ops.Transient(fmt.Errorf("%s %s: another writer changed the ConfigMap; the next run reads it again", verb, path))
	}
	return status(verb, path, code, body)
}

// slow is the wait for a reader: the owner is told once it lasts.
func (c *ckRun) slow(since, detail string) error {
	p := &ckPause{until: c.now(), detail: detail}
	if t := when(since); !t.IsZero() && c.now().Sub(t) >= ckSlow {
		p.reason, p.keyID = whyReader, c.saga.FirstKeyID
	}
	return p
}

// reach waits until every reader in every region runs on the key give wrote
// last, and every control-plane node is marked with its key pair. A reader the
// cloud refuses with that key is an error of rotation.ErrRefused.
func (c *ckRun) reach(ctx context.Context, since string) error {
	args := []string{"roll-storage-nodes", "--status-configmap", c.cfg.statusName, "--bootstrap-credentials-secret", bringUpSecret}
	if c.cfg.kubeconfigDir != "" {
		args = append(args, "--kubeconfig-dir", c.cfg.kubeconfigDir)
	}
	code, text, err := c.o.roll(ctx, args)
	switch {
	case err != nil:
		return ops.Transient(fmt.Errorf("roll-storage-nodes: %w", err))
	case code == ops.ExitTransient:
		return &ckAgain{why: "roll-storage-nodes goes on from a new Pod: " + text}
	case code == 1:
		return c.slow(since, "a node's disk driver cannot take the key yet: "+text)
	case code != 0:
		return fmt.Errorf("roll-storage-nodes exited %d: %s", code, text)
	}
	return c.readers(ctx, since)
}

func (c *ckRun) readers(ctx context.Context, since string) error {
	base := rotation.SyncedSecret{Namespace: baseNamespace, Secret: baseSecretName, Key: baseSecretKey,
		Read: func(ctx context.Context) (string, error) {
			return c.d.cluster.secret(ctx, baseNamespace, baseSecretName, baseSecretKey)
		}}
	cs := append([]rotation.Consumer{base}, c.bringUp...)
	if _, err := rotation.Wait(ctx, cs, rotation.Fingerprint(string(c.secret)), c.o.clock, c.o.interval, c.o.deadline); err != nil {
		if errors.Is(err, rotation.ErrRefused) {
			return err
		}
		return c.slow(since, err.Error())
	}
	nodes, err := c.nodesWithout(ctx, bringup.SnapshotMark)
	if err != nil {
		return ops.Transient(err)
	}
	if nodes != "" {
		return c.slow(since, "the etcd snapshots of these control-plane nodes are not on the key yet: "+nodes)
	}
	return nil
}

// nodesWithout names the control-plane nodes whose annotation mark is not the
// key pair of the object storage; "" when every one is, or the object storage
// does not sign with the cloud key.
func (c *ckRun) nodesWithout(ctx context.Context, mark string) (string, error) {
	if c.up.storageNext == nil {
		return "", nil
	}
	var out []string
	for _, g := range c.up.storageRegs {
		nodes, err := bringup.NodesWithout(ctx, g.API, mark, bringup.Fingerprint(c.up.storageNext))
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.Name, err)
		}
		if len(nodes) > 0 {
			out = append(out, "region "+g.Name+": "+strings.Join(nodes, ", "))
		}
	}
	return strings.Join(out, "; "), nil
}

// carried is step 7: every reader runs on the new key, the base plan passes
// with it, and the units after the hand-over reconciled with it.
func (c *ckRun) carried(ctx context.Context) error {
	s := c.saga
	if s.CarriedAt == "" {
		first, err := c.firstKey(ctx)
		if err != nil {
			return err
		}
		if err := c.give(ctx, first, c.newKey(), false); err != nil {
			return err
		}
		if err := c.reach(ctx, s.MovedAt); err != nil {
			if !errors.Is(err, rotation.ErrRefused) {
				return err
			}
			if s.NoBack {
				return ops.Transient(err)
			}
			s.Back = c.red.clean(err.Error())
			return c.save(ctx)
		}
		if err := c.plan(ctx); err != nil {
			if errors.Is(err, ops.ErrTransient) {
				return err
			}
			return c.wrong(ctx, err)
		}
		s.CarriedAt = c.stamp()
		if err := c.save(ctx); err != nil {
			return err
		}
	}
	// A unit shows no time of its last reconcile: an hour is longer than the
	// time between two of them.
	if due := when(s.CarriedAt).Add(ckSlow); c.now().Before(due) {
		return &ckPause{until: due, detail: "every reader runs on the new key; the units after the hand-over reconcile with it"}
	}
	lag, err := c.units(ctx)
	if err != nil {
		return err
	}
	if lag != "" {
		p := &ckPause{until: c.now(), detail: "units after the hand-over are not ready on the new key: " + lag}
		if c.now().Sub(when(s.CarriedAt)) >= 2*ckSlow {
			p.reason, p.keyID = whyReader, s.FirstKeyID
		}
		return p
	}
	s.ReplacedAt = c.stamp()
	return c.tell(ctx, map[string]string{ckKeyReplacedAt: s.ReplacedAt, keyRotationSucceededAt: s.ReplacedAt, ckKeyAttempts: ""})
}

func (c *ckRun) plan(ctx context.Context) error {
	if err := c.relink(); err != nil {
		return err
	}
	_, err := c.verifyNew(ctx)
	return err
}

// units names the units of the own region that are not reconciled and ready.
func (c *ckRun) units(ctx context.Context) (string, error) {
	self, err := c.self()
	if err != nil {
		return "", err
	}
	apis, err := c.regionAPIs(ctx)
	if err != nil {
		return "", err
	}
	if apis[self] == nil {
		return "", fmt.Errorf("the run reaches no API of its own region %s", self)
	}
	code, body, err := apis[self].Get(ctx, unitsPath)
	if err != nil {
		return "", err
	}
	if code == http.StatusNotFound {
		return "", nil // The Sovereign runs no unit.
	}
	if err := status(http.MethodGet, unitsPath, code, body); err != nil {
		return "", err
	}
	var list struct {
		Items []struct {
			Metadata struct{ Namespace, Name string } `json:"metadata"`
			Status   struct {
				Conditions []struct{ Type, Status string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", ops.Transient(fmt.Errorf("GET %s: the answer is not a list", unitsPath))
	}
	var out []string
	for _, w := range list.Items {
		ok := map[string]bool{}
		for _, cond := range w.Status.Conditions {
			ok[cond.Type] = cond.Status == "True"
		}
		if !ok["Synced"] || !ok["Ready"] {
			out = append(out, w.Metadata.Namespace+"/"+w.Metadata.Name)
		}
	}
	return strings.Join(out, ", "), nil
}

// view makes the consumers of the new key without writing anything. lag says
// what of the store is not on the new key.
func (c *ckRun) view(ctx context.Context) (lag string, err error) {
	first, err := c.firstKey(ctx)
	if err != nil {
		return "", err
	}
	c.old, c.next = first, c.newKey()
	cur, err := c.kv.get(ctx, baseSecretPath)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	s, _ := cur[cloudvalues.Key].(string)
	for _, l := range allStrings([]byte(s)) {
		if len(l) >= 8 {
			c.red.add(l)
		}
	}
	for k, v := range c.old.creds {
		if c.next.creds[k] != v && strings.Contains(s, v) {
			return "the secret inputs hold the first key again", nil
		}
	}
	if !carries([]byte(s), c.old.creds, c.next.creds) {
		return "the secret inputs do not hold the new key", nil
	}
	c.secret = []byte(s)
	m, err := cloudvalues.Load(c.dir)
	if err != nil {
		return "", err
	}
	if m != nil {
		vars, err := c.vars()
		if err != nil {
			return "", err
		}
		strs := map[string]string{}
		for k, v := range vars {
			if s, ok := v.(string); ok {
				strs[k] = s
			}
		}
		groups, _, err := c.valueGroups(ctx, c.dir, m, strs, false)
		if err != nil {
			return "", err
		}
		_, missing, err := checkValues(ctx, groups)
		if err != nil {
			return "", err
		}
		if missing != "" {
			return "a cloud value is not of the new key: " + missing, nil
		}
	}
	return "", c.storageView(ctx)
}

// storageView finds the regions of the provider and the consumers there.
func (c *ckRun) storageView(ctx context.Context) error {
	if c.d.bringUp == nil {
		return errors.New("the run has no access to the regions' Secrets")
	}
	all, err := c.d.bringUp(ctx, c.kv, c.kit)
	if err != nil {
		return err
	}
	regs, _, err := c.ownProviderRegions(all)
	if err != nil {
		return err
	}
	c.bringUp, c.up.storageRegs, c.up.storageNext = nil, nil, nil
	keys, err := BootstrapSecretKeys(c.status)
	if err != nil {
		return err
	}
	next := c.saga.Credentials
	if len(keys) > 0 {
		readers, found, err := bringup.Load(c.dir)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("the pack declares a bootstrap Secret and lists no bring-up reader in %s", bringup.File)
		}
		want := map[string]string{}
		for f := range keys {
			want[f] = next[f]
		}
		ns, name, _ := strings.Cut(bringUpSecret, "/")
		cs, err := bringup.Consumers(regs, ns, name, keys, readers)
		if err != nil {
			return err
		}
		c.bringUp = bringup.Pinned(cs, bringup.Fingerprint(want))
	}
	if pair := ObjectStoragePair(c.storage, next); pair != nil {
		c.up.storageRegs, c.up.storageNext = regs, pair
		c.bringUp = append(c.bringUp, bringup.Pinned(bringup.ObjectStorageConsumers(regs), bringup.Fingerprint(pair))...)
	}
	return nil
}

// restOver ends a run whose first key is its owner's to end. A check the owner
// asks for proves that the cloud refuses a key the owner deleted.
func (c *ckRun) restOver(ctx context.Context) error {
	s := c.saga
	if s.EndBy == ckByNobody {
		return &ckRest{reason: whyShared, keyID: s.FirstKeyID, detail: "every reader runs on the new key; something else uses the old one, so the Sovereign leaves it"}
	}
	if c.manual() {
		first, err := c.firstKey(ctx)
		if err != nil {
			return err
		}
		ok, err := c.acceptsOld(ctx, first.creds)
		if err != nil {
			return err
		}
		if !ok {
			if err := c.proveEnded(ctx, first.creds); err != nil {
				return err
			}
			s.EndedAt, s.Step = c.stamp(), 9
			return nil
		}
	}
	if err := c.leaveMarked(ctx); err != nil {
		return err
	}
	return &ckRest{reason: whyStillValid, keyID: s.FirstKeyID, detail: "every reader runs on the new key and the cloud still accepts the old one, which only its owner can delete"}
}

// quiet is step 8: the cloud reports no use of the first key for long enough,
// and every region has whole backups made since the readers moved.
func (c *ckRun) quiet(ctx context.Context) error {
	s := c.saga
	if s.over() {
		return c.restOver(ctx)
	}
	if err := c.leaveMarked(ctx); err != nil {
		return err
	}
	hour := c.now().Add(time.Hour)
	if err := c.storageView(ctx); err != nil {
		return err
	}
	// A node whose file is not on the new pair, or being changed, takes the old
	// key at its next start: it holds the switch off back as a running one does.
	held, err := c.nodesWithout(ctx, bringup.SnapshotMark)
	if err != nil {
		return ops.Transient(err)
	}
	if held != "" {
		return &ckPause{until: hour, reason: whyReader, keyID: s.FirstKeyID,
			detail: "the etcd snapshots of these control-plane nodes are not on the new key: " + held}
	}
	if held, err = c.nodesWithout(ctx, bringup.SnapshotLoaded); err != nil {
		return ops.Transient(err)
	}
	if held != "" {
		return &ckPause{until: hour, reason: whyReader, keyID: s.FirstKeyID,
			detail: "K3s of these control-plane nodes was started before the change and holds the old key; this ends by itself at the node's next restart: " + held}
	}
	if s.CountFrom == "" {
		s.CountFrom = c.stamp()
		if c.up.storageNext == nil {
			s.CountFrom = s.ReplacedAt
		}
		if err := c.save(ctx); err != nil {
			return err
		}
	}
	i, err := c.inspect(ctx, s.Credentials)
	if err != nil {
		return c.blocked(err, s.FirstKeyID)
	}
	k, ok := i.key(s.FirstKeyID)
	if !ok {
		return c.foreign(ctx, "the first key is not one of the user of the new key, or is deleted")
	}
	// Nothing stands in for the measurement, the owner's word neither: without it
	// nobody knows what the switch-off does or how to read its proof.
	if why, _ := c.unmeasured(ctx, s.Credentials); why != "" {
		return &ckPause{until: hour, reason: whyUnmeasured, keyID: s.FirstKeyID,
			detail: "the old key is not switched off and stays valid: " + why}
	}
	from := when(s.CountFrom)
	late := c.now().Sub(from) >= ckLong
	used, why := lastUse(k, when(s.FirstKeyUsedAt), c.pack.Measured.Rounding())
	said := false
	if why != "" {
		if said, err = c.isListed(ctx, ckListUnused, s.FirstFingerprint); err != nil {
			return err
		}
	}
	// The owner's word stands in for a report that cannot be read, and for no
	// more: a use that is reported counts, and so does every other check.
	if why != "" && !said {
		p := &ckPause{until: hour, detail: "the cloud's report of the first key's last use counts as no answer: " + why}
		if late {
			p.reason, p.keyID = whyUnread, s.FirstKeyID
		}
		return p
	}
	if used.After(from) {
		from = used
	}
	due := from.Add(time.Duration(c.setting(ctx, keyQuietHours, quietFloor))*time.Hour + c.pack.Measured.Delay())
	if now := c.now(); now.Before(due) {
		p := &ckPause{until: due, detail: "the first key was last used at " + used.UTC().Format(time.RFC3339) + "; it is switched off after a time without use"}
		if due.After(hour) {
			p.until = hour
		}
		if late {
			p.reason, p.keyID = whyUsed, s.FirstKeyID
		}
		return p
	}
	missing, err := c.backups(ctx)
	if err != nil {
		return err
	}
	if missing != "" {
		return &ckPause{until: hour, detail: "no whole backup since every reader moved: " + missing}
	}
	c.quietIn = true
	return nil
}

// lastUse is the latest time at which the key may have been used, or why the
// cloud's answer is not one: known is a call this product made with the key,
// round how much earlier than the use the cloud's time may be.
func lastUse(k ckKey, known time.Time, round time.Duration) (time.Time, string) {
	used := when(k.LastUsedAt)
	switch {
	case k.LastUsedUnread != "":
		return used, k.LastUsedUnread
	case k.LastUsedAt == "":
		return used, "it is empty, and the key was used"
	case used.IsZero():
		return used, "it is no time"
	case known.IsZero() || used.Add(round).Before(known):
		return used, "it is earlier than a call that this Sovereign made with the key"
	}
	return used.Add(round), ""
}

// foreign leaves a first key the Sovereign cannot end to its owner.
func (c *ckRun) foreign(ctx context.Context, why string) error {
	c.saga.EndBy, c.saga.Step = ckByOwner, 7
	c.saga.DisableIntentAt, c.saga.DeleteIntentAt = "", ""
	if err := c.tell(ctx, map[string]string{ckKeyDisabledAt: ""}); err != nil {
		return err
	}
	if err := c.leaveMarked(ctx); err != nil {
		return err
	}
	return &ckRest{reason: whyStillValid, keyID: c.saga.FirstKeyID, detail: why + "; nothing is switched off, its owner is asked"}
}

// leaveMarked leaves the first key at once when a mark says by now that something
// else uses it. A mark that cannot be read changes nothing here: it is judged
// directly before the calls that end the key.
func (c *ckRun) leaveMarked(ctx context.Context) error {
	first, err := c.firstKey(ctx)
	if err != nil {
		return err
	}
	if m, why := c.markOnce(ctx, first.creds); m == ckShared {
		return c.leaveAlone(ctx, m, why)
	}
	return nil
}

// leaveAlone is the end of steps 8 to 10 for a first key whose marks no longer
// say that this Sovereign alone uses it: switched on again if it was off, and
// left.
func (c *ckRun) leaveAlone(ctx context.Context, m ckMark, why string) error {
	if c.saga.off() {
		if err := c.switchOn(ctx); err != nil {
			return ops.Transient(fmt.Errorf("the key may be used by something else (%s) and could not be switched on again: %w", why, err))
		}
	}
	if m == ckShared {
		c.saga.EndBy = ckByNobody
		if err := c.addTo(ctx, ckListShared, c.saga.FirstFingerprint); err != nil {
			return err
		}
	}
	return &ckRest{reason: whyShared, keyID: c.saga.FirstKeyID, detail: "the old key is left: " + why}
}

// switchOn is the compensation of step 9. Every reader stays on the new key;
// the quiet time starts again.
func (c *ckRun) switchOn(ctx context.Context) error {
	s := c.saga
	if err := c.change(ctx, "own-key-enable", s.Credentials, s.FirstKeyID); err != nil {
		return err
	}
	i, err := c.inspect(ctx, s.Credentials)
	if err != nil {
		return err
	}
	if k, _ := i.key(s.FirstKeyID); !k.Active {
		return ops.Transient(errors.New("the cloud does not list the old key as switched on"))
	}
	s.Step, s.DisableIntentAt, s.DeleteIntentAt, s.HealthyAt, s.CountFrom, s.Fails = 7, "", "", "", c.stamp(), 0
	if err := c.save(ctx); err != nil {
		return err
	}
	return c.tell(ctx, map[string]string{ckKeyDisabledAt: "", ckKeyState: ckReplacing})
}

// markFirst reads the marks of the first key anew, directly before a call that
// switches it off or deletes it. It holds that call to the one key the record
// names, which is not the key in use.
func (c *ckRun) markFirst(ctx context.Context) (ckMark, string, error) {
	cur, err := c.inUse(ctx)
	if err != nil {
		return ckUnread, "", err
	}
	s := c.saga
	if s.FirstKeyID == "" || s.FirstKeyID == s.KeyID || s.FirstKeyID == c.keyID(cur.creds) || c.print(cur.creds) != s.Fingerprint {
		return ckUnread, "", errors.New("the key in use is not the new key of the record; no key is touched")
	}
	first, err := c.firstKey(ctx)
	if err != nil {
		return ckUnread, "", err
	}
	m, why := c.mark(ctx, first.creds)
	return m, why, nil
}

// switchOff is step 9.
func (c *ckRun) switchOff(ctx context.Context) error {
	s := c.saga
	i, err := c.inspect(ctx, s.Credentials)
	if err != nil {
		return c.blocked(err, s.FirstKeyID)
	}
	k, ok := i.key(s.FirstKeyID)
	if !ok {
		return c.foreign(ctx, "the first key is not one of the user of the new key, or is deleted")
	}
	if k.Active || s.DisableIntentAt == "" {
		// Time may have passed since another run did step 8.
		if !c.quietIn {
			if err := c.quiet(ctx); err != nil || s.over() || s.Step == 9 {
				return err
			}
		}
		before := s.DisableIntentAt
		s.DisableIntentAt = c.stamp()
		if err := c.save(ctx); err != nil {
			return err
		}
		m, why, err := c.markFirst(ctx)
		if err != nil || m != ckAlone {
			// No earlier run called for the switch-off either: nothing to undo.
			if before == "" {
				s.DisableIntentAt = ""
				if serr := c.save(ctx); serr != nil {
					return serr
				}
			}
		}
		if err != nil {
			return err
		}
		if m != ckAlone {
			return c.leaveAlone(ctx, m, why)
		}
		if err := c.change(ctx, "own-key-disable", s.Credentials, s.FirstKeyID); err != nil {
			if ckCode(err) < codeUnsupported && !errors.Is(err, errUnmeasured) {
				return err
			}
			s.DisableIntentAt = "" // The cloud changed nothing.
			if serr := c.save(ctx); serr != nil {
				return serr
			}
			return c.blocked(err, s.FirstKeyID)
		}
		if i, err = c.inspect(ctx, s.Credentials); err != nil {
			return err
		}
		if k, ok = i.key(s.FirstKeyID); !ok || k.Active {
			return ops.Transient(errors.New("the cloud does not list the old key as switched off yet"))
		}
	}
	// The mark may have changed inside the call, or while its answer was lost.
	if err := c.leaveMarked(ctx); err != nil {
		return err
	}
	s.HealthyAt = c.stamp()
	return c.tell(ctx, map[string]string{ckKeyDisabledAt: s.DisableIntentAt, ckKeyState: ckDisabled})
}

// errLag is a reader that is not on the new key.
var errLag = errors.New("a reader misses the old key")

// look reads, without a change, that every reader runs on the new key and that
// the base plan passes with it.
func (c *ckRun) look(ctx context.Context) error {
	lag, err := c.view(ctx)
	if err != nil {
		return err
	}
	if lag != "" {
		return fmt.Errorf("%w: %s", errLag, lag)
	}
	var pause *ckPause
	if err := c.readers(ctx, ""); errors.As(err, &pause) || errors.Is(err, rotation.ErrRefused) {
		return fmt.Errorf("%w: %s", errLag, err.Error())
	} else if err != nil {
		return err
	}
	return c.plan(ctx)
}

// delete is step 10, the one call of the replacement that nothing undoes.
func (c *ckRun) delete(ctx context.Context) error {
	s := c.saga
	if s.DeletedAt != "" {
		return c.ended(ctx)
	}
	if when(s.DisableIntentAt).IsZero() {
		if err := c.countDays(ctx); err != nil {
			return err
		}
	}
	i, err := c.inspect(ctx, s.Credentials)
	if err != nil {
		return ops.Transient(err)
	}
	k, ok := i.key(s.FirstKeyID)
	switch {
	case !ok && s.DeleteIntentAt == "":
		return c.foreign(ctx, "the first key is gone from the cloud's list and this Sovereign did not delete it")
	case !ok:
		s.DeletedAt = c.stamp()
		if err := c.save(ctx); err != nil {
			return err
		}
		return c.ended(ctx)
	case k.Active:
		s.Step, s.DisableIntentAt, s.DeleteIntentAt, s.HealthyAt, s.CountFrom = 7, "", "", "", c.stamp()
		if err := c.tell(ctx, map[string]string{ckKeyDisabledAt: ""}); err != nil {
			return err
		}
		if err := c.save(ctx); err != nil {
			return err
		}
		return &ckPause{until: c.now(), detail: "the old key was switched on by something else; the time without use counts again"}
	}
	if err := c.leaveMarked(ctx); err != nil {
		return err
	}
	// A key that was switched off before the measurement was asked for, or whose
	// record is gone, works again until there is one.
	if why, _ := c.unmeasured(ctx, s.Credentials); why != "" {
		if err := c.switchOn(ctx); err != nil {
			return ops.Transient(fmt.Errorf("the old key is not to be ended (%s) and could not be switched on again: %w", why, err))
		}
		return &ckPause{until: c.now().Add(time.Hour), reason: whyUnmeasured, keyID: s.FirstKeyID,
			detail: "the old key is switched on again and stays valid: " + why}
	}
	if err := c.look(ctx); err != nil {
		return c.unhealthy(ctx, err)
	}
	if t := when(s.HealthyAt); t.IsZero() || c.now().Sub(t) > ckGap {
		if err := c.countDays(ctx); err != nil {
			return err
		}
	}
	s.HealthyAt, s.Fails = c.stamp(), 0
	if err := c.save(ctx); err != nil {
		return err
	}
	due := when(s.DisableIntentAt).Add(time.Duration(c.setting(ctx, keyDisabled, disabledFloor)) * 24 * time.Hour)
	if c.now().Before(due) {
		return &ckPause{until: due, detail: "the old key is switched off and no reader misses it; it is deleted after " + due.UTC().Format(time.RFC3339)}
	}
	before := s.DeleteIntentAt
	s.DeleteIntentAt = c.stamp()
	if err := c.save(ctx); err != nil {
		return err
	}
	// noCall takes the intent of this run back: a key that is gone later counts
	// as ended by this step only when the step made its call.
	noCall := func(err error) error {
		s.DeleteIntentAt = before
		if serr := c.save(ctx); serr != nil {
			return serr
		}
		return ops.Transient(err)
	}
	if i, err = c.inspect(ctx, s.Credentials); err != nil {
		return noCall(err)
	}
	if k, ok = i.key(s.FirstKeyID); !ok || k.Active {
		return noCall(errors.New("the cloud no longer lists the old key as switched off; it is not deleted"))
	}
	// Nothing stands between this reading and the call that nothing undoes.
	m, why, err := c.markFirst(ctx)
	if err != nil {
		return noCall(err)
	}
	if m != ckAlone {
		return c.leaveAlone(ctx, m, why)
	}
	if err := c.change(ctx, "own-key-delete", s.Credentials, s.FirstKeyID); err != nil && ckCode(err) != codeNoKey {
		if errors.Is(err, errUnmeasured) {
			return noCall(err)
		}
		if ckCode(err) < codeUnsupported {
			return err // It may be deleted: the next run reads the list.
		}
		s.DeleteIntentAt = ""
		if serr := c.save(ctx); serr != nil {
			return serr
		}
		reason := whyEndRefused
		if ckCode(err) == codeRight {
			reason = whyRight
		}
		return &ckPause{until: c.now(), reason: reason, keyID: s.FirstKeyID, detail: err.Error()}
	}
	s.DeletedAt = c.stamp()
	if err := c.save(ctx); err != nil {
		return err
	}
	return c.ended(ctx)
}

// countDays starts the days during which the first key is switched off again.
func (c *ckRun) countDays(ctx context.Context) error {
	c.saga.DisableIntentAt, c.saga.HealthyAt = c.stamp(), c.stamp()
	if err := c.save(ctx); err != nil {
		return err
	}
	return c.tell(ctx, map[string]string{ckKeyDisabledAt: c.saga.DisableIntentAt})
}

// unhealthy switches the first key on again for a reader that misses it: at
// once where a reader says so, else once the look failed three times in a row.
func (c *ckRun) unhealthy(ctx context.Context, err error) error {
	c.saga.Fails++
	if !errors.Is(err, errLag) && c.saga.Fails < 3 {
		if serr := c.save(ctx); serr != nil {
			return serr
		}
		return ops.Transient(err)
	}
	if on := c.switchOn(ctx); on != nil {
		return ops.Transient(fmt.Errorf("%w; and the old key could not be switched on again: %v", err, on))
	}
	return ops.Transient(fmt.Errorf("%w; the old key is switched on again", err))
}

// ended proves that the cloud refuses the deleted first key.
func (c *ckRun) ended(ctx context.Context) error {
	first, err := c.firstKey(ctx)
	if err != nil {
		return err
	}
	if err := c.proveEnded(ctx, first.creds); err != nil {
		return err
	}
	c.saga.EndedAt = c.stamp()
	return nil
}

// plainHolds names a credential of k that the plain inputs hold and next lacks.
func plainHolds(plain []byte, k, next map[string]string) string {
	for _, f := range sortedKeys(k) {
		if next[f] != k[f] && bytes.Contains(plain, []byte(k[f])) {
			return f
		}
	}
	return ""
}
