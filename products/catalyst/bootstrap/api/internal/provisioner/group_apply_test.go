package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// TestOneGroupRecording_MatchesBase holds the one-provider path to the base:
// every shape, provisioned and destroyed through the recording runner, runs
// the same tofu commands in the same folders with the same variables
// documents, events, Result and errors as the engine did before it
// provisioned per provider group. The destroy half of each case runs with the
// document its own create wrote.
func TestOneGroupRecording_MatchesBase(t *testing.T) {
	want, err := os.ReadFile(oneGroupRecordingFile)
	if err != nil {
		t.Fatal(err)
	}
	rec := recordOneGroup(t, func(t *testing.T, work string, outputs []byte) (*Provisioner, func() []rawCommand) {
		runner := &recordingRunner{outputs: func(string) []byte { return outputs }}
		p := &Provisioner{WorkDir: work, ModulePath: filepath.Join(ProvidersDir, "hetzner"), tofu: runner}
		return p, runner.recorded
	})
	got, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if !bytes.Equal(got, want) {
		var base oneGroupRecording
		if err := json.Unmarshal(want, &base); err != nil {
			t.Fatal(err)
		}
		for name, run := range rec.Cases {
			b, _ := json.Marshal(base.Cases[name])
			g, _ := json.Marshal(run)
			if !bytes.Equal(b, g) {
				t.Errorf("case %s drifted from the base:\n got %s\nwant %s", name, g, b)
				for i, c := range run.Commands {
					if i >= len(base.Cases[name].Commands) || base.Cases[name].Commands[i].Doc != c.Doc {
						t.Errorf("case %s command %d (%s) wrote the variables document %s:\n%s", name, i, c.Args, c.Doc, rec.docs[c.Doc])
					}
				}
			}
		}
		t.Fatalf("the one-group path drifted from %s (%d bytes, want %d)", oneGroupRecordingFile, len(got), len(want))
	}
}

// recordingRunner is a tofuRunner that runs nothing: it records each command
// with its folder and the folder's variables document, leaves
// oneGroupFakeState at every apply, prints the documents outputs and show
// give for `tofu output` and `tofu show`, and fails a command fail names.
type recordingRunner struct {
	mu       sync.Mutex
	commands []rawCommand
	outputs  func(dir string) []byte
	show     func(dir string) []byte
	fail     func(dir string, args []string) error
}

func (r *recordingRunner) record(dir string, args []string) error {
	c := rawCommand{dir: dir, args: slices.Clone(args)}
	if doc, err := os.ReadFile(filepath.Clean(filepath.Join(dir, tfvarsFile))); err == nil {
		c.doc = doc
	}
	r.mu.Lock()
	r.commands = append(r.commands, c)
	r.mu.Unlock()
	if r.fail != nil {
		return r.fail(dir, args)
	}
	return nil
}

func (r *recordingRunner) Run(_ context.Context, dir string, args []string, _ func(string, string, string)) error {
	if err := r.record(dir, args); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "apply" {
		return os.WriteFile(filepath.Join(dir, stateFile), []byte(oneGroupFakeState), 0o600)
	}
	return nil
}

func (r *recordingRunner) Output(_ context.Context, dir string, args []string) ([]byte, error) {
	if err := r.record(dir, args); err != nil {
		return nil, err
	}
	switch {
	case len(args) > 0 && args[0] == "output" && r.outputs != nil:
		return r.outputs(dir), nil
	case len(args) > 0 && args[0] == "show" && r.show != nil:
		return r.show(dir), nil
	}
	return []byte("{}"), nil
}

// recorded returns the commands the runner saw, in order.
func (r *recordingRunner) recorded() []rawCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.commands)
}

// oneGroupRecordingFile is the recording of the engine before it provisioned
// per provider group (the engine at the base of this change):
// each one-provider shape provisioned and then destroyed, with every tofu
// command, the folder it ran in and the sha256 of that folder's variables
// document.
const oneGroupRecordingFile = "testdata/one-group-recording.json"

// rawCommand is one tofu command as a runner saw it: the folder it ran in,
// its arguments and the variables document of that folder when it ran (nil
// when the folder had none).
type rawCommand struct {
	dir  string
	args []string
	doc  []byte
}

// recordedCommand is a rawCommand of the recording: the folder relative to
// the Provisioner's WorkDir, the arguments, and the sha256 of the variables
// document ("-" when the folder had none).
type recordedCommand struct {
	Dir  string `json:"dir"`
	Args string `json:"args"`
	Doc  string `json:"doc"`
}

// recordedRun is one case of the recording: the tofu commands of the
// Provision and of the Destroy that follows, their events, the Result and the
// two errors, each with the WorkDir written as <work>.
type recordedRun struct {
	Commands       []recordedCommand `json:"commands"`
	Events         []string          `json:"events"`
	Result         json.RawMessage   `json:"result"`
	ProvisionError string            `json:"provisionError"`
	DestroyError   string            `json:"destroyError"`
}

