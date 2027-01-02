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
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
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

const rotateUsage = "usage: rotate-credential (--first | --nonce <value|scheduled|none>) --request-id <job name> [--propagate-deadline <duration>] [--propagate-interval <duration>] [the flags of ownership-pivot]"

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
	// first is a run of the CronJob cloud-key-replacement, which carries a
	// replacement on; without it a run may only start one.
	first bool
	ckSeams
}

// bringUpSecret is the bootstrap Secret every region's first boot writes, which
// the bring-up drivers read: a rotation writes the new key into it.
const bringUpSecret = "flux-system/cloud-credentials" // #nosec G101 -- the name of a Secret

// RotateMain parses the flags of rotate-credential and rotates the
// Sovereign's own cloud key in the Pod's cluster.
func RotateMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, stderr)
	fs.Init("rotate-credential", flag.ContinueOnError)
	o := rotateOpts{clock: wallClock{}, ckSeams: ckWired()}
	fs.BoolVar(&o.first, "first", false, "carry the replacement of the cloud key on from its recorded step (the CronJob cloud-key-replacement)")
	fs.StringVar(&o.nonce, "nonce", "", "the value of CLOUD_CREDENTIAL_ROTATION_NONCE, scheduled for the CronJob's run; none asks for nothing")
	fs.StringVar(&o.requestID, "request-id", "", "the name of the Job, the id of the request")
	fs.DurationVar(&o.deadline, "propagate-deadline", 70*time.Minute, "how long the run waits for the consumers to carry the new key")
	fs.DurationVar(&o.interval, "propagate-interval", 30*time.Second, "how often the run reads the consumers")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (o.nonce == "") != o.first || !requestIDRe.MatchString(o.requestID) {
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
	return rotate(ctx, cfg, rotateDeps(cfg, c, storetls.New(30*time.Second, cfg.caFile, cfg.peerCAFile), *tofu, *identity, cfg.kubeconfigDir), o)
}

// rotateDeps are the deps of a run in the Pod's cluster, whose API server
// also holds the Lease of the rotations. A peer region is reached through its
// kubeconfig of dir (peerAPIs).
func rotateDeps(cfg config, c *apiServer, hc *http.Client, tofu, identity, dir string) deps {
	d := wire(cfg, c, hc, tofu, identity)
	d.leases = c
	d.bringUp = peerAPIs(c, dir)
	return d
}

// peerTokenPath is where the hand-over keeps the installation's own login of a
// further region (parent-release, access-revoke).
const peerTokenPath = "catalyst/tofu/region-peer/" // #nosec G101 -- a path in the store

// Get sends a GET of path, which may carry a query.
func (a *apiServer) Get(ctx context.Context, path string) (int, []byte, error) {
	return a.do(ctx, http.MethodGet, path, "", nil)
}

// Put replaces the object at path with body.
func (a *apiServer) Put(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return a.do(ctx, http.MethodPut, path, "application/json", body)
}

// Post creates the object body in the collection at path.
func (a *apiServer) Post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return a.do(ctx, http.MethodPost, path, "application/json", body)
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

// errLeaseHeld is a Lease that another run holds.
var errLeaseHeld = errors.New("another rotation runs")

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

