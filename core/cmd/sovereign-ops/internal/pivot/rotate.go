package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// The keys rotate-credential writes into the status ConfigMap.
const (
	keyRotationSucceededAt = "rotation.lastSucceededAt"
	keyRotationError       = "rotation.lastError"
)

// nonceNone, the default of CLOUD_CREDENTIAL_ROTATION_NONCE, asks for
// nothing; the CronJob's runs pass the nonce scheduled.
const nonceNone = "none"

// The Secret the base Workspace reads its secret inputs from, which the
// store's sync writes from baseSecretPath.
const (
	baseNamespace  = "catalyst-infra"
	baseSecretName = "sovereign-base-secret-inputs"
	baseSecretKey  = "secret.auto.tfvars.json"
	plainInputsKey = "inputs.auto.tfvars.json"
)

const rotateUsage = "usage: rotate-credential --nonce <value|scheduled|none> --request-id <job name> [--propagate-deadline <duration>] [--propagate-interval <duration>] [the flags of ownership-pivot]"

// requestIDRe is a Job name, the id of a request, which names an OpenBao path.
var requestIDRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,61}[a-z0-9])?$`)

// rotationLease is the Lease, in the run's namespace, that one rotation holds
// at a time.
const rotationLease = "credential-rotation"

// rotateOpts are the flags of rotate-credential besides those of
// ownership-pivot, the run's Pod and the clock the wait for the consumers runs on.
type rotateOpts struct {
	nonce, requestID, pod string
	interval, deadline    time.Duration
	clock                 rotation.Clock
}

// RotateMain parses the flags of rotate-credential and rotates the
// Sovereign's own cloud key in the Pod's cluster.
func RotateMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, stderr)
	fs.Init("rotate-credential", flag.ContinueOnError)
	o := rotateOpts{clock: wallClock{}}
	fs.StringVar(&o.nonce, "nonce", "", "the value of CLOUD_CREDENTIAL_ROTATION_NONCE, scheduled for the CronJob's run; none asks for nothing")
	fs.StringVar(&o.requestID, "request-id", "", "the name of the Job, the id of the request")
	fs.DurationVar(&o.deadline, "propagate-deadline", 70*time.Minute, "how long the run waits for the consumers to carry the new key")
	fs.DurationVar(&o.interval, "propagate-interval", 30*time.Second, "how often the run reads the consumers")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || o.nonce == "" || !requestIDRe.MatchString(o.requestID) {
		return nil, errors.New(rotateUsage)
	}
	if o.nonce == nonceNone {
		return []string{"no rotation requested: the nonce is none"}, nil
	}
	c, ns, err := inCluster()
	if err != nil {
		return nil, err
	}
	if o.pod, err = os.Hostname(); err != nil {
		return nil, fmt.Errorf("the name of the run's Pod: %w", err)
	}
	cfg.statusNS = ns
	return rotate(ctx, cfg, rotateDeps(cfg, c, &http.Client{Timeout: 30 * time.Second}, *tofu, *identity), o)
}

// rotateDeps are the deps of a run in the Pod's cluster, whose API server
// also holds the Lease of the rotations.
func rotateDeps(cfg config, c *apiServer, hc *http.Client, tofu, identity string) deps {
	d := wire(cfg, c, hc, tofu, identity)
	d.leases = c
	return d
}

// lease is a Lease of coordination.k8s.io: version is its resourceVersion, ""
// for one that does not exist yet.
type lease struct {
	holder, version string
	renew           time.Time
	seconds         int
}

// errLeaseTaken is a write of the Lease that another writer got to first.
var errLeaseTaken = errors.New("another run wrote the Lease first")

// leases reads (nil when it does not exist) and writes a Lease.
type leases interface {
	getLease(ctx context.Context, ns, name string) (*lease, error)
	putLease(ctx context.Context, ns, name string, l lease) (string, error)
}

type leaseJSON struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name            string `json:"name"`
		ResourceVersion string `json:"resourceVersion,omitempty"`
	} `json:"metadata"`
	Spec struct {
		HolderIdentity       string `json:"holderIdentity,omitempty"`
		LeaseDurationSeconds int    `json:"leaseDurationSeconds,omitempty"`
		RenewTime            string `json:"renewTime,omitempty"`
	} `json:"spec"`
}

func leasesPath(ns string) string { return "/apis/coordination.k8s.io/v1/namespaces/" + ns + "/leases" }

func (a *apiServer) getLease(ctx context.Context, ns, name string) (*lease, error) {
	path := leasesPath(ns) + "/" + name
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if err := status("GET", path, code, body); err != nil {
		return nil, err
	}
	var j leaseJSON
	if json.Unmarshal(body, &j) != nil || j.Metadata.ResourceVersion == "" {
		return nil, ops.Transient(fmt.Errorf("GET %s: the answer is not a Lease", path))
	}
	l := &lease{holder: j.Spec.HolderIdentity, version: j.Metadata.ResourceVersion, seconds: j.Spec.LeaseDurationSeconds}
	if j.Spec.RenewTime != "" {
		if l.renew, err = time.Parse(time.RFC3339Nano, j.Spec.RenewTime); err != nil {
			return nil, fmt.Errorf("GET %s: the renewTime %q is not a time", path, j.Spec.RenewTime)
		}
	}
	return l, nil
}

// putLease creates the Lease when l.version is "" and replaces it otherwise,
// and returns its new resourceVersion.
func (a *apiServer) putLease(ctx context.Context, ns, name string, l lease) (string, error) {
	method, path := http.MethodPost, leasesPath(ns)
	if l.version != "" {
		method, path = http.MethodPut, path+"/"+name
	}
	var j leaseJSON
	j.APIVersion, j.Kind, j.Metadata.Name, j.Metadata.ResourceVersion = "coordination.k8s.io/v1", "Lease", name, l.version
	j.Spec.HolderIdentity, j.Spec.LeaseDurationSeconds = l.holder, l.seconds
	if !l.renew.IsZero() {
		j.Spec.RenewTime = l.renew.UTC().Format("2006-01-02T15:04:05.000000Z07:00")
	}
	body, err := json.Marshal(j)
	if err != nil {
		return "", err
	}
	code, out, err := a.do(ctx, method, path, "application/json", body)
	if err != nil {
		return "", err
	}
	if code == http.StatusConflict {
		return "", errLeaseTaken
	}
	if err := status(method, path, code, out); err != nil {
		return "", err
	}
	var got leaseJSON
	if json.Unmarshal(out, &got) != nil || got.Metadata.ResourceVersion == "" {
		return "", ops.Transient(fmt.Errorf("%s %s: the answer is not a Lease", method, path))
	}
	return got.Metadata.ResourceVersion, nil
}

// wallClock is the clock of a run in a Pod.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// key is a cloud key with its record's id.
type key struct {
	creds map[string]string
	id    string
}

// rotationRun is one run of rotate-credential.
type rotationRun struct {
	*pivot
	o            rotateOpts
	old, next    key
	identityName string
	resumed      bool
	resumedID    string // the request whose rotation this run resumes
	plain        []byte // the plain inputs of the base Workspace
	secret       []byte // the secret inputs, with the new key
	leaseVersion string // of the Lease the run holds
}

func (p *pivot) prevPath() string   { return p.ownKeyPath() + "-previous" }
func (p *pivot) nextPath() string   { return p.ownKeyPath() + "-next" }
func (p *pivot) mintedPath() string { return p.ownKeyPath() + "-minted" }

// requestPath records that the request id finished; a Job recreated for it
// reads the record and changes nothing.
func (p *pivot) requestPath(id string) string { return p.ownKeyPath() + "-requests/" + id }

// finished tells whether the request id finished. A failed read is an error.
func (r *rotationRun) finished(ctx context.Context, id string) (bool, error) {
	if !requestIDRe.MatchString(id) {
		return false, fmt.Errorf("the request id %q is not the name of a Job", id)
	}
	rec, err := r.kv.get(ctx, r.requestPath(id))
	if err != nil {
		return false, fmt.Errorf("read %s/%s: %w", kvMount, r.requestPath(id), err)
	}
	return rec["state"] == "done", nil
}

// lock takes the Lease of the rotations: a run holds it while it rotates, and
// one whose Pod died frees it when its duration ends. A Lease another run holds
// stops this run before it changes anything; a retry waits for it.
func (r *rotationRun) lock(ctx context.Context) error {
	ns := r.cfg.statusNS
	l, err := r.d.leases.getLease(ctx, ns, rotationLease)
	if err != nil {
		return fmt.Errorf("read the Lease %s/%s: %w", ns, rotationLease, err)
	}
	if l == nil {
		l = &lease{}
	}
	if until := l.renew.Add(time.Duration(l.seconds) * time.Second); l.holder != "" && (l.renew.IsZero() || r.d.now().Before(until)) {
		return ops.Transient(fmt.Errorf("the rotation %s holds the Lease %s/%s until %s; this run changes nothing and a retry waits for it",
			l.holder, ns, rotationLease, until.UTC().Format(time.RFC3339)))
	}
	r.leaseVersion = l.version
	return r.renew(ctx)
}

// renew writes the run as the holder of the Lease, from now on for the longest
// stage: the wait for the consumers and the plan after it.
func (r *rotationRun) renew(ctx context.Context) error {
	v, err := r.d.leases.putLease(ctx, r.cfg.statusNS, rotationLease, lease{holder: r.o.requestID + "/" + r.o.pod,
		version: r.leaseVersion, renew: r.d.now(), seconds: int((r.o.deadline + 30*time.Minute) / time.Second)})
	if errors.Is(err, errLeaseTaken) {
		r.leaseVersion = ""
		return ops.Transient(fmt.Errorf("another run took the Lease %s/%s; this run stops before its next stage", r.cfg.statusNS, rotationLease))
	}
	if err != nil {
		return fmt.Errorf("write the Lease %s/%s: %w", r.cfg.statusNS, rotationLease, err)
	}
	r.leaseVersion = v
	return nil
}

// unlock frees the Lease the run holds; one it could not free frees itself
// when its duration ends.
func (r *rotationRun) unlock(ctx context.Context) string {
	if r.leaseVersion == "" {
		return ""
	}
	_, err := r.d.leases.putLease(context.WithoutCancel(ctx), r.cfg.statusNS, rotationLease, lease{version: r.leaseVersion})
	if err == nil {
		return ""
	}
	return fmt.Sprintf("the Lease %s/%s was not freed (%v); it frees itself %s after the last stage began", r.cfg.statusNS, rotationLease, err, r.o.deadline+30*time.Minute)
}

// dropOrphan revokes a key that a run minted and stopped before it stored it,
// with the key in use, and adopts one the run stored as the key in use.
func (r *rotationRun) dropOrphan(ctx context.Context, cur key) (string, error) {
	rec, err := r.kv.get(ctx, r.mintedPath())
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, r.mintedPath(), err)
	}
	id, _ := rec["keyId"].(string)
	if rec["state"] != "minted" || id == "" {
		return "", nil
	}
	state, ev := "stored", "adopted the key "+id+" that a run minted and stored"
	if id != cur.id {
		if err := r.revokeKey(ctx, cur.creds, id); err != nil {
			return "", fmt.Errorf("revoke the key %s a run minted and never stored: %w", id, err)
		}
		state, ev = "revoked", "revoked the key "+id+" that a run minted and never stored"
	}
	if err := r.kv.put(ctx, r.mintedPath(), map[string]interface{}{"state": state, "keyId": id,
		"at": r.d.now().UTC().Format("2006-01-02T15:04:05Z")}); err != nil {
		return "", fmt.Errorf("record the key %s as %s at %s/%s: %w", id, state, kvMount, r.mintedPath(), err)
	}
	return ev, nil
}

// rotate replaces the own cloud key: it gets a new key, stores it where the
// base Workspace reads it, waits until the Secret it reads carries it, plans
// the base Workspace with it, and only then revokes the old key and checks the
// cloud rejects it. A run of a request that finished before does nothing; a
// run after one that stopped between storing and finishing resumes it.
func rotate(ctx context.Context, cfg config, d deps, o rotateOpts) (evidence []string, err error) {
	red := &redactor{}
	defer func() {
		for i := range evidence {
			evidence[i] = red.clean(evidence[i])
		}
		err = red.error(err)
	}()
	p, cleanup, err := openRun(ctx, cfg, d, red)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	record := true
	defer func() {
		if record {
			err = p.recordRotation(ctx, err)
		}
	}()
	if p.status[subKey(stepBaseCommit)] != "done" {
		return nil, ops.Transient(errors.New("the ownership pivot has not committed the base Workspace yet; a rotation replaces the key it installed"))
	}
	if err := p.logIn(ctx); err != nil {
		return nil, err
	}
	r := &rotationRun{pivot: p, o: o}
	before := []string{"rotation " + o.requestID + " finished before; nothing to do"}
	done, err := r.finished(ctx, o.requestID)
	if err != nil {
		return nil, err
	}
	if done {
		record = false
		return before, nil
	}
	if err := r.lock(ctx); err != nil {
		record = false
		return nil, err
	}
	defer func() {
		if msg := r.unlock(ctx); msg != "" {
			evidence = append(evidence, msg)
		}
	}()
	// A run of the same request may have finished while this one waited.
	if done, err = r.finished(ctx, o.requestID); err != nil {
		return nil, err
	}
	if done {
		record = false
		return before, nil
	}
	prev, err := p.kv.get(ctx, p.prevPath())
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", kvMount, p.prevPath(), err)
	}
	cur, err := r.readKey(ctx, p.ownKeyPath())
	if err != nil {
		return nil, err
	}
	if cur.creds == nil {
		return nil, fmt.Errorf("%s/%s holds no own key to rotate", kvMount, p.ownKeyPath())
	}
	orphan, err := r.dropOrphan(ctx, cur)
	if err != nil {
		return nil, err
	}
	if orphan != "" {
		evidence = append(evidence, orphan)
	}
	r.old = cur
	if prev["state"] == "stored" {
		id, _ := prev["requestId"].(string)
		over, err := r.finished(ctx, id)
		if err != nil {
			return evidence, err
		}
		if old, err := r.recordKey(prev, p.prevPath()); err == nil && !over && old.creds != nil && !sameKey(cur.creds, old.creds) {
			r.old, r.next, r.resumed, r.resumedID = old, cur, true, id
		}
	}
	if !r.resumed && p.kit.mode == "minted" && r.old.id == "" {
		return nil, fmt.Errorf("the own key at %s/%s has no keyId, so the old key could not be revoked", kvMount, p.ownKeyPath())
	}
	plain, err := d.cluster.configMap(ctx, baseNamespace, inputsName)
	if err != nil {
		return nil, fmt.Errorf("read ConfigMap %s/%s: %w", baseNamespace, inputsName, err)
	}
	r.plain = []byte(plain[plainInputsKey])
	if len(r.plain) == 0 {
		return nil, fmt.Errorf("ConfigMap %s/%s has no value %s", baseNamespace, inputsName, plainInputsKey)
	}
	stages := map[rotation.Stage]rotation.Func{
		rotation.Store:         r.store,
		rotation.Propagate:     r.propagate,
		rotation.VerifyNew:     r.verifyNew,
		rotation.VerifyOldDead: r.verifyOldDead,
	}
	if !r.resumed {
		stages[rotation.Obtain] = r.obtain
	}
	if p.kit.mode == "minted" {
		stages[rotation.RevokeOld] = r.revokeOld
	}
	// Each stage renews the Lease first: a run that lost it stops before the stage.
	for s, f := range stages {
		stages[s] = func(ctx context.Context) (string, error) {
			if err := r.renew(ctx); err != nil {
				return "", err
			}
			return f(ctx)
		}
	}
	if r.resumed {
		evidence = append(evidence, "resumes the rotation of request "+r.resumedID)
	}
	ev, err := rotation.Run(ctx, stages)
	evidence = append(evidence, ev...)
	if err != nil {
		return evidence, err
	}
	if err := r.finish(ctx); err != nil {
		return evidence, err
	}
	return append(evidence, "rotation "+o.requestID+" finished"), nil
}

// readKey reads the key at path; no record is no key.
func (r *rotationRun) readKey(ctx context.Context, path string) (key, error) {
	rec, err := r.kv.get(ctx, path)
	if err != nil {
		return key{}, fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	return r.recordKey(rec, path)
}

func (r *rotationRun) recordKey(rec map[string]interface{}, path string) (key, error) {
	if rec == nil {
		return key{}, nil
	}
	raw, _ := rec["credentials"].(map[string]interface{})
	if len(raw) == 0 {
		return key{}, nil
	}
	creds := map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return key{}, fmt.Errorf("the credential %s at %s/%s is not a string", k, kvMount, path)
		}
		creds[k] = strings.TrimSpace(s)
	}
	r.red.add(values(creds)...)
	id, _ := rec["keyId"].(string)
	return key{creds: creds, id: id}, nil
}

// whole tells why next is not a key that replaces old, or "" when it is.
func (r *rotationRun) whole(next map[string]string) string {
	for _, k := range sortedKeys(r.old.creds) {
		if next[k] == "" {
			return "it lacks the credential " + k
		}
	}
	if sameKey(next, r.old.creds) {
		return "it is the key in use"
	}
	return ""
}

func (r *rotationRun) obtain(ctx context.Context) (string, error) {
	if r.kit.mode == "supplied" {
		next, err := r.readKey(ctx, r.nextPath())
		if err != nil {
			return "", err
		}
		why := "it holds no key"
		if next.creds != nil {
			why = r.whole(next.creds)
		}
		if why != "" {
			return "", ops.Transient(fmt.Errorf("CredentialRequired: CLOUD_CREDENTIAL_MODE is supplied and %s/%s is no new key (%s); the owner writes the new key there, as an object credentials with the keys %s, and the run goes on",
				kvMount, r.nextPath(), why, strings.Join(sortedKeys(r.old.creds), ", ")))
		}
		r.next = next
		return "the owner's new key is at " + kvMount + "/" + r.nextPath(), nil
	}
	in, err := json.Marshal(map[string]interface{}{"credentials": r.old.creds, "deploymentId": r.kit.deploymentID,
		"sovereignFqdn": r.kit.fqdn, "requestId": "rotate-credential-" + r.o.requestID})
	if err != nil {
		return "", err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.work, r.env(), in, "rotate", "--provider", r.kit.provider)
	if err != nil {
		return "", fmt.Errorf("provider-identity rotate: %w", err)
	}
	if code != 0 {
		return "", ops.Transient(fmt.Errorf("provider-identity rotate exited %d: %s", code, lastLines(errOut)))
	}
	var minted struct {
		Identity    string            `json:"identity"`
		KeyID       string            `json:"keyId"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := json.Unmarshal(out, &minted); err != nil {
		return "", errors.New("provider-identity rotate answered no JSON object")
	}
	r.red.add(values(minted.Credentials)...)
	if minted.KeyID == "" || minted.KeyID == r.old.id {
		return "", errors.New("provider-identity rotate answered no new key id")
	}
	// The id of the minted key is recorded before the key is used or stored: the
	// next run revokes a key a run minted and never stored.
	if err := r.kv.put(ctx, r.mintedPath(), map[string]interface{}{"state": "minted", "keyId": minted.KeyID, "identity": minted.Identity,
		"requestId": r.o.requestID, "mintedAt": r.d.now().UTC().Format("2006-01-02T15:04:05Z")}); err != nil {
		err = fmt.Errorf("record the minted key %s at %s/%s: %w", minted.KeyID, kvMount, r.mintedPath(), err)
		if rerr := r.revokeKey(ctx, r.old.creds, minted.KeyID); rerr != nil {
			return "", fmt.Errorf("%w; and its revoke failed, so the key %s stays valid until a person revokes it: %v", err, minted.KeyID, rerr)
		}
		return "", fmt.Errorf("%w; the key is revoked", err)
	}
	if why := r.whole(minted.Credentials); why != "" {
		return "", fmt.Errorf("provider-identity rotate answered no new key: %s", why)
	}
	r.next, r.identityName = key{creds: minted.Credentials, id: minted.KeyID}, minted.Identity
	return fmt.Sprintf("minted key %s of identity %s", minted.KeyID, minted.Identity), nil
}

