package restore

// The subcommand decommission destroys a released Sovereign from the owner's
// machine. After the release the parent holds no credential of the
// Sovereign's state and refuses to wipe it, so the owner runs this command
// outside any cluster, with the offline backup of the state key: it restores
// the backup into a scratch OpenBao, as restore-drill does, lists the states
// under tofu-state/ of the Sovereign's bucket, destroys every bootstrap unit
// of the provider's pack, then the base, and prints OpenTofu's destroy log. The
// further clouds of a Sovereign on more than one go first, each with its own
// states, var-files and provider module.
// The bucket of the state stays: it holds the state of the destroy itself.
// decommission-check runs every check of it and destroys nothing; it is the
// gate before the owner deletes the Sovereign's OpenBao.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const decommissionUsage = "usage: decommission --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --module <dir> --inputs <dir> --confirm-fqdn <fqdn> [--region <name>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"

const (
	// baseState is the name of the base Workspace's state under tofu-state/,
	// and unitPrefix that of a bootstrap unit's, as ownership-pivot names them.
	baseState   = "sovereign-base"
	unitPrefix  = "catalyst-infra-"
	statePrefix = "tofu-state"
	// canaryState is the state of the permanent canary Workspace
	// catalyst-infra/state-canary that every Sovereign has
	// (clusters/_template/infrastructure/base/state-canary.yaml, CLD-171): its
	// inline module holds one terraform_data, a resource of OpenTofu's
	// built-in provider that makes nothing in a cloud. The step that deletes
	// the day-2 claims leaves it, so its state keeps that resource.
	canaryState = unitPrefix + "state-canary"
	// builtinData is the type of the canary's resource.
	builtinData = "terraform_data"
	// baseInputs and secretInputs are the exported var-files of the base
	// Workspace: the ConfigMap sovereign-base-inputs and the Secret
	// sovereign-base-secret-inputs of the namespace catalyst-infra. A unit's
	// var-file is <unit>-inputs.json, the ConfigMap <unit>-inputs.
	baseInputs   = "sovereign-base-inputs.json"
	secretInputs = "sovereign-base-secret-inputs.json"
	// tfFile is the back end and encryption the command writes into each
	// folder it runs OpenTofu in.
	tfFile = "decommission.tf"
)

// unitName is the name a bootstrap unit of a pack can take.
var unitName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

type decom struct {
	config
	module, inputs, fqdn string
	// check stops before the first destroy.
	check bool
}

// decomFlags is every string flag of decommission: those of restore-drill
// without the state key, which the command reads from the bucket, and its own.
func decomFlags(c *decom) []stringFlag {
	var flags []stringFlag
	for _, f := range stringFlags(&c.config) {
		if f.name != "state-key" {
			flags = append(flags, f)
		}
	}
	return append(flags,
		stringFlag{"module", "", "the OpenTofu module of the Sovereign's provider at its running release (infra/providers/<provider>)", &c.module, path},
		stringFlag{"inputs", "", "the folder of the exported var-files: " + baseInputs + ", " + secretInputs + " and <unit>-inputs.json", &c.inputs, path},
		stringFlag{"confirm-fqdn", "", "the Sovereign's FQDN, as sovereign_fqdn of its inputs names it", &c.fqdn, text},
	)
}

// DecommissionMain runs decommission with the flags of args.
func DecommissionMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return decommissionMain(ctx, decom{}, args, stderr)
}

// CheckMain runs decommission-check: the refusals of decommission with the
// same flags, and no destroy.
func CheckMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return decommissionMain(ctx, decom{check: true}, args, stderr)
}

func decommissionMain(ctx context.Context, c decom, args []string, stderr io.Writer) ([]string, error) {
	name, usage := "decommission", decommissionUsage
	if c.check {
		name += "-check"
		usage = strings.Replace(usage, "decommission", name, 1)
	}
	flags := decomFlags(&c)
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(stderr)
	for _, f := range flags {
		set.StringVar(f.v, f.name, f.def, f.help)
	}
	if err := set.Parse(args); err != nil || set.NArg() != 0 {
		return nil, errors.New(usage)
	}
	for _, f := range flags {
		if *f.v == "" && f.name != "tofu-cli-config" {
			return nil, fmt.Errorf("--%s is required; %s", f.name, usage)
		}
	}
	for _, f := range flags {
		if err := f.absolute(); err != nil {
			return nil, err
		}
	}
	return decommission(ctx, c, deps{start: startBao, tofu: execRunner{bin: c.tofu, cliConfig: c.cliConfig},
		client: &http.Client{Timeout: 10 * time.Second}, pause: sleep, listen: loopback}, stderr)
}

