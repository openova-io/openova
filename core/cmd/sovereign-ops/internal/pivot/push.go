package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// noClear ends the sentence of a failed read or push of the bucket's state.
const noClear = "nothing is pushed in clear: OpenTofu writes no state it cannot encrypt with the transit key " + transitKey + " of this Sovereign's OpenBao"

// custodyPath is the bootstrap run's folder, stored at the hand-over; read only.
const custodyPath = "catalyst/tofu-phase0-archive"

// custodyFile returns one file of the custody bundle.
func (p *pivot) custodyFile(ctx context.Context, name string) ([]byte, error) {
	if p.custody == nil {
		rec, err := p.kv.get(ctx, custodyPath)
		if err != nil {
			return nil, fmt.Errorf("read the custody bundle %s/%s: %w", kvMount, custodyPath, err)
		}
		if rec == nil {
			return nil, fmt.Errorf("the custody bundle %s/%s holds no value: the parent stores it at the hand-over, before this step", kvMount, custodyPath)
		}
		if id, _ := rec["deploymentId"].(string); id != p.kit.deploymentID {
			return nil, fmt.Errorf("the custody bundle is of deployment %q and this Sovereign of deployment %q", id, p.kit.deploymentID)
		}
		files, _ := rec["files"].(string)
		var enc map[string]string
		if err := json.Unmarshal([]byte(files), &enc); err != nil {
			return nil, fmt.Errorf("the field files of the custody bundle is not a JSON object of files: %w", err)
		}
		p.custody = map[string][]byte{}
		for rel, v := range enc {
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("the file %s of the custody bundle is not base64: %w", rel, err)
			}
			p.custody[rel] = b
		}
	}
	b, ok := p.custody[name]
	if !ok || len(bytes.TrimSpace(b)) == 0 {
		return nil, fmt.Errorf("the custody bundle holds no file %s", name)
	}
	return b, nil
}

// tfstate is what a run reads of a state.
type tfstate struct {
	Serial    uint64            `json:"serial"`
	Lineage   string            `json:"lineage"`
	Resources []json.RawMessage `json:"resources"`
}

// parseState reads a state; an empty input is no state, nil.
func parseState(b []byte) (*tfstate, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var s tfstate
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("not a state: %w", err)
	}
	if s.Lineage == "" {
		return nil, errors.New("a state without a lineage")
	}
	return &s, nil
}

// stateFile is the name of a state in the folder the parent ran it in.
const stateFile = "terraform.tfstate"

// target is one state state-push moves from the custody bundle to the
// bucket: the base state, the state of a bootstrap unit of the pack, or a
// state of a further provider group of the deployment.
type target struct {
	key     string // the key of the state in the bucket
	dir     string // the folder of the run that reads and writes it
	custody string // the file of the custody bundle that holds it
	status  string // the prefix of its keys in the status
}

// baseTarget is the state of the Workspace sovereign-base.
func baseTarget() target {
	return target{key: stateKey, dir: "state", custody: stateFile, status: "pivot.state"}
}

// unitTarget is the state of the bootstrap unit u, which the parent ran in
// the folder tofu-state/<u> of the deployment and which the Workspace
// catalyst-infra/<u> reads.
func unitTarget(u string) target {
	return target{key: unitKey(u), dir: "state-" + u, custody: "tofu-state/" + u + "/terraform.tfstate", status: "pivot.unit." + u + ".state"}
}

// targets are the base state and the states of the units, in this order.
func targets(units []string) []target {
	ts := []target{baseTarget()}
	for _, u := range units {
		ts = append(ts, unitTarget(u))
	}
	return ts
}

// groupFile matches the name of a file of a further provider group in the
// custody bundle, below the deployment id: the parent runs each group in the
// directory <id>~r<n> and stores its files under that name. groupStateFile
// matches the ones that are a state: the group's own, or the one of a
// bootstrap unit of its pack.
var (
	groupFile      = regexp.MustCompile(`^~r[0-9]+/`)
	groupStateFile = regexp.MustCompile(`^~r([0-9]+)/(?:tofu-state/([a-z0-9][a-z0-9-]*)/)?terraform\.tfstate$`)
)