// oneGroupRecording is the whole recording. A variables document is held by
// the sha256 of its bytes as written (the WorkDir written as <work>), so the
// comparison stays byte for byte; the text itself is not committed, because
// the documents carry the deployment's registry and region values and the
// installation-literals guard admits no new file that holds them. docs keeps
// the text of this run's documents, by sha256, to print a drifted one.
type oneGroupRecording struct {
	Cases map[string]recordedRun `json:"cases"`
	docs  map[string][]byte
}

// oneGroupCase is one shape of the recording: the request, the outputs the
// module reports after its apply, and the request of the destroy that follows.
type oneGroupCase struct {
	build   func() Request
	outputs map[string]any
	destroy func(Request) Request
}

// oneGroupCases are the shapes of oneProviderShapes, plus a two-region run of
// which one region did not materialise (a partial failure) and a wipe whose
// request lost the regions (the variables document of the run is kept).
func oneGroupCases() map[string]oneGroupCase {
	shapes := oneProviderShapes()
	same := func(r Request) Request { return r }
	with := func(perRegion map[string]string) map[string]any {
		out := map[string]any{"control_plane_ip": "192.0.2.10", "load_balancer_ip": "192.0.2.20", "console_load_balancer_ip": "192.0.2.30"}
		out["control_plane_ips_per_region"] = maps.Clone(perRegion)
		return out
	}
	both := map[string]string{"zone-tag-a": "192.0.2.10", "zone-tag-b": "192.0.2.11"}
	return map[string]oneGroupCase{
		"singular":                {shapes["singular"], with(map[string]string{"primary": "192.0.2.10"}), same},
		"one-region":              {shapes["one-region"], with(map[string]string{"primary": "192.0.2.10"}), same},
		"two-regions":             {shapes["two-regions"], with(both), same},
		"two-regions-one-missing": {shapes["two-regions"], with(map[string]string{"zone-tag-a": "192.0.2.10"}), same},
		"two-regions-wipe-without-regions": {shapes["two-regions"], with(both), func(r Request) Request {
			r.Regions = nil
			return r
		}},
		"secondary-layout": {shapes["secondary-layout"], with(map[string]string{"primary": "192.0.2.10", "fsn1-dataplane": "192.0.2.11"}), same},
	}
}

// oneGroupFakeState is the state a recording's tofu leaves in its folder at
// every apply: the facts a bootstrap unit reads (output day2_facts), so a
// pack with units runs them and the destroy finds their state.
const oneGroupFakeState = `{"version":4,"outputs":{"day2_facts":{"value":{"huawei_access_key":"fact-access","huawei_project_id":"fact-project","huawei_secret_key":"fact-secret","security_group_ids_json":"[\"sg-fact\"]"}}}}`

