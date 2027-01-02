package pivot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// noClear ends the sentence of a failed read or push of the bucket's state.
const noClear = "nothing is pushed in clear: OpenTofu writes no state it cannot encrypt with the transit key " + transitKey + " of this Sovereign's OpenBao"

// custodyPath is the bootstrap run's folder, stored at the hand-over. The steps
// of the cutover read it; dropUsedBundle removes it when the cutover is over.
const custodyPath = custodybundle.Path

// readCustody reads the custody bundle once for the run; held is false when
// the store has none.
func (p *pivot) readCustody(ctx context.Context) (held bool, err error) {
	if p.custody != nil {
		return true, nil
	}
	rec, err := p.kv.get(ctx, custodyPath)
	if err != nil {
		return false, fmt.Errorf("read the custody bundle %s/%s: %w", kvMount, custodyPath, err)
	}
	if rec == nil {
		return false, nil
	}
	if id, _ := rec["deploymentId"].(string); id != p.kit.deploymentID {
		return false, fmt.Errorf("the custody bundle is of deployment %q and this Sovereign of deployment %q", id, p.kit.deploymentID)
	}
	enc, err := custodybundle.Files(ctx, rec, p.kv.get)
	if err != nil {
		return false, err
	}
	custody := make(map[string][]byte, len(enc))
	for rel, v := range enc {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return false, fmt.Errorf("the file %s of the custody bundle is not base64: %w", rel, err)
		}
		custody[rel] = b
	}
	p.custody = custody
	return true, nil
}

// custodyFile returns one file of the custody bundle.
func (p *pivot) custodyFile(ctx context.Context, name string) ([]byte, error) {
	held, err := p.readCustody(ctx)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, fmt.Errorf("the custody bundle %s/%s holds no value: the parent stores it at the hand-over, before this step", kvMount, custodyPath)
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

// parseState reads a state. No state, nil, is an empty input, and also what
// OpenTofu pulls from an s3 back end without an object at the key: a document
// without a lineage, at serial 0, without a resource.
func parseState(b []byte) (*tfstate, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var s tfstate
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("not a state: %w", err)
	}
	if s.Lineage == "" && s.Serial == 0 && len(s.Resources) == 0 {
		return nil, nil
	}
	if s.Lineage == "" {
		return nil, errors.New("a state without a lineage")
	}
	return &s, nil
}

// sum is the sha256 of what s holds: the name of each resource and the
// attributes of each of its instances, in an order of its own. Two states of one
// lineage and one serial are the same only when their sums are. What OpenTofu
// writes beside these may differ between two of its versions.
func (s *tfstate) sum() (string, error) {
	lines, err := s.content()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(h[:]), nil
}

// content is what sum is made of, one line for each resource and instance.
func (s *tfstate) content() ([]string, error) {
	lines := make([]string, 0, len(s.Resources))
	for _, raw := range s.Resources {
		var r struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   interface{} `json:"index_key"`
				Deposed    string      `json:"deposed"`
				Attributes interface{} `json:"attributes"`
			} `json:"instances"`
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("a resource of the state: %w", err)
		}
		at := r.Module + " " + r.Mode + " " + r.Type + "." + r.Name
		lines = append(lines, at)
		for _, in := range r.Instances {
			b, err := json.Marshal(in)
			if err != nil {
				return nil, err
			}
			lines = append(lines, at+" "+string(b))
		}
	}
	slices.Sort(lines)
	return lines, nil
}

// changed tells whether s, the state in the bucket, holds other resources than
// an earlier run recorded for t at the same serial. A pivot of an older release
// recorded no sum.
func (p *pivot) changed(t target, s *tfstate) (bool, error) {
	want := p.status[t.status+"Sum"]
	if want == "" || p.status[t.status+"Lineage"] != s.Lineage || p.status[t.status+"Serial"] != strconv.FormatUint(s.Serial, 10) {
		return false, nil
	}
	got, err := s.sum()
	if err != nil {
		return false, fmt.Errorf("%s: %w", t.key, err)
	}
	return got != want, nil
}

