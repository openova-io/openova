// Package pivot is the subcommand ownership-pivot of sovereign-ops, part 1 of
// the move of a Sovereign's cloud ownership from its parent into the
// Sovereign. Its three sub-steps, in this order:
//
//	credential-install  a cloud key the parent has never seen, at
//	                    secret/catalyst/cloud/<provider>/sovereign
//	state-push          the bootstrap state of the custody bundle, unsplit and
//	                    encrypted, to tofu-state/sovereign-base/terraform.tfstate
//	plan-gate           tofu plan of the bootstrap module at the running revision
//	                    with the new key; a plan that destroys, replaces or
//	                    creates, or is not known, is refused; nothing is applied
//
// Each sub-step writes pivot.<sub-step>: done and its facts into the cutover's
// status ConfigMap in one patch, and a later run skips it while its check
// holds. A failed run is run again as it is: every sub-step starts from what
// it reads, never from what an earlier run meant to do.
//
// No standing token: the run logs in to OpenBao with its own projected service
// account token (role sovereign-ops, audience openbao) and keeps the token it
// gets in memory and in one file of the work folder, which only OpenTofu's key
// provider reads. Every error and evidence line is cut of each credential
// value the run knows.
//
// Where the state is, in which form ("own key" is a data key of the transit
// key tofu-state of the Sovereign's own OpenBao, method aes_gcm, enforced, with
// no unencrypted method), and what happens when the key cannot be read:
//
//	place                         form       key       when the key cannot be read
//	custody bundle in OpenBao     as stored  OpenBao's read only here; the run never writes it
//	work folder (--workdir)       clear      none      must be in memory (tmpfs), else the run refuses before it reads the bundle
//	push, OpenTofu to the bucket  encrypted  own key   OpenTofu exits non-zero and sends nothing; the sub-step fails with its sentence
//	object in the bucket          encrypted  own key   nothing is written; an object already there is left as it was
//	plan file in the work folder  encrypted  own key   no plan file; the plan is not known and the gate refuses
//
// The parent's key never encrypts anything here, and nothing is pushed in clear.
package pivot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The sub-steps, in their order.
const (
	stepCredential = "credential-install" // #nosec G101 -- the name of a sub-step
	stepPush       = "state-push"
	stepPlan       = "plan-gate"
)

// Status keys besides pivot.<sub-step>.
const (
	keyStateSerial    = "pivot.stateSerial"
	keyStateLineage   = "pivot.stateLineage"
	keyStateResources = "pivot.stateResources"
	keyPlanGateAt     = "pivot.planGateAt"
	keyPlanSummary    = "pivot.planSummary"
	keyPlanRevision   = "pivot.planRevision"
	keyPlanSerial     = "pivot.planSerial"
)

// defaultRepoURL is the default of GITOPS_REPO_URL (contract C5).
const defaultRepoURL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"

// config holds the flags of a run.
type config struct {
	statusNS, statusName string
	workdir              string
	baoAddr, baoRole     string
	jwtFile              string
	bucketCreds          string
	bootstrapCreds       string
	cliConfig            string
	gitCreds             string
	backend              string // replaces the s3 back end of the bucket; tests only
	anyDisk              bool   // lets the work folder be on a disk; tests only
}

// deps are what a run talks to.
type deps struct {
	cluster  cluster
	login    func(ctx context.Context) (store, string, error)
	tofu     runner
	identity runner
	now      func() time.Time
}

// usage is the error of a run with wrong flags.
const usage = "usage: ownership-pivot [--status-configmap <name>] [--workdir <dir>] [--openbao-addr <url>] [--openbao-role <role>] [--openbao-jwt <file>] [--bucket-credentials <dir>] [--bootstrap-credentials <dir>] [--tofu-cli-config <file>] [--git-credentials <dir>] [--tofu <bin>] [--provider-identity <bin>]"

// Main parses the flags of ownership-pivot and runs it in the Pod's cluster.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, stderr)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return nil, errors.New(usage)
	}
	c, ns, err := inCluster()
	if err != nil {
		return nil, err
	}
	cfg.statusNS = ns
	hc := &http.Client{Timeout: 30 * time.Second}
	d := deps{
		cluster: c,
		login: func(ctx context.Context) (store, string, error) {
			return baoLogin(ctx, hc, cfg.baoAddr, cfg.baoRole, cfg.jwtFile)
		},
		tofu:     execRunner{bin: *tofu, cliConfig: cfg.cliConfig},
		identity: execRunner{bin: *identity},
		now:      time.Now,
	}
	return run(ctx, cfg, d)
}