// tofuOutputDocument is the document `tofu output -json` prints for values.
func tofuOutputDocument(t *testing.T, values map[string]any) []byte {
	t.Helper()
	doc := map[string]any{}
	for k, v := range values {
		doc[k] = map[string]any{"value": v, "sensitive": false}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// recordOneGroup provisions, then destroys, each case with the Provisioner
// newProvisioner returns for the case's WorkDir and output document; the
// function it returns gives the tofu commands that Provisioner ran.
func recordOneGroup(t *testing.T, newProvisioner func(t *testing.T, work string, outputs []byte) (*Provisioner, func() []rawCommand)) oneGroupRecording {
	t.Helper()
	groupsFixedEnv(t)
	// A cloud whose credentials carry no region names it per entry; the double
	// must not blank it, because no create writes a region without its name.
	withDouble(t, func(spec *providers.ProvisionSpec) {
		if spec.Creds.Get("region") != "" {
			oneCloudRegion(spec)
		}
	}, echoAdapterSpec)
	rec := oneGroupRecording{Cases: map[string]recordedRun{}, docs: map[string][]byte{}}
	for name, c := range oneGroupCases() {
		work := t.TempDir()
		resolved, err := filepath.EvalSymlinks(work)
		if err != nil {
			t.Fatal(err)
		}
		norm := func(s string) string {
			return strings.ReplaceAll(strings.ReplaceAll(s, resolved, "<work>"), work, "<work>")
		}
		p, commands := newProvisioner(t, work, tofuOutputDocument(t, c.outputs))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		events := make(chan Event, 4096)
		result, perr := p.Provision(ctx, c.build(), events)
		derr := p.Destroy(ctx, c.destroy(c.build()), events)
		cancel()
		close(events)
		run := recordedRun{Events: []string{}, Commands: []recordedCommand{}}
		if perr != nil {
			run.ProvisionError = norm(perr.Error())
		}
		if derr != nil {
			run.DestroyError = norm(derr.Error())
		}
		for e := range events {
			run.Events = append(run.Events, norm(e.Phase+"|"+e.Level+"|"+e.Message))
		}
		rj, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		run.Result = json.RawMessage(norm(string(rj)))
		for _, cmd := range commands() {
			rc := recordedCommand{Dir: norm(cmd.dir), Args: strings.Join(cmd.args, " "), Doc: "-"}
			if cmd.doc != nil {
				doc := []byte(norm(string(cmd.doc)))
				if !json.Valid(doc) {
					t.Fatalf("%s: the variables document of %q is no JSON", name, rc.Args)
				}
				rc.Doc = sha(doc)
				rec.docs[rc.Doc] = doc
			}
			run.Commands = append(run.Commands, rc)
		}
		rec.Cases[name] = run
	}
	return rec
}

// The two-group tests: a deployment of two providers, provider group A (the
// first, the home group, one region zone-tag-a) and group B (one region fsn1),
// provisioned through the port double and the recording runner, with no cloud
// and no binary.

// loadedAValue and loadedBValue are the credentials each provider was loaded
// with at New() (Provisioner.OperatorCredentials), one key per provider, so a
// value that reaches the other group is seen.
const (
	loadedAValue = "LOADED-A-VALUE"
	loadedBValue = "LOADED-B-VALUE"
)

// peerRulesUpdatePlan is the plan `tofu show -json` prints for a peer-rules
// pass that only updates: what the default runner of the fixture prints.
const peerRulesUpdatePlan = `{"format_version":"1.2","resource_changes":[{"address":"module.network.peer_rule","change":{"actions":["update"]}}]}`

// twoGroupFixture is the request of two groups, its Provisioner, the folders
// of the two groups, the outputs each module reports, the credentials the
// adapters were given (by the cloud region of the spec's first region) and
// the events of the runs.
type twoGroupFixture struct {
	t          *testing.T
	p          *Provisioner
	req        Request
	groups     []ProviderGroup
	dirA, dirB string
	outA, outB []byte
	mu         sync.Mutex
	creds      map[string][]map[string]string
	events     []string
}

func newTwoGroupFixture(t *testing.T) *twoGroupFixture {
	t.Helper()
	groupsFixedEnv(t)
	f := &twoGroupFixture{t: t, creds: map[string][]map[string]string{}}
	capture := func(spec providers.ProvisionSpec) {
		key := "-"
		if len(spec.Regions) > 0 {
			key = spec.Regions[0].CloudRegion
		}
		f.mu.Lock()
		f.creds[key] = append(f.creds[key], maps.Clone(spec.Creds.Raw))
		f.mu.Unlock()
	}
	withDouble(t, func(spec *providers.ProvisionSpec) { capture(*spec) }, func(spec providers.ProvisionSpec) (map[string]any, error) {
		capture(spec)
		return echoAdapterSpec(spec)
	})
	req := huaweiValidBase()
	req.SetCredential("region", "eu-test-9")
	req.Regions = []RegionSpec{
		{Provider: "huawei", CloudRegion: "zone-tag-a", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 3},
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2},
	}
	req.CredentialsByProvider = map[string]map[string]string{"hetzner": {"hcloud_token": "TEST-TOKEN-NOT-REAL", "hcloud_project_id": "test-project"}}
	groups := ProviderGroups(&req)
	if len(groups) != 2 {
		t.Fatalf("ProviderGroups: %d groups, want 2", len(groups))
	}
	if err := req.normalizeGroups(groups); err != nil {
		t.Fatalf("normalizeGroups: %v", err)
	}
	own, found, err := ReadParentDocument(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	req.OwnDoc = &OwnDocResult{Own: own, Found: found}
	work := t.TempDir()
	f.p = &Provisioner{
		WorkDir:             work,
		ModulePath:          filepath.Join(ProvidersDir, "hetzner"),
		OperatorCredentials: map[string]map[string]string{"huawei": {"loaded_a_only": loadedAValue}, "hetzner": {"loaded_b_only": loadedBValue}},
	}
	f.p.ownDoc, f.p.ownDocFound = own, found
	f.req, f.groups = req, groups
	f.dirA = filepath.Join(work, req.GroupWorkdirKey(groups[0]))
	f.dirB = filepath.Join(work, req.GroupWorkdirKey(groups[1]))
	f.outA = tofuOutputDocument(t, map[string]any{
		"control_plane_ip": "192.0.2.10", "load_balancer_ip": "192.0.2.20", "console_load_balancer_ip": "192.0.2.30",
		"control_plane_ips_per_region": map[string]string{"zone-tag-a": "192.0.2.10"},
		"network_registry":             `{"regions":[{"code":"zone-tag-a","clusterID":1,"clusterName":"a-zone-tag-a","nodeCIDR":"10.0.0.0/16","podCIDR":"10.240.0.0/16","serviceCIDR":"10.96.0.0/16","edgeAddress":"192.0.2.20/32","egressAddresses":["192.0.2.21/32"],"meshEndpoint":{"ips":["192.0.2.22/32"],"port":2379}}],"mtu":1450,"podSupernet":"10.240.0.0/12"}`,
	})
	f.outB = tofuOutputDocument(t, map[string]any{
		"control_plane_ip": "198.51.100.40", "load_balancer_ip": "198.51.100.50", "console_load_balancer_ip": "198.51.100.60",
		"control_plane_ips_per_region": map[string]string{"fsn1": "198.51.100.40"},
		"network_registry":             `{"regions":[{"code":"fsn1","clusterID":2,"clusterName":"b-fsn1","nodeCIDR":"10.1.0.0/16","podCIDR":"10.241.0.0/16","serviceCIDR":"10.97.0.0/16","edgeAddress":"198.51.100.50/32","egressAddresses":["198.51.100.51/32"],"meshEndpoint":{"ips":["198.51.100.52/32"],"port":2379}}],"mtu":1400,"podSupernet":"10.240.0.0/12"}`,
	})
	return f
}

// outputs is what `tofu output -json` prints in dir: the outputs of the group
// whose folder dir is or is in.
func (f *twoGroupFixture) outputs(dir string) []byte {
	switch {
	case inDir(dir, f.dirB):
		return f.outB
	case inDir(dir, f.dirA):
		return f.outA
	}
	return []byte("{}")
}

// runner is a recording runner with the fixture's outputs, show (the
// update-only plan when nil) and fail.
func (f *twoGroupFixture) runner(show func(dir string) []byte, fail func(dir string, args []string) error) *recordingRunner {
	if show == nil {
		show = func(string) []byte { return []byte(peerRulesUpdatePlan) }
	}
	return &recordingRunner{outputs: f.outputs, show: show, fail: fail}
}

// provision runs provisionGroups (Validate refuses a request of two providers
// until the last step of the repair lifts it) with runner as its tofu, and
// returns what Provision returns of it: the partial failure with its Result,
// else the Result fields the tests read, from the merged outputs (the primary,
// the regions materialised as Provision detects them) and the groups' status.
func (f *twoGroupFixture) provision(runner *recordingRunner) (*Result, error) {
	f.p.tofu = runner
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _, statuses, err := f.p.provisionGroups(ctx, f.req, f.groups, func(phase, level, msg string) {
		f.mu.Lock()
		f.events = append(f.events, phase+"|"+level+"|"+msg)
		f.mu.Unlock()
	})
	if err != nil {
		var partial *PartialRegionMaterialisationError
		if errors.As(err, &partial) {
			return partial.Result, err
		}
		return nil, err
	}
	materialised, _ := detectPartialRegionMaterialisation(f.req.Regions, normalisePerRegionKeys(f.req.Regions, out.ControlPlaneIPsPerRegion))
	return &Result{ControlPlaneIP: out.ControlPlaneIP, MaterializedRegions: materialised, Groups: statuses}, nil
}

// groupOf names the group whose folder dir is or is in: "A", "B", or
// "?:<dir>" for a folder of neither.
func (f *twoGroupFixture) groupOf(dir string) string {
	switch {
	case inDir(dir, f.dirB):
		return "B"
	case inDir(dir, f.dirA):
		return "A"
	}
	return "?:" + dir
}

// sequence is the groups the commands ran in, one entry per run of
// consecutive commands of the same group.
func (f *twoGroupFixture) sequence(cmds []rawCommand) []string {
	var seq []string
	for _, c := range cmds {
		if g := f.groupOf(c.dir); len(seq) == 0 || seq[len(seq)-1] != g {
			seq = append(seq, g)
		}
	}
	return seq
}

// inDir reports whether dir is base or a folder inside it.
func inDir(dir, base string) bool {
	return dir == base || strings.HasPrefix(dir, base+string(filepath.Separator))
}

// lastIndexFunc is the index of the last element of s that f holds for, or -1.
func lastIndexFunc[T any](s []T, f func(T) bool) int {
	for i := len(s) - 1; i >= 0; i-- {
		if f(s[i]) {
			return i
		}
	}
	return -1
}

// verb is the tofu subcommand of c.
func verb(c rawCommand) string {
	if len(c.args) == 0 {
		return ""
	}
	return c.args[0]
}

// lastCommand is the last command of cmds that ran in exactly dir with the
// subcommand v, or nil.
func lastCommand(cmds []rawCommand, dir, v string) *rawCommand {
	i := lastIndexFunc(cmds, func(c rawCommand) bool { return c.dir == dir && verb(c) == v })
	if i < 0 {
		return nil
	}
	return &cmds[i]
}

// decodeDoc decodes a variables document, numbers kept as written.
func decodeDoc(t *testing.T, b []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	doc := map[string]any{}
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("variables document is no JSON: %v", err)
	}
	return doc
}

// firstRegion is regions[0] of a variables document.
func firstRegion(t *testing.T, label string, doc map[string]any) map[string]any {
	t.Helper()
	regions, ok := doc["regions"].([]any)
	if !ok || len(regions) == 0 {
		t.Fatalf("%s: regions = %v", label, doc["regions"])
	}
	r, ok := regions[0].(map[string]any)
	if !ok {
		t.Fatalf("%s: regions[0] = %v", label, regions[0])
	}
	return r
}

// checkPeers holds raw, the value of peer_registry_json, to one peer of the
// region code with exactly one edge, one egress and one mesh address.
// checkSovereignRegions holds the regions_total_json of a group's variables
// document against want, both compared as decoded JSON.
func checkSovereignRegions(t *testing.T, label string, raw any, want string) {
	t.Helper()
	got, ok := raw.(string)
	if !ok || got == "" {
		t.Errorf("%s: regions_total_json = %v, want every region of the Sovereign", label, raw)
		return
	}
	var gotList, wantList any
	if err := json.Unmarshal([]byte(got), &gotList); err != nil {
		t.Errorf("%s: regions_total_json is not JSON: %v (%s)", label, err, got)
		return
	}
	if err := json.Unmarshal([]byte(want), &wantList); err != nil {
		t.Fatalf("%s: the wanted list is not JSON: %v", label, err)
	}
	if !reflect.DeepEqual(gotList, wantList) {
		t.Errorf("%s: regions_total_json =\n%s\nwant\n%s", label, got, want)
	}
}

func checkPeers(t *testing.T, label string, raw any, code, edge, egress, mesh string) {
	t.Helper()
	s, ok := raw.(string)
	if !ok {
		t.Errorf("%s: peer_registry_json is %T (%v), not a string", label, raw, raw)
		return
	}
	var peers []map[string]any
	if err := json.Unmarshal([]byte(s), &peers); err != nil {
		t.Errorf("%s: peer_registry_json %q is no JSON list: %v", label, s, err)
		return
	}
	if len(peers) != 1 {
		t.Errorf("%s: %d peers (%s), want 1", label, len(peers), s)
		return
	}
	endpoint, _ := peers[0]["meshEndpoint"].(map[string]any)
	got := []any{peers[0]["code"], peers[0]["edgeAddress"], peers[0]["egressAddresses"], endpoint["ips"]}
	want := []any{code, edge, []any{egress}, []any{mesh}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: peer [code edge egress mesh] = %v, want %v", label, got, want)
	}
}

// snapshotDir is every entry under dir: a link its target, a file the sha256
// of its bytes, a folder "dir".
func snapshotDir(dir string) (map[string]string, error) {
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			snap[rel] = "link:" + target
		case d.IsDir():
			snap[rel] = "dir"
		default:
			b, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				return err
			}
			snap[rel] = sha(b)
		}
		return nil
	})
	return snap, err
}