func (r *rotationRun) store(ctx context.Context) (string, error) {
	for _, k := range sortedKeys(r.old.creds) {
		if v := r.old.creds[k]; r.next.creds[k] != v && bytes.Contains(r.plain, []byte(v)) {
			return "", fmt.Errorf("the plain inputs in ConfigMap %s/%s hold the credential %s; a rotation does not write a key into a ConfigMap", baseNamespace, inputsName, k)
		}
	}
	now := r.d.now().UTC().Format("2006-01-02T15:04:05Z")
	if !r.resumed {
		if err := r.kv.put(ctx, r.prevPath(), map[string]interface{}{"state": "stored", "requestId": r.o.requestID,
			"credentials": r.old.creds, "keyId": r.old.id, "storedAt": now}); err != nil {
			return "", fmt.Errorf("keep the old key at %s/%s: %w", kvMount, r.prevPath(), err)
		}
		rec := map[string]interface{}{"credentials": r.next.creds, "mode": r.kit.mode, "storedAt": now}
		if r.next.id != "" {
			rec["keyId"], rec["identity"] = r.next.id, r.identityName
		}
		if err := r.kv.put(ctx, r.ownKeyPath(), rec); err != nil {
			return "", fmt.Errorf("store the new key at %s/%s: %w", kvMount, r.ownKeyPath(), err)
		}
		if r.next.id != "" {
			if err := r.kv.put(ctx, r.mintedPath(), map[string]interface{}{"state": "stored", "keyId": r.next.id, "storedAt": now}); err != nil {
				return "", fmt.Errorf("record the minted key %s as stored at %s/%s: %w", r.next.id, kvMount, r.mintedPath(), err)
			}
		}
	}
	cur, err := r.kv.get(ctx, baseSecretPath)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	s, _ := cur[cloudvalues.Key].(string)
	out, err := substitute([]byte(s), r.old.creds, r.next.creds)
	if err != nil {
		return "", fmt.Errorf("the secret inputs at %s/%s: %w", kvMount, baseSecretPath, err)
	}
	if !r.carriesNew(out) {
		return "", fmt.Errorf("the secret inputs at %s/%s hold neither the old key nor the new one; a person writes the credentials of the key at %s/%s into them in place of the cloud key there, then requests a rotation with a new nonce or waits for the scheduled run",
			kvMount, baseSecretPath, kvMount, r.ownKeyPath())
	}
	r.secret = out
	for _, l := range allStrings(out) {
		// Short strings of the secret inputs are flags and counts, not secrets.
		if len(l) >= 8 {
			r.red.add(l)
		}
	}
	if string(out) != s {
		if err := r.kv.put(ctx, baseSecretPath, map[string]interface{}{cloudvalues.Key: string(out)}); err != nil {
			return "", fmt.Errorf("write %s/%s: %w", kvMount, baseSecretPath, err)
		}
	}
	dir, err := r.fetchTree(ctx)
	if err != nil {
		return "", err
	}
	m, err := cloudvalues.Load(dir)
	if err != nil {
		return "", err
	}
	ev := "stored the new key and the secret inputs at " + kvMount
	if m == nil {
		return ev + "; the pack has no map of cloud values", nil
	}
	vars, err := r.vars()
	if err != nil {
		return "", err
	}
	strs := map[string]string{}
	for k, v := range vars {
		if s, ok := v.(string); ok {
			strs[k] = s
		}
	}
	stores, err := r.regionStores(ctx)
	if err != nil {
		return "", err
	}
	written, kept, err := cloudvalues.Write(ctx, m, strs, stores)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s; cloud values in %d regions: %d written, %d in place", ev, len(stores), written, kept), nil
}

