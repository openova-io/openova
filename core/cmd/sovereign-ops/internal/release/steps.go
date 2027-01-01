package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

const (
	// custodyPath is the custody bundle the parent handed over: the phase-0
	// files and the release token.
	custodyPath = custodybundle.Path
	// reportPath is where release-call keeps the parent's custody report. It
	// sits below catalyst/tofu/, which the OpenBao policy sovereign-ops lets
	// this Job create and read (platform/openbao/chart/templates/_config.tpl):
	// a path outside it is refused after the parent has released, and the
	// finalise call cannot be repeated.
	reportPath = "catalyst/tofu/parent-report"
)

// parentObjects are the API paths of the parent's bootstrap access, in every
// region.
var parentObjects = []string{
	"/api/v1/namespaces/kube-system/secrets/parent-bootstrap-token",
	"/api/v1/namespaces/kube-system/serviceaccounts/parent-bootstrap",
	"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/parent-bootstrap",
}

// The reverse inventory: a Secret whose namespace/name or key holds one of
// parentMarks carries a credential of the parent (SOV-G06 uses the same marks).
var (
	parentMarks = []string{"dynadot", "pdm-basic-auth", "pdm-basicauth", "pdm_basic_auth", "pool-domain-manager", "parent-mail", "parent-smtp",
		"sovereign-tls-secrets", "powerdns_api_key", "ghcr_pull_token", "parent-bootstrap"}
	// allowedSecrets carry a pull login of the public registry, not a
	// credential of the parent.
	allowedSecrets = map[string]bool{"flux-system/ghcr-pull": true}
)

func parentMark(s string) string {
	for _, m := range parentMarks {
		if strings.Contains(strings.ToLower(s), m) {
			return m
		}
	}
	return ""
}

type releaser struct {
	cfg    config
	d      deps
	kit    kit
	bao    store
	status map[string]string
	red    *redactor
	git    *pivot.Git // made at the first use
	// The object storage's key pair in the own key and in the bootstrap key;
	// nil when the object storage does not sign with the cloud key.
	storageOwn, storageBoot map[string]string
	files                   map[string][]byte // bundleFiles
}

// accessGit is the bootstrap units ownership-pivot recorded and the root of
// the own region in the repository of the regions, where it committed their
// inputs. The repository is not reached when there is no unit.
func (r *releaser) accessGit(ctx context.Context) (pivot.Git, []string, error) {
	units, err := pivot.BootstrapUnits(r.status)
	if err != nil || len(units) == 0 {
		return pivot.Git{}, nil, err
	}
	if r.git == nil {
		w, token, err := r.d.git(ctx, r.kit.fqdn)
		r.red.add(token)
		if err != nil {
			return pivot.Git{}, nil, err
		}
		g, err := pivot.RegionGit(w, r.kit.fqdn, r.kit.self, r.cfg.repo)
		if err != nil {
			return pivot.Git{}, nil, err
		}
		r.git = &g
	}
	return *r.git, units, nil
}

func (r *releaser) steps() []step {
	return []step{
		{name: "credential-revoke", holds: r.keysHold, do: r.keysRevoke},
		{name: "access-revoke", holds: r.accessHolds, do: r.accessRevoke},
		{name: "session-key-renew", holds: r.sessionKeyHolds, do: r.sessionKeyRenew},
		{name: "release-call", holds: r.releaseHolds, do: r.releaseCall},
		{name: "custody-proof", holds: r.proofHolds, do: r.custodyProof},
	}
}

// ownKey is the Sovereign's own key of the cloud provider that ownership-pivot
// stored.
func (r *releaser) ownKey(ctx context.Context, provider string) (map[string]string, error) {
	path := pivot.OwnKeyPath(provider)
	rec, err := r.bao.get(ctx, path)
	if err != nil {
		return nil, err
	}
	creds, _ := rec["credentials"].(map[string]interface{})
	own := map[string]string{}
	for k, v := range creds {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			own[k] = strings.TrimSpace(s)
			r.red.add(s)
		}
	}
	if len(own) == 0 {
		return nil, fmt.Errorf("the Sovereign's own cloud key is not in OpenBao at %s: ownership-pivot stores it first", path)
	}
	return own, nil
}

// bootRecord is the bootstrap key recorded in the own store before the
// bootstrap Secret was written with the own key; nil when there is no record.
func (r *releaser) bootRecord(ctx context.Context) (map[string]string, error) {
	path := pivot.BootRecordPath(r.kit.provider)
	rec, err := r.bao.get(ctx, path)
	if err != nil {
		return nil, err
	}
	creds, _ := rec["credentials"].(map[string]interface{})
	if len(creds) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for k, v := range creds {
		s, _ := v.(string)
		if strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("the bootstrap key recorded at %s has no value for %s", path, k)
		}
		out[k] = strings.TrimSpace(s)
		r.red.add(s)
	}
	return out, nil
}

// bootKey is the bootstrap cloud key in the Sovereign, by credential field,
// read under the keys of the bootstrap Secret that the ownership pivot
// recorded from the pack (pivot.BootstrapSecretKeys: one mapping, never a
// copy). Once the key is recorded in the own store, it is read from that
// record: from then on the bootstrap Secret holds the own key. It is empty only
// when the pack declares no bootstrap key; a Secret that is gone, or a mapped
// key that is absent or empty, is an error.
func (r *releaser) bootKey(ctx context.Context) (map[string]string, error) {
	keys, err := pivot.BootstrapSecretKeys(r.status)
	if err != nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: %w", err)
	}
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	rec, err := r.bootRecord(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: %w", err)
	}
	if rec != nil {
		boot := map[string]string{}
		for f := range keys {
			if rec[f] == "" {
				return nil, fmt.Errorf("cannot read the bootstrap key: its record at %s has no credential field %s", pivot.BootRecordPath(r.kit.provider), f)
			}
			boot[f] = rec[f]
		}
		return boot, nil
	}
	ns, name, _ := strings.Cut(r.cfg.bootSecret, "/")
	data, err := r.d.cluster.secretData(ctx, ns, name)
	if err != nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: %w", err)
	}
	if data == nil {
		return nil, fmt.Errorf("cannot read the bootstrap key: the Secret %s does not exist", r.cfg.bootSecret)
	}
	fields := make([]string, 0, len(keys))
	for f := range keys {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	boot := map[string]string{}
	for _, f := range fields {
		v := strings.TrimSpace(data[keys[f]])
		if v == "" {
			return nil, fmt.Errorf("cannot read the bootstrap key: the Secret %s has no value under the key %s (credential field %s)", r.cfg.bootSecret, keys[f], f)
		}
		boot[f] = v
		r.red.add(v)
	}
	return boot, nil
}

// errNoProbe is a pack that has no way to ask its cloud about a key.
var errNoProbe = errors.New("cannot probe a key")

// firstVars are the variables of the first cloud's bootstrap run, a file of the
// custody bundle.
func (r *releaser) firstVars(ctx context.Context) ([]byte, error) {
	files, err := r.bundleFiles(ctx)
	if err != nil {
		return nil, err
	}
	if len(files[varsName]) == 0 {
		return nil, fmt.Errorf("the custody bundle %s holds no file %s: whether the cloud accepts a key cannot be asked without it", custodyPath, varsName)
	}
	return files[varsName], nil
}

// oldKeyDead probes the first cloud with key: true when the cloud rejects it.
func (r *releaser) oldKeyDead(ctx context.Context, key map[string]string) (bool, error) {
	vars, err := r.firstVars(ctx)
	if err != nil {
		return false, err
	}
	return r.keyDead(ctx, r.kit.provider, vars, key)
}

