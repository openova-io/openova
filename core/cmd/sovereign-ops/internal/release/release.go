// Package release is the parent-release step of the hand-over
// (sovereign-ops parent-release). It runs after ownership-pivot made the
// Sovereign's own cloud key and own state the ones in use, and ends what the
// parent still holds, in five sub-steps, each recorded in the status
// ConfigMap as release.<sub-step>: done:
//
//	credential-revoke  mode supplied: the Sovereign goes on with the key it was
//	                   created with, so nothing moves and nothing is ended. The
//	                   cloud must accept the own key, and the bootstrap Secret
//	                   of every region of its provider must hold the own key or
//	                   the bootstrap key. Mode minted:
//	                   the bootstrap cloud key is recorded in the own store,
//	                   the own key is written into the bootstrap Secret of
//	                   every region of its provider and, where the object
//	                   storage signs with the cloud key, given to the
//	                   object storage (store), and the step waits until every
//	                   bring-up driver, the registry and the backups of those
//	                   regions run on it (propagate, package bringup); only
//	                   then is the bootstrap key revoked with the own key as
//	                   signer and a probe with it rejected; revoke runs only
//	                   after verify-new. On a Sovereign on more than one cloud
//	                   the state of every cloud must be in its own hands and
//	                   each further cloud accept its key before any of this;
//	access-revoke      every further region gets an account of the
//	                   installation's own, region-peer; the console API carries
//	                   its login in every kubeconfig the installation keeps,
//	                   and each region must be reached with those kubeconfigs.
//	                   Only then are the parent-bootstrap ServiceAccount, its
//	                   token and its binding deleted in every region, and
//	                   handover-peer, whose login the parent held, in every
//	                   further region, which must refuse that login. Then each
//	                   further region gets a second login of region-peer, made
//	                   when nothing of the parent can read it, the installation
//	                   moves to it and the first one is deleted and must be
//	                   refused. The address
//	                   list of each bootstrap unit ownership-pivot moved
//	                   (first: provisioner-access) is committed empty in the
//	                   repository of the regions, so the unit's managed
//	                   Workspace removes the parent's rule. On more than one
//	                   cloud the rule is then removed on each by a call and read
//	                   back as gone (clouds.go);
//	session-key-renew  the console API makes a new key for the sessions it
//	                   signs and stores it over the present one; one API
//	                   serves every region. A session signed before must be
//	                   refused and the API must serve the new key alone. Every
//	                   region is asked first: one that does not answer fails
//	                   the sub-step with the present key still in use, and a
//	                   repeat makes one more key. Every console session ends;
//	release-call       the parent is asked to release the Sovereign and purge
//	                   what it holds, once the custody bundle is seen to hold
//	                   the state of every cloud of the Sovereign, the pivot's
//	                   record says each is planned, and each is read once more
//	                   in the Sovereign's own bucket: it is there and not older
//	                   than the bundle's. A state that is not, or a newer
//	                   bundle, has the pivot run again first. On more than one
//	                   cloud each accepts the Sovereign's key. The custody
//	                   report is stored, and a key the parent uses itself, or
//	                   knows from another installation, is marked shared;
//	custody-proof      the Sovereign proves on its own that the parent holds
//	                   nothing: in mode minted the bootstrap key is rejected,
//	                   no parent-bootstrap object is left, every further
//	                   region refuses the login the parent held, every bootstrap
//	                   unit's address list is empty, each of several clouds is
//	                   read as closed for the parent, the sessions are signed
//	                   with the renewed key, the stored report is
//	                   empty and no Secret carries a parent credential. Only
//	                   then is the custody holder written as self. The
//	                   custody bundle is kept, as the cutover's retry and
//	                   its internal trigger read it until the chain is
//	                   complete; its deletion is recorded as owed
//	                   (custodyBundleDeletionOwed), and the runs of
//	                   cloud-key-replacement remove it after that.
//
// A failure before release-call never reaches the parent, so the parent's
// record stays as it was and the hand-over stays retryable. The parent's report
// is never the only proof: custody-proof checks the cloud and every region
// itself.
package release

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const usage = "usage: sovereign-ops parent-release --bootstrap-credentials-secret=<namespace>/<name> [--status-configmap=<name>] [--workdir=<dir>] [--openbao-addr=<url>] [--openbao-role=<role>] [--openbao-jwt=<file>] [--provider-identity=<binary>] [--kubeconfig-dir=<dir>] [--peer-kubeconfigs-secret=<name>] [--key-id-field=<field>] [--git-url=<url>] [--repo=<owner>/<name>] [--git-token-secret=<namespace>/<name>/<key>] [--catalyst-api-url=<url>] --bucket-credentials-secret=<namespace>/<name> [--tree-dir=<dir>] [--tofu-cli-config=<file>] [--tofu=<binary>]"