// noDestroy fails t when any command destroyed anything.
func noDestroy(t *testing.T, cmds []rawCommand) {
	t.Helper()
	for _, c := range cmds {
		if verb(c) == "destroy" {
			t.Errorf("a destroy ran in %s: nothing is destroyed automatically", c.dir)
		}
	}
}

// TestProvisionGroups_FirstSecondFirstAgain: the first group, then the second,
// then the first again for the peer rules only; each variables document
// carries each region's global position and the total, the peers are the
// other group's published addresses (one each) and the merged primary is the
// first group's control-plane address.
func TestProvisionGroups_FirstSecondFirstAgain(t *testing.T) {
	f := newTwoGroupFixture(t)
	runner := f.runner(nil, nil)
	result, err := f.provision(runner)
	if err != nil {
		t.Fatalf("provisionGroups: %v", err)
	}
	cmds := runner.recorded()
	if seq := f.sequence(cmds); !slices.Equal(seq, []string{"A", "B", "A"}) {
		t.Fatalf("groups in order %v, want [A B A]", seq)
	}
	isB := func(c rawCommand) bool { return f.groupOf(c.dir) == "B" }
	firstB, lastB := slices.IndexFunc(cmds, isB), lastIndexFunc(cmds, isB)
	a1, b, a2 := cmds[:firstB], cmds[firstB:lastB+1], cmds[lastB+1:]

	var verbs []string
	for _, c := range a2 {
		if c.dir != f.dirA {
			t.Errorf("the peer-rules pass ran %q in %s, not in the first group's folder", c.args, c.dir)
		}
		verbs = append(verbs, verb(c))
	}
	inits := 0
	for inits < len(verbs) && verbs[inits] == "init" {
		inits++
	}
	if inits == 0 || !slices.Equal(verbs[inits:], []string{"plan", "show", "apply"}) {
		t.Fatalf("the peer-rules pass ran %v, want init, plan, show, apply", verbs)
	}
	plan, show, apply := a2[inits], a2[inits+1], a2[inits+2]
	if !slices.Contains(plan.args, "-out=tfplan") || show.args[len(show.args)-1] != "tfplan" || apply.args[len(apply.args)-1] != "tfplan" {
		t.Errorf("the peer-rules pass does not apply the plan it showed: plan %q, show %q, apply %q", plan.args, show.args, apply.args)
	}

	applyA1, applyB := lastCommand(a1, f.dirA, "apply"), lastCommand(b, f.dirB, "apply")
	if applyA1 == nil || applyB == nil {
		t.Fatalf("an apply is missing: first group %v, second group %v", applyA1 != nil, applyB != nil)
	}
	docA1, docB, docA2 := decodeDoc(t, applyA1.doc), decodeDoc(t, applyB.doc), decodeDoc(t, plan.doc)

	// The peer-rules pass plans the first group's module with nothing changed
	// but its peers.
	peersA1, peersA2 := docA1["peer_registry_json"], docA2["peer_registry_json"]
	delete(docA1, "peer_registry_json")
	delete(docA2, "peer_registry_json")
	if !reflect.DeepEqual(docA1, docA2) {
		t.Errorf("the peer-rules pass changed more than peer_registry_json in the first group's variables")
	}
	if peersA1 != "" {
		t.Errorf("first group, first pass: peer_registry_json = %v, want \"\" (no group before it)", peersA1)
	}
	checkPeers(t, "second group", docB["peer_registry_json"], "zone-tag-a", "192.0.2.20", "192.0.2.21", "192.0.2.22")
	checkPeers(t, "first group, peer-rules pass", peersA2, "fsn1", "198.51.100.50", "198.51.100.51", "198.51.100.52")

	for _, c := range []struct {
		label       string
		doc         map[string]any
		index, role string
	}{{"first group", docA1, "0", "primary"}, {"second group", docB, "1", "secondary"}} {
		if got := fmt.Sprint(c.doc["region_count_total"]); got != "2" {
			t.Errorf("%s: region_count_total = %s, want 2", c.label, got)
		}
		r := firstRegion(t, c.label, c.doc)
		if fmt.Sprint(r["index"]) != c.index || fmt.Sprint(r["role"]) != c.role {
			t.Errorf("%s: regions[0] index %v role %v, want %s %s", c.label, r["index"], r["role"], c.index, c.role)
		}
		// Every group is told every region of the Sovereign, in the order of
		// their positions and with the label each module derives: a pack of one
		// region of a pair takes the primary and the replica label, the region
		// list of the first boot and the database peer from this list alone.
		checkSovereignRegions(t, c.label, c.doc["regions_total_json"], `[
			{"provider":"huawei","cloudRegion":"hw-zone-tag-a-rtz-prod","controlPlaneSize":"s7n.large.4","workerSize":"m7n.xlarge.8","workerCount":3},
			{"provider":"hetzner","cloudRegion":"hz-fsn-rtz-prod","controlPlaneSize":"cx42","workerSize":"cx32","workerCount":2}]`)
	}

	if result.ControlPlaneIP != "192.0.2.10" {
		t.Errorf("merged primary = %q, want the first group's control-plane address 192.0.2.10", result.ControlPlaneIP)
	}
	materialised := slices.Sorted(slices.Values(result.MaterializedRegions))
	if !slices.Equal(materialised, []string{"fsn1", "zone-tag-a"}) {
		t.Errorf("materialised regions = %v, want both", result.MaterializedRegions)
	}
	if len(result.Groups) != 2 {
		t.Fatalf("result groups = %+v, want 2", result.Groups)
	}
	for i, g := range result.Groups {
		if !g.Applied || !g.PeerRulesApplied || g.Error != "" {
			t.Errorf("group %d status = %+v, want applied with its peer rules", i, g)
		}
	}
	noDestroy(t, cmds)
}