// keyDead probes the cloud provider, whose base run has the variables vars,
// with key: true when the cloud rejects it.
func (r *releaser) keyDead(ctx context.Context, provider string, vars []byte, key map[string]string) (bool, error) {
	in, err := pivot.ProbeInput(vars, key)
	if err != nil {
		return false, err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, in, "probe", "--provider", provider)
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		var v struct {
			Accepted *bool `json:"accepted"`
		}
		if json.Unmarshal(out, &v) != nil || v.Accepted == nil {
			return false, ops.Transient(errors.New("provider-identity probe answered without a verdict"))
		}
		return !*v.Accepted, nil
	case 3:
		return true, nil
	case 4:
		return false, fmt.Errorf("the provider pack %s %w: %s", provider, errNoProbe, firstLine(errOut))
	default:
		return false, ops.Transient(fmt.Errorf("provider-identity probe exited %d, the key's state is not known: %s", code, firstLine(errOut)))
	}
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return s
}

// keysRevoke is credential-revoke. On a Sovereign on more than one cloud no
// key is touched before the state of every cloud is seen in the Sovereign's own
// hands and each further cloud accepts the Sovereign's key: a cloud that does
// not holds the release while the parent still has everything.
func (r *releaser) keysRevoke(ctx context.Context) (string, map[string]string, error) {
	clouds, err := r.severalClouds()
	if err != nil {
		return "", nil, err
	}
	further := ""
	if len(clouds) > 0 {
		if _, err := r.handedOver(ctx); err != nil {
			return "", nil, err
		}
		if further, err = r.keysAccepted(ctx, false); err != nil {
			return "", nil, err
		}
		further += "; "
	}
	ev, facts, err := r.credentialRevoke(ctx)
	return further + ev, facts, err
}

// keysHold tells whether what keysRevoke did still holds; each further cloud is
// asked again.
func (r *releaser) keysHold(ctx context.Context) (bool, string, error) {
	ok, why, err := r.credentialHolds(ctx)
	if err != nil || !ok {
		return ok, why, err
	}
	further, err := r.keysAccepted(ctx, false)
	if err != nil {
		return false, "", err
	}
	if further != "" {
		why += "; " + further
	}
	return true, why, nil
}

func (r *releaser) credentialRevoke(ctx context.Context) (string, map[string]string, error) {
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(boot) == 0 {
		return "the pack declares no bootstrap key: nothing to revoke", nil, nil
	}
	own, err := r.ownKey(ctx, r.kit.provider)
	if err != nil {
		return "", nil, err
	}
	if r.kit.mode == "supplied" {
		return r.keepKeys(ctx, own, boot)
	}
	if pivot.SharesKey(own, boot) {
		return "", nil, errors.New("the Sovereign's own cloud key is the bootstrap key: ownership-pivot has not replaced it")
	}
	keys, err := pivot.BootstrapSecretKeys(r.status)
	if err != nil {
		return "", nil, err
	}
	readers, err := pivot.BringUpReaders(r.status)
	if err != nil {
		return "", nil, err
	}
	next := map[string]string{}
	for f := range keys {
		if own[f] == "" {
			return "", nil, fmt.Errorf("the Sovereign's own cloud key has no credential field %s, which the bootstrap Secret holds", f)
		}
		next[f] = own[f]
	}
	// The plan gate is checked before the own key reaches any driver.
	if r.status["pivot.plan-gate"] != "done" {
		return "", nil, errors.New("verify-new: ownership-pivot has not passed a plan of sovereign-base with the own key")
	}
	fields, err := pivot.ObjectStorageFields(r.status)
	if err != nil {
		return "", nil, err
	}
	// The object storage moves with the cloud key only where it signs with it.
	if a, b := pivot.ObjectStoragePair(fields, own), pivot.ObjectStoragePair(fields, boot); a != nil && b != nil {
		r.storageOwn, r.storageBoot = a, b
	}
	regs, err := r.bringUpRegions(ctx)
	if err != nil {
		return "", nil, err
	}
	if refused, err := r.refusedBefore(ctx, keys, next, boot, regs); refused || err != nil {
		return "", nil, err
	}
	stages := map[rotation.Stage]rotation.Func{
		// Store: the cloud must accept the own key first; then the bootstrap
		// key is recorded, so a run that stops after any write still reads
		// it; then the bring-up Secret of every region gets the own key.
		// Nothing is revoked yet: both keys work.
		rotation.Store: func(ctx context.Context) (string, error) {
			dead, err := r.oldKeyDead(ctx, own)
			if err != nil {
				return "", err
			}
			if dead {
				return "", errors.New("the cloud refuses the own key (a probe with it is rejected): no bring-up Secret is written and the bootstrap key stays valid")
			}
			return r.storeBringUp(ctx, boot, keys, next, regs)
		},
		// Propagate: every bring-up reader of every region runs on the own
		// key; a reader that reports the cloud refuses it puts the bootstrap
		// key back.
		rotation.Propagate: func(ctx context.Context) (string, error) {
			ev, err := r.propagateBringUp(ctx, keys, next, readers, regs)
			if errors.Is(err, rotation.ErrRefused) {
				return "", r.rollBack(ctx, keys, next, boot, readers, regs, err)
			}
			return ev, err
		},
		rotation.VerifyNew: func(context.Context) (string, error) {
			if r.status["pivot.plan-gate"] != "done" {
				return "", errors.New("ownership-pivot has not passed a plan of sovereign-base with the own key")
			}
			return "a plan of sovereign-base passed with the own key", nil
		},
		rotation.VerifyOldDead: func(ctx context.Context) (string, error) {
			dead, err := r.oldKeyDead(ctx, boot)
			if err != nil {
				return "", err
			}
			if !dead {
				return "", rotation.ErrOldCredentialStillValid
			}
			return "a probe with the bootstrap key is rejected", nil
		},
	}
	id := boot[r.cfg.keyIDField]
	if id == "" {
		return "", nil, fmt.Errorf("the bootstrap key has no field %s that names the key to revoke", r.cfg.keyIDField)
	}
	// No person stands between this stage and the loss of the etcd snapshots,
	// so it waits until no node uploads them with the key.
	stages[rotation.RevokeOld] = func(ctx context.Context) (string, error) {
		warn, err := r.etcdSnapshots(ctx, regs)
		if err != nil {
			return "", err
		}
		if warn != "" {
			return "", ops.Transient(fmt.Errorf("the bootstrap key is not revoked and stays valid: %s; once every one of these nodes is recorded so, the next run of the hand-over revokes the bootstrap key", warn))
		}
		return r.revoke(ctx, own, id)
	}
	ev, err := rotation.Run(ctx, stages)
	if err != nil {
		return "", nil, err
	}
	return strings.Join(ev, "; "), map[string]string{ownerwait.KeyBootstrapDeadAt: r.d.now().UTC().Format(ownerwait.TimeLayout)}, nil
}