// readLimit is the share of the Job's time (parentReleaseSeconds in the
// cutover chart's values) for the read of the states before the call: a read
// that hangs must not leave the call, which counts once, too little time.
const readLimit = 10 * time.Minute

type config struct {
	statusNS, statusName string
	workdir              string
	openbaoAddr          string
	openbaoRole          string
	jwtFile              string
	identityBin          string
	bootSecret           string
	kubeconfigDir        string
	peerSecret           string // the Secret of the peer regions' kubeconfigs, in statusNS
	keyIDField           string
	gitURL               string
	repo                 string
	gitTokenSecret       string
	apiURL               string // the console API
	// How long and how often credential-revoke reads the bring-up drivers of
	// every region before it revokes the bootstrap key.
	propagateDeadline, propagateInterval time.Duration
	readLimit                            time.Duration // how long the read of the states before the call may take
}

// deps is what the step reaches outside itself; tests replace each.
type deps struct {
	cluster cluster
	saToken string // the token of the step for the console API (apiToken)
	peers   func(k kit) ([]region, error)
	// parsePeers reads the documents of the Secret the installation's services
	// and Jobs reach the peer regions with.
	parsePeers func(k kit, docs map[string]string) ([]region, error)
	login      func(ctx context.Context) (store, string, error)
	identity   runner
	http       *http.Client
	now        func() time.Time
	sleep      func(ctx context.Context, d time.Duration) error
	// git is the writer of the in-cluster Gitea of the Sovereign fqdn and the
	// token it logs in with, which the evidence never shows.
	git func(ctx context.Context, fqdn string) (gitwrite.Writer, string, error)
	// states reads every state the ownership pivot moved from the Sovereign's
	// own bucket, as it is there now.
	states func(ctx context.Context) ([]pivot.StoredState, error)
}