// key is a cloud key with its record's id, where it came from and whether the
// record marks it as shared. A key without a mark counts as shared.
type key struct {
	creds  map[string]string
	id     string
	origin string
	shared bool
	unsaid bool // its record has no mark: shared is only the safe reading of that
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
	// The bring-up drivers' consumers of the new key in every region, which
	// store makes once it wrote the key into each bootstrap Secret; none when
	// the pack declares no bootstrap Secret.
	bringUp []rotation.Consumer
	// up is what a rollback writes back: the regions, the keys of the
	// bootstrap Secret, the old key under them and the pack's readers.
	up struct {
		regs      []bringup.Region
		keys, old map[string]string
		readers   []bringup.Reader
		// The regions whose object storage the run gave the new key, and the
		// old and the new key pair of it.
		storageRegs []bringup.Region
		storageOld  map[string]string
		storageNext map[string]string
	}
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
		return ops.Transient(fmt.Errorf("%w: the rotation %s holds the Lease %s/%s until %s; this run changes nothing and a retry waits for it",
			errLeaseHeld, l.holder, ns, rotationLease, until.UTC().Format(time.RFC3339)))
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
	// A lost status ConfigMap reads as an empty one: the gate below is then
	// closed, and a key that is switched off can still be switched on again.
	d.cluster = maybeStatus{cluster: d.cluster, ns: cfg.statusNS, name: cfg.statusName}
	p, cleanup, err := openRun(ctx, cfg, d, red)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if o.first {
		// Of its own: a correction that fails stops no replacement of the key,
		// and the run reports both.
		said, failed := p.correctInputs(ctx, o)
		defer func() {
			if said != "" {
				evidence = append([]string{said}, evidence...)
			}
			err = errors.Join(err, failed)
		}()
		// The bundle and the cloud key do not wait for each other: a removal that
		// fails lets the replacement go on, fails the run, and is repeated.
		dropped, dropErr := p.dropUsedBundle(ctx)
		defer func() {
			if dropped != "" {
				evidence = append(evidence, dropped)
			}
			if err == nil {
				err = dropErr
			} else if dropErr != nil {
				evidence = append(evidence, dropErr.Error())
			}
		}()
	}
	if p.kit.mode == "supplied" {
		return (&ckRun{rotationRun: &rotationRun{pivot: p, o: o}}).run(ctx)
	}
	if o.first {
		return []string{"CLOUD_CREDENTIAL_MODE is minted: the Sovereign mints its own key and the monthly rotation replaces it"}, nil
	}
	if why := p.gateClosed(); why != "" {
		return []string{why}, nil
	}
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
	// A key the bring-up drivers refused is not moved onto again: in mode
	// minted no key is minted until a person clears the record.
	refusedFP, refusedWhy, err := r.refusal(ctx)
	if err != nil {
		return evidence, err
	}
	if refusedFP != "" {
		return evidence, fmt.Errorf("the bring-up drivers refused a minted key: %s; the own key in use stays valid; a person gives the identity the rights the drivers need, then deletes %s/%s, and the next run mints again",
			refusedWhy, kvMount, r.refusedPath())
	}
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
	if !r.resumed && r.old.id == "" {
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
	stages[rotation.RevokeOld] = r.revokeOld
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
	origin, _ := rec["origin"].(string)
	if origin == "" {
		origin = ckCreation
	}
	// A minted key is the Sovereign's own whatever its record says. Every other
	// one is, only where the record says so of this very key: a "false" beside the
	// fingerprint of another key says nothing.
	shared := r.kit.mode != "minted" && Shared(rec, r.kit.provider, creds)
	return key{creds: creds, id: id, origin: origin, shared: shared, unsaid: shared && (rec["shared"] == nil || rec["shared"] == false)}, nil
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
	// The cloud must accept the new key before it is written anywhere.
	if err := r.proveNext(ctx); err != nil {
		return "", err
	}
	now := r.d.now().UTC().Format("2006-01-02T15:04:05Z")
	if !r.resumed {
		if err := r.kv.put(ctx, r.prevPath(), map[string]interface{}{"state": "stored", "requestId": r.o.requestID,
			"credentials": r.old.creds, "keyId": r.old.id, "storedAt": now, "origin": r.old.origin, "shared": r.old.shared,
			"fingerprint": r.print(r.old.creds)}); err != nil {
			return "", fmt.Errorf("keep the old key at %s/%s: %w", kvMount, r.prevPath(), err)
		}
		rec := map[string]interface{}{"credentials": r.next.creds, "mode": r.kit.mode, "storedAt": now, "origin": ckReplaced,
			"shared": false, "fingerprint": r.print(r.next.creds)}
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
	ev, err := r.writeInputs(ctx, r.old.creds, r.next.creds)
	if err != nil {
		return "", err
	}
	dir, err := r.fetchTree(ctx)
	if err != nil {
		return "", err
	}
	up, err := r.storeBringUp(ctx, dir)
	if err != nil {
		return "", err
	}
	storage, err := r.storeObjectStorage(ctx, dir)
	if err != nil {
		return "", err
	}
	return "stored the new key and the secret inputs at " + kvMount + "; " + ev + "; " + up + "; " + storage, nil
}

// storeObjectStorage gives the new key to the object storage of every region of
// the rotated key's provider, where that storage signs with the key, and makes
// the consumers for propagate: the registry, the backups and the state back end
// run on the new key before the old one is revoked.
func (r *rotationRun) storeObjectStorage(ctx context.Context, dir string) (string, error) {
	fields, err := packObjectStorageFields(dir, r.kit.provider)
	if err != nil {
		return "", err
	}
	next, old := ObjectStoragePair(fields, r.next.creds), ObjectStoragePair(fields, r.old.creds)
	if next == nil || old == nil {
		return "the object storage has a key pair of its own, which this rotation does not replace", nil
	}
	if r.d.bringUp == nil {
		return "", errors.New("the run has no access to the regions' object storage Secrets")
	}
	all, err := r.d.bringUp(ctx, r.kv, r.kit)
	if err != nil {
		return "", err
	}
	regs, foreign, err := r.ownProviderRegions(all)
	if err != nil {
		return "", err
	}
	r.up.storageRegs, r.up.storageOld, r.up.storageNext = regs, old, next
	wrote := 0
	for _, g := range regs {
		w, err := bringup.WriteObjectStorage(ctx, g.API, next)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.Name, err)
		}
		if w {
			wrote++
		}
	}
	r.bringUp = append(r.bringUp, bringup.Pinned(bringup.ObjectStorageConsumers(regs), bringup.Fingerprint(next))...)
	ev := fmt.Sprintf("the object storage has the new key in %d regions, written in %d", len(regs), wrote)
	if len(foreign) > 0 {
		ev += fmt.Sprintf("; that of the %d regions of another provider is left", len(foreign))
	}
	return ev, nil
}

