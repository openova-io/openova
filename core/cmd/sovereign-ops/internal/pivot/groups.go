package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// A Sovereign on more than one cloud has one bootstrap run per cloud. The
// first cloud's lies at the top of the custody bundle and becomes the
// Workspace sovereign-base; each further cloud's lies in a folder of its own,
// <deployment id>~r<n>, and becomes an object of its own in the same bucket.
// state-push and plan-gate do for every cloud what they do for the first one:
// a cloud whose state is not pushed, or whose plan is not known, stops the step
// with the name of its group, and the parent is asked to let go of none.

// KeyCloudGroups is the status key under which state-push records, as JSON, the
// further clouds whose states it moved ([]CloudGroup). A Sovereign on one cloud
// has no such record.
const KeyCloudGroups = "pivot.cloudGroups"

// CloudGroup is the part of a Sovereign on a further cloud: what one bootstrap
// run of the parent made there.
type CloudGroup struct {
	// Name is r<n>, n the position of the group's first region among the
	// regions of the Sovereign, as the parent names the run's folder.
	Name     string   `json:"group"`
	Provider string   `json:"provider"`
	Units    []string `json:"units"` // the bootstrap units of its pack
}

// CloudGroups are the groups of the further clouds, in the order of their first
// regions: one for each provider in providers (RegionProviders) but first, the
// provider of the own region self. A list that names no provider at all is a
// Sovereign on one cloud; one that names some and leaves a region out is an
// error, for that region's cloud would stay with the parent unseen.
func CloudGroups(all []string, providers map[string]string, self, first string) ([]CloudGroup, error) {
	if len(providers) == 0 {
		return nil, nil
	}
	seen := map[string]bool{first: true}
	var out []CloudGroup
	for n, id := range all {
		prov := providers[id]
		if prov == "" && id != self {
			return nil, noProvider(id)
		}
		if prov == "" || seen[prov] {
			continue
		}
		seen[prov] = true
		out = append(out, CloudGroup{Name: "r" + strconv.Itoa(n), Provider: prov, Units: []string{}})
	}
	return out, nil
}

// BaseName is the name of the group's base state and of its files, and UnitName
// that of its bootstrap unit u.
func (g CloudGroup) BaseName() string         { return baseName + "-" + g.Name }
func (g CloudGroup) UnitName(u string) string { return g.BaseName() + "-" + u }

func (g CloudGroup) String() string { return "cloud group " + g.Name + " (" + g.Provider + ")" }

func (g CloudGroup) status(key string) string { return "pivot.cloud." + g.Name + "." + key }

// The status keys of a group's plan.
func (g CloudGroup) keyPlanSerial() string  { return g.status("planSerial") }
func (g CloudGroup) keyPlanKey() string     { return g.status("planKey") }
func (g CloudGroup) keyPlanSummary() string { return g.status("planSummary") }

// Folder is the group's folder in the custody bundle of the deployment id.
func (g CloudGroup) Folder(id string) string { return id + "~" + g.Name + "/" }

// GroupInputsPath is where the variables of the bootstrap run called name
// (BaseName or UnitName) are kept, in the field variables: the module of a
// further cloud has no Workspace that keeps them, and its objects can only be
// destroyed with them.
func GroupInputsPath(name string) string { return "catalyst/tofu/" + name + "-inputs" }

// targets are the group's base state and the states of its units.
func (g CloudGroup) targets(id string) []target {
	key := func(name string) string { return "tofu-state/" + name + "/terraform.tfstate" }
	ts := []target{{key: key(g.BaseName()), dir: "cloud-" + g.Name, custody: g.Folder(id) + "terraform.tfstate", status: g.status("state")}}
	for _, u := range g.Units {
		ts = append(ts, target{key: key(g.UnitName(u)), dir: "cloud-" + g.Name + "-" + u,
			custody: g.Folder(id) + "tofu-state/" + u + "/terraform.tfstate", status: g.status("unit." + u + ".state")})
	}
	return ts
}