// flags are the flags of ownership-pivot, into cfg; it returns the flag set
// and the two binaries.
func flags(cfg *config, stderr io.Writer) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet("ownership-pivot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.statusName, "status-configmap", "self-sovereign-cutover-status", "the cutover's status ConfigMap, in the Pod's namespace")
	fs.StringVar(&cfg.workdir, "workdir", "/work", "the work folder, an emptyDir of medium Memory")
	fs.StringVar(&cfg.baoAddr, "openbao-addr", "http://openbao.openbao.svc.cluster.local:8200", "the address of the Sovereign's OpenBao")
	fs.StringVar(&cfg.baoRole, "openbao-role", "sovereign-ops", "the Kubernetes auth role")
	fs.StringVar(&cfg.jwtFile, "openbao-jwt", "/var/run/secrets/openbao/token", "the projected service account token of audience openbao")
	fs.StringVar(&cfg.bucketCreds, "bucket-credentials", "/var/run/secrets/openova/object-storage", "the folder of the bucket's key pair (files access-key and secret-key)")
	fs.StringVar(&cfg.bootstrapCreds, "bootstrap-credentials", "/var/run/secrets/openova/bootstrap-credential", "the folder of the bootstrap cloud key, one file per credential key of the pack")
	fs.StringVar(&cfg.cliConfig, "tofu-cli-config", "", "the OpenTofu CLI configuration (the provider mirror)")
	fs.StringVar(&cfg.gitCreds, "git-credentials", "", "a folder with the files username and password for GITOPS_REPO_URL")
	tofu := fs.String("tofu", "tofu", "the OpenTofu binary")
	identity := fs.String("provider-identity", "provider-identity", "the provider-identity binary")
	return fs, tofu, identity
}

// kit holds the kit keys a run reads.
type kit struct {
	provider, deploymentID, fqdn, mode string
	bucket, endpoint, region           string
	repoURL, revision                  string
}

// kitKeys are the keys a run reads of each ConfigMap of flux-system
// (GITOPS_REPO_URL has a default), and safe is the form each value must
// have: they are written into OpenTofu files, so no quote, backslash or
// template sequence.
var kitKeys = map[string][]string{
	"sovereign-variables": {"PROVIDER", "SOVEREIGN_DEPLOYMENT_ID", "SOVEREIGN_FQDN", "CLOUD_CREDENTIAL_MODE",
		"OBJECT_STORAGE_BUCKET", "OBJECT_STORAGE_ENDPOINT", "OBJECT_STORAGE_REGION", "GITOPS_REPO_URL"},
	"sovereign-release": {"GITOPS_REVISION"},
}