// writeInputs puts the key to in place of the key from in the base
// Workspace's secret inputs and writes the pack's cloud values of the result
// into the store of every region. It keeps the result as r.secret.
func (r *rotationRun) writeInputs(ctx context.Context, from, to map[string]string) (string, error) {
	cur, err := r.kv.get(ctx, baseSecretPath)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	s, _ := cur[cloudvalues.Key].(string)
	out, err := substitute([]byte(s), from, to)
	if err != nil {
		return "", fmt.Errorf("the secret inputs at %s/%s: %w", kvMount, baseSecretPath, err)
	}
	if !carries(out, from, to) {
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
	strs := map[string]string{}
	if m != nil {
		vars, err := r.vars()
		if err != nil {
			return "", err
		}
		for k, v := range vars {
			if s, ok := v.(string); ok {
				strs[k] = s
			}
		}
	}
	// The key rotated is the own provider's: a region of another provider
	// holds its own provider's values, which this rotation does not write.
	groups, notes, err := r.valueGroups(ctx, dir, m, strs, false)
	if err != nil {
		return "", err
	}
	if len(groups) == 0 {
		return withNotes("the pack has no map of cloud values", notes), nil
	}
	n, written, kept, err := writeValues(ctx, groups)
	if err != nil {
		return "", err
	}
	return withNotes(fmt.Sprintf("cloud values in %d regions: %d written, %d in place", n, written, kept), notes), nil
}

// storeBringUp writes the new key into the bootstrap Secret of every region,
// which the pack's bring-up drivers read, and makes their consumers for
// propagate. A bootstrap key the Secret still holds is recorded in the store
// first (pivot.BootRecordPath), as the hand-over reads it there once the
// Secret holds another key.
func (r *rotationRun) storeBringUp(ctx context.Context, dir string) (string, error) {
	keys, err := BootstrapSecretKeys(r.status)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "the pack declares no bootstrap Secret", nil
	}
	readers, found, err := bringup.Load(dir)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("the pack declares a bootstrap Secret and lists no bring-up reader in %s", bringup.File)
	}
	next, old := map[string]string{}, map[string]string{}
	for f := range keys {
		if r.next.creds[f] == "" {
			return "", fmt.Errorf("the new key has no credential field %s, which the bootstrap Secret holds", f)
		}
		next[f], old[f] = r.next.creds[f], r.old.creds[f]
	}
	if r.d.bringUp == nil {
		return "", errors.New("the run has no access to the regions' bootstrap Secrets")
	}
	all, err := r.d.bringUp(ctx, r.kv, r.kit)
	if err != nil {
		return "", err
	}
	// The bootstrap Secret of a region of another provider holds that
	// provider's key: the own provider's new key is written into the regions
	// of the own provider alone.
	regs, foreign, err := r.ownProviderRegions(all)
	if err != nil {
		return "", err
	}
	ns, name, _ := strings.Cut(bringUpSecret, "/")
	path := BootRecordPath(r.kit.provider)
	rec, err := r.kv.get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	if creds, _ := rec["credentials"].(map[string]interface{}); len(creds) == 0 {
		cur, err := bringup.Values(ctx, regs[0].API, ns, name, keys)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", regs[0].Name, err)
		}
		if !sameKey(cur, old) && !sameKey(cur, next) {
			boot := map[string]interface{}{}
			for k, v := range cur {
				boot[k] = v
			}
			r.red.add(values(cur)...)
			if err := r.kv.put(ctx, path, map[string]interface{}{"credentials": boot, "state": "stored",
				"recordedAt": r.d.now().UTC().Format(time.RFC3339), "origin": ckCreation, "fingerprint": r.print(cur)}); err != nil {
				return "", fmt.Errorf("record the bootstrap key at %s/%s: %w", kvMount, path, err)
			}
		}
	}
	wrote := 0
	for _, g := range regs {
		w, err := bringup.Write(ctx, g.API, ns, name, keys, next)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.Name, err)
		}
		if w {
			wrote++
		}
	}
	cs, err := bringup.Consumers(regs, ns, name, keys, readers)
	if err != nil {
		return "", err
	}
	r.bringUp = bringup.Pinned(cs, bringup.Fingerprint(next))
	r.up.regs, r.up.keys, r.up.old, r.up.readers = regs, keys, old, readers
	return withNotes(fmt.Sprintf("the bootstrap Secret %s holds the new key in %d regions, written in %d", bringUpSecret, len(regs), wrote), foreign), nil
}