// decommission refuses before anything starts unless it runs outside any
// cluster, the inputs name the Sovereign of --confirm-fqdn, the module's
// pack reads, the provider of every further cloud is in the release and the
// folder _shared is beside the module; it refuses before
// the first destroy unless the base pulls as a state that names the
// Sovereign of --confirm-fqdn, every state with resources is a base, a
// unit of a pack with its var-file, or the canary's with terraform_data
// only, and every further cloud can be destroyed here or is proven destroyed.
func decommission(ctx context.Context, c decom, d deps, log io.Writer) (evidence []string, err error) {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return nil, errors.New("decommission runs on the owner's machine outside any cluster, and this process runs in a Pod (KUBERNETES_SERVICE_HOST is set); nothing is destroyed")
	}
	base, err := confirm(c)
	if err != nil {
		return nil, err
	}
	others, err := farClouds(c, base)
	if err != nil {
		return nil, err
	}
	units, err := packUnits(c.module)
	if err != nil {
		return nil, err
	}
	// The destroy runs in a copy of the module's parent folder, the providers
	// folder of the release, so that the module's references to _shared resolve.
	if st, err := os.Lstat(filepath.Join(filepath.Dir(c.module), "_shared")); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("the module %s has no folder _shared beside it: name the module of a provider in the providers folder of the release; nothing is destroyed", c.module)
	}
	backup, err := readFile(c.backup, "the key backup")
	if err != nil {
		return nil, err
	}
	access, err := readFile(filepath.Join(c.creds, "access-key"), "the bucket's access key")
	if err != nil {
		return nil, err
	}
	secret, err := readFile(filepath.Join(c.creds, "secret-key"), "the bucket's secret key")
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "decommission-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	b, ch, opened, err := openKey(ctx, c.bao, work, backup, d)
	if ch != nil {
		defer func() {
			ch.kill()
			evidence = append(evidence, fmt.Sprintf("the scratch OpenBao (pid %d) is stopped", ch.pid))
		}()
	}
	evidence = append(evidence, opened...)
	if err != nil {
		return evidence, err
	}
	for name, body := range map[string]string{"bao-token": b.token, "s3-credentials": s3Credentials(access, secret)} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			return evidence, err
		}
	}
	r := decomRun{c: c, d: d, b: b, work: work, log: log}
	states, err := r.states(ctx)
	if err != nil {
		return evidence, err
	}
	plan, err := r.plan(units, others, states)
	if err != nil {
		return evidence, err
	}
	evidence = append(evidence, "the bucket's states: "+strings.Join(plan.listed, ", "))
	evidence = append(evidence, plan.kept...)
	if len(plan.order) == 0 {
		return append(evidence, "no state holds a resource to destroy: nothing is left to destroy"), nil
	}
	if c.check {
		return append(evidence, "checked only, nothing is destroyed: decommission would destroy "+strings.Join(plan.names(), ", ")), nil
	}
	if err := copyTree(filepath.Dir(c.module), filepath.Join(work, "tree")); err != nil {
		return evidence, fmt.Errorf("copy the module: %w", err)
	}
	for _, j := range plan.order {
		done, err := r.destroy(ctx, j, states[j.name])
		evidence = append(evidence, done...)
		if err != nil {
			return evidence, err
		}
	}
	return evidence, nil
}

// confirm refuses var-files that are not JSON objects and a --confirm-fqdn
// that is not the sovereign_fqdn of the base inputs, which it returns. An error never holds
// the content of a var-file.
func confirm(c decom) (map[string]json.RawMessage, error) {
	base, err := varFile(filepath.Join(c.inputs, baseInputs), "the base inputs")
	if err != nil {
		return nil, err
	}
	if _, err := varFile(filepath.Join(c.inputs, secretInputs), "the base secret inputs"); err != nil {
		return nil, err
	}
	var fqdn string
	if json.Unmarshal(base["sovereign_fqdn"], &fqdn) != nil || fqdn == "" {
		return nil, fmt.Errorf("the base inputs %s name no sovereign_fqdn; nothing is destroyed", filepath.Join(c.inputs, baseInputs))
	}
	if fqdn != c.fqdn {
		return nil, fmt.Errorf("--confirm-fqdn %s is not the Sovereign of the inputs, %s; nothing is destroyed", c.fqdn, fqdn)
	}
	return base, nil
}