// TestProvisionGroups_PeerPassRefusesAReplacingPlan: a peer-rules plan that
// deletes or replaces anything is refused before it is applied, and recorded
// on the first group.
func TestProvisionGroups_PeerPassRefusesAReplacingPlan(t *testing.T) {
	f := newTwoGroupFixture(t)
	runner := f.runner(func(string) []byte {
		return []byte(`{"format_version":"1.2","resource_changes":[{"address":"module.network.peer_rule","change":{"actions":["delete","create"]}}]}`)
	}, nil)
	_, err := f.provision(runner)
	var partial *PartialRegionMaterialisationError
	if !errors.As(err, &partial) || !strings.Contains(err.Error(), "deletes or replaces") {
		t.Fatalf("provisionGroups: err = %v, want the replacing plan refused as a partial failure", err)
	}
	cmds := runner.recorded()
	shown := lastIndexFunc(cmds, func(c rawCommand) bool { return c.dir == f.dirA && verb(c) == "show" })
	if shown < 0 {
		t.Fatal("the peer-rules plan was never shown")
	}
	for _, c := range cmds[shown+1:] {
		if verb(c) == "apply" {
			t.Errorf("an apply ran in %s after the replacing plan was shown", c.dir)
		}
	}
	noDestroy(t, cmds)
	if partial.Result == nil || len(partial.Result.Groups) != 2 {
		t.Fatalf("partial result = %+v, want the two groups' status", partial.Result)
	}
	if g := partial.Result.Groups[0]; !g.Applied || g.PeerRulesApplied || g.Error == "" {
		t.Errorf("first group status = %+v, want applied, peer rules not applied, the refusal recorded", g)
	}
}