// carries tells whether the secret inputs b hold a credential of the key to
// that differs from the key from.
func carries(b []byte, from, to map[string]string) bool {
	leaves := map[string]bool{}
	for _, l := range allStrings(b) {
		leaves[l] = true
	}
	for k, v := range to {
		if from[k] != v && leaves[v] {
			return true
		}
	}
	return false
}

// refusedPath records the key the bring-up drivers refused, by fingerprint,
// and why: a later run does not move the drivers onto it again.
func (p *pivot) refusedPath() string { return p.ownKeyPath() + "-refused" }

// refusal is the recorded refusal: its fingerprint and reason; "" when none.
func (r *rotationRun) refusal(ctx context.Context) (string, string, error) {
	rec, err := r.kv.get(ctx, r.refusedPath())
	if err != nil {
		return "", "", fmt.Errorf("read %s/%s: %w", kvMount, r.refusedPath(), err)
	}
	if rec["state"] != "refused" {
		return "", "", nil
	}
	fp, _ := rec["fingerprint"].(string)
	why, _ := rec["reason"].(string)
	at, _ := rec["at"].(string)
	return fp, why + " (at " + at + ")", nil
}

// proveNext asks the cloud, read-only, whether it accepts the new key, before
// the rotation writes it anywhere: provider-identity probe, the call
// verify-old-dead makes for the old key.
func (r *rotationRun) proveNext(ctx context.Context) error {
	in, err := ProbeInput(r.plain, r.next.creds)
	if err != nil {
		return err
	}
	out, errOut, code, err := r.d.identity.run(ctx, r.work, r.env(), in, "probe", "--provider", r.kit.provider)
	if err != nil {
		return fmt.Errorf("provider-identity probe: %w", err)
	}
	var verdict struct {
		Accepted *bool `json:"accepted"`
	}
	switch {
	case code == 0 && json.Unmarshal(out, &verdict) == nil && verdict.Accepted != nil && *verdict.Accepted:
		return nil
	case code == 0 && verdict.Accepted == nil:
		return ops.Transient(errors.New("provider-identity probe of the new key answered no verdict; nothing is written"))
	case code == 0, code == 3:
		return errors.New("the cloud refuses the minted key (a probe with it is rejected); nothing is written and the old key stays in use")
	case code == 4:
		return fmt.Errorf("the pack %s cannot probe a key", r.kit.provider)
	}
	return ops.Transient(fmt.Errorf("provider-identity probe of the new key exited %d: %s", code, lastLines(errOut)))
}