// recordedGroups reads KeyCloudGroups; no record is no further cloud.
func recordedGroups(status map[string]string) ([]CloudGroup, error) {
	raw := status[KeyCloudGroups]
	if raw == "" {
		return nil, nil
	}
	var out []CloudGroup
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("the status's %s is not a list of cloud groups: %q", KeyCloudGroups, raw)
	}
	for _, g := range out {
		bad := !packName.MatchString(g.Name) || !packName.MatchString(g.Provider)
		for _, u := range g.Units {
			bad = bad || !packName.MatchString(u)
		}
		if bad {
			return nil, fmt.Errorf("the status's %s names a group, a provider or a unit in another form: %q", KeyCloudGroups, raw)
		}
	}
	return out, nil
}

// groupsRecord is the value of KeyCloudGroups for groups: empty when there is
// none, which also takes away the record of an earlier run.
func groupsRecord(groups []CloudGroup) (string, error) {
	if len(groups) == 0 {
		return "", nil
	}
	b, err := json.Marshal(groups)
	return string(b), err
}

// groupsPushed are the recorded groups when they are exactly the groups want,
// and an error that names the first one that is not.
func groupsPushed(status map[string]string, want []CloudGroup) ([]CloudGroup, error) {
	got, err := recordedGroups(status)
	if err != nil {
		return nil, err
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g CloudGroup) bool { return g.Name == w.Name && g.Provider == w.Provider }) {
			return nil, fmt.Errorf("the ownership pivot has not taken over the state of %s", w)
		}
	}
	if len(got) != len(want) {
		return nil, fmt.Errorf("the ownership pivot recorded %d further cloud groups and the Sovereign has %d", len(got), len(want))
	}
	return got, nil
}

// GroupState is one state of a further cloud as state-push left it in the
// Sovereign's bucket.
type GroupState struct {
	Group   CloudGroup
	Unit    string // "" for the group's base state
	Serial  uint64
	Lineage string
}

// TakenOver are the states of the groups want as the pivot's status records
// them: each pushed to the Sovereign's bucket, and each group planned on the
// pushed serial without a refused change. It is an error that names the group
// when one of them is not; the parent is then not asked to let go.
func TakenOver(status map[string]string, want []CloudGroup) ([]GroupState, error) {
	groups, err := groupsPushed(status, want)
	if err != nil {
		return nil, err
	}
	var out []GroupState
	for _, g := range groups {
		for i, t := range g.targets("") {
			serial, err := strconv.ParseUint(status[t.status+"Serial"], 10, 64)
			lineage := status[t.status+"Lineage"]
			if err != nil || lineage == "" || status[subKey(stepPush)] != "done" {
				return nil, fmt.Errorf("the ownership pivot has not recorded the push of the state %s of %s", t.key, g)
			}
			s := GroupState{Group: g, Serial: serial, Lineage: lineage}
			if i > 0 {
				s.Unit = g.Units[i-1]
			}
			out = append(out, s)
		}
		if on := status[g.keyPlanSerial()]; status[subKey(stepPlan)] != "done" || on == "" || on != status[g.status("state")+"Serial"] {
			return nil, fmt.Errorf("the ownership pivot has not planned the state of %s", g)
		}
	}
	return out, nil
}

// groups are the further clouds the kit names.
func (p *pivot) groups() ([]CloudGroup, error) {
	return CloudGroups(p.kit.regions, p.kit.providers, p.kit.self, p.kit.provider)
}

