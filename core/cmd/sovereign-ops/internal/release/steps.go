package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

const (
	// custodyPath is the custody bundle the parent handed over: the phase-0
	// files and the release token.
	custodyPath = "catalyst/tofu-phase0-archive"
	// reportPath is where release-call keeps the parent's custody report. It
	// sits below catalyst/tofu/, which the OpenBao policy sovereign-ops lets
	// this Job create and read (platform/openbao/chart/templates/_config.tpl):
	// a path outside it is refused after the parent has released, and the
	// finalise call cannot be repeated.
	reportPath = "catalyst/tofu/parent-report"
	// peerTokenPath is where access-revoke keeps a peer region's re-issued
	// handover-peer token.
	peerTokenPath = "catalyst/tofu/handover-peer/"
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
		{name: "credential-revoke", holds: r.credentialHolds, do: r.credentialRevoke},
		{name: "access-revoke", holds: r.accessHolds, do: r.accessRevoke},
		{name: "release-call", holds: r.releaseHolds, do: r.releaseCall},
		{name: "custody-proof", holds: r.proofHolds, do: r.custodyProof},
	}
}

// ownKey is the Sovereign's own cloud key that ownership-pivot stored.
func (r *releaser) ownKey(ctx context.Context) (map[string]string, error) {
	path := "catalyst/cloud/" + r.kit.provider + "/sovereign"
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

func sameKey(a, b map[string]string) bool {
	if len(b) == 0 {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// oldKeyDead probes the cloud with key: true when the cloud rejects it.
func (r *releaser) oldKeyDead(ctx context.Context, key map[string]string) (bool, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": key})
	if err != nil {
		return false, err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, in, "probe", "--provider", r.kit.provider)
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
		return false, fmt.Errorf("the provider pack %s cannot probe a key: %s", r.kit.provider, firstLine(errOut))
	default:
		return false, ops.Transient(fmt.Errorf("provider-identity probe exited %d, the key's state is not known: %s", code, firstLine(errOut)))
	}
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return s
}

func (r *releaser) credentialRevoke(ctx context.Context) (string, map[string]string, error) {
	own, err := r.ownKey(ctx)
	if err != nil {
		return "", nil, err
	}
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(boot) == 0 {
		return "the pack declares no bootstrap key: nothing to revoke", nil, nil
	}
	if r.kit.mode == "minted" && sameKey(own, boot) {
		return "", nil, errors.New("the Sovereign's own cloud key is the bootstrap key: ownership-pivot has not replaced it")
	}
	if sameKey(own, boot) {
		return "", nil, errors.New("the Sovereign's own cloud key is the bootstrap key: the bring-up drivers would keep the key this step proves dead")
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
			if err != nil {
				return "", err
			}
			warn, err := r.etcdSnapshots(ctx, regs)
			if err != nil {
				return "", err
			}
			if warn != "" {
				ev += "; WARNING: " + warn
			}
			return ev, nil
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
				warn, err := r.etcdSnapshots(ctx, regs)
				if err != nil {
					return "", err
				}
				if warn != "" {
					return "", r.waitForOwner(ownerwait.BootstrapKeyInUse, fmt.Errorf("%w; the bring-up drivers of every region run on the own key, but one thing still uses the bootstrap key and stops when it is deleted in the cloud's console: %s", rotation.ErrOldCredentialStillValid, warn))
				}
				return "", r.waitForOwner(ownerwait.BootstrapKeyStillValid, fmt.Errorf("%w; the bring-up drivers of every region run on the own key, so the bootstrap key may now be deleted in the cloud's console", rotation.ErrOldCredentialStillValid))
			}
			return "a probe with the bootstrap key is rejected", nil
		},
	}
	if r.kit.mode == "minted" {
		id := boot[r.cfg.keyIDField]
		if id == "" {
			return "", nil, fmt.Errorf("the bootstrap key has no field %s that names the key to revoke", r.cfg.keyIDField)
		}
		// No person stands between this stage and the loss of the etcd
		// snapshots, so it waits until no node uploads them with the key.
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
	}
	ev, err := rotation.Run(ctx, stages)
	if err != nil {
		return "", nil, err
	}
	return strings.Join(ev, "; "), map[string]string{ownerwait.KeyBootstrapDeadAt: r.d.now().UTC().Format(ownerwait.TimeLayout)}, nil
}