// groupTarget is the state the custody bundle holds in the file name, of a
// further provider group of deployment id. Its key is one no Workspace has.
func groupTarget(id, name string) (target, error) {
	rest, ok := strings.CutPrefix(name, id)
	m := groupStateFile.FindStringSubmatch(rest)
	if !ok || m == nil {
		return target{}, fmt.Errorf("%q is not a state of a further provider group of deployment %s", name, id)
	}
	group, status := "r"+m[1], "pivot.group.r"+m[1]+"."
	if m[2] != "" {
		group, status = group+"-"+m[2], status+"unit."+m[2]+"."
	}
	return target{key: "tofu-state/" + baseName + "-" + group + "/" + stateFile, dir: "groupstate-" + group, custody: name, status: status + "state"}, nil
}

// recordedGroups are the states of the further provider groups that
// state-push recorded under KeyGroupStates.
func recordedGroups(status map[string]string, id string) ([]target, error) {
	raw := status[KeyGroupStates]
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil || names == nil {
		return nil, fmt.Errorf("the status's %s is not a list of the states of the further provider groups: %q", KeyGroupStates, raw)
	}
	ts := make([]target, 0, len(names))
	for _, n := range names {
		t, err := groupTarget(id, n)
		if err != nil {
			return nil, fmt.Errorf("the status's %s: %w", KeyGroupStates, err)
		}
		ts = append(ts, t)
	}
	return ts, nil
}

// bundleGroups finds, in the custody bundle, the states of the further
// provider groups, and says of each group what the Sovereign does not take
// over of it.
func (p *pivot) bundleGroups() (names, gaps []string) {
	id := p.kit.deploymentID
	dirs := map[string]bool{}
	for name, b := range p.custody {
		rest, ok := strings.CutPrefix(name, id)
		if !ok || !groupFile.MatchString(rest) {
			continue
		}
		dir, _, _ := strings.Cut(name, "/")
		held := groupStateFile.MatchString(rest) && len(bytes.TrimSpace(b)) > 0
		if held {
			names = append(names, name)
		}
		dirs[dir] = dirs[dir] || held && name == dir+"/"+stateFile
	}
	for dir, held := range dirs {
		if held {
			gaps = append(gaps, dir+": its state is in the bucket, and no base Workspace of its region reads it")
		} else {
			gaps = append(gaps, dir+": the custody bundle holds no "+stateFile+" of it")
		}
	}
	sort.Strings(names)
	sort.Strings(gaps)
	return names, gaps
}

// pull reads the state at t's key, decrypted by OpenTofu; nil when the
// bucket holds none.
func (p *pivot) pull(ctx context.Context, t target) (*tfstate, error) {
	dir, err := p.stateDir(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("read the state of %s: %w; %s", t.key, err, noClear)
	}
	out, _, err := p.tofuRun(ctx, dir, []int{0}, "state", "pull")
	if err != nil {
		return nil, fmt.Errorf("read the state of %s: %w; %s", t.key, err, noClear)
	}
	s, err := parseState(out)
	if err != nil {
		return nil, fmt.Errorf("the state of %s: %w", t.key, err)
	}
	return s, nil
}

// pushHolds holds when the bucket holds, for the base state and for each
// unit and each state of a further provider group state-push recorded, the
// lineage it pushed at its serial or higher.
func (p *pivot) pushHolds(ctx context.Context) (bool, string, error) {
	units, err := BootstrapUnits(p.status)
	if err != nil {
		return false, err.Error(), nil
	}
	groups, err := recordedGroups(p.status, p.kit.deploymentID)
	if err != nil {
		return false, err.Error(), nil
	}
	var proofs []string
	for _, t := range append(targets(units), groups...) {
		ok, ev, err := p.targetHolds(ctx, t)
		if err != nil || !ok {
			return false, ev, err
		}
		proofs = append(proofs, ev)
	}
	return true, strings.Join(proofs, "; "), nil
}