// Main runs the parent-release step in a Pod of the Sovereign's cluster.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("parent-release", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := config{readLimit: readLimit}
	fs.StringVar(&cfg.statusName, "status-configmap", "self-sovereign-cutover-status", "the status ConfigMap of the cutover")
	fs.StringVar(&cfg.workdir, "workdir", "/work", "the working folder")
	fs.StringVar(&cfg.openbaoAddr, "openbao-addr", "https://openbao.openbao.svc.cluster.local:8202", "the Sovereign's OpenBao")
	caFile := fs.String("openbao-ca-file", storetls.DefaultCAFile, "the listener CA of the Sovereign's OpenBao (ConfigMap openbao-listener-ca), trusted over https")
	fs.StringVar(&cfg.openbaoRole, "openbao-role", "sovereign-ops", "the role of the Kubernetes auth method")
	fs.StringVar(&cfg.jwtFile, "openbao-jwt", "/var/run/secrets/openbao/token", "the projected service account token")
	fs.StringVar(&cfg.identityBin, "provider-identity", "provider-identity", "the provider-identity binary")
	fs.StringVar(&cfg.bootSecret, "bootstrap-credentials-secret", "", "the Secret that holds the bootstrap cloud key, as namespace/name")
	fs.StringVar(&cfg.kubeconfigDir, "kubeconfig-dir", "/secondary-kubeconfigs", "the folder of the peer regions' kubeconfigs, one <regionKey>.yaml each")
	fs.StringVar(&cfg.peerSecret, "peer-kubeconfigs-secret", "cutover-secondary-kubeconfigs", "the Secret of the peer regions' kubeconfigs, in the step's own namespace")
	fs.StringVar(&cfg.keyIDField, "key-id-field", "access_key", "the field of the cloud key that names the key to revoke")
	fs.StringVar(&cfg.gitURL, "git-url", "http://gitea-http.gitea.svc.cluster.local:3000", "the in-cluster Gitea ownership-pivot committed the Workspaces to, with the login of --git-token-secret")
	fs.StringVar(&cfg.repo, "repo", "openova/sovereign-regions", "the repository of the regions, owner/name")
	fs.StringVar(&cfg.gitTokenSecret, "git-token-secret", "catalyst-system/catalyst-gitea-token/token", "the Gitea token, namespace/name/key of a Secret")
	fs.StringVar(&cfg.apiURL, "catalyst-api-url", "http://catalyst-api.catalyst-system.svc.cluster.local:8080", "the console API of the own region, which renews the key of the sessions")
	// The flags of the read of the states, each as ownership-pivot has it.
	own := pivot.StoreReader{}
	fs.StringVar(&own.BucketSecret, "bucket-credentials-secret", "", "the Secret of the key pair of the Sovereign's own bucket, as namespace/name")
	fs.StringVar(&own.TreeDir, "tree-dir", "", "the folder of the OpenTofu providers a read of the states installs, on the disk; empty is the work folder")
	fs.StringVar(&own.CLIConfig, "tofu-cli-config", "", "the OpenTofu CLI configuration (the provider mirror)")
	fs.StringVar(&own.Tofu, "tofu", "tofu", "the OpenTofu binary")
	// The deadline covers a release interval of the bring-up slots (15
	// minutes), should the watch label not render them at once, and a roll.
	fs.DurationVar(&cfg.propagateDeadline, "propagate-deadline", 40*time.Minute, "how long credential-revoke waits for the bring-up drivers of every region to run on the own key")
	fs.DurationVar(&cfg.propagateInterval, "propagate-interval", 30*time.Second, "how often credential-revoke reads the bring-up drivers")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !strings.Contains(cfg.bootSecret, "/") || !strings.Contains(own.BucketSecret, "/") {
		return nil, errors.New(usage)
	}
	// The chart passes the wait's bound (stepTimeouts.parentReleasePropagateSeconds)
	// and sets the Job's deadline to it plus the step's other work, so the wait
	// ends inside the Job; a bound of zero would end it before the first read.
	if cfg.propagateDeadline <= 0 || cfg.propagateInterval <= 0 {
		return nil, fmt.Errorf("--propagate-deadline (%s) and --propagate-interval (%s) must be above zero", cfg.propagateDeadline, cfg.propagateInterval)
	}
	c, ns, err := inCluster()
	if err != nil {
		return nil, err
	}
	cfg.statusNS = ns
	own.StatusNS, own.StatusName, own.Workdir = ns, cfg.statusName, cfg.workdir
	own.BaoAddr, own.BaoRole, own.CAFile, own.JWTFile, own.Identity = cfg.openbaoAddr, cfg.openbaoRole, *caFile, cfg.jwtFile, cfg.identityBin
	forAPI, err := apiToken(c.token)
	if err != nil {
		return nil, err
	}
	hc := storetls.New(30*time.Second, *caFile)
	d := deps{
		cluster:    c,
		saToken:    forAPI,
		peers:      func(k kit) ([]region, error) { return loadPeers(cfg.kubeconfigDir, k) },
		parsePeers: parsePeers,
		login: func(ctx context.Context) (store, string, error) {
			return baoLogin(ctx, hc, cfg.openbaoAddr, cfg.openbaoRole, cfg.jwtFile)
		},
		identity: execRunner{bin: cfg.identityBin},
		http:     &http.Client{Timeout: 5 * time.Minute}, // the parent purges before it answers; a cut answer is lost
		now:      time.Now,
		sleep:    sleepCtx,
		states:   own.Read,
		git: func(ctx context.Context, fqdn string) (gitwrite.Writer, string, error) {
			parts := strings.Split(cfg.gitTokenSecret, "/")
			if len(parts) != 3 || !packName.MatchString(parts[0]) || !packName.MatchString(parts[1]) || !safe.MatchString(parts[2]) {
				return nil, "", fmt.Errorf("--git-token-secret %q is not namespace/name/key", cfg.gitTokenSecret)
			}
			data, err := c.secretData(ctx, parts[0], parts[1])
			if err != nil {
				return nil, "", fmt.Errorf("read the Gitea token: %w", err)
			}
			token := strings.TrimSpace(data[parts[2]])
			if token == "" {
				return nil, "", fmt.Errorf("the Secret %s/%s has no %s", parts[0], parts[1], parts[2])
			}
			w, err := gitwrite.New(gitwrite.Config{BaseURL: cfg.gitURL, Tokens: gitwrite.SharedTokenSource(token), RobotDomain: "robots." + fqdn})
			return w, token, err
		},
	}
	return run(ctx, cfg, d)
}