// TestProvisionGroups_SecondGroupFailsFirstKept: the second group fails; the
// first group's folder and state are untouched, nothing is destroyed and the
// failure is a partial failure naming the group.
func TestProvisionGroups_SecondGroupFailsFirstKept(t *testing.T) {
	f := newTwoGroupFixture(t)
	var before map[string]string
	var snapErr error
	runner := f.runner(nil, func(dir string, args []string) error {
		if inDir(dir, f.dirB) && before == nil && snapErr == nil {
			before, snapErr = snapshotDir(f.dirA)
		}
		if dir == f.dirB && len(args) > 0 && args[0] == "apply" {
			return errors.New("simulated failure of the second group's apply")
		}
		return nil
	})
	result, err := f.provision(runner)
	var partial *PartialRegionMaterialisationError
	if !errors.As(err, &partial) || !strings.Contains(err.Error(), "provider group 1 (hetzner") {
		t.Fatalf("provisionGroups: err = %v, want a partial failure naming provider group 1", err)
	}
	if snapErr != nil || len(before) == 0 {
		t.Fatalf("first group's folder before the second group: %v (%d entries)", snapErr, len(before))
	}
	after, err := snapshotDir(f.dirA)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before, after) {
		t.Errorf("the first group's folder changed after the second group failed:\nbefore %v\n after %v", before, after)
	}
	if _, ok := after[stateFile]; !ok {
		t.Errorf("the first group's state is gone: %v", after)
	}
	if !slices.Equal(partial.MissingRegions, []string{"fsn1"}) || !slices.Equal(partial.MaterializedRegions, []string{"zone-tag-a"}) {
		t.Errorf("missing %v materialised %v, want [fsn1] [zone-tag-a]", partial.MissingRegions, partial.MaterializedRegions)
	}
	if result == nil || len(result.Groups) != 2 {
		t.Fatalf("result = %+v, want the two groups' status", result)
	}
	if g := result.Groups[1]; g.Applied || g.Error == "" {
		t.Errorf("second group status = %+v, want not applied with its error", g)
	}
	if !result.Groups[0].Applied {
		t.Errorf("first group status = %+v, want applied", result.Groups[0])
	}
	noDestroy(t, runner.recorded())
}