// target is one state state-push moves from the custody bundle to the
// bucket: the base state, or the state of a bootstrap unit of the pack.
type target struct {
	key     string // the key of the state in the bucket
	dir     string // the folder of the run that reads and writes it
	custody string // the file of the custody bundle that holds it
	status  string // the prefix of its keys in the status
}

// baseTarget is the state of the Workspace sovereign-base.
func baseTarget() target {
	return target{key: stateKey, dir: "state", custody: "terraform.tfstate", status: "pivot.state"}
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

// pushHolds holds when the bucket holds, for the base state, for each unit
// state-push recorded and for each state of each further cloud, the lineage it
// pushed at its serial or higher, and at the same serial the same resources,
// and when the custody bundle holds nothing newer: a bundle the parent sent
// after the take-over is taken over by the run that finds it.
func (p *pivot) pushHolds(ctx context.Context) (bool, string, error) {
	units, err := BootstrapUnits(p.status)
	if err != nil {
		return false, err.Error(), nil
	}
	want, err := p.groups()
	if err != nil {
		return false, err.Error(), nil
	}
	groups, err := groupsPushed(p.status, want)
	if err != nil {
		return false, err.Error(), nil
	}
	var proofs []string
	ts := p.allTargets(units, groups)
	for _, t := range ts {
		ok, ev, err := p.targetHolds(ctx, t)
		if err != nil || !ok {
			return false, ev, err
		}
		proofs = append(proofs, ev)
	}
	if stray := p.strayState(ts); stray != "" {
		return false, "the custody bundle holds the state " + stray + ", which was not pushed", nil
	}
	return true, strings.Join(proofs, "; "), nil
}

// allTargets are targets of units and then the targets of each group.
func (p *pivot) allTargets(units []string, groups []CloudGroup) []target {
	ts := targets(units)
	for _, g := range groups {
		ts = append(ts, g.targets(p.kit.deploymentID)...)
	}
	return ts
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
	if other, err := p.changed(t, remote); err != nil {
		return false, "", err
	} else if other {
		return false, fmt.Sprintf("%s holds other resources than the pushed ones at the same serial %d", t.key, serial), nil
	}
	if why, err := p.handedNewer(ctx, t, remote); err != nil || why != "" {
		return false, why, err
	}
	return true, fmt.Sprintf("%s holds lineage %s at serial %d", t.key, remote.Lineage, remote.Serial), nil
}

// pushState moves the bootstrap state of the custody bundle, and the state
// of each bootstrap unit the pack at the running revision lists, to the
// bucket, each to its own key, and with them the states of each further cloud.
// The units are recorded under KeyBootstrapUnits and the further clouds under
// KeyCloudGroups; a unit or a cloud whose state the custody bundle does not
// hold stops the step before anything is pushed.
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
	groups, err := p.groupsWithUnits(ctx)
	if err != nil {
		return "", nil, err
	}
	for _, g := range groups {
		for _, t := range g.targets(p.kit.deploymentID) {
			if raws[t.key], err = p.custodyFile(ctx, t.custody); err != nil {
				return "", nil, fmt.Errorf("%s: %w; the parent stores the state of each cloud it ran", g, err)
			}
		}
	}
	ts := p.allTargets(units, groups)
	if stray := p.strayState(ts); stray != "" {
		return "", nil, fmt.Errorf("the custody bundle holds the state %s, and the pack at the running revision lists no such bootstrap unit: nobody would take it over", stray)
	}
	rec, err := json.Marshal(units)
	if err != nil {
		return "", nil, fmt.Errorf("record the bootstrap units: %w", err)
	}
	facts := map[string]string{KeyBootstrapUnits: string(rec)}
	if facts[KeyCloudGroups], err = groupsRecord(groups); err != nil {
		return "", nil, err
	}
	// Every state is judged before the first is pushed, so that a stop leaves
	// all of them as they are, and the next run finds none half taken over.
	for _, t := range ts {
		local, err := bundleState(t, raws[t.key])
		if err != nil {
			return "", nil, err
		}
		remote, err := p.pull(ctx, t)
		if err != nil {
			return "", nil, err
		}
		if err := p.ownChange(t, local, remote); err != nil {
			return "", nil, err
		}
	}
	var proofs []string
	for _, t := range ts {
		ev, err := p.pushTarget(ctx, t, raws[t.key], facts)
		if err != nil {
			return "", nil, err
		}
		proofs = append(proofs, ev)
	}
	return strings.Join(proofs, "; "), facts, nil
}

