package provisioner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// createdOneGroup provisions a one-region deployment through the port double,
// whose adapter gives a region without a cloud region the first of the
// profile, and returns its Provisioner, the request and its directory.
func createdOneGroup(t *testing.T) (*Provisioner, Request, string) {
	t.Helper()
	groupsFixedEnv(t)
	withDouble(t, nil, echoAdapterSpec)
	req := validBase()
	req.Region = ""
	req.Regions = []RegionSpec{{Provider: "hetzner", CloudRegion: "hel1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2}}
	outputs := tofuOutputDocument(t, map[string]any{
		"control_plane_ip": "192.0.2.10", "load_balancer_ip": "192.0.2.20", "console_load_balancer_ip": "192.0.2.30",
		"control_plane_ips_per_region": map[string]string{"primary": "192.0.2.10"},
	})
	work := t.TempDir()
	p := &Provisioner{WorkDir: work, ModulePath: filepath.Join(ProvidersDir, "hetzner"), tofu: &recordingRunner{outputs: func(string) []byte { return outputs }}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := p.Provision(ctx, req, make(chan Event, 4096)); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	return p, req, filepath.Join(work, req.workdirKey())
}

func destroyRecorded(t *testing.T, p *Provisioner, req Request) ([]rawCommand, error) {
	t.Helper()
	runner := &recordingRunner{}
	p.tofu = runner
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := p.Destroy(ctx, req, make(chan Event, 4096))
	return runner.recorded(), err
}

func cloudRegionsOf(t *testing.T, doc map[string]any) []string {
	t.Helper()
	entries, _ := doc["regions"].([]any)
	out := []string{}
	for _, e := range entries {
		m, _ := e.(map[string]any)
		s, _ := m["cloud_region"].(string)
		out = append(out, s)
	}
	return out
}

// A wipe-time request without regions destroys in the created region, never
// in a default, and only the credential of the create's file is replaced.
func TestDestroy_RequestWithoutRegionsUsesTheCreatedRegion(t *testing.T) {
	p, req, dir := createdOneGroup(t)
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
	if err != nil {
		t.Fatal(err)
	}
	created := decodeDoc(t, raw)

	req.Regions, req.Region, req.ControlPlaneSize, req.WorkerSize, req.WorkerCount = nil, "", "", "", 0
	cmds, err := destroyRecorded(t, p, req)
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	cmd := lastCommand(cmds, dir, "destroy")
	if cmd == nil {
		t.Fatalf("no tofu destroy ran: %v", cmds)
	}
	got := decodeDoc(t, cmd.doc)
	if regions := cloudRegionsOf(t, got); !reflect.DeepEqual(regions, []string{"hel1"}) {
		t.Fatalf("the destroy runs in %v, the create ran in [hel1]", regions)
	}
	if !reflect.DeepEqual(got, created) {
		t.Fatalf("the destroy does not run with the variables of the create")
	}
}

// Variables that name another region than the record, or none where the record
// names none, refuse the destroy before any tofu command and stay for a look.
func TestDestroy_RefusesOtherRegionsBeforeAnyTofuCommand(t *testing.T) {
	for name, tc := range map[string]struct {
		file   func(doc map[string]any)
		record func(req *Request)
		want   []string
	}{
		"another region": {
			file: func(doc map[string]any) {
				r, _ := doc["regions"].([]any)
				m, _ := r[0].(map[string]any)
				m["cloud_region"] = "fsn1"
			},
			want: []string{"refused", "[fsn1]", "[hel1]"},
		},
		"one region less than the record": {
			record: func(req *Request) {
				second := req.Regions[0]
				second.CloudRegion = "nbg1"
				req.Regions = append(append([]RegionSpec{}, req.Regions...), second)
			},
			want: []string{"refused", "[hel1]", "[hel1, nbg1]"},
		},
		"no region anywhere": {
			file:   func(doc map[string]any) { doc["regions"] = []any{} },
			record: func(req *Request) { req.Regions, req.Region = nil, "" },
			want:   []string{"refused", "no cloud region is known"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, req, dir := createdOneGroup(t)
			path := filepath.Join(dir, "tofu.auto.tfvars.json")
			raw, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}
			if tc.file != nil {
				doc := decodeDoc(t, raw)
				tc.file(doc)
				if raw, err = json.Marshal(doc); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.record != nil {
				tc.record(&req)
			}
			cmds, err := destroyRecorded(t, p, req)
			if err == nil || len(cmds) != 0 {
				t.Fatalf("err %v after %d tofu commands, want a refusal and no command", err, len(cmds))
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not name %q", err, w)
				}
			}
			after, readErr := os.ReadFile(filepath.Clean(path))
			if readErr != nil || string(after) != string(raw) {
				t.Errorf("the refused destroy changed the variables file (%v)", readErr)
			}
		})
	}
}

// Without the file and without a region in the record nothing may be guessed.
func TestDestroy_RefusesWithoutFileAndRegion(t *testing.T) {
	p, req, dir := createdOneGroup(t)
	if err := os.Remove(filepath.Join(dir, "tofu.auto.tfvars.json")); err != nil {
		t.Fatal(err)
	}
	req.Regions, req.Region = nil, ""
	cmds, err := destroyRecorded(t, p, req)
	if err == nil || len(cmds) != 0 || !strings.Contains(err.Error(), "names no cloud region") {
		t.Fatalf("err %v after %d tofu commands, want a refusal", err, len(cmds))
	}
}

// Each group of a pair destroys with the document its own create wrote.
func TestDestroyGroups_EachWithTheVariablesOfItsCreate(t *testing.T) {
	f := newTwoGroupFixture(t)
	if _, err := f.provision(f.runner(nil, nil)); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	created := map[string]map[string]any{}
	for _, dir := range []string{f.dirA, f.dirB} {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
		if err != nil {
			t.Fatal(err)
		}
		created[dir] = decodeDoc(t, raw)
	}
	cmds, err := destroyRecorded(t, f.p, f.req)
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	for _, dir := range []string{f.dirA, f.dirB} {
		cmd := lastCommand(cmds, dir, "destroy")
		if cmd == nil {
			t.Fatalf("no tofu destroy in %s", filepath.Base(dir))
		}
		if got := decodeDoc(t, cmd.doc); !reflect.DeepEqual(got, created[dir]) {
			t.Errorf("%s: the destroy does not run with the variables of its create (regions %v, created %v)",
				filepath.Base(dir), cloudRegionsOf(t, got), cloudRegionsOf(t, created[dir]))
		}
	}
}