// kit is what the step reads from the Sovereign's own variables.
type kit struct {
	provider, deploymentID, mode, parentURL, self, fqdn string
	regions                                             []string
	providers                                           map[string]string // the provider of each region, as SOVEREIGN_REGIONS_JSON names it
	mailService                                         string            // own or parent (ADR-0044 N9)
	sharedMark, sharedFor                               string            // whether something else uses the key of creation, and the fingerprint of the key that is said of
}

var (
	safe     = regexp.MustCompile(`^[A-Za-z0-9._:/@+=,~-]+$`)
	packName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// mailService says whose notification service the Sovereign sends through:
// parent (also after the release, ADR-0045) or own. The address of the parent's
// service alone proves nothing, because the create gives it to a child in every
// MAIL_MODE. The parent's service is used in the mode parent, and in the mode
// local (the default) while the Sovereign offers no service itself: the
// condition of api-deployment.yaml in the catalyst chart.
func mailService(vals map[string]string) string {
	if strings.TrimSpace(vals["ORIGIN_PARENT_NOTIFY_URL"]) == "" {
		return "own"
	}
	switch strings.TrimSpace(vals["MAIL_MODE"]) {
	case "parent":
		return "parent"
	case "", "local":
		if strings.TrimSpace(vals["NOTIFY_OFFER_DOMAIN"]) == "" {
			return "parent"
		}
	}
	return "own"
}

func readKit(ctx context.Context, c cluster) (kit, error) {
	vals := map[string]string{}
	for _, name := range []string{"sovereign-variables", "sovereign-release"} {
		m, err := c.configMap(ctx, "flux-system", name)
		if err != nil {
			return kit{}, err
		}
		if m == nil {
			return kit{}, fmt.Errorf("the ConfigMap flux-system/%s does not exist", name)
		}
		for k, v := range m {
			if _, ok := vals[k]; !ok {
				vals[k] = v
			}
		}
	}
	k := kit{provider: vals["PROVIDER"], deploymentID: vals["SOVEREIGN_DEPLOYMENT_ID"], mode: vals["CLOUD_CREDENTIAL_MODE"],
		parentURL: vals["ORIGIN_PARENT_API_URL"], self: vals["SOVEREIGN_REGION_CANONICAL_LABEL"], fqdn: vals["SOVEREIGN_FQDN"],
		sharedMark: vals["CLOUD_CREDENTIAL_SHARED"], sharedFor: vals["CLOUD_CREDENTIAL_FINGERPRINT"]}
	for key, v := range map[string]string{"PROVIDER": k.provider, "SOVEREIGN_DEPLOYMENT_ID": k.deploymentID, "CLOUD_CREDENTIAL_MODE": k.mode,
		"ORIGIN_PARENT_API_URL": k.parentURL, "SOVEREIGN_REGION_CANONICAL_LABEL": k.self, "SOVEREIGN_FQDN": k.fqdn} {
		if v == "" || !safe.MatchString(v) {
			return kit{}, fmt.Errorf("the Sovereign's variable %s is empty or not a plain value", key)
		}
	}
	k.mailService = mailService(vals)
	if k.mode != "minted" && k.mode != "supplied" {
		return kit{}, fmt.Errorf("CLOUD_CREDENTIAL_MODE is %q, neither minted nor supplied", k.mode)
	}
	if !packName.MatchString(k.provider) || !packName.MatchString(k.self) {
		return kit{}, errors.New("PROVIDER or SOVEREIGN_REGION_CANONICAL_LABEL is not the name of a pack or a region")
	}
	// The release token goes to the parent in a header: an address that is not
	// https is refused here, before the step logs in or sends anything.
	u, err := url.Parse(k.parentURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return kit{}, errors.New("ORIGIN_PARENT_API_URL is not an https address")
	}
	k.regions = []string{k.self}
	if raw := vals["SOVEREIGN_REGIONS_JSON"]; raw != "" {
		reg, err := regions.Parse(raw)
		if err != nil {
			return kit{}, fmt.Errorf("SOVEREIGN_REGIONS_JSON: %w", err)
		}
		k.regions = reg.IDs()
		if k.providers, err = pivot.RegionProviders(raw); err != nil {
			return kit{}, fmt.Errorf("SOVEREIGN_REGIONS_JSON: %w", err)
		}
	}
	found := false
	for _, id := range k.regions {
		if !packName.MatchString(id) {
			return kit{}, fmt.Errorf("the region %q is not the name of a region", id)
		}
		found = found || id == k.self
	}
	if !found {
		return kit{}, fmt.Errorf("the own region %s is not one of the Sovereign's regions", k.self)
	}
	return k, nil
}

// step is one sub-step: holds tells whether what an earlier run did still
// stands; do does it and returns its evidence and the status keys it sets.
type step struct {
	name  string
	holds func(ctx context.Context) (bool, string, error)
	do    func(ctx context.Context) (string, map[string]string, error)
}

func subKey(name string) string { return "release." + name }

// run runs the five sub-steps in order. A sub-step recorded as done is
// skipped while what it did still holds and runs again when it does not.
func run(ctx context.Context, cfg config, d deps) (evidence []string, err error) {
	red := &redactor{}
	defer func() {
		for i := range evidence {
			evidence[i] = red.clean(evidence[i])
		}
		if err != nil {
			err = red.error(err)
		}
	}()
	status, err := d.cluster.configMap(ctx, cfg.statusNS, cfg.statusName)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, fmt.Errorf("the status ConfigMap %s/%s does not exist: the cutover creates it before its first step", cfg.statusNS, cfg.statusName)
	}
	released := status["custodyHolder"] == "self" && status[subKey("custody-proof")] == "done"
	if !released {
		if err := holdIsOver(ctx, d.cluster, status, d.now()); err != nil {
			return nil, err
		}
	}
	defer func() {
		if err != nil {
			msg := red.clean(err.Error())
			if len(msg) > 1000 {
				msg = msg[:1000]
			}
			_ = d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{"rotation.lastError": msg})
		}
		evidence, err = ownerwait.Record(ctx, evidence, err, ownerwait.Patch(status, err), red.clean,
			func(patch map[string]string) error {
				return d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, patch)
			})
	}()
	k, err := readKit(ctx, d.cluster)
	if err != nil {
		return nil, err
	}
	red.add(d.saToken)
	r := &releaser{cfg: cfg, d: d, kit: k, status: status, red: red}
	if err := r.login(ctx); err != nil {
		return nil, err
	}
	if released {
		return r.releasedBefore(ctx)
	}
	for _, s := range r.steps() {
		key := subKey(s.name)
		if status[key] == "done" {
			ok, why, err := s.holds(ctx)
			if err != nil {
				return evidence, fmt.Errorf("%s: %w", s.name, err)
			}
			if ok {
				evidence = append(evidence, s.name+": done before; "+why)
				continue
			}
			if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{key: ""}); err != nil {
				return evidence, err
			}
			delete(status, key)
			evidence = append(evidence, s.name+": done before, but "+why+"; it runs again")
		}
		ev, facts, err := s.do(ctx)
		if err != nil {
			return evidence, fmt.Errorf("%s: %w", s.name, err)
		}
		if facts == nil {
			facts = map[string]string{}
		}
		facts[key] = "done"
		if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, facts); err != nil {
			return evidence, err
		}
		for fk, fv := range facts {
			if fv == "" {
				delete(status, fk)
			} else {
				status[fk] = fv
			}
		}
		evidence = append(evidence, s.name+": "+ev)
	}
	return evidence, nil
}