// TestProvisionGroups_RetryContinuesWithTheSecondGroup: a retry after the
// second group failed reads the first group's outputs and applies nothing
// there, then applies the second group.
func TestProvisionGroups_RetryContinuesWithTheSecondGroup(t *testing.T) {
	f := newTwoGroupFixture(t)
	if _, err := f.provision(f.runner(nil, func(dir string, args []string) error {
		if dir == f.dirB && len(args) > 0 && args[0] == "apply" {
			return errors.New("simulated failure of the second group's apply")
		}
		return nil
	})); err == nil {
		t.Fatal("first run: the second group's failure was not reported")
	}
	runner := f.runner(nil, nil)
	result, err := f.provision(runner)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	cmds := runner.recorded()
	firstB := slices.IndexFunc(cmds, func(c rawCommand) bool { return f.groupOf(c.dir) == "B" })
	if firstB < 0 {
		t.Fatal("retry: the second group never ran")
	}
	var verbs []string
	for _, c := range cmds[:firstB] {
		verbs = append(verbs, verb(c))
	}
	if !slices.Equal(verbs, []string{"output"}) {
		t.Errorf("retry ran %v in the first group before the second, want only output", verbs)
	}
	if lastCommand(cmds, f.dirB, "apply") == nil {
		t.Error("retry: the second group was not applied")
	}
	for i, g := range result.Groups {
		if !g.Applied {
			t.Errorf("retry: group %d status = %+v, want applied", i, g)
		}
	}
	if !slices.ContainsFunc(f.events, func(e string) bool { return strings.Contains(e, "was applied by an earlier run") }) {
		t.Errorf("retry: no event says the first group was applied by an earlier run: %v", f.events)
	}
}