// groupsWithUnits are the groups with the bootstrap units of each one's pack
// at the running revision. The custody bundle must hold a folder for exactly
// these groups: one it lacks is not taken over, and one the kit does not name
// is a cloud nobody would take over.
func (p *pivot) groupsWithUnits(ctx context.Context) ([]CloudGroup, error) {
	groups, err := p.groups()
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for i, g := range groups {
		known[g.Folder(p.kit.deploymentID)] = true
		pack, err := p.groupPack(ctx, g)
		if err != nil {
			return nil, err
		}
		if groups[i].Units, err = packUnits(pack); err != nil {
			return nil, fmt.Errorf("%s: %w", g, err)
		}
	}
	for _, name := range sortedNames(p.custody) {
		folder, _, sub := strings.Cut(name, "/")
		if sub && strings.HasPrefix(folder, p.kit.deploymentID+"~") && !known[folder+"/"] {
			return nil, fmt.Errorf("the custody bundle holds the folder %s of a further cloud, and SOVEREIGN_REGIONS_JSON names none there", folder)
		}
	}
	return groups, nil
}

func sortedNames(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// groupPack is the folder of the bootstrap module of the group's provider in
// the fetched tree.
func (p *pivot) groupPack(ctx context.Context, g CloudGroup) (string, error) {
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return "", err
	}
	pack := filepath.Join(filepath.Dir(dir), g.Provider)
	if st, err := os.Stat(filepath.Join(pack, "main.tf")); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("the tree of revision %s holds no bootstrap module infra/providers/%s/main.tf for %s", p.kit.revision, g.Provider, g)
	}
	return pack, nil
}

// groupKey is the cloud key a group is planned with. boot is the key the cloud
// was created with (createdWith), and the own key when no place holds that one
// any more. own is the key at the Sovereign's own path of that provider when
// one is there, as the owner may have written it, and boot when the path is
// empty (held is then false). A key is whole when it has every part the pack's
// profile requires. A value there that is no whole key is an error: the run
// writes over nothing.
func (p *pivot) groupKey(ctx context.Context, g CloudGroup, pack string, raw []byte) (boot, own map[string]string, held bool, err error) {
	if boot, err = p.createdWith(ctx, g, pack, raw); err != nil {
		return nil, nil, false, err
	}
	own, held, err = p.storedKey(ctx, g.Provider, pack)
	if err != nil {
		return nil, nil, false, err
	}
	fields, err := profileCredentials(pack)
	if err != nil {
		return nil, nil, false, err
	}
	if lacks := keyLacks(g.Provider, fields, boot); lacks != "" {
		if !held {
			return nil, nil, false, fmt.Errorf("no place holds a whole cloud key of the %s pack: not its variables, not the Secret %s of its first region, not %s/%s; the key the cloud was created with lacks %s", g.Provider, bringUpSecret, kvMount, OwnKeyPath(g.Provider), lacks)
		}
		return own, own, true, nil
	}
	if !held {
		return boot, boot, false, nil
	}
	for _, field := range sortedKeys(boot) {
		if own[field] == "" {
			return nil, nil, false, fmt.Errorf("the key at %s/%s lacks the credential %s of the key the cloud was created with", kvMount, OwnKeyPath(g.Provider), field)
		}
	}
	return boot, own, true, nil
}