// firstState is the state pushTarget puts at a key that holds none: a lineage
// and no resource.
const firstState = `{"version":4,"serial":1,"lineage":"sovereign-ops-first-state","outputs":{},"resources":[]}`

// bundleState reads raw, the state of the custody bundle at t.
func bundleState(t target, raw []byte) (*tfstate, error) {
	s, err := parseState(raw)
	if err == nil && s == nil {
		err = errors.New("no state")
	}
	if err != nil {
		return nil, fmt.Errorf("the %s of the custody bundle: %w", t.custody, err)
	}
	return s, nil
}

// ownChange stops a push of local, the bundle's state at t, that would lose a
// change the Sovereign made itself since the hand-over. remote is what the
// bucket holds, nil when it holds none. What the parent HANDED is the measure
// and not what the bucket held at the last push: a run for another state
// records a change of the Sovereign too, and it stays the Sovereign's.
func (p *pivot) ownChange(t target, local, remote *tfstate) error {
	was, handed := p.recorded(t), p.handed(t)
	if was.Lineage != local.Lineage {
		return nil // nothing was taken over yet
	}
	now, err := local.state()
	if err != nil {
		return fmt.Errorf("the %s of the custody bundle: %w", t.custody, err)
	}
	var held State
	if remote != nil && remote.Lineage == local.Lineage {
		if held, err = remote.state(); err != nil {
			return fmt.Errorf("%s: %w", t.key, err)
		}
	}
	if held.Lineage == "" || held.Serial < was.Serial {
		if was.Sum != handed.Sum || (was.Sum != "" && was.Serial > now.Serial && was.Sum != now.Sum) {
			return fmt.Errorf("the bucket no longer holds the state %s at serial %d, which the Sovereign had changed since the hand-over, and the custody bundle holds serial %d without that change: nothing is pushed in its place",
				t.key, was.Serial, now.Serial)
		}
		if held.Lineage == "" {
			return nil
		}
	}
	if now.Serial <= handed.Serial || (held.Serial >= now.Serial && held.Sum == now.Sum) {
		return nil // no newer bundle, or it is in the bucket already
	}
	same := held.Sum == handed.Sum
	if handed.Sum == "" { // recorded by an older release
		same = held.Serial == handed.Serial
	}
	if same && held.Serial < now.Serial {
		return nil
	}
	return fmt.Errorf("the state %s was handed over at serial %d; since then the parent wrote serial %d of it and the Sovereign serial %d: each may hold a change the other lacks, and nothing is pushed over either",
		t.key, handed.Serial, now.Serial, held.Serial)
}