func (p *pivot) targetHolds(ctx context.Context, t target) (bool, string, error) {
	remote, err := p.pull(ctx, t)
	if err != nil {
		return false, "", err
	}
	if remote == nil {
		return false, t.key + " holds no state", nil
	}
	serial, err := strconv.ParseUint(p.status[t.status+"Serial"], 10, 64)
	if err != nil {
		return false, "the status holds no serial " + t.status + "Serial", nil
	}
	if remote.Lineage != p.status[t.status+"Lineage"] {
		return false, fmt.Sprintf("%s holds lineage %s, not the pushed %s", t.key, remote.Lineage, p.status[t.status+"Lineage"]), nil
	}
	if remote.Serial < serial {
		return false, fmt.Sprintf("%s holds serial %d, lower than the pushed %d", t.key, remote.Serial, serial), nil
	}
	return true, fmt.Sprintf("%s holds lineage %s at serial %d", t.key, remote.Lineage, remote.Serial), nil
}

// pushState moves the bootstrap state of the custody bundle, and the state
// of each bootstrap unit the pack at the running revision lists, to the
// bucket, each to its own key. The units are recorded under
// KeyBootstrapUnits; a unit whose state the custody bundle does not hold
// stops the step before anything is pushed. The state of each further
// provider group the bundle holds goes to a key of its own beside them,
// recorded under KeyGroupStates; what is not taken over of a group is recorded
// under keyNotTakenOver and said in the evidence, and does not stop the step.
func (p *pivot) pushState(ctx context.Context) (string, map[string]string, error) {
	raws := map[string][]byte{}
	base := baseTarget()
	raw, err := p.custodyFile(ctx, base.custody)
	if err != nil {
		return "", nil, err
	}
	raws[base.key] = raw
	units, err := p.bootUnits(ctx)
	if err != nil {
		return "", nil, err
	}
	for _, u := range units {
		t := unitTarget(u)
		if raws[t.key], err = p.custodyFile(ctx, t.custody); err != nil {
			return "", nil, fmt.Errorf("the pack lists the bootstrap unit %s: %w; the parent stores the state of each unit it ran", u, err)
		}
	}
	rec, err := json.Marshal(units)
	if err != nil {
		return "", nil, fmt.Errorf("record the bootstrap units: %w", err)
	}
	facts := map[string]string{KeyBootstrapUnits: string(rec)}
	all := targets(units)
	names, gaps := p.bundleGroups()
	for _, n := range names {
		t, err := groupTarget(p.kit.deploymentID, n)
		if err != nil {
			return "", nil, err
		}
		raws[t.key] = p.custody[n]
		all = append(all, t)
	}
	for key, list := range map[string][]string{KeyGroupStates: names, keyNotTakenOver: gaps} {
		b, err := json.Marshal(append([]string{}, list...))
		if err != nil {
			return "", nil, fmt.Errorf("record the further provider groups: %w", err)
		}
		facts[key] = string(b)
	}
	var proofs []string
	for _, t := range all {
		ev, err := p.pushTarget(ctx, t, raws[t.key], facts)
		if err != nil {
			return "", nil, err
		}
		proofs = append(proofs, ev)
	}
	for _, g := range gaps {
		proofs = append(proofs, "not taken over: "+g)
	}
	return strings.Join(proofs, "; "), facts, nil
}