// storedKey reads the key at the Sovereign's own path of the provider; held is
// false when the path holds no value. pack names the parts of a whole key.
func (p *pivot) storedKey(ctx context.Context, provider, pack string) (creds map[string]string, held bool, err error) {
	path := OwnKeyPath(provider)
	rec, err := p.kv.get(ctx, path)
	if err != nil {
		return nil, false, fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	if rec == nil {
		return nil, false, nil
	}
	raw, _ := rec["credentials"].(map[string]interface{})
	creds = map[string]string{}
	for k, v := range raw {
		s, _ := v.(string)
		creds[k] = strings.TrimSpace(s)
	}
	p.red.add(values(creds)...)
	fields, err := profileCredentials(pack)
	if err != nil {
		return nil, false, err
	}
	if lacks := keyLacks(provider, fields, creds); lacks != "" {
		return nil, true, fmt.Errorf("%s/%s holds a value that is no whole cloud key: it lacks %s", kvMount, path, lacks)
	}
	return creds, true, nil
}

// workingKey is the key of boot and own (groupKey) that the group's cloud
// accepts: the one at the Sovereign's own path, and when the cloud refuses that
// one the key it was created with, which then takes its place (held is false,
// dead the cloud's words). When the cloud refuses both the step fails and the
// request names this provider, so that the route takes another key for it. No
// step asks anyone to write into the store.
func (p *pivot) workingKey(ctx context.Context, g CloudGroup, vars []byte, boot, own map[string]string, held bool) (key map[string]string, kept bool, dead string, err error) {
	name := "the key the cloud was created with"
	if held {
		name = "the key at " + kvMount + "/" + OwnKeyPath(g.Provider)
	}
	_, err = p.probeOf(ctx, g.Provider, vars, own, name)
	if err == nil {
		return own, held, "", nil
	}
	if dead = refusal(err); dead == "" {
		return nil, false, "", err
	}
	if held && !maps.Equal(own, boot) {
		if _, err = p.probeOf(ctx, g.Provider, vars, boot, "the key the cloud was created with"); err == nil {
			return boot, false, dead, nil
		}
		words := refusal(err)
		if words == "" {
			return nil, false, "", err
		}
		dead += "; and " + words
	}
	return nil, false, "", &ownerwait.KeyRefused{Provider: g.Provider, Fields: sortedKeys(boot), Err: errors.New(dead)}
}

// planGroup is the plan gate of one further cloud: the bootstrap module of its
// pack at the running revision, with the variables and on the state of its own
// run and with its own key. After a plan that passes, the Sovereign keeps what
// the cloud needs from then on: its key and the variables of each of its runs.
// Once parent-release has closed the parent's access on the cloud, the
// variables open nothing for the parent (asClosed).
//
// The key gets no mark: the kit says of the first cloud's key only whether
// something else uses it, so this one counts as shared and nothing ends it.
func (p *pivot) planGroup(ctx context.Context, g CloudGroup, facts map[string]string) (string, error) {
	pack, err := p.groupPack(ctx, g)
	if err != nil {
		return "", err
	}
	raw, err := p.custodyFile(ctx, g.Folder(p.kit.deploymentID)+varsName)
	if err != nil {
		return "", err
	}
	p.red.add(secretLeaves(raw)...)
	boot, own, held, err := p.groupKey(ctx, g, pack, raw)
	if err != nil {
		return "", err
	}
	own, held, dead, err := p.workingKey(ctx, g, raw, boot, own, held)
	if err != nil {
		return "", err
	}
	vars, err := placeKey(ctx, p.groupPlace(g, pack, pack), raw, boot, own)
	if err != nil {
		return "", err
	}
	if vars, err = p.asClosed(&g, vars); err != nil {
		return "", err
	}
	inputs := map[string][]byte{g.BaseName(): vars}
	var notes []string
	for _, u := range g.Units {
		raw, err := p.custodyFile(ctx, g.Folder(p.kit.deploymentID)+"tofu-state/"+u+"/"+varsName)
		if err != nil {
			return "", fmt.Errorf("the variables of the bootstrap unit %s: %w", u, err)
		}
		p.red.add(secretLeaves(raw)...)
		at := p.groupPlace(g, pack, filepath.Join(pack, "day2", u))
		unit, err := placeKey(ctx, at, raw, boot, own)
		if err != nil {
			return "", err
		}
		if inputs[g.UnitName(u)], err = p.asClosed(&g, unit); err != nil {
			return "", err
		}
		moved, err := movedPlaces(at, u, raw, inputs[g.UnitName(u)])
		if err != nil {
			return "", err
		}
		notes = append(notes, moved...)
	}
	serial := p.status[g.status("state")+"Serial"]
	base := g.targets(p.kit.deploymentID)[0]
	if err := p.initModule(ctx, pack, base.key, "variables-"+g.Name+".json", vars); err != nil {
		return "", err
	}
	summary, err := p.planModule(ctx, pack, serial)
	if err != nil {
		return "", err
	}
	if dead != "" {
		if err := p.setAsideOf(ctx, g.Provider, sortedKeys(boot), dead); err != nil {
			return "", err
		}
	}
	if !held {
		rec := map[string]interface{}{"credentials": own, "mode": "supplied", fieldOrigin: originCreation, "storedAt": p.d.now().UTC().Format(storedLayout)}
		if err := p.kv.put(ctx, OwnKeyPath(g.Provider), rec); err != nil {
			return "", fmt.Errorf("write its key to %s/%s: %w", kvMount, OwnKeyPath(g.Provider), err)
		}
	}
	for _, name := range sortedNames(inputs) {
		if err := p.keepInputs(ctx, name, inputs[name]); err != nil {
			return "", err
		}
	}
	facts[g.keyPlanSerial()] = serial
	facts[g.keyPlanSummary()] = summary
	facts[g.keyPlanKey()] = cloudkey.Fingerprint(g.Provider, own)
	ev := g.String() + " passed: " + summary
	if dead != "" {
		ev += "; " + dead + "; the key the cloud was created with took its place"
	}
	return withNotes(ev, notes), nil
}

// keepInputs stores the variables of the bootstrap run name; a record that
// holds them is left as it is.
func (p *pivot) keepInputs(ctx context.Context, name string, vars []byte) error {
	path := GroupInputsPath(name)
	rec, err := p.kv.get(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	if held, _ := rec["variables"].(string); bytes.Equal([]byte(held), vars) {
		return nil
	}
	if err := p.kv.put(ctx, path, map[string]interface{}{"variables": string(vars), "deploymentId": p.kit.deploymentID}); err != nil {
		return fmt.Errorf("write its variables to %s/%s: %w", kvMount, path, err)
	}
	return nil
}

// groupPlansHold tells whether the plan of every further cloud still stands: on
// the pushed serial, with the key at the Sovereign's own path, and with the
// variables of each run kept. While a request for a key stands the cloud is
// asked again whether it accepts that key.
func (p *pivot) groupPlansHold(ctx context.Context) (bool, string, error) {
	want, err := p.groups()
	if err != nil {
		return false, err.Error(), nil
	}
	groups, err := groupsPushed(p.status, want)
	if err != nil {
		return false, err.Error(), nil
	}
	ev := ""
	for _, g := range groups {
		serial := p.status[g.status("state")+"Serial"]
		if s := p.status[g.keyPlanSerial()]; s == "" || s != serial {
			return false, fmt.Sprintf("the plan of %s was made on serial %q of its state and the pushed serial is %q", g, s, serial), nil
		}
		pack, err := p.groupPack(ctx, g)
		if err != nil {
			return false, "", err
		}
		creds, held, err := p.storedKey(ctx, g.Provider, pack)
		if err != nil {
			return false, "", err
		}
		if !held || cloudkey.Fingerprint(g.Provider, creds) != p.status[g.keyPlanKey()] {
			return false, "the plan of " + g.String() + " was not made with the key at " + kvMount + "/" + OwnKeyPath(g.Provider), nil
		}
		if p.status[ownerwait.KeyRequest] != "" {
			vars, err := p.custodyFile(ctx, g.Folder(p.kit.deploymentID)+varsName)
			if err != nil {
				return false, "", err
			}
			if _, err := p.probeOf(ctx, g.Provider, vars, creds, "the key at "+kvMount+"/"+OwnKeyPath(g.Provider)); err != nil {
				if words := refusal(err); words != "" {
					return false, words, nil
				}
				return false, "", err
			}
		}
		names := []string{g.BaseName()}
		for _, u := range g.Units {
			names = append(names, g.UnitName(u))
		}
		for _, name := range names {
			rec, err := p.kv.get(ctx, GroupInputsPath(name))
			if err != nil {
				return false, "", fmt.Errorf("read %s/%s: %w", kvMount, GroupInputsPath(name), err)
			}
			if held, _ := rec["variables"].(string); held == "" {
				return false, kvMount + "/" + GroupInputsPath(name) + " holds no variables of " + g.String(), nil
			}
		}
		ev += "; " + g.String() + ": " + p.status[g.keyPlanSummary()]
	}
	return true, ev, nil
}