var (
	safe     = regexp.MustCompile(`^[A-Za-z0-9._:/@+=,~-]+$`)
	packName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

func readKit(ctx context.Context, c cluster) (kit, error) {
	vals := map[string]string{}
	for _, name := range []string{"sovereign-variables", "sovereign-release"} {
		m, err := c.configMap(ctx, "flux-system", name)
		if err != nil {
			return kit{}, fmt.Errorf("read ConfigMap flux-system/%s: %w", name, err)
		}
		if m == nil {
			return kit{}, fmt.Errorf("ConfigMap flux-system/%s does not exist", name)
		}
		if m["GITOPS_REPO_URL"] == "" {
			m["GITOPS_REPO_URL"] = defaultRepoURL
		}
		for _, key := range kitKeys[name] {
			if vals[key] = m[key]; vals[key] == "" {
				return kit{}, fmt.Errorf("ConfigMap flux-system/%s has no value %s", name, key)
			}
			if !safe.MatchString(vals[key]) {
				return kit{}, fmt.Errorf("the value %s of ConfigMap flux-system/%s holds a character a run does not write into an OpenTofu file", key, name)
			}
		}
	}
	k := kit{provider: vals["PROVIDER"], deploymentID: vals["SOVEREIGN_DEPLOYMENT_ID"], fqdn: vals["SOVEREIGN_FQDN"], mode: vals["CLOUD_CREDENTIAL_MODE"],
		bucket: vals["OBJECT_STORAGE_BUCKET"], endpoint: vals["OBJECT_STORAGE_ENDPOINT"], region: vals["OBJECT_STORAGE_REGION"],
		repoURL: vals["GITOPS_REPO_URL"], revision: vals["GITOPS_REVISION"]}
	if !packName.MatchString(k.provider) {
		return kit{}, fmt.Errorf("PROVIDER %q is not the name of a provider pack", k.provider)
	}
	if k.mode != "minted" && k.mode != "supplied" {
		return kit{}, fmt.Errorf("CLOUD_CREDENTIAL_MODE is %q; it is minted or supplied", k.mode)
	}
	return k, nil
}

// pivot is one run.
type pivot struct {
	cfg        config
	d          deps
	kit        kit
	status     map[string]string
	kv         store
	red        *redactor
	work       string
	boot       map[string]string
	bucket     map[string]string
	own        map[string]string // the own cloud key, once credential-install holds
	custody    map[string][]byte // the files of the custody bundle, read once per run
	stateReady bool              // the state folder is configured
	gitFile    string            // the git credential file, empty without --git-credentials
}

// env is the environment of every program a run starts, besides PATH: the
// run's folder as HOME, a folder of it as TMPDIR, so that no program writes
// a temporary file to a disk, and, with --git-credentials, git's credential
// helper, which reads the login from a file. It holds paths only.
func (p *pivot) env() []string {
	env := []string{"HOME=" + p.work, "TMPDIR=" + filepath.Join(p.work, "tmp")}
	if p.gitFile != "" {
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=store --file="+p.gitFile)
	}
	return env
}

// step is one sub-step: holds tells whether a sub-step marked done still
// stands, do runs it and returns its evidence and status facts.
type step struct {
	name  string
	holds func(ctx context.Context) (bool, string, error)
	do    func(ctx context.Context) (string, map[string]string, error)
}

func run(ctx context.Context, cfg config, d deps) (evidence []string, err error) {
	red := &redactor{}
	defer func() {
		for i := range evidence {
			evidence[i] = red.clean(evidence[i])
		}
		err = red.error(err)
	}()
	status, err := d.cluster.configMap(ctx, cfg.statusNS, cfg.statusName)
	if err != nil {
		return nil, fmt.Errorf("read the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	if status == nil {
		return nil, fmt.Errorf("the status ConfigMap %s/%s does not exist: the cutover creates it before its first step", cfg.statusNS, cfg.statusName)
	}
	k, err := readKit(ctx, d.cluster)
	if err != nil {
		return nil, err
	}
	p := &pivot{cfg: cfg, d: d, kit: k, status: status, red: red}
	if p.boot, err = readFolder(cfg.bootstrapCreds, nil); err != nil {
		return nil, fmt.Errorf("read the bootstrap cloud key: %w", err)
	}
	red.add(values(p.boot)...)
	if p.bucket, err = readFolder(cfg.bucketCreds, []string{"access-key", "secret-key"}); err != nil {
		return nil, fmt.Errorf("read the bucket's key pair: %w", err)
	}
	red.add(values(p.bucket)...)
	for _, v := range p.bucket {
		if strings.ContainsAny(v, " \t\r\n") {
			return nil, errors.New("the bucket's key pair holds a space or a line break")
		}
	}
	var git map[string]string
	if cfg.gitCreds != "" {
		if git, err = readFolder(cfg.gitCreds, []string{"username", "password"}); err != nil {
			return nil, fmt.Errorf("read the Git login: %w", err)
		}
		red.add(values(git)...)
		red.add(url.QueryEscape(git["password"]), url.UserPassword(git["username"], git["password"]).String())
	}
	if !safe.MatchString(cfg.baoAddr) {
		return nil, fmt.Errorf("the OpenBao address %q holds a character a run does not write into an OpenTofu file", cfg.baoAddr)
	}
	cleanup, err := p.workFolder()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if git != nil {
		u, err := url.Parse(k.repoURL)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("GITOPS_REPO_URL %q is not an address", k.repoURL)
		}
		u.User, u.Path, u.RawQuery = url.UserPassword(git["username"], git["password"]), "", ""
		p.gitFile = filepath.Join(p.work, "git-credentials")
		if err := writeSecretFile(p.gitFile, []byte(u.String()+"\n")); err != nil {
			return nil, err
		}
	}
	if err := writeSecretFile(filepath.Join(p.work, "s3-credentials"), []byte("[default]\naws_access_key_id = "+p.bucket["access-key"]+"\naws_secret_access_key = "+p.bucket["secret-key"]+"\n")); err != nil {
		return nil, err
	}
	for _, s := range p.steps() {
		// A token per sub-step: the role's tokens live 15 minutes, and a plan
		// may take longer than the sub-steps before it.
		if err := p.logIn(ctx); err != nil {
			return evidence, fmt.Errorf("%s: %w", s.name, err)
		}
		if status[subKey(s.name)] == "done" {
			ok, why, err := s.holds(ctx)
			if err != nil {
				return evidence, fmt.Errorf("%s: check the step done before: %w", s.name, err)
			}
			if ok {
				evidence = append(evidence, s.name+": done before; "+why)
				continue
			}
			// The mark goes before the step runs again, so the status never
			// says done of a step whose check does not hold.
			if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, map[string]string{subKey(s.name): ""}); err != nil {
				return evidence, fmt.Errorf("%s: write the status ConfigMap %s/%s: %w", s.name, cfg.statusNS, cfg.statusName, err)
			}
			status[subKey(s.name)] = ""
			evidence = append(evidence, s.name+": done before, but "+why+"; it runs again")
		}
		ev, facts, err := s.do(ctx)
		if err != nil {
			return evidence, fmt.Errorf("%s: %w", s.name, err)
		}
		facts[subKey(s.name)] = "done"
		if err := d.cluster.patchConfigMap(ctx, cfg.statusNS, cfg.statusName, facts); err != nil {
			return evidence, fmt.Errorf("%s: write the status ConfigMap %s/%s: %w", s.name, cfg.statusNS, cfg.statusName, err)
		}
		for key, v := range facts {
			status[key] = v
		}
		evidence = append(evidence, s.name+": "+ev)
	}
	return evidence, nil
}