// rollBack undoes a rotation whose new key a bring-up driver reports the cloud
// refuses: the refusal is recorded first, then the old key is the own key
// again, in the secret inputs, in the cloud values and in every region's
// bootstrap Secret, and the run waits until the drivers run on it. A minted
// new key is recorded as minted and never stored, so the next run revokes it.
// It returns the error the run ends with.
func (r *rotationRun) rollBack(ctx context.Context, cause error) error {
	now := r.d.now().UTC().Format("2006-01-02T15:04:05Z")
	reason := r.red.clean(cause.Error())
	if len(reason) > 600 {
		reason = reason[:600]
	}
	if err := r.kv.put(ctx, r.refusedPath(), map[string]interface{}{"state": "refused", "fingerprint": bringup.Fingerprint(r.next.creds),
		"reason": reason, "requestId": r.o.requestID, "at": now}); err != nil {
		return ops.Transient(fmt.Errorf("%w; and the refusal could not be recorded, so nothing was written back yet: %v", cause, err))
	}
	rec := map[string]interface{}{"credentials": r.old.creds, "mode": r.kit.mode, "storedAt": now, "origin": r.old.origin,
		"shared": r.old.shared, "fingerprint": r.print(r.old.creds)}
	if r.old.id != "" {
		rec["keyId"] = r.old.id
	}
	steps := []struct {
		path string
		data map[string]interface{}
	}{
		{r.ownKeyPath(), rec},
		{r.prevPath(), map[string]interface{}{"state": "refused", "requestId": r.o.requestID, "keyId": r.old.id, "at": now}},
	}
	if r.next.id != "" {
		steps = append(steps, struct {
			path string
			data map[string]interface{}
		}{r.mintedPath(), map[string]interface{}{"state": "minted", "keyId": r.next.id, "at": now}})
	}
	for _, s := range steps {
		if err := r.kv.put(ctx, s.path, s.data); err != nil {
			return ops.Transient(fmt.Errorf("%w; putting the old key back failed at %s/%s: %v", cause, kvMount, s.path, err))
		}
	}
	if _, err := r.writeInputs(ctx, r.next.creds, r.old.creds); err != nil {
		return ops.Transient(fmt.Errorf("%w; putting the old key back into the secret inputs failed: %v", cause, err))
	}
	ns, name, _ := strings.Cut(bringUpSecret, "/")
	for _, g := range r.up.regs {
		if _, err := bringup.Write(ctx, g.API, ns, name, r.up.keys, r.up.old); err != nil {
			return ops.Transient(fmt.Errorf("%w; writing the old key back failed in region %s: %v", cause, g.Name, err))
		}
	}
	for _, g := range r.up.storageRegs {
		if _, err := bringup.WriteObjectStorage(ctx, g.API, r.up.storageOld); err != nil {
			return ops.Transient(fmt.Errorf("%w; giving the old key back to the object storage failed in region %s: %v", cause, g.Name, err))
		}
	}
	cs, err := bringup.Consumers(r.up.regs, ns, name, r.up.keys, r.up.readers)
	if err != nil {
		return err
	}
	cs = append(cs, bringup.Pinned(bringup.ObjectStorageConsumers(r.up.storageRegs), bringup.Fingerprint(r.up.storageOld))...)
	if _, err := rotation.Wait(ctx, cs, bringup.Fingerprint(r.up.old), r.o.clock, r.o.interval, r.o.deadline); err != nil {
		return ops.Transient(fmt.Errorf("%w; the old key is back as the own key and in every region, and the drivers have not all rolled back yet: %v", cause, err))
	}
	return fmt.Errorf("%w; the old key is back as the own key, in the secret inputs and in every region's bootstrap Secret, the drivers run on it again and it stays valid; the refused key is recorded at %s/%s", cause, kvMount, r.refusedPath())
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
	// The bring-up drivers of every region wait in the same wait, each against
	// the new key: the old key is revoked only once they run on the new one.
	cs := append([]rotation.Consumer{c}, r.bringUp...)
	ev, err := rotation.Wait(ctx, cs, rotation.Fingerprint(string(r.secret)), r.o.clock, r.o.interval, r.o.deadline)
	if errors.Is(err, rotation.ErrRefused) {
		return "", r.rollBack(ctx, err)
	}
	if err != nil {
		return "", ops.Transient(err)
	}
	warn, err := r.etcdSnapshots(ctx)
	if err != nil {
		return "", err
	}
	if warn != "" {
		ev += "; WARNING: " + warn
	}
	return ev, nil
}