// carriesNew tells whether the secret inputs b hold a credential of the new
// key that differs from the old one.
func (r *rotationRun) carriesNew(b []byte) bool {
	leaves := map[string]bool{}
	for _, l := range allStrings(b) {
		leaves[l] = true
	}
	for k, v := range r.next.creds {
		if r.old.creds[k] != v && leaves[v] {
			return true
		}
	}
	return false
}

// allStrings are the string values of the JSON document b.
func allStrings(b []byte) []string {
	var v interface{}
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	var out []string
	eachString(v, func(s string) string { out = append(out, s); return s })
	return out
}

// vars are the base Workspace's variables: the plain inputs and the secret
// ones with the new key.
func (r *rotationRun) vars() (map[string]interface{}, error) {
	vars := map[string]interface{}{}
	for name, b := range map[string][]byte{"the plain inputs": r.plain, "the secret inputs": r.secret} {
		m := map[string]interface{}{}
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("%s are no JSON object", name)
		}
		for k, v := range m {
			vars[k] = v
		}
	}
	return vars, nil
}

func (r *rotationRun) propagate(ctx context.Context) (string, error) {
	c := rotation.SyncedSecret{Namespace: baseNamespace, Secret: baseSecretName, Key: baseSecretKey,
		Read: func(ctx context.Context) (string, error) {
			return r.d.cluster.secret(ctx, baseNamespace, baseSecretName, baseSecretKey)
		}}
	ev, err := rotation.Wait(ctx, []rotation.Consumer{c}, rotation.Fingerprint(string(r.secret)), r.o.clock, r.o.interval, r.o.deadline)
	if err != nil {
		return "", ops.Transient(err)
	}
	return ev, nil
}