// logIn logs in to OpenBao with the service account and writes the token it
// gets over the one file OpenTofu's key provider reads.
func (p *pivot) logIn(ctx context.Context) error {
	kv, token, err := p.d.login(ctx)
	if err != nil {
		return fmt.Errorf("log in to OpenBao with the service account: %w", err)
	}
	p.red.add(token)
	p.kv = kv
	return writeSecretFile(filepath.Join(p.work, "openbao-token"), []byte(token))
}

func subKey(name string) string { return "pivot." + name }

func (p *pivot) steps() []step {
	return []step{
		{stepCredential, p.ownKeyHolds, p.installCredential},
		{stepPush, p.pushHolds, p.pushState},
		{stepPlan, p.planHolds, p.planGate},
	}
}

// workFolder makes the run's folder below the work folder, which must be in
// memory, and returns the function that removes it.
func (p *pivot) workFolder() (func(), error) {
	if !safe.MatchString(p.cfg.workdir) {
		return nil, fmt.Errorf("the work folder %q holds a character a run does not write into an OpenTofu file", p.cfg.workdir)
	}
	if !p.cfg.anyDisk {
		mem, err := inMemory(p.cfg.workdir)
		if err != nil {
			return nil, fmt.Errorf("the work folder %s: %w", p.cfg.workdir, err)
		}
		if !mem {
			return nil, fmt.Errorf("the work folder %s is not in memory (tmpfs): the bootstrap state would be written to a disk in clear", p.cfg.workdir)
		}
	}
	dir, err := os.MkdirTemp(p.cfg.workdir, "ownership-pivot-")
	if err != nil {
		return nil, fmt.Errorf("make a folder in the work folder %s: %w", p.cfg.workdir, err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700); err != nil {
		cleanup()
		return nil, fmt.Errorf("make the folder of temporary files: %w", err)
	}
	p.work = dir
	return cleanup, nil
}

// readFolder reads each file of dir as one value, named by the file. With
// want, exactly those files are read and each must be there; without it,
// every regular file and at least one. Kubernetes' ..data links of a mounted
// Secret are skipped.
func readFolder(dir string, want []string) (map[string]string, error) {
	names := want
	if names == nil {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("the folder %s cannot be read: %w", dir, err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("the folder %s holds no file", dir)
		}
	}
	out := map[string]string{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- a file of the mounted credential folder
		if err != nil {
			return nil, fmt.Errorf("the file %s of %s cannot be read: %w", n, dir, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return nil, fmt.Errorf("the file %s of %s is empty", n, dir)
		}
		out[n] = v
	}
	return out, nil
}

func values(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func writeSecretFile(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

// redactor cuts every value it knows out of a line.
type redactor struct{ secrets []string }

func (r *redactor) add(v ...string) {
	for _, s := range v {
		if len(s) >= 4 {
			r.secrets = append(r.secrets, s)
		}
	}
	// The longest first, so that a value holding another is cut whole.
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

func (r *redactor) clean(s string) string {
	for _, v := range r.secrets {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

func (r *redactor) error(err error) error {
	if err == nil {
		return nil
	}
	return cleanError{msg: r.clean(err.Error()), transient: errors.Is(err, ops.ErrTransient)}
}

// cleanError is an error with its values cut out that keeps its transience.
type cleanError struct {
	msg       string
	transient bool
}

func (e cleanError) Error() string { return e.msg }

func (e cleanError) Is(target error) bool { return e.transient && target == ops.ErrTransient }