// login opens OpenBao. Its token lives for a quarter of an hour (role
// sovereign-ops), so a sub-step that waits for long calls it again.
func (r *releaser) login(ctx context.Context) error {
	own, token, err := r.d.login(ctx)
	if err != nil {
		return err
	}
	r.red.add(token)
	r.bao = own
	return nil
}

// releasedBefore is a run on an installation whose release is complete. The
// parent has let go and is not asked again; what is judged is the access alone,
// and access-revoke runs again when it does not hold: an earlier version of the
// step ended fewer logins, and a kubeconfig may carry a login that has ended.
func (r *releaser) releasedBefore(ctx context.Context) ([]string, error) {
	ok, why, err := r.accessHolds(ctx)
	if err != nil {
		return nil, fmt.Errorf("access-revoke: %w", err)
	}
	if ok {
		return []string{"the Sovereign holds its own custody: nothing is left to release; " + why}, nil
	}
	evidence := []string{"access-revoke: the release is complete, but " + why + "; it runs again"}
	ev, _, err := r.accessRevoke(ctx)
	if err != nil {
		return evidence, fmt.Errorf("access-revoke: %w", err)
	}
	evidence = append(evidence, "access-revoke: "+ev)
	if ok, why, err = r.accessHolds(ctx); err != nil {
		return evidence, fmt.Errorf("access-revoke: %w", err)
	} else if !ok {
		return evidence, errors.New("access-revoke: " + why)
	}
	return evidence, r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{"rotation.lastError": ""})
}