// verifyNew plans the base Workspace with the new key: the old key is revoked
// only after a plan that refreshes the cloud's resources with the new one.
func (r *rotationRun) verifyNew(ctx context.Context) (string, error) {
	if err := r.logIn(ctx); err != nil {
		return "", err
	}
	dir, err := r.fetchTree(ctx)
	if err != nil {
		return "", err
	}
	vars, err := r.vars()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "ownership-pivot.auto.tfvars.json"), b, 0o600); err != nil {
		return "", err
	}
	if err := r.configure(ctx, dir, stateKey); err != nil {
		return "", err
	}
	_, code, err := r.tofuRun(ctx, dir, []int{0, 2}, "plan", "-input=false", "-lock=false", "-detailed-exitcode", "-out=plan.bin")
	if err != nil {
		return "", fmt.Errorf("the plan of the base Workspace with the new key: %w", err)
	}
	var show []byte
	var showErr error
	if code == 2 {
		show, _, showErr = r.tofuRun(ctx, dir, []int{0}, "show", "-json", "plan.bin")
	}
	v := classify(code, show, showErr)
	if !v.pass {
		return "", fmt.Errorf("the plan of the base Workspace with the new key is refused, the old key is kept: %s", v.why)
	}
	return "the base Workspace plans with the new key: " + v.why, nil
}