// waitForOwner is a run that ends because the bootstrap key still works at
// the cloud and only the owner can delete it there. In mode minted the hand-over
// revokes the key itself, so there a key that still works is a failure.
func (r *releaser) waitForOwner(reason string, err error) error {
	if r.kit.mode != "supplied" {
		return err
	}
	return &ownerwait.Error{Reason: reason, Provider: r.kit.provider, Err: err}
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
		rec, err := r.bao.get(ctx, peerTokenPath+g.name)
		if err != nil {
			return nil, err
		}
		c := g.c
		if tok, _ := rec["token"].(string); strings.TrimSpace(tok) != "" {
			r.red.add(tok)
			c = g.withToken(tok)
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
	return fmt.Errorf("%w; the bootstrap key is written back in every region, the drivers run on it again and it stays valid: replace the own key at secret/catalyst/cloud/%s/sovereign with one the drivers accept (mode supplied: the owner writes it), and the next run moves the drivers again", cause, r.kit.provider)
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
	dead, err := r.oldKeyDead(ctx, boot)
	if err != nil || dead {
		return dead, "a probe with the bootstrap key is rejected", err
	}
	return false, "the cloud accepts the bootstrap key again", nil
}

// reached is a region reached with the token the Sovereign holds for it.
type reached struct {
	name string
	c    cluster
}

// regions are the own region and every peer reached with its stored
// handover-peer token; missing names the peers with no stored token.
func (r *releaser) regions(ctx context.Context) ([]reached, []region, []string, error) {
	peers, err := r.d.peers(r.kit)
	if err != nil {
		return nil, nil, nil, err
	}
	out := []reached{{name: r.kit.self, c: r.d.cluster}}
	var missing []string
	for _, g := range peers {
		rec, err := r.bao.get(ctx, peerTokenPath+g.name)
		if err != nil {
			return nil, nil, nil, err
		}
		tok, _ := rec["token"].(string)
		if strings.TrimSpace(tok) == "" {
			missing = append(missing, g.name)
			continue
		}
		r.red.add(tok)
		out = append(out, reached{name: g.name, c: g.withToken(tok)})
	}
	return out, peers, missing, nil
}

func (r *releaser) accessRevoke(ctx context.Context) (string, map[string]string, error) {
	_, peers, _, err := r.regions(ctx)
	if err != nil {
		return "", nil, err
	}
	all := []reached{{name: r.kit.self, c: r.d.cluster}}
	var said []string
	for _, g := range peers {
		c, ev, err := r.reissue(ctx, g)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		all = append(all, reached{name: g.name, c: c})
		said = append(said, ev)
	}
	for _, g := range all {
		for _, p := range parentObjects {
			if err := g.c.remove(ctx, p); err != nil {
				return "", nil, fmt.Errorf("region %s: %w", g.name, err)
			}
		}
	}
	said = append(said, fmt.Sprintf("the parent-bootstrap ServiceAccount, its token and its binding are deleted in %d regions", len(all)))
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
	return strings.Join(said, "; "), nil, nil
}

// reissue gives a peer region a new handover-peer token and stores it in the
// own OpenBao. The old kube-system/handover-peer-token is kept: the
// Sovereign's own peer kubeconfigs carry it. A token an earlier run stored
// that still reaches the region is kept.
func (r *releaser) reissue(ctx context.Context, g region) (cluster, string, error) {
	path := peerTokenPath + g.name
	rec, err := r.bao.get(ctx, path)
	if err != nil {
		return nil, "", err
	}
	if tok, _ := rec["token"].(string); strings.TrimSpace(tok) != "" {
		r.red.add(tok)
		c := g.withToken(tok)
		if _, err := c.exists(ctx, "/api/v1/namespaces/kube-system/serviceaccounts/handover-peer"); err == nil {
			return c, "region " + g.name + ": the handover-peer token issued before is in OpenBao", nil
		}
	}
	name := "handover-peer-token-" + r.d.now().UTC().Format("20060102150405")
	body, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/service-account-token",
		"metadata": map[string]interface{}{"name": name, "namespace": "kube-system",
			"annotations": map[string]string{"kubernetes.io/service-account.name": "handover-peer"}},
	})
	if err != nil {
		return nil, "", err
	}
	if err := g.c.create(ctx, "/api/v1/namespaces/kube-system/secrets", body); err != nil {
		return nil, "", err
	}
	tok := ""
	for i := 0; i < 30 && tok == ""; i++ {
		data, err := g.c.secretData(ctx, "kube-system", name)
		if err != nil {
			return nil, "", err
		}
		if tok = data["token"]; tok == "" {
			if err := r.d.sleep(ctx, 2*time.Second); err != nil {
				return nil, "", err
			}
		}
	}
	if tok == "" {
		return nil, "", ops.Transient(fmt.Errorf("the token controller has not filled kube-system/%s", name))
	}
	r.red.add(tok)
	if err := r.bao.put(ctx, path, map[string]interface{}{"token": tok, "secret": name, "storedAt": r.d.now().UTC().Format(time.RFC3339)}); err != nil {
		return nil, "", err
	}
	return g.withToken(tok), "region " + g.name + ": the handover-peer token is re-issued as kube-system/" + name + " and stored in OpenBao", nil
}