// keepKeys is credential-revoke of mode supplied. The Sovereign goes on with
// the key it was created with, or runs beside it on one its owner entered: no
// driver is moved, no key is ended and no refusal is asked for, so no run waits
// for a person or for a node. Moving everything onto another key and ending the
// first is the work of the time after the cutover.
func (r *releaser) keepKeys(ctx context.Context, own, boot map[string]string) (string, map[string]string, error) {
	if r.status["pivot.plan-gate"] != "done" {
		return "", nil, errors.New("ownership-pivot has not passed a plan of sovereign-base with the own key")
	}
	dead, err := r.oldKeyDead(ctx, own)
	switch {
	case errors.Is(err, errNoProbe): // the plan gate has judged the key
	case err != nil:
		return "", nil, err
	case dead:
		// The next run of the cutover begins at ownership-pivot, which takes
		// another key that works, or fails with the route for a new one open.
		return "", nil, &ownerwait.KeyRefused{Provider: r.kit.provider, Fields: slices.Sorted(maps.Keys(boot)),
			Err: fmt.Errorf("the cloud %s refuses the Sovereign's own key at secret/%s", r.kit.provider, pivot.OwnKeyPath(r.kit.provider))}
	}
	// A key written since the plan would leave the parent erased and the
	// Sovereign on a key that no plan has passed with. A pivot of an older
	// release recorded no key of its plan.
	if on := r.status[pivot.KeyPlanKey]; on != "" && on != cloudkey.Fingerprint(r.kit.provider, own) {
		return "", nil, &ownerwait.KeyRefused{Provider: r.kit.provider, Fields: slices.Sorted(maps.Keys(boot)),
			Err: fmt.Errorf("secret/%s holds another key than the one the plan of ownership-pivot passed with: ownership-pivot has to plan with it first", pivot.OwnKeyPath(r.kit.provider))}
	}
	keys, err := pivot.BootstrapSecretKeys(r.status)
	if err != nil {
		return "", nil, err
	}
	regs, err := r.bringUpRegions(ctx)
	if err != nil {
		return "", nil, err
	}
	ns, name, _ := strings.Cut(r.cfg.bootSecret, "/")
	onFirst := 0
	for _, g := range regs {
		held, err := bringup.Values(ctx, g.API, ns, name, keys)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.Name, err)
		}
		switch {
		case holdsKey(held, own):
		case holdsKey(held, boot):
			onFirst++
		default:
			return "", nil, fmt.Errorf("region %s: the bring-up Secret %s holds neither the Sovereign's own key nor the key it was created with", g.Name, r.cfg.bootSecret)
		}
	}
	if pivot.SharesKey(own, boot) {
		return fmt.Sprintf("the Sovereign keeps the key it was created with: the cloud accepts it and the bring-up Secret %s of %d regions holds it; nothing is moved and nothing is ended", r.cfg.bootSecret, len(regs)), nil, nil
	}
	return fmt.Sprintf("the Sovereign's own key is another one than the key it was created with; the bring-up Secret %s holds the own key in %d regions and the first key in %d; nothing is moved and nothing is ended during the cutover", r.cfg.bootSecret, len(regs)-onFirst, onFirst),
		map[string]string{pivot.KeyCloudKeyState: pivot.CloudKeyReplacing}, nil
}

// holdsKey tells whether each value of held, by credential field, is the one
// of key.
func holdsKey(held, key map[string]string) bool {
	for f, v := range held {
		if v == "" || v != key[f] {
			return false
		}
	}
	return len(held) > 0
}

// etcdSnapshots is bringup.SnapshotWarning of the regions whose object storage
// has the own key, written to the status ConfigMap; a run that finds nothing to
// warn of clears it there. It is "" where the object storage does not sign with
// the cloud key.
func (r *releaser) etcdSnapshots(ctx context.Context, regs []bringup.Region) (string, error) {
	if r.storageOwn == nil {
		return "", nil
	}
	warn, err := bringup.SnapshotWarning(ctx, regs, r.storageOwn, "secret/catalyst/cloud/"+r.kit.provider+"/sovereign")
	if err != nil {
		return "", err
	}
	if err := r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{bringup.StatusSnapshots: warn}); err != nil {
		return "", err
	}
	return warn, nil
}

// keyPropagatedAt is the status key that says when the bring-up drivers of
// every region last ran on the own key, written as Propagate passes.
const keyPropagatedAt = "release.bringUpPropagatedAt"

// bringUpRegions are the own region and every peer of the own provider: the
// key this step replaces is that provider's, and a region of another provider
// keeps its own provider's key. A peer is reached with the
// token the Sovereign stored for it (access-revoke stores it) and, before that
// step, with the token of its kubeconfig.
func (r *releaser) bringUpRegions(ctx context.Context) ([]bringup.Region, error) {
	peers, err := r.d.peers(r.kit)
	if err != nil {
		return nil, err
	}
	out := []bringup.Region{{Name: r.kit.self, API: r.d.cluster}}
	for _, g := range peers {
		switch r.kit.providers[g.name] {
		case r.kit.provider:
		case "":
			return nil, fmt.Errorf("SOVEREIGN_REGIONS_JSON names no provider of region %s; the %s key is written only into the regions of its own provider", g.name, r.kit.provider)
		default:
			continue
		}
		held, err := r.peerLogin(ctx, g.name)
		if err != nil {
			return nil, err
		}
		c := g.c
		if held.token != "" {
			c = g.withToken(held.token)
		}
		out = append(out, bringup.Region{Name: g.name, API: c})
	}
	return out, nil
}

// writeKey gives key to the bootstrap Secret of every region and pair, unless
// nil, to its object storage. It returns how many of each it wrote.
func (r *releaser) writeKey(ctx context.Context, regs []bringup.Region, keys, key, pair map[string]string) (up, storage int, err error) {
	ns, name, _ := strings.Cut(r.cfg.bootSecret, "/")
	for _, g := range regs {
		w, err := bringup.Write(ctx, g.API, ns, name, keys, key)
		if err != nil {
			return up, storage, fmt.Errorf("region %s: %w", g.Name, err)
		}
		if w {
			up++
		}
	}
	if pair == nil {
		return up, storage, nil
	}
	for _, g := range regs {
		w, err := bringup.WriteObjectStorage(ctx, g.API, pair)
		if err != nil {
			return up, storage, fmt.Errorf("region %s: %w", g.Name, err)
		}
		if w {
			storage++
		}
	}
	return up, storage, nil
}

// consumers are what must run on key, and on pair unless nil, in every region.
func (r *releaser) consumers(regs []bringup.Region, keys map[string]string, readers []bringup.Reader, pair map[string]string) ([]rotation.Consumer, error) {
	ns, name, _ := strings.Cut(r.cfg.bootSecret, "/")
	cs, err := bringup.Consumers(regs, ns, name, keys, readers)
	if err != nil || pair == nil {
		return cs, err
	}
	return append(cs, bringup.Pinned(bringup.ObjectStorageConsumers(regs), bringup.Fingerprint(pair))...), nil
}

// storeBringUp records the bootstrap key in the own store, then writes the own
// key into the bootstrap Secret of every region. A record that exists is kept:
// boot was read from it.
func (r *releaser) storeBringUp(ctx context.Context, boot, keys, next map[string]string, regs []bringup.Region) (string, error) {
	path := pivot.BootRecordPath(r.kit.provider)
	rec, err := r.bootRecord(ctx)
	if err != nil {
		return "", err
	}
	said := "the bootstrap key was recorded at " + path + " before"
	if rec == nil {
		creds := map[string]interface{}{}
		for k, v := range boot {
			creds[k] = v
		}
		if err := r.bao.put(ctx, path, map[string]interface{}{"credentials": creds, "state": "stored",
			"recordedAt": r.d.now().UTC().Format(time.RFC3339)}); err != nil {
			return "", fmt.Errorf("record the bootstrap key at %s: %w", path, err)
		}
		said = "the bootstrap key is recorded at " + path
	}
	up, storage, err := r.writeKey(ctx, regs, keys, next, r.storageOwn)
	if err != nil {
		return "", err
	}
	said = fmt.Sprintf("%s; the bring-up Secret %s holds the own key in %d regions, written in %d", said, r.cfg.bootSecret, len(regs), up)
	if r.storageOwn == nil {
		return said + "; the object storage has a key pair of its own, which this step does not replace", nil
	}
	return fmt.Sprintf("%s; the object storage has the own key in %d regions, written in %d", said, len(regs), storage), nil
}