// varFile reads a var-file of the inputs, which must be a JSON object.
func varFile(path, what string) (map[string]json.RawMessage, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a file of the folder the owner names
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, fmt.Errorf("%s %s is not a JSON object of OpenTofu variables; nothing is destroyed", what, path)
	}
	return m, nil
}

// packUnits reads the bootstrap units of the module's pack as the parent
// reads them: spec.bootstrapUnits of pack.yaml, each a folder day2/<unit>.
// A pack without a pack.yaml has no unit.
func packUnits(module string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(module, "pack.yaml")) // #nosec G304 -- the pack of the module the owner names
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the pack.yaml of the module: %w", err)
	}
	var pack struct {
		Spec struct {
			BootstrapUnits []string `json:"bootstrapUnits"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &pack); err != nil {
		return nil, fmt.Errorf("the pack.yaml of the module: %w", err)
	}
	seen := map[string]bool{}
	for _, u := range pack.Spec.BootstrapUnits {
		if !unitName.MatchString(u) || u == baseState || seen[u] {
			return nil, fmt.Errorf("the pack.yaml of the module lists the bootstrap unit %q twice or under a name no unit can take", u)
		}
		seen[u] = true
		// Lstat, as the copy of the module leaves links out: a link is no folder.
		if st, err := os.Lstat(filepath.Join(module, "day2", u)); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("the pack.yaml of the module lists the bootstrap unit %s and the module holds no folder day2/%s (a link is none, as the copy leaves links out)", u, u)
		}
	}
	return pack.Spec.BootstrapUnits, nil
}

// copyTree copies the folders and regular files of src to dst, so that a
// reference of the module to a folder beside it resolves; it leaves out
// OpenTofu's own folder, Git's, local states and links.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch name := e.Name(); {
		case e.IsDir() && (name == ".terraform" || name == ".git"):
			return filepath.SkipDir
		case e.IsDir():
			return os.MkdirAll(to, 0o700)
		case !e.Type().IsRegular() || strings.HasSuffix(name, ".tfstate") || strings.HasSuffix(name, ".tfstate.backup"):
			return nil
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the module the owner names
		if err != nil {
			return err
		}
		return os.WriteFile(to, b, 0o600)
	})
}

// decomRun is one run of decommission.
type decomRun struct {
	c    decom
	d    deps
	b    bao
	work string
	log  io.Writer
}

// state is a pulled state: its managed resource instances, whether it pulled
// as nothing, its lineage, and the Sovereign its output sovereign_fqdn names.
type state struct {
	instances []instance
	absent    bool
	lineage   string
	fqdn      string
}

type instance struct {
	address, bucket string
}

// states lists the states under tofu-state/ of the bucket and pulls each.
func (r decomRun) states(ctx context.Context) (map[string]state, error) {
	dir := filepath.Join(r.work, "list")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := r.backend(dir, "terraform.tfstate"); err != nil {
		return nil, err
	}
	where := "s3://" + r.c.bucket + "/" + statePrefix + "/"
	if _, err := tofu(ctx, r.d.tofu, dir, where, "init", "-input=false", "-no-color", "-backend-config=workspace_key_prefix="+statePrefix); err != nil {
		return nil, err
	}
	out, err := tofu(ctx, r.d.tofu, dir, where, "workspace", "list")
	if err != nil {
		return nil, err
	}
	states := map[string]state{}
	for _, l := range plainLines(out) {
		name := strings.TrimSpace(strings.TrimPrefix(l, "*"))
		if name == "default" {
			continue
		}
		at := where + name + "/terraform.tfstate"
		if _, err := tofu(ctx, r.d.tofu, dir, at, "workspace", "select", name); err != nil {
			return nil, err
		}
		pulled, err := tofu(ctx, r.d.tofu, dir, at, "state", "pull")
		if err != nil {
			return nil, err
		}
		if states[name], err = parseState(pulled); err != nil {
			return nil, fmt.Errorf("the state at %s: %w", at, err)
		}
	}
	return states, nil
}

// parseState reads the managed resource instances of a pulled state and its
// output sovereign_fqdn. OpenTofu pulls an absent object as nothing or as an
// empty document, without lineage, serial or resources, as restore-drill
// reads it; a destroyed state keeps its lineage.
func parseState(pulled []byte) (state, error) {
	if len(bytes.TrimSpace(pulled)) == 0 {
		return state{absent: true}, nil
	}
	var doc struct {
		Serial  int64  `json:"serial"`
		Lineage string `json:"lineage"`
		Outputs map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"outputs"`
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   json.RawMessage            `json:"index_key"`
				Attributes map[string]json.RawMessage `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(pulled, &doc); err != nil {
		return state{}, errors.New("it did not open to a state document")
	}
	s := state{lineage: doc.Lineage, absent: doc.Lineage == "" && doc.Serial == 0 && len(doc.Resources) == 0}
	_ = json.Unmarshal(doc.Outputs["sovereign_fqdn"].Value, &s.fqdn)
	for _, res := range doc.Resources {
		if res.Mode != "managed" {
			continue
		}
		addr := res.Type + "." + res.Name
		if res.Module != "" {
			addr = res.Module + "." + addr
		}
		for _, in := range res.Instances {
			i := instance{address: addr + index(in.IndexKey)}
			_ = json.Unmarshal(in.Attributes["bucket"], &i.bucket)
			s.instances = append(s.instances, i)
		}
	}
	return s, nil
}

// index is the part of an instance's address its index key makes: [0] for
// count, ["key"] for for_each, nothing for a single instance.
func index(key json.RawMessage) string {
	k := strings.TrimSpace(string(key))
	if k == "" || k == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(key, &s) == nil {
		return fmt.Sprintf("[%q]", s)
	}
	return "[" + k + "]"
}

// job is one destroy: the name of its state, its folder in the copy of the
// providers folder, its var-files in the inputs folder, and whether it is of a
// further cloud, which has no part in the bucket of the states.
type job struct {
	name, dir string
	files     []string
	further   bool
}

// destroyPlan is the order of the destroy, the further clouds first and in each
// cloud the units in the reverse order of the pack and the base last, the
// states the bucket lists, and a line for each state that stays without a
// destroy.
type destroyPlan struct {
	order        []job
	listed, kept []string
}

func (p destroyPlan) names() []string {
	var names []string
	for _, j := range p.order {
		names = append(names, j.name)
	}
	return names
}

// plan orders the destroy and refuses, before the first destroy, a bucket
// without the base, a base that pulled as nothing, a base that names another
// Sovereign than --confirm-fqdn, a state with resources that is neither the
// base nor a unit of the pack nor of a further cloud nor the canary's, a
// further cloud farCloud.plan refuses, a canary state that holds a
// resource other than terraform_data, a unit with resources and no var-file,
// and a destroy while the base names no Sovereign. The canary's state is
// left out of the destroy: what it holds makes nothing in a cloud, and it
// stays in the bucket, which stays.
func (r decomRun) plan(units []string, others []farCloud, states map[string]state) (destroyPlan, error) {
	p := destroyPlan{}
	base, ok := states[baseState]
	if !ok {
		return p, fmt.Errorf("the bucket %s holds no state %s under tofu-state/: it is not the bucket of a Sovereign's state; nothing is destroyed", r.c.bucket, baseState)
	}
	if base.absent {
		return p, fmt.Errorf("the bucket holds no state at s3://%s/%s/%s/terraform.tfstate: it pulled as nothing; nothing is destroyed", r.c.bucket, statePrefix, baseState)
	}
	if base.fqdn != "" && base.fqdn != r.c.fqdn {
		return p, fmt.Errorf("the state %s names the Sovereign %s, not --confirm-fqdn %s: the bucket holds another Sovereign's states; nothing is destroyed", baseState, base.fqdn, r.c.fqdn)
	}
	known := map[string]bool{baseState: true}
	for _, u := range units {
		known[unitPrefix+u] = true
	}
	for _, o := range others {
		for _, j := range o.jobs() {
			known[j.name] = true
		}
	}
	for name, s := range states {
		if len(s.instances) == 0 || known[name] {
			continue
		}
		if name != canaryState {
			return p, fmt.Errorf("the bucket holds the state %s with %d resources, which is neither the base nor a bootstrap unit of the pack: delete its claim in the Sovereign first; nothing is destroyed", name, len(s.instances))
		}
		var held []string
		for _, i := range s.instances {
			if !strings.HasPrefix(i.address, builtinData+".") {
				return p, fmt.Errorf("the canary's state %s holds %s, which is not a %s of OpenTofu's own and may hold a cloud resource: the canary holds one %s only; nothing is destroyed", name, i.address, builtinData, builtinData)
			}
			held = append(held, i.address)
		}
		p.kept = append(p.kept, fmt.Sprintf("the canary's state %s stays: %s makes nothing in a cloud", name, strings.Join(held, ", ")))
	}
	for _, o := range others {
		order, proven, err := o.plan(r.c, states)
		if err != nil {
			return destroyPlan{}, err
		}
		p.order, p.kept = append(p.order, order...), append(p.kept, proven...)
	}
	module := filepath.Base(r.c.module)
	for i := len(units) - 1; i >= 0; i-- {
		name := unitPrefix + units[i]
		if len(states[name].instances) == 0 {
			continue
		}
		if _, err := varFile(filepath.Join(r.c.inputs, units[i]+"-inputs.json"), "the inputs of the unit "+units[i]); err != nil {
			return p, err
		}
		p.order = append(p.order, job{name: name, dir: filepath.Join(module, "day2", units[i]), files: []string{units[i] + "-inputs.json", secretInputs}})
	}
	if len(base.instances) > 0 {
		p.order = append(p.order, job{name: baseState, dir: module, files: []string{baseInputs, secretInputs}})
	}
	// Whatever is destroyed, the base must show the bucket is the Sovereign's:
	// a base with resources and no output sovereign_fqdn is refused, and so is
	// a unit with resources beside a base that names no Sovereign.
	if base.fqdn == "" && len(p.order) > 0 {
		return destroyPlan{}, fmt.Errorf("the state %s has no output sovereign_fqdn, so the bucket is not shown to hold the states of --confirm-fqdn %s, and %d states hold resources; nothing is destroyed", baseState, r.c.fqdn, len(p.order))
	}
	for name, s := range states {
		p.listed = append(p.listed, fmt.Sprintf("%s (%d resources)", name, len(s.instances)))
	}
	sort.Strings(p.listed)
	return p, nil
}

// backend writes into dir the back end of the state at key, with the
// encryption of the scratch OpenBao.
func (r decomRun) backend(dir, key string) error {
	cfg := r.c.config
	cfg.key = key
	body := workspace(cfg, r.b.addr, filepath.Join(r.work, "bao-token"), filepath.Join(r.work, "s3-credentials"))
	return os.WriteFile(filepath.Join(dir, tfFile), []byte(body), 0o600)
}

// destroy runs the job j, whose state is s: a unit in its folder day2/<unit>, a
// base in the module of its provider. Before, it leaves out of the state of the
// first cloud every resource on the bucket of the states, which the later
// destroys still need and which stays. A bucket of that name on a further cloud
// is another one.
func (r decomRun) destroy(ctx context.Context, j job, s state) ([]string, error) {
	name, dir := j.name, filepath.Join(r.work, "tree", j.dir)
	key := statePrefix + "/" + name + "/terraform.tfstate"
	where := "s3://" + r.c.bucket + "/" + key
	if err := r.backend(dir, key); err != nil {
		return nil, err
	}
	if _, err := tofu(ctx, r.d.tofu, dir, where, "init", "-input=false", "-no-color"); err != nil {
		return nil, err
	}
	var evidence, kept []string
	for _, i := range s.instances {
		if !j.further && i.bucket == r.c.bucket {
			kept = append(kept, i.address)
		}
	}
	if len(kept) > 0 {
		if _, err := tofu(ctx, r.d.tofu, dir, where, append([]string{"state", "rm", "-no-color"}, kept...)...); err != nil {
			return nil, err
		}
		evidence = append(evidence, fmt.Sprintf("the bucket %s of the state stays: %s left out of the state %s", r.c.bucket, strings.Join(kept, ", "), name))
	}
	args := []string{"destroy", "-auto-approve", "-input=false", "-no-color"}
	for _, f := range j.files {
		args = append(args, "-var-file="+filepath.Join(r.c.inputs, f))
	}
	out, errOut, code, err := r.d.tofu.run(ctx, dir, args...)
	_, _ = fmt.Fprintf(r.log, "--- tofu destroy of the state %s\n", name)
	for _, l := range append(plainLines(out), plainLines(errOut)...) {
		_, _ = fmt.Fprintln(r.log, l)
	}
	if err != nil {
		return evidence, fmt.Errorf("tofu destroy of the state %s: %w", name, err)
	}
	if code != 0 {
		return evidence, fmt.Errorf("tofu destroy of the state %s: exit %d: %s", name, code, lastLines(errOut))
	}
	summary := "exit 0"
	for _, l := range plainLines(out) {
		if strings.HasPrefix(l, "Destroy complete!") {
			summary = l
		}
	}
	return append(evidence, fmt.Sprintf("the state %s is destroyed: %s", name, summary)), nil
}