// parentAccessLeft names every parent-bootstrap object, every peer with no
// stored token and every bootstrap unit whose committed address list is not
// empty.
func (r *releaser) parentAccessLeft(ctx context.Context) ([]reached, []string, error) {
	regs, _, missing, err := r.regions(ctx)
	if err != nil {
		return nil, nil, err
	}
	g, units, err := r.accessGit(ctx)
	if err != nil {
		return nil, nil, err
	}
	left, err := pivot.AccessLeft(ctx, g, units)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range missing {
		left = append(left, "region "+m+" has no re-issued handover-peer token in OpenBao")
	}
	for _, g := range regs {
		for _, p := range parentObjects {
			ok, err := g.c.exists(ctx, p)
			if err != nil {
				return nil, nil, fmt.Errorf("region %s: %w", g.name, err)
			}
			if ok {
				left = append(left, "region "+g.name+" still has "+p)
			}
		}
	}
	return regs, left, nil
}

func (r *releaser) accessHolds(ctx context.Context) (bool, string, error) {
	_, left, err := r.parentAccessLeft(ctx)
	if err != nil {
		return false, "", err
	}
	if len(left) > 0 {
		return false, strings.Join(left, "; "), nil
	}
	return true, "no parent-bootstrap object is left in any region and no bootstrap unit lists an address of the parent", nil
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
		return r.judged(*rep, raw)
	}
	rec, err := r.bao.get(ctx, custodyPath)
	if err != nil {
		return "", nil, err
	}
	if rec == nil {
		return "", nil, fmt.Errorf("the custody bundle %s is not in OpenBao: release-call needs its release token", custodyPath)
	}
	if id, _ := rec["deploymentId"].(string); id != r.kit.deploymentID {
		return "", nil, fmt.Errorf("the custody bundle belongs to deployment %q, not %s", id, r.kit.deploymentID)
	}
	tok, _ := rec["releaseToken"].(string)
	if strings.TrimSpace(tok) == "" {
		return "", nil, errors.New("the custody bundle holds no release token")
	}
	r.red.add(tok)
	serial, err := strconv.Atoi(r.status["pivot.stateSerial"])
	if err != nil || serial < 0 || r.status["pivot.stateLineage"] == "" {
		return "", nil, errors.New("ownership-pivot recorded no state serial and lineage")
	}
	body, err := json.Marshal(map[string]interface{}{"stateSerial": serial, "stateLineage": r.status["pivot.stateLineage"],
		"bootstrapAccessRevoked": true, "cloudCredentialRevoked": true})
	if err != nil {
		return "", nil, err
	}
	u := strings.TrimRight(r.kit.parentURL, "/") + "/api/v1/handover/finalise/" + url.PathEscape(r.kit.deploymentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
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
				return r.judged(rep, out)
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
func (r *releaser) judged(rep report, raw []byte) (string, map[string]string, error) {
	if left := rep.left(); len(left) > 0 {
		return "", nil, fmt.Errorf("the parent used the release token, its report is stored, and %s", strings.Join(left, "; "))
	}
	return "the parent released deployment " + r.kit.deploymentID + "; its custody report sha256:" + digest(raw) + " is stored in OpenBao", nil, nil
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
// the custody bundle until the chain is complete, and the egress-block test
// runs after this step. The deletion of the bundle is recorded as owed
// (custodyBundleDeletionOwed) for the chain's end.
func (r *releaser) custodyProof(ctx context.Context) (string, map[string]string, error) {
	var failed []string
	boot, err := r.bootKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(boot) > 0 {
		dead, err := r.oldKeyDead(ctx, boot)
		if err != nil {
			return "", nil, err
		}
		if !dead {
			failed = append(failed, "the cloud still accepts the bootstrap key")
		}
	}
	regs, left, err := r.parentAccessLeft(ctx)
	if err != nil {
		return "", nil, err
	}
	failed = append(failed, left...)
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
	if len(failed) > 0 {
		sort.Strings(failed)
		return "", nil, fmt.Errorf("the custody proof failed: %s", strings.Join(failed, "; "))
	}
	facts := map[string]string{
		"custodyHolder":            "self",
		keyDeletionOwed:            custodyPath,
		"cloudAccount":             rep.CloudAccount,
		"custodyReportDigest":      digest(raw),
		"rotation.lastSucceededAt": r.d.now().UTC().Format(time.RFC3339),
		"rotation.lastError":       "",
	}
	return fmt.Sprintf("the bootstrap key is rejected, no parent access is left in %d regions, no Secret carries a parent credential and the parent's report holds nothing; the custody bundle %s is kept for the steps after this one and its deletion is recorded as owed", len(regs), custodyPath), facts, nil
}

// keyDeletionOwed is the status key that names the custody bundle whose
// deletion is owed once the cutover chain is complete.
const keyDeletionOwed = "custodyBundleDeletionOwed"

func (r *releaser) proofHolds(context.Context) (bool, string, error) {
	if r.status["custodyHolder"] == "self" && r.status[keyDeletionOwed] == custodyPath {
		return true, "the Sovereign holds its own custody; the deletion of the custody bundle is recorded as owed", nil
	}
	return false, "the custody proof has not passed", nil
}