// propagateBringUp waits until, in every region, the bootstrap Secret and each
// of the pack's bring-up readers hold the own key and every workload that
// reads one has rolled, then records when.
func (r *releaser) propagateBringUp(ctx context.Context, keys, next map[string]string, readers []bringup.Reader, regs []bringup.Region) (string, error) {
	cs, err := r.consumers(regs, keys, readers, r.storageOwn)
	if err != nil {
		return "", err
	}
	ev, err := rotation.Wait(ctx, cs, bringup.Fingerprint(next), stepClock{r.d}, r.cfg.propagateInterval, r.cfg.propagateDeadline)
	if errors.Is(err, rotation.ErrRefused) {
		return "", err
	}
	if err != nil {
		return "", ops.Transient(fmt.Errorf("the bootstrap key stays valid and nothing is revoked: %w; once each of them runs on the own key, the next run of the hand-over goes on from here", err))
	}
	if err := r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{keyPropagatedAt: r.d.now().UTC().Format(time.RFC3339)}); err != nil {
		return "", err
	}
	return fmt.Sprintf("the bring-up drivers run on the own key in %d regions: %s", len(regs), ev), nil
}

// keyRefused is the status key that names the own key the bring-up drivers
// refused, as "<fingerprint> <reason>": a run with the same key stops before
// it writes anything.
const keyRefused = "release.bringUpRefused"

// rollBack puts the bootstrap key back after a reader reported the cloud
// refuses the own key: the refusal is recorded first, so a run that stops on
// the way finds it and moves no driver again; then the bootstrap key is written
// into every region and the step waits until the drivers run on it. It returns
// the error the step ends with.
func (r *releaser) rollBack(ctx context.Context, keys, next, boot map[string]string, readers []bringup.Reader, regs []bringup.Region, cause error) error {
	reason := r.red.clean(cause.Error())
	if len(reason) > 600 {
		reason = reason[:600]
	}
	if err := r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{keyRefused: bringup.Fingerprint(next) + " " + reason}); err != nil {
		return ops.Transient(fmt.Errorf("%w; and the refusal could not be recorded, so nothing was written back yet: %v", cause, err))
	}
	r.status[keyRefused] = bringup.Fingerprint(next) + " " + reason
	if _, _, err := r.writeKey(ctx, regs, keys, boot, r.storageBoot); err != nil {
		return ops.Transient(fmt.Errorf("%w; writing the bootstrap key back failed, the next run writes it again: %v", cause, err))
	}
	cs, err := r.consumers(regs, keys, readers, r.storageBoot)
	if err != nil {
		return err
	}
	if _, err := rotation.Wait(ctx, cs, bringup.Fingerprint(boot), stepClock{r.d}, r.cfg.propagateInterval, r.cfg.propagateDeadline); err != nil {
		return ops.Transient(fmt.Errorf("%w; the bootstrap key is written back in every region and stays valid, and the drivers have not all rolled back yet: %v", cause, err))
	}
	return fmt.Errorf("%w; the bootstrap key is written back in every region, the drivers run on it again and it stays valid: replace the own key at secret/catalyst/cloud/%s/sovereign with one the drivers accept, and the next run moves the drivers again", cause, r.kit.provider)
}

// refusedBefore ends a run whose own key the drivers refused before: it makes
// sure every region holds the bootstrap key again and fails with the recorded
// reason, so the step does not move the drivers onto the same key again.
func (r *releaser) refusedBefore(ctx context.Context, keys, next, boot map[string]string, regs []bringup.Region) (bool, error) {
	fp, why, _ := strings.Cut(r.status[keyRefused], " ")
	if fp == "" || fp != bringup.Fingerprint(next) {
		return false, nil
	}
	if _, _, err := r.writeKey(ctx, regs, keys, boot, r.storageBoot); err != nil {
		return true, err
	}
	return true, fmt.Errorf("%w: the bring-up drivers refused this own key in an earlier run (%s); every region holds the bootstrap key, which stays valid: replace the own key at secret/catalyst/cloud/%s/sovereign with one the drivers accept, and the next run moves the drivers again", rotation.ErrRefused, why, r.kit.provider)
}

// stepClock is the step's clock as a wait reads it.
type stepClock struct{ d deps }

func (c stepClock) Now() time.Time { return c.d.now() }

func (c stepClock) Sleep(ctx context.Context, d time.Duration) error { return c.d.sleep(ctx, d) }

// revoke deletes the key id with the own key as signer.
func (r *releaser) revoke(ctx context.Context, own map[string]string, id string) (string, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": own, "keyId": id})
	if err != nil {
		return "", err
	}
	_, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, in, "revoke", "--provider", r.kit.provider)
	if err != nil {
		return "", err
	}
	switch code {
	case 0:
		return "the bootstrap key is revoked with the own key as signer", nil
	case 4:
		return "", fmt.Errorf("the provider pack %s cannot revoke a key: %s", r.kit.provider, firstLine(errOut))
	default:
		return "", ops.Transient(fmt.Errorf("provider-identity revoke exited %d: %s", code, firstLine(errOut)))
	}
}

func (r *releaser) credentialHolds(ctx context.Context) (bool, string, error) {
	boot, err := r.bootKey(ctx)
	if err != nil {
		return false, "", err
	}
	if len(boot) == 0 {
		return true, "the pack declares no bootstrap key", nil
	}
	if r.kit.mode == "supplied" {
		return true, "no key was moved or ended", nil
	}
	dead, err := r.oldKeyDead(ctx, boot)
	if err != nil || dead {
		return dead, "a probe with the bootstrap key is rejected", err
	}
	return false, "the cloud accepts the bootstrap key again", nil
}

// reached is a region reached with the token the Sovereign holds for it; the
// token is empty for the own region.
type reached struct {
	name  string
	c     cluster
	token string
}

// regions are the own region and every peer reached with its own login
// (regionpeer.go); missing names the peers with no stored one.
func (r *releaser) regions(ctx context.Context) ([]reached, []region, []string, error) {
	peers, err := r.d.peers(r.kit)
	if err != nil {
		return nil, nil, nil, err
	}
	out := []reached{{name: r.kit.self, c: r.d.cluster}}
	var missing []string
	for _, g := range peers {
		held, err := r.peerLogin(ctx, g.name)
		if err != nil {
			return nil, nil, nil, err
		}
		if held.token == "" {
			missing = append(missing, g.name)
			continue
		}
		out = append(out, reached{name: g.name, c: g.withToken(held.token), token: held.token})
	}
	return out, peers, missing, nil
}