// etcdSnapshots is bringup.SnapshotWarning of the regions whose object storage
// has the new key, written to the status ConfigMap; a run that finds nothing to
// warn of clears it there. A rotation that leaves the object storage's key pair
// changes nothing.
func (r *rotationRun) etcdSnapshots(ctx context.Context) (string, error) {
	if r.up.storageNext == nil {
		return "", nil
	}
	warn, err := bringup.SnapshotWarning(ctx, r.up.storageRegs, r.up.storageNext, kvMount+"/"+r.ownKeyPath())
	if err != nil {
		return "", err
	}
	if err := r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{bringup.StatusSnapshots: warn}); err != nil {
		return "", fmt.Errorf("write the state of the etcd snapshots to the status ConfigMap %s/%s: %w", r.cfg.statusNS, r.cfg.statusName, err)
	}
	return warn, nil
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
	if err := r.initPack(ctx, dir, b); err != nil {
		return "", err
	}
	_, code, err := r.tofuRun(ctx, dir, []int{0, 2}, "plan", "-input=false", "-lock=false", "-detailed-exitcode", "-out="+r.planFile())
	if err != nil {
		return "", fmt.Errorf("the plan of the base Workspace with the new key: %w", err)
	}
	var show []byte
	var showErr error
	if code == 2 {
		show, _, showErr = r.tofuRun(ctx, dir, []int{0}, "show", "-json", r.planFile())
	}
	v := classify(code, show, showErr)
	if !v.pass {
		return "", fmt.Errorf("the plan of the base Workspace with the new key is refused, the old key is kept: %s", v.why)
	}
	return "the base Workspace plans with the new key: " + v.why, nil
}

// revokeOld revokes the old key, unless a control-plane node still uploads its
// etcd snapshots with it: no person stands between this step and the loss.
func (r *rotationRun) revokeOld(ctx context.Context) (string, error) {
	warn, err := r.etcdSnapshots(ctx)
	if err != nil {
		return "", err
	}
	if warn != "" {
		return "", ops.Transient(fmt.Errorf("the old key is not revoked and stays valid: %s; once every one of these nodes is recorded so, the next run revokes the old key", warn))
	}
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
	in, err := ProbeInput(r.plain, r.old.creds)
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
// key.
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