func (r *rotationRun) revokeOld(ctx context.Context) (string, error) {
	if err := r.revokeKey(ctx, r.next.creds, r.old.id); err != nil {
		return "", err
	}
	return "revoked the old key " + r.old.id, nil
}

// revokeKey revokes the key id, logged in with creds.
func (r *rotationRun) revokeKey(ctx context.Context, creds map[string]string, id string) error {
	in, err := json.Marshal(map[string]interface{}{"credentials": creds, "keyId": id})
	if err != nil {
		return err
	}
	_, errOut, code, err := r.d.identity.run(ctx, r.work, r.env(), in, "revoke", "--provider", r.kit.provider)
	if err != nil {
		return fmt.Errorf("provider-identity revoke: %w", err)
	}
	switch code {
	case 0:
		return nil
	case 4:
		return fmt.Errorf("the pack %s cannot revoke a key", r.kit.provider)
	}
	return ops.Transient(fmt.Errorf("provider-identity revoke exited %d: %s", code, lastLines(errOut)))
}

func (r *rotationRun) verifyOldDead(ctx context.Context) (string, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": r.old.creds})
	if err != nil {
		return "", err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.work, r.env(), in, "probe", "--provider", r.kit.provider)
	if err != nil {
		return "", fmt.Errorf("provider-identity probe: %w", err)
	}
	switch code {
	case 0:
	case 3:
		return "the cloud rejects the old key", nil
	case 4:
		return "", fmt.Errorf("the pack %s cannot probe a key", r.kit.provider)
	default:
		return "", ops.Transient(fmt.Errorf("provider-identity probe exited %d: %s", code, lastLines(errOut)))
	}
	var verdict struct {
		Accepted *bool `json:"accepted"`
	}
	if json.Unmarshal(out, &verdict) != nil || verdict.Accepted == nil {
		return "", ops.Transient(errors.New("provider-identity probe answered no verdict; whether the cloud rejects the old key is unknown"))
	}
	if *verdict.Accepted {
		return "", ops.Transient(rotation.ErrOldCredentialStillValid)
	}
	return "the cloud rejects the old key", nil
}