func (r *releaser) accessRevoke(ctx context.Context) (string, map[string]string, error) {
	peers, err := r.d.peers(r.kit)
	if err != nil {
		return "", nil, err
	}
	at, err := r.replacePeerLogins(ctx, peers)
	if err != nil {
		return "", nil, err
	}
	all := append([]reached{{name: r.kit.self, c: r.d.cluster}}, at...)
	var said []string
	for _, g := range all {
		for _, p := range parentObjects {
			if err := g.c.remove(ctx, p); err != nil {
				return "", nil, fmt.Errorf("region %s: %w", g.name, err)
			}
		}
	}
	said = append(said, fmt.Sprintf("the parent-bootstrap ServiceAccount, its token and its binding are deleted in %d regions", len(all)))
	if len(peers) > 0 {
		ev, err := r.endFormerLogins(ctx, peers, at)
		if err != nil {
			return "", nil, err
		}
		said = append(said, ev)
		if ev, err = r.renewPeerLogins(ctx, peers, at); err != nil {
			return "", nil, err
		}
		said = append(said, ev)
	}
	// The parent's address list goes with the bootstrap unit's own managed
	// Workspace, so the base Workspace is not re-applied for it.
	g, units, err := r.accessGit(ctx)
	if err != nil {
		return "", nil, err
	}
	ev, err := pivot.EmptyAccess(ctx, g, units)
	if err != nil {
		return "", nil, err
	}
	said = append(said, ev)
	// A further cloud has no Workspace that removes the rule, and on none of
	// several clouds is it taken as removed: each is closed by a call and read.
	if ev, err = r.closeCloudAccess(ctx); err != nil {
		return "", nil, err
	}
	if ev != "" {
		said = append(said, ev)
	}
	return strings.Join(said, "; "), nil, nil
}