// pushTarget moves raw, whole, to t's key over no state, a lower serial of
// its lineage, or another lineage without a resource; another lineage with
// resources stops the step, and so do other resources at the bootstrap state's
// own serial, and a change of the Sovereign the push would lose (ownChange).
// It adds what the bucket then holds to facts, and beside it what was handed.
//
// A key without a state gets firstState before raw: to an s3 key without an
// object OpenTofu writes a state under a new lineage, also with -force, and
// keeps the lineage only over a state that is there. A run that ends between
// the two leaves a state without a resource, which the next run pushes over.
func (p *pivot) pushTarget(ctx context.Context, t target, raw []byte, facts map[string]string) (string, error) {
	local, err := bundleState(t, raw)
	if err != nil {
		return "", err
	}
	remote, err := p.pull(ctx, t)
	if err != nil {
		return "", err
	}
	if err := p.ownChange(t, local, remote); err != nil {
		return "", err
	}
	empty := remote == nil
	if empty {
		if remote, err = p.pushFile(ctx, t, []byte(firstState), false); err != nil {
			return "", err
		}
		if remote == nil {
			return "", fmt.Errorf("%s holds no state after a push", t.key)
		}
	}
	var ev string
	push, force := true, false
	switch {
	case remote.Lineage == local.Lineage && remote.Serial >= local.Serial:
		ev, push = fmt.Sprintf("%s holds lineage %s at serial %d, not lower than the bootstrap state's %d; nothing pushed", t.key, remote.Lineage, remote.Serial, local.Serial), false
	case remote.Lineage == local.Lineage:
		ev = fmt.Sprintf("pushed over serial %d of the same lineage", remote.Serial)
	case len(remote.Resources) > 0:
		return "", fmt.Errorf("%s holds lineage %s with %d resources, and the bootstrap state is lineage %s: another state is there; nothing is pushed over it",
			t.key, remote.Lineage, len(remote.Resources), local.Lineage)
	default:
		ev, force = fmt.Sprintf("pushed over lineage %s, which holds no resource", remote.Lineage), true
		if empty {
			ev = "pushed to the empty " + t.key
		}
	}
	if push {
		if remote, err = p.pushFile(ctx, t, raw, force); err != nil {
			return "", err
		}
	}
	if remote == nil || remote.Lineage != local.Lineage || remote.Serial < local.Serial {
		return "", fmt.Errorf("after the push %s does not hold lineage %s at serial %d or higher", t.key, local.Lineage, local.Serial)
	}
	other, err := p.changed(t, remote)
	if err != nil {
		return "", err
	}
	sum, err := remote.sum()
	if err != nil {
		return "", fmt.Errorf("%s: %w", t.key, err)
	}
	want, err := local.sum()
	if err != nil {
		return "", fmt.Errorf("the %s of the custody bundle: %w", t.custody, err)
	}
	if remote.Serial == local.Serial {
		other = other || sum != want
	}
	if other {
		return "", fmt.Errorf("%s holds lineage %s at serial %d with %d resources, which are not the ones the Sovereign was handed at that serial: nothing is pushed over it",
			t.key, remote.Lineage, remote.Serial, len(remote.Resources))
	}
	facts[t.status+"Sum"] = sum
	facts[t.status+"Serial"] = strconv.FormatUint(remote.Serial, 10)
	facts[t.status+"Lineage"] = remote.Lineage
	facts[t.status+"Resources"] = strconv.Itoa(len(remote.Resources))
	facts[t.status+"HandedSerial"] = strconv.FormatUint(local.Serial, 10)
	facts[t.status+"HandedSum"] = want
	return fmt.Sprintf("%s; %s holds lineage %s at serial %d with %d resources", ev, t.key, remote.Lineage, remote.Serial, len(remote.Resources)), nil
}

// pushFile pushes the state raw to t's key and reads what the key then holds.
func (p *pivot) pushFile(ctx context.Context, t target, raw []byte, force bool) (*tfstate, error) {
	dir, err := p.stateDir(ctx, t)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "bootstrap.tfstate")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, fmt.Errorf("write the bootstrap state: %w", err)
	}
	args := []string{"state", "push", "-lock=false"}
	if force {
		args = append(args, "-force")
	}
	if _, _, err := p.tofuRun(ctx, dir, []int{0}, append(args, file)...); err != nil {
		return nil, fmt.Errorf("push the bootstrap state to %s: %w; %s", t.key, err, noClear)
	}
	if err := os.Remove(file); err != nil {
		return nil, fmt.Errorf("remove the bootstrap state from the work folder: %w", err)
	}
	return p.pull(ctx, t)
}

// bootUnits are the bootstrap units of the own provider's pack.
func (p *pivot) bootUnits(ctx context.Context) ([]string, error) {
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return nil, err
	}
	return packUnits(dir)
}

// packUnits reads the bootstrap units of the pack dir at the running revision,
// as the parent reads them before it runs them: spec.bootstrapUnits of the
// pack.yaml of the bootstrap module, each the name of a folder day2/<unit>.
// A pack without a pack.yaml has no unit.
func packUnits(dir string) ([]string, error) {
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