// finish records the request finished under its own id, then drops the old
// key; in mode supplied it empties the path the owner wrote the new key to.
func (r *rotationRun) finish(ctx context.Context) error {
	now := r.d.now().UTC().Format("2006-01-02T15:04:05Z")
	for _, id := range []string{r.resumedID, r.o.requestID} {
		if id == "" {
			continue
		}
		if err := r.kv.put(ctx, r.requestPath(id), map[string]interface{}{"state": "done", "keyId": r.next.id, "finishedAt": now}); err != nil {
			return fmt.Errorf("record the request %s finished at %s/%s: %w", id, kvMount, r.requestPath(id), err)
		}
	}
	if err := r.kv.put(ctx, r.prevPath(), map[string]interface{}{"state": "done", "requestId": r.o.requestID,
		"keyId": r.old.id, "finishedAt": now}); err != nil {
		return fmt.Errorf("mark the rotation done at %s/%s: %w", kvMount, r.prevPath(), err)
	}
	if r.kit.mode == "supplied" {
		if err := r.kv.put(ctx, r.nextPath(), map[string]interface{}{"consumedBy": r.o.requestID}); err != nil {
			return fmt.Errorf("empty %s/%s: %w", kvMount, r.nextPath(), err)
		}
	}
	return nil
}

// recordRotation writes the outcome of the run into the status ConfigMap.
func (p *pivot) recordRotation(ctx context.Context, err error) error {
	facts := map[string]string{keyRotationError: ""}
	if err == nil {
		facts[keyRotationSucceededAt] = p.d.now().UTC().Format(time.RFC3339)
	} else {
		facts[keyRotationError] = p.red.clean(err.Error())
	}
	perr := p.d.cluster.patchConfigMap(ctx, p.cfg.statusNS, p.cfg.statusName, facts)
	if perr == nil {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w; and the status ConfigMap %s/%s was not written: %v", err, p.cfg.statusNS, p.cfg.statusName, perr)
	}
	return ops.Transient(fmt.Errorf("write the rotation's outcome to the status ConfigMap %s/%s: %w", p.cfg.statusNS, p.cfg.statusName, perr))
}