// pushTarget moves raw, whole, to t's key over no state, a lower serial of
// its lineage, or another lineage without a resource; another lineage with
// resources stops the step. It adds what the bucket then holds to facts.
func (p *pivot) pushTarget(ctx context.Context, t target, raw []byte, facts map[string]string) (string, error) {
	local, err := parseState(raw)
	if err == nil && local == nil {
		err = errors.New("no state")
	}
	if err != nil {
		return "", fmt.Errorf("the %s of the custody bundle: %w", t.custody, err)
	}
	remote, err := p.pull(ctx, t)
	if err != nil {
		return "", err
	}
	var ev string
	push, force := true, false
	switch {
	case remote == nil:
		ev = "pushed to the empty " + t.key
	case remote.Lineage == local.Lineage && remote.Serial >= local.Serial:
		ev, push = fmt.Sprintf("%s holds lineage %s at serial %d, not lower than the bootstrap state's %d; nothing pushed", t.key, remote.Lineage, remote.Serial, local.Serial), false
	case remote.Lineage == local.Lineage:
		ev = fmt.Sprintf("pushed over serial %d of the same lineage", remote.Serial)
	case len(remote.Resources) > 0:
		return "", fmt.Errorf("%s holds lineage %s with %d resources, and the bootstrap state is lineage %s: another state is there; nothing is pushed over it",
			t.key, remote.Lineage, len(remote.Resources), local.Lineage)
	default:
		ev, force = fmt.Sprintf("pushed over lineage %s, which holds no resource", remote.Lineage), true
	}
	if push {
		dir, err := p.stateDir(ctx, t)
		if err != nil {
			return "", err
		}
		file := filepath.Join(dir, "bootstrap.tfstate")
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			return "", fmt.Errorf("write the bootstrap state: %w", err)
		}
		args := []string{"state", "push", "-lock=false"}
		if force {
			args = append(args, "-force")
		}
		if _, _, err := p.tofuRun(ctx, dir, []int{0}, append(args, file)...); err != nil {
			return "", fmt.Errorf("push the bootstrap state to %s: %w; %s", t.key, err, noClear)
		}
		if err := os.Remove(file); err != nil {
			return "", fmt.Errorf("remove the bootstrap state from the work folder: %w", err)
		}
		if remote, err = p.pull(ctx, t); err != nil {
			return "", err
		}
	}
	if remote == nil || remote.Lineage != local.Lineage || remote.Serial < local.Serial {
		return "", fmt.Errorf("after the push %s does not hold lineage %s at serial %d or higher", t.key, local.Lineage, local.Serial)
	}
	facts[t.status+"Serial"] = strconv.FormatUint(remote.Serial, 10)
	facts[t.status+"Lineage"] = remote.Lineage
	facts[t.status+"Resources"] = strconv.Itoa(len(remote.Resources))
	return fmt.Sprintf("%s; %s holds lineage %s at serial %d with %d resources", ev, t.key, remote.Lineage, remote.Serial, len(remote.Resources)), nil
}

// bootUnits reads the bootstrap units of the pack at the running revision,
// as the parent reads them before it runs them: spec.bootstrapUnits of the
// pack.yaml of the bootstrap module, each the name of a folder day2/<unit>.
// A pack without a pack.yaml has no unit.
func (p *pivot) bootUnits(ctx context.Context) ([]string, error) {
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pack.yaml")) // #nosec G304 -- the pack's file in the run's folder
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the pack.yaml of the pack: %w", err)
	}
	var pack struct {
		Spec struct {
			BootstrapUnits []string `json:"bootstrapUnits"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &pack); err != nil {
		return nil, fmt.Errorf("the pack.yaml of the pack: %w", err)
	}
	units := []string{}
	seen := map[string]bool{}
	for _, u := range pack.Spec.BootstrapUnits {
		if !packName.MatchString(u) || u == baseName || seen[u] {
			return nil, fmt.Errorf("the pack.yaml of the pack lists the bootstrap unit %q twice or under a name no Workspace of a unit can take", u)
		}
		seen[u] = true
		if st, err := os.Stat(filepath.Join(dir, "day2", u)); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("the pack lists the bootstrap unit %s and holds no folder day2/%s", u, u)
		}
		units = append(units, u)
	}
	return units, nil
}