// runner runs a binary in dir with env and stdin and returns what it wrote and
// its exit code; err is a run that did not happen.
type runner interface {
	run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) (stdout, stderr []byte, code int, err error)
}

type execRunner struct{ bin string }

func (e execRunner) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, e.bin, args...) // #nosec G204 -- the provider-identity binary of the image, with arguments of this package
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && ctx.Err() == nil {
		return out.Bytes(), errOut.Bytes(), exitErr.ExitCode(), nil
	}
	if err != nil {
		return nil, errOut.Bytes(), -1, fmt.Errorf("%s did not run: %w", filepath.Base(e.bin), err)
	}
	return out.Bytes(), errOut.Bytes(), 0, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// redactor replaces every secret value it was given in a text.
type redactor struct{ secrets []string }

func (r *redactor) add(s string) {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return
	}
	for _, x := range r.secrets {
		if x == s {
			return
		}
	}
	r.secrets = append(r.secrets, s)
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

func (r *redactor) clean(s string) string {
	for _, x := range r.secrets {
		s = strings.ReplaceAll(s, x, "[redacted]")
	}
	return s
}

// kinds are the errors a caller tells apart; a cleaned error keeps them.
var kinds = []error{ops.ErrTransient, rotation.ErrOldCredentialStillValid, rotation.ErrNotVerified, rotation.ErrRefused}

func (r *redactor) error(err error) error {
	e := cleanError{msg: r.clean(err.Error())}
	for _, k := range kinds {
		if errors.Is(err, k) {
			e.kinds = append(e.kinds, k)
		}
	}
	return e
}

// cleanError carries the cleaned message only, never the cause, whose message
// may name a secret.
type cleanError struct {
	msg   string
	kinds []error
}

func (e cleanError) Error() string { return e.msg }

func (e cleanError) Is(target error) bool {
	for _, k := range e.kinds {
		if target == k {
			return true
		}
	}
	return false
}