// parentAccessLeft names every parent-bootstrap object, what is left of the
// logins the parent held of the further regions, every bootstrap unit whose
// committed address list is not empty and, on more than one cloud, what each
// cloud still has open (said is the evidence when none has).
func (r *releaser) parentAccessLeft(ctx context.Context) (regs []reached, left []string, said string, err error) {
	regs, left, err = r.peerLoginsLeft(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	g, units, err := r.accessGit(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	listed, err := pivot.AccessLeft(ctx, g, units)
	if err != nil {
		return nil, nil, "", err
	}
	left = append(left, listed...)
	open, said, err := r.cloudAccessLeft(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	left = append(left, open...)
	for _, g := range regs {
		for _, p := range parentObjects {
			ok, err := g.c.exists(ctx, p)
			if err != nil {
				return nil, nil, "", fmt.Errorf("region %s: %w", g.name, err)
			}
			if ok {
				left = append(left, "region "+g.name+" still has "+p)
			}
		}
	}
	return regs, left, said, nil
}

func (r *releaser) accessHolds(ctx context.Context) (bool, string, error) {
	_, left, clouds, err := r.parentAccessLeft(ctx)
	if err != nil {
		return false, "", err
	}
	if len(left) > 0 {
		return false, strings.Join(left, "; "), nil
	}
	why := "no parent-bootstrap object is left in any region, the parent's login of no further region is accepted, the installation's own was made after it had ended, and no bootstrap unit lists an address of the parent"
	if clouds != "" {
		why += "; " + clouds
	}
	return true, why, nil
}

// report is the custody report of the parent, field for field the parent's
// lifecycle.Report (a test holds the two in step). A pointer is nil when its
// field is absent or null, and such a field holds.
type report struct {
	DeploymentID        string            `json:"deploymentId"`
	SovereignFQDN       string            `json:"sovereignFQDN"`
	State               string            `json:"state"`
	Holds               *holds            `json:"holds"`
	CloudAccount        string            `json:"cloudAccount"`
	HandoverCompletedAt string            `json:"handoverCompletedAt"`
	ReleasedAt          string            `json:"releasedAt"`
	GeneratedAt         string            `json:"generatedAt"`
	Found               *[]string         `json:"found"`
	NotKnown            *[]string         `json:"notKnown"`
	Unreadable          map[string]string `json:"unreadable"`
	NothingHeld         *bool             `json:"nothingHeld"`
	Failed              []string          `json:"failed"`
	Error               *string           `json:"error"`
	Detail              string            `json:"detail"`
	// What the parent goes on knowing of the key of each cloud, by the pack's
	// name. They are no part of what the parent must have erased.
	OperatorCredentialSame   map[string]bool `json:"operatorCredentialSame"`
	CredentialKnownElsewhere map[string]bool `json:"credentialKnownElsewhere"`
	// What the parent removes by itself after the release. It gives it to an
	// owner session, not in the answer to the release, and it holds nothing up.
	ToRemove []string `json:"toRemove"`
	// When the parent was told that the released Sovereign is decommissioned.
	// It is set only after the release, and it holds nothing up.
	CredentialFreedAt string `json:"credentialFreedAt"`
}

// usedElsewhere tells whether something beside the Sovereign may use the key
// of the cloud provider after the release, and why. Only two plain answers
// "false" say it is the Sovereign's alone: an older parent gives none.
func (p report) usedElsewhere(provider string) (bool, string) {
	same, okSame := p.OperatorCredentialSame[provider]
	known, okKnown := p.CredentialKnownElsewhere[provider]
	switch {
	case same:
		return true, "the parent uses the same key for itself and goes on holding it"
	case known:
		return true, "the parent knows the same key from another installation"
	case !okSame || !okKnown:
		return true, "the parent does not say whether anything else uses the key"
	}
	return false, ""
}

// holds is the parent's lifecycle.Holds, every place a pointer. It is the one
// list of the places a report must show empty: left reads every field of it
// by its JSON name.
type holds struct {
	TofuWorkdir      *bool   `json:"tofuWorkdir"`
	StateFile        *bool   `json:"stateFile"`
	VariablesFile    *bool   `json:"variablesFile"`
	Kubeconfigs      *int    `json:"kubeconfigs"`
	PeerTokens       *int    `json:"peerTokens"`
	OtherFiles       *int    `json:"otherFiles"`
	ClusterClients   *int    `json:"clusterClients"`
	CacheSnapshots   *int    `json:"cacheSnapshots"`
	JobRecords       *int    `json:"jobRecords"`
	CloudCredential  *bool   `json:"cloudCredential"`
	StandingLoops    *int    `json:"standingLoops"`
	ReleaseToken     *bool   `json:"releaseToken"`
	DeploymentRecord *string `json:"deploymentRecord"`
}

// tombstone is the only deploymentRecord of a released Sovereign.
const tombstone = "tombstone"

// held names each place of h that is absent, null or not empty: a flag must
// be false, a count 0 and the record the tombstone.
func (h holds) held() []string {
	var out []string
	v := reflect.ValueOf(h)
	for i := 0; i < v.NumField(); i++ {
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		f := v.Field(i)
		if f.IsNil() {
			out = append(out, "the report does not say what the parent holds at "+name)
			continue
		}
		e := f.Elem()
		empty := false
		switch e.Kind() {
		case reflect.Bool:
			empty = !e.Bool()
		case reflect.Int:
			empty = e.Int() == 0
		case reflect.String:
			empty = e.String() == tombstone
		}
		if !empty {
			out = append(out, "the parent still holds "+name)
		}
	}
	return out
}

// errorCode is the report's error field; empty when it has none.
func (p report) errorCode() string {
	if p.Error == nil {
		return ""
	}
	return *p.Error
}

// left names everything a report does not show released: its state, an error
// field, nothingHeld not true, found or notKnown absent or not empty, a place
// unreadable or not purged, and every hold that is absent, null or not empty.
// An empty answer is a report that says released for every place.
func (p report) left() []string {
	set := map[string]bool{}
	if p.State != "released" {
		set["the report's state is "+strconv.Quote(p.State)+", not released"] = true
	}
	if p.Error != nil {
		set["the report carries the error "+strconv.Quote(*p.Error)] = true
	}
	switch {
	case p.NothingHeld == nil:
		set["the report does not say nothingHeld"] = true
	case !*p.NothingHeld:
		set["the report says nothingHeld false"] = true
	}
	if p.Found == nil {
		set["the report does not list found"] = true
	} else {
		for _, f := range *p.Found {
			set["the parent still holds "+f] = true
		}
	}
	if p.NotKnown == nil {
		set["the report does not list notKnown"] = true
	} else {
		for _, f := range *p.NotKnown {
			set["the parent could not read "+f] = true
		}
	}
	for f := range p.Unreadable {
		set["the parent could not read "+f] = true
	}
	for _, f := range p.Failed {
		set["the parent could not purge "+f] = true
	}
	if p.Holds == nil {
		set["the report lists no holds"] = true
	} else {
		for _, s := range p.Holds.held() {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// releaseCall asks the parent to release the Sovereign. An answer 200 or
// held-after-release used the token (a repeat gets 401), so it is stored
// before it is judged, and a stored one is judged again without a call.
func (r *releaser) releaseCall(ctx context.Context) (string, map[string]string, error) {
	if rep, raw, err := r.storedReport(ctx); err != nil || rep != nil {
		if err != nil {
			return "", nil, err
		}
		return r.judged(ctx, *rep, raw)
	}
	// The bundle is judged before the states are read, which takes minutes, and
	// again after it: the parent may have sent a newer one in between, and the
	// last look at both copies is the one right before the call.
	if _, err := r.handedOver(ctx); err != nil {
		return "", nil, err
	}
	limited, stop := context.WithTimeout(ctx, r.cfg.readLimit)
	defer stop()
	stored, err := r.d.states(limited)
	if err != nil {
		if limited.Err() != nil && ctx.Err() == nil {
			err = ops.Transient(fmt.Errorf("no end after %s: %w", r.cfg.readLimit, err))
		}
		return "", nil, fmt.Errorf("read the states in the Sovereign's own bucket: %w: the parent is not asked to erase its copy", err)
	}
	if err := r.login(ctx); err != nil { // a login lives 15 minutes
		return "", nil, err
	}
	// The parent erases for good what it holds of every cloud, so each is asked
	// right before it. That takes a call to each cloud, so it comes before the
	// last look at the bundle.
	accepted, err := r.keysAccepted(ctx, true)
	if err != nil {
		return "", nil, err
	}
	b, err := r.handedOver(ctx)
	if err != nil {
		return "", nil, err
	}
	if err := storeHolds(stored, b.states); err != nil {
		return "", nil, err
	}
	// The serial is the one of the bundle and not of the bucket, which the
	// Sovereign may have written on: it is the parent's last one the Sovereign
	// has, and a parent that holds a newer one must refuse the call.
	first := b.states[stateName]
	body, err := json.Marshal(map[string]interface{}{"stateSerial": first.Serial, "stateLineage": first.Lineage,
		"bootstrapAccessRevoked": true, "cloudCredentialRevoked": true})
	if err != nil {
		return "", nil, err
	}
	u := strings.TrimRight(r.kit.parentURL, "/") + "/api/v1/handover/finalise/" + url.PathEscape(r.kit.deploymentID) +
		"?mailService=" + r.kit.mailService
	// The body must say cloudCredentialRevoked, or an older parent refuses the
	// call. In mode supplied no key was revoked, and the query says so to a
	// parent that knows it.
	if r.kit.mode == "supplied" {
		u += "&credential=adopted"
	}
	// The body names the first cloud's state alone, and an older parent takes no
	// other field. The query names every further one: the parent compares each
	// with its own copy before it erases anything.
	for _, h := range b.further {
		u += "&heldState=" + url.QueryEscape(h)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := r.d.http.Do(req)
	if err != nil {
		return "", nil, ops.Transient(fmt.Errorf("the parent did not answer the release call: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", nil, ops.Transient(fmt.Errorf("the parent's answer to the release call: %w", err))
	}
	var rep report
	jsonErr := json.Unmarshal(out, &rep)
	if jsonErr == nil && (resp.StatusCode == http.StatusOK || rep.errorCode() == "held-after-release") {
		for i := 0; ; i++ {
			if err = r.bao.put(ctx, reportPath, map[string]interface{}{"report": string(out), "storedAt": r.d.now().UTC().Format(time.RFC3339)}); err == nil {
				ev, facts, err := r.judged(ctx, rep, out)
				if accepted != "" {
					ev = accepted + "; " + ev
				}
				return ev, facts, err
			}
			if i == 4 || r.d.sleep(ctx, 2*time.Second) != nil {
				return "", nil, fmt.Errorf("the parent used the release token, but its custody report cannot be stored (%v): store it by hand at %s as report: %s", err, reportPath, out)
			}
		}
	}
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
		return "", nil, fmt.Errorf("the parent answered the release call without a custody report: %w", jsonErr)
	case code == http.StatusUnauthorized:
		return "", nil, errors.New("the parent refused the release token (HTTP 401) and no answer of it is stored: the token is wrong, or an earlier call used it and its answer was lost, which the parent shows only to an owner session")
	case code == http.StatusConflict:
		return "", nil, fmt.Errorf("the parent does not hold the Sovereign as handed over, or refused a flag (HTTP 409): %s", firstLine(out))
	case code == http.StatusTooManyRequests || code >= 500:
		return "", nil, ops.Transient(fmt.Errorf("the parent has not finished its purge (HTTP %d): the release call runs again", code))
	default:
		return "", nil, fmt.Errorf("the parent refused the release call (HTTP %d): %s", code, firstLine(out))
	}
}

// judged is the verdict on an answer of the parent that used the token.
func (r *releaser) judged(ctx context.Context, rep report, raw []byte) (string, map[string]string, error) {
	if left := rep.left(); len(left) > 0 {
		return "", nil, fmt.Errorf("the parent used the release token, its report is stored, and %s", strings.Join(left, "; "))
	}
	states, err := r.takenOver()
	if err != nil {
		return "", nil, fmt.Errorf("the parent used the release token, its report is stored, and %w", err)
	}
	said := "the parent released deployment " + r.kit.deploymentID + further(states) + "; its custody report sha256:" + digest(raw) + " is stored in OpenBao"
	facts, why := map[string]string{}, ""
	if r.kit.mode == "supplied" {
		if facts, why, err = r.markShared(ctx, rep); err != nil {
			return "", nil, err
		}
	}
	if len(states) > 0 {
		if facts == nil {
			facts = map[string]string{}
		}
		facts[keyClouds] = cloudList(r.kit.provider, states)
	}
	if why != "" {
		said += "; the key the Sovereign was created with counts as shared: " + why
	}
	return said, facts, nil
}

// markShared writes into the store which keys something else may use too, so
// that nothing ever ends them. The key the Sovereign was created with is one
// unless the parent's report rep, the Sovereign's document and the record of
// the key all say of this very key that it is not; why is what makes it one. An
// own key beside it is one unless its record says otherwise. Each goes by its
// fingerprint into the lasting list (pivot.SharedListPath), and the first key's
// record gets the mark as well.
func (r *releaser) markShared(ctx context.Context, rep report) (facts map[string]string, why string, err error) {
	boot, err := r.bootKey(ctx)
	if err != nil || len(boot) == 0 {
		return nil, "", err
	}
	own, err := r.ownKey(ctx, r.kit.provider)
	if err != nil {
		return nil, "", err
	}
	prov := r.kit.provider
	ownRec, err := r.bao.get(ctx, pivot.OwnKeyPath(prov))
	if err != nil {
		return nil, "", err
	}
	path, key, rec := pivot.BootRecordPath(prov), boot, map[string]interface{}(nil)
	same := pivot.SharesKey(own, boot)
	if same {
		path, key, rec = pivot.OwnKeyPath(prov), own, ownRec
	} else {
		if rec, err = r.bao.get(ctx, path); err != nil {
			return nil, "", err
		}
		if pivot.Shared(ownRec, prov, own) {
			if err := r.listShared(ctx, own); err != nil {
				return nil, "", err
			}
		}
	}
	used, why := rep.usedElsewhere(prov)
	if !used {
		switch {
		case !cloudkey.Alone(r.kit.sharedMark, r.kit.sharedFor, prov, boot):
			why = "nothing said at the creation that it serves this Sovereign alone"
		case same && pivot.Shared(ownRec, prov, own):
			why = "its record says so"
		default:
			return nil, "", nil
		}
	}
	if err := r.listShared(ctx, key); err != nil {
		return nil, "", err
	}
	next := map[string]interface{}{}
	for k, v := range rec {
		next[k] = v
	}
	if next["credentials"] == nil {
		creds := map[string]interface{}{}
		for k, v := range boot {
			creds[k] = v
		}
		next["credentials"], next["state"], next["recordedAt"] = creds, "stored", r.d.now().UTC().Format(time.RFC3339)
	}
	pivot.MarkShared(next, prov, key, true)
	if err := r.bao.put(ctx, path, next); err != nil {
		return nil, "", fmt.Errorf("mark the key at %s as shared: %w", path, err)
	}
	if same {
		facts = map[string]string{pivot.KeyCloudKeyShared: "true"}
	}
	return facts, why, nil
}

// listShared adds the key creds to the lasting list of the shared keys.
func (r *releaser) listShared(ctx context.Context, creds map[string]string) error {
	path := pivot.SharedListPath(r.kit.provider)
	if err := r.bao.update(ctx, path, func(held map[string]interface{}) (map[string]interface{}, error) {
		return pivot.AddToList(held, r.kit.provider, creds)
	}); err != nil {
		return fmt.Errorf("add a shared key to the list at %s: %w", path, err)
	}
	return nil
}

// keyClouds is the status key under which release-call records, for a Sovereign
// on more than one cloud, each cloud the parent let go of: the first provider
// and r<n>=<provider> for each further one.
const keyClouds = "release.clouds"

// takenOver are the states of the further clouds of the Sovereign as the
// ownership pivot recorded them: each in the Sovereign's own bucket and planned
// there. A cloud that is not taken over is an error with the name of its group,
// and of the kind that has the engine run the pivot again.
func (r *releaser) takenOver() ([]pivot.GroupState, error) {
	want, err := pivot.CloudGroups(r.kit.regions, r.kit.providers, r.kit.self, r.kit.provider)
	if err != nil {
		return nil, err
	}
	states, err := pivot.TakenOver(r.status, want)
	if err != nil {
		return nil, &ownerwait.PivotOwed{Err: err}
	}
	return states, nil
}

// further names each further cloud of states, for the evidence.
func further(states []pivot.GroupState) string {
	out := ""
	for _, s := range states {
		if s.Unit == "" {
			out += fmt.Sprintf(" and its %s, whose state the Sovereign holds at serial %d", s.Group, s.Serial)
		}
	}
	return out
}

// letGo is the custody proof's sentence on the further clouds.
func letGo(states []pivot.GroupState) string {
	if len(states) == 0 {
		return ""
	}
	return ", of the first cloud" + further(states)
}

func cloudList(first string, states []pivot.GroupState) string {
	for _, s := range states {
		if s.Unit == "" {
			first += "," + s.Group.Name + "=" + s.Group.Provider
		}
	}
	return first
}

// stateName is the state file of one working directory of the parent.
const stateName = "terraform.tfstate"

// varsName is the file of the custody bundle with a bootstrap run's variables.
const varsName = "tofu.auto.tfvars.json"

// handover is what the custody bundle holds for the release call.
type handover struct {
	token   string                 // the release token
	states  map[string]pivot.State // every state of this Sovereign, by its file
	further []string               // those of the further clouds, sorted, as the parent compares them
}

// handedOver reads the custody bundle and makes sure it holds a state for every
// cloud of the Sovereign. The parent erases the working directory of each cloud
// at the release, and the state of a cloud that was not handed over would be
// gone for good. The bundle has the files of the first cloud at its top and
// those of each further one below "<deployment id>~r<n>/". Each state of a
// further cloud must also be the one the ownership pivot moved into the
// Sovereign's own bucket and planned there (takenOver). A state of a further
// cloud is named "r<n>[/tofu-state/<unit>]:<serial>:<lineage>" to the parent.
func (r *releaser) handedOver(ctx context.Context) (handover, error) {
	none := handover{}
	rec, err := r.bao.get(ctx, custodyPath)
	if err != nil {
		return none, err
	}
	if rec == nil {
		return none, fmt.Errorf("the custody bundle %s is not in OpenBao: release-call needs its release token", custodyPath)
	}
	if id, _ := rec["deploymentId"].(string); id != r.kit.deploymentID {
		return none, fmt.Errorf("the custody bundle belongs to deployment %q, not %s", id, r.kit.deploymentID)
	}
	tok, _ := rec["releaseToken"].(string)
	out := handover{token: strings.TrimSpace(tok), states: map[string]pivot.State{}}
	if out.token == "" {
		return none, errors.New("the custody bundle holds no release token")
	}
	r.red.add(out.token)
	enc, err := custodybundle.Files(ctx, rec, r.bao.get)
	if err != nil {
		return none, err
	}
	clouds := map[string]bool{r.kit.provider: true}
	for _, p := range r.kit.providers {
		clouds[p] = true
	}
	further := 0
	bundle := map[string]pivot.State{}
	for name, v := range enc {
		dir, below := strings.CutSuffix(name, "/"+stateName)
		dir, ofFurther := strings.CutPrefix(dir, r.kit.deploymentID+"~")
		group, unit, isUnit := strings.Cut(dir, "/tofu-state/")
		firstUnit, ofFirst := strings.CutPrefix(dir, "tofu-state/")
		switch {
		case name == stateName, below && !ofFurther && ofFirst && !strings.Contains(firstUnit, "/"):
			ofFurther = false
		case !below, !ofFurther, !strings.HasPrefix(group, "r"), strings.Contains(group, "/"), strings.Contains(unit, "/"):
			continue
		}
		var state pivot.State
		raw, err := base64.StdEncoding.DecodeString(v)
		if err == nil {
			state, err = pivot.StateOf(raw)
		}
		if err != nil {
			return none, fmt.Errorf("the custody bundle's file %s is no state: the parent is not asked to erase its copy", name)
		}
		out.states[name] = state
		if !ofFurther {
			continue
		}
		out.further = append(out.further, fmt.Sprintf("%s:%d:%s", dir, state.Serial, state.Lineage))
		bundle[dir] = state
		if !isUnit {
			further++
		}
	}
	if _, first := out.states[stateName]; !first || further < len(clouds)-1 {
		return none, fmt.Errorf("the custody bundle does not hold a state for each of the Sovereign's %d clouds (first cloud: %t, further ones: %d): the parent is not asked to erase its copies, which would be the only ones", len(clouds), first, further)
	}
	states, err := r.takenOver()
	if err != nil {
		return none, fmt.Errorf("%w: the parent is not asked to erase its copy", err)
	}
	for _, s := range states {
		dir := s.Group.Name
		if s.Unit != "" {
			dir += "/tofu-state/" + s.Unit
		}
		if b, ok := bundle[dir]; !ok || b.Lineage != s.Lineage || b.Serial > s.Serial {
			return none, &ownerwait.PivotOwed{Err: fmt.Errorf("the state %s of %s in the Sovereign's own bucket is not the one of the custody bundle, or an older one: the parent is not asked to erase its copy", dir, s.Group)}
		}
		delete(bundle, dir)
	}
	for _, dir := range slices.Sorted(maps.Keys(bundle)) {
		return none, &ownerwait.PivotOwed{Err: fmt.Errorf("the custody bundle holds the state %s of a further cloud, and the ownership pivot has not taken it over: the parent is not asked to erase its copy", dir)}
	}
	sort.Strings(out.further)
	return out, nil
}

// storeHolds makes sure stored, the states in the Sovereign's own bucket as
// they are now, can stand alone once the parent has erased its copies: each
// state the pivot moved is there, is the one it moved or a later one, and is
// not older than the one in the custody bundle (handed, by file), and none of
// the bundle is missing among them. Anything else is of the kind that has the
// engine run the pivot again, which pushes a missing or a newer state.
func storeHolds(stored []pivot.StoredState, handed map[string]pivot.State) error {
	owed := func(format string, a ...interface{}) error {
		return &ownerwait.PivotOwed{Err: fmt.Errorf(format+": the parent is not asked to erase its copy", a...)}
	}
	left := maps.Clone(handed)
	for _, s := range stored {
		delete(left, s.File)
		if !s.Held {
			return owed("the Sovereign's own bucket holds no state %s", s.Key)
		}
		if why := s.State.Behind(s.Recorded); why != "" {
			return owed("the state %s in the Sovereign's own bucket %s, which the ownership pivot recorded", s.Key, why)
		}
		b, ok := handed[s.File]
		if !ok {
			continue // compared with the record alone
		}
		if why := s.State.Behind(b); why != "" {
			return owed("the state %s in the Sovereign's own bucket %s, which the custody bundle holds", s.Key, why)
		}
		if b.Serial > s.Handed.Serial {
			return owed("the custody bundle holds the state %s at serial %d, newer than the %d the ownership pivot took over", s.Key, b.Serial, s.Handed.Serial)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(left)) {
		return owed("the custody bundle holds the state %s, and the ownership pivot has not taken it over", name)
	}
	return nil
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// storedReport is the parent's report release-call stored, and its bytes.
func (r *releaser) storedReport(ctx context.Context) (*report, []byte, error) {
	rec, err := r.bao.get(ctx, reportPath)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := rec["report"].(string)
	if raw == "" {
		return nil, nil, nil
	}
	var rep report
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return nil, nil, fmt.Errorf("the stored custody report is not JSON: %w", err)
	}
	return &rep, []byte(raw), nil
}

func (r *releaser) releaseHolds(ctx context.Context) (bool, string, error) {
	rep, _, err := r.storedReport(ctx)
	if err != nil || rep == nil {
		return false, "no custody report of the parent is stored", err
	}
	if left := rep.left(); len(left) > 0 {
		return false, strings.Join(left, "; "), nil
	}
	return true, "the parent's released report is stored", nil
}

// strays names every Secret of a region that carries a credential of the
// parent, by its name or by one of its keys.
func strays(regionName string, items []secretItem) []string {
	var out []string
	for _, s := range items {
		id := s.Namespace + "/" + s.Name
		if allowedSecrets[id] {
			continue
		}
		if parentMark(id) != "" {
			out = append(out, "region "+regionName+": Secret "+id+" is a parent credential")
			continue
		}
		for _, k := range s.Keys {
			if parentMark(k) != "" {
				out = append(out, "region "+regionName+": Secret "+id+" carries the parent key "+k)
				break
			}
		}
	}
	return out
}

// custodyProof proves the parent holds nothing, on the Sovereign's own
// reading; only when every condition holds is the custody holder written as
// self. It deletes nothing: the cutover's retry and its internal trigger read
// the custody bundle until the chain is complete, the egress-block test runs
// after this step. The deletion of the bundle is recorded as owed
// (custodyBundleDeletionOwed); the run of cloud-key-replacement removes it when
// the cutover is complete (pivot, usedbundle.go). In
// mode supplied the Sovereign keeps the key it was created with, so there no
// key is asked to be dead and no rotation is recorded.
func (r *releaser) custodyProof(ctx context.Context) (string, map[string]string, error) {
	var failed []string
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	said := ""
	if r.kit.mode == "supplied" {
		said = "no key was ended, the Sovereign runs on the one it was created with or its owner's; "
	} else if len(boot) > 0 {
		said = "the bootstrap key is rejected, "
		dead, err := r.oldKeyDead(ctx, boot)
		if err != nil {
			return "", nil, err
		}
		if !dead {
			failed = append(failed, "the cloud still accepts the bootstrap key")
		}
	}
	regs, left, clouds, err := r.parentAccessLeft(ctx)
	if err != nil {
		return "", nil, err
	}
	failed = append(failed, left...)
	renewed, why, err := r.sessionKeyHolds(ctx)
	if err != nil {
		return "", nil, err
	}
	if !renewed {
		failed = append(failed, why)
	}
	for _, g := range regs {
		items, err := g.c.secrets(ctx)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		failed = append(failed, strays(g.name, items)...)
	}
	rep, raw, err := r.storedReport(ctx)
	if err != nil {
		return "", nil, err
	}
	switch {
	case rep == nil:
		failed = append(failed, "no custody report of the parent is stored")
	case rep.CloudAccount == "":
		failed = append(failed, "the custody report names no cloud account")
	default:
		failed = append(failed, rep.left()...)
	}
	states, stateErr := r.takenOver()
	if stateErr != nil {
		failed = append(failed, stateErr.Error())
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		err := fmt.Errorf("the custody proof failed: %s", strings.Join(failed, "; "))
		var owed *ownerwait.PivotOwed
		if errors.As(stateErr, &owed) {
			err = &ownerwait.PivotOwed{Err: err}
		}
		return "", nil, err
	}
	facts := map[string]string{
		"custodyHolder":       "self",
		keyDeletionOwed:       custodyPath,
		"cloudAccount":        rep.CloudAccount,
		"custodyReportDigest": digest(raw),
		"rotation.lastError":  "",
	}
	if r.kit.mode == "minted" {
		facts["rotation.lastSucceededAt"] = r.d.now().UTC().Format(time.RFC3339)
	}
	if clouds != "" {
		said += clouds + ", "
	}
	return said + fmt.Sprintf("no parent access is left in %d regions, the sessions are signed with the renewed key, no Secret carries a parent credential and the parent's report holds nothing%s; the custody bundle %s is kept for the steps after this one and its deletion is recorded as owed", len(regs), letGo(states), custodyPath), facts, nil
}

// keyDeletionOwed is the status key that names the custody bundle whose
// deletion is owed once the cutover chain is complete.
const keyDeletionOwed = pivot.KeyBundleDeletionOwed

func (r *releaser) proofHolds(context.Context) (bool, string, error) {
	if r.status["custodyHolder"] == "self" && r.status[keyDeletionOwed] == custodyPath {
		return true, "the Sovereign holds its own custody; the deletion of the custody bundle is recorded as owed", nil
	}
	if at := r.status[pivot.KeyBundleDeletedAt]; r.status["custodyHolder"] == "self" && at != "" {
		return true, "the Sovereign holds its own custody; the used custody bundle was removed at " + at, nil
	}
	return false, "the custody proof has not passed", nil
}