// TestProvisionGroups_CredentialsStayWithTheirProvider: no credential VALUE
// of one provider reaches the other group's adapter or variables document.
func TestProvisionGroups_CredentialsStayWithTheirProvider(t *testing.T) {
	f := newTwoGroupFixture(t)
	runner := f.runner(nil, nil)
	if _, err := f.provision(runner); err != nil {
		t.Fatalf("provisionGroups: %v", err)
	}
	secretsA := []string{"TESTAK1234567890", "TESTSKABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890", "0a1b2c3d4e5f6789abcd", loadedAValue}
	secretsB := []string{"TEST-TOKEN-NOT-REAL", loadedBValue}
	holds := func(s string, secrets []string) string {
		for _, secret := range secrets {
			if strings.Contains(s, secret) {
				return secret
			}
		}
		return ""
	}
	f.mu.Lock()
	creds := maps.Clone(f.creds)
	f.mu.Unlock()
	var sawA, sawB bool
	for key, seen := range creds {
		for _, raw := range seen {
			for name, value := range raw {
				if key == "fsn1" && holds(value, secretsA) != "" {
					t.Errorf("the second group's adapter got %s = a credential of the first provider", name)
				}
				if key == "zone-tag-a" && holds(value, secretsB) != "" {
					t.Errorf("the first group's adapter got %s = a credential of the second provider", name)
				}
			}
			sawA = sawA || key == "zone-tag-a" && raw["access_key"] == "TESTAK1234567890" && raw["loaded_a_only"] == loadedAValue
			sawB = sawB || key == "fsn1" && raw["hcloud_token"] == "TEST-TOKEN-NOT-REAL" && raw["loaded_b_only"] == loadedBValue
		}
	}
	if !sawA || !sawB {
		t.Errorf("each adapter must get its own provider's credentials: first group %v, second group %v (%v)", sawA, sawB, slices.Sorted(maps.Keys(creds)))
	}
	var docB bool
	for _, c := range runner.recorded() {
		switch {
		case inDir(c.dir, f.dirB):
			if s := holds(string(c.doc), secretsA); s != "" {
				t.Errorf("a variables document of the second group (%s, %q) holds a credential of the first provider", c.dir, c.args)
			}
			docB = docB || strings.Contains(string(c.doc), "TEST-TOKEN-NOT-REAL")
		case inDir(c.dir, f.dirA):
			if s := holds(string(c.doc), secretsB); s != "" {
				t.Errorf("a variables document of the first group (%s, %q) holds a credential of the second provider", c.dir, c.args)
			}
		}
	}
	if !docB {
		t.Error("no variables document of the second group holds its own credential: the check above saw nothing")
	}
}

// TestDestroyGroups_LastGroupFirst: Destroy of a deployment of two providers
// destroys each group in its own folder, the last group first, and leaves both
// folders standing, so that a second Destroy runs through them again.
func TestDestroyGroups_LastGroupFirst(t *testing.T) {
	f := newTwoGroupFixture(t)
	if _, err := f.provision(f.runner(nil, nil)); err != nil {
		t.Fatalf("provisionGroups: %v", err)
	}
	runner := f.runner(nil, nil)
	f.p.tofu = runner
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.p.Destroy(ctx, f.req, make(chan Event, 4096)); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	cmds := runner.recorded()
	if seq := f.sequence(cmds); !slices.Equal(seq, []string{"B", "A"}) {
		t.Errorf("destroyed in order %v, want [B A]", seq)
	}
	if lastCommand(cmds, f.dirB, "destroy") == nil || lastCommand(cmds, f.dirA, "destroy") == nil {
		t.Fatalf("a group was not destroyed: second %v, first %v", lastCommand(cmds, f.dirB, "destroy") != nil, lastCommand(cmds, f.dirA, "destroy") != nil)
	}
	// A destroy writes the variables its apply wrote: a pack refuses a group
	// of a larger Sovereign that is not told every region of it.
	for label, dir := range map[string]string{"first group": f.dirA, "second group": f.dirB} {
		checkSovereignRegions(t, label+", destroy", decodeDoc(t, lastCommand(cmds, dir, "destroy").doc)["regions_total_json"], `[
			{"provider":"huawei","cloudRegion":"hw-zone-tag-a-rtz-prod","controlPlaneSize":"s7n.large.4","workerSize":"m7n.xlarge.8","workerCount":3},
			{"provider":"hetzner","cloudRegion":"hz-fsn-rtz-prod","controlPlaneSize":"cx42","workerSize":"cx32","workerCount":2}]`)
		if _, err := os.Stat(filepath.Join(dir, tfvarsFile)); err != nil {
			t.Errorf("%s: its folder must stand after the destroy: %v", label, err)
		}
	}
	again := f.runner(nil, nil)
	f.p.tofu = again
	if err := f.p.Destroy(ctx, f.req, make(chan Event, 4096)); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	if seq := f.sequence(again.recorded()); !slices.Equal(seq, []string{"B", "A"}) {
		t.Errorf("destroyed again in order %v, want [B A]", seq)
	}
}

// TestRegionLabel_AdapterWithoutLabel: a registered provider whose adapter
// states no region label is refused, never given a made-up one.
func TestRegionLabel_AdapterWithoutLabel(t *testing.T) {
	if got, err := regionLabel("plain", "region-a", "cloud-region-1"); err == nil {
		t.Errorf("regionLabel of a provider with no module label = %q, want a refusal", got)
	}
}
