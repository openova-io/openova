package givenserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func fieldOf(err error) string {
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return fe.Field
	}
	return ""
}

// owner is a complete and good set of answers of an owner.
func owner(t *testing.T) map[string]string {
	key, _ := newKey(t)
	return map[string]string{
		fieldAddress: "203.0.113.7:2222", fieldHostKey: "SHA256:" + strings.Repeat("a", 43), fieldKey: key, fieldDisks: "nvme-one",
		fieldEndpoint: "https://s3.example.test", fieldRegion: "r", fieldBucket: "b", fieldAccessKey: "a", fieldSecretKey: "s",
	}
}

// TestNormalize: the defaults come from the profile, and every answer that can
// not be is refused on its own field.
func TestNormalize(t *testing.T) {
	profile := packProfile(t)
	good := owner(t)
	key := good[fieldKey]
	cases := []struct {
		name  string
		set   map[string]string
		spec  func(*providers.ProvisionSpec)
		field string
	}{
		{"good", nil, nil, ""},
		{"a key pasted into a field of one line", map[string]string{fieldKey: strings.ReplaceAll(key, "\n", "")}, nil, ""},
		{"a key with spaces for its line breaks", map[string]string{fieldKey: strings.ReplaceAll(key, "\n", " ")}, nil, ""},
		{"the key of a stored record", map[string]string{fieldKey: provisioner.RedactedMarker}, nil, ""},
		{"two regions", nil, func(s *providers.ProvisionSpec) { s.Regions = append(s.Regions, providers.RegionSpec{Code: "b"}) }, "regions"},
		{"no region", nil, func(s *providers.ProvisionSpec) { s.Regions = nil }, "regions"},
		{"a worker", nil, func(s *providers.ProvisionSpec) { s.Regions[0].WorkerCount = 1 }, "regions[0].workerCount"},
		{"another cloud region", nil, func(s *providers.ProvisionSpec) { s.Regions[0].CloudRegion = "x" }, "regions[0].cloudRegion"},
		{"another zone", nil, func(s *providers.ProvisionSpec) { s.Regions[0].Zone = "x" }, "regions[0].zone"},
		{"another flavor", nil, func(s *providers.ProvisionSpec) { s.Regions[0].ControlPlaneSize = "x" }, "regions[0].controlPlaneSize"},
		{"no address", map[string]string{fieldAddress: ""}, nil, "credentials." + fieldAddress},
		{"a name for an address", map[string]string{fieldAddress: "server.example.test"}, nil, "credentials." + fieldAddress},
		{"a bad port", map[string]string{fieldAddress: "203.0.113.7:0"}, nil, "credentials." + fieldAddress},
		{"the parent itself", map[string]string{fieldAddress: "127.0.0.1"}, nil, "credentials." + fieldAddress},
		{"no fingerprint", map[string]string{fieldHostKey: "ssh-ed25519 AAAA"}, nil, "credentials." + fieldHostKey},
		{"a user that is a command", map[string]string{fieldUser: "a;b"}, nil, "credentials." + fieldUser},
		{"no key", map[string]string{fieldKey: " "}, nil, "credentials." + fieldKey},
		{"half a key", map[string]string{fieldKey: key[:80]}, nil, "credentials." + fieldKey},
		{"a disk that changes its name", map[string]string{fieldDisks: "/dev/sdb"}, nil, "credentials." + fieldDisks},
		{"a disk that is a path", map[string]string{fieldDisks: "../../sdb"}, nil, "credentials." + fieldDisks},
		{"one disk twice", map[string]string{fieldDisks: "a,a"}, nil, "credentials." + fieldDisks},
		{"three disks", map[string]string{fieldDisks: "a,b,c"}, nil, "credentials." + fieldDisks},
		{"a bad own address", map[string]string{fieldNodeIP: "x"}, nil, "credentials." + fieldNodeIP},
		{"a stub name server", map[string]string{fieldNameServers: "127.0.0.53"}, nil, "credentials." + fieldNameServers},
		{"four name servers", map[string]string{fieldNameServers: "192.0.2.1,192.0.2.2,192.0.2.3,192.0.2.4"}, nil, "credentials." + fieldNameServers},
		{"neither true nor false", map[string]string{fieldPermissive: "yes"}, nil, "credentials." + fieldPermissive},
		{"a Pods' range too small", map[string]string{fieldPodCIDR: "10.50.0.0/24"}, nil, "credentials." + fieldPodCIDR},
		{"a Pods' range over the server", map[string]string{fieldPodCIDR: "203.0.0.0/16"}, nil, "credentials." + fieldPodCIDR},
		{"a Pods' range over the Services", map[string]string{fieldPodCIDR: "10.96.0.0/12"}, nil, "credentials." + fieldPodCIDR},
		{"a Services' range the kit does not open", map[string]string{fieldServiceCIDR: "10.40.0.0/16"}, nil, "credentials." + fieldServiceCIDR},
		{"no store outside the server", noStore, nil, ""},
		{"a store without its address", map[string]string{fieldEndpoint: " "}, nil, "credentials." + fieldEndpoint},
		{"a store without its region", map[string]string{fieldRegion: ""}, nil, "credentials." + fieldRegion},
		{"a store without its bucket", map[string]string{fieldBucket: ""}, nil, "credentials." + fieldBucket},
		{"a store without its access key", map[string]string{fieldAccessKey: ""}, nil, "credentials." + fieldAccessKey},
		{"a store without its secret key", map[string]string{fieldSecretKey: ""}, nil, "credentials." + fieldSecretKey},
		{"a store without encryption", map[string]string{fieldEndpoint: "http://s3.example.test"}, nil, "credentials." + fieldEndpoint},
		{"the server as its own store", map[string]string{fieldEndpoint: "https://203.0.113.7"}, nil, "credentials." + fieldEndpoint},
		{"the Sovereign as its own store", map[string]string{fieldEndpoint: "https://s3.sov.example.test"}, func(s *providers.ProvisionSpec) { s.SovereignFQDN = "sov.example.test" }, "credentials." + fieldEndpoint},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := map[string]string{}
			for _, m := range []map[string]string{good, c.set} {
				for k, v := range m {
					raw[k] = v
				}
			}
			spec := &providers.ProvisionSpec{Regions: []providers.RegionSpec{{}}, Creds: providers.ProviderCreds{Raw: raw}}
			if c.spec != nil {
				c.spec(spec)
			}
			err := New().Normalize(spec, profile)
			if fieldOf(err) != c.field || (c.field == "") != (err == nil) {
				t.Fatalf("Normalize = %v, want the field %q", err, c.field)
			}
			if err != nil && strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatalf("the refusal repeats the key: %v", err)
			}
			if err == nil && !reflect.DeepEqual(spec.Regions, []providers.RegionSpec{{Code: "site-1", CloudRegion: "site-1", Zone: "site-1a", ControlPlaneSize: "whole-server", WorkerSize: "whole-server"}}) {
				t.Fatalf("the defaults: %+v", spec.Regions)
			}
		})
	}
	if err := New().Normalize(&providers.ProvisionSpec{Regions: []providers.RegionSpec{{}}}, nil); fieldOf(err) != "provider" {
		t.Fatalf("no profile: %v", err)
	}
}

// TestTfVars: what the module gets is declared by it, belongs to this pack
// alone and never holds the owner's key, also not the marker that stands for
// it while the engine learns which input carries which credential.
func TestTfVars(t *testing.T) {
	raw := owner(t)
	raw[fieldNodeIP] = "192.0.2.10"
	spec := providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: raw}, Regions: []providers.RegionSpec{{Code: "home"}}}
	vars, err := New().TfVars(spec, packProfile(t))
	must(t, err)
	want := map[string]any{
		"object_storage_endpoint": "https://s3.example.test", "object_storage_bucket": "b", "storage_driver": "local.csi.openebs.io",
		"servers": map[string]any{"home": map[string]any{"address": "203.0.113.7", "node_ip": "192.0.2.10", "pod_cidr": defaultPodCIDR, "service_cidr": defaultServiceCIDR}},
	}
	if !reflect.DeepEqual(vars, want) {
		t.Fatalf("TfVars = %v, want %v", vars, want)
	}
	module, err := os.ReadFile(filepath.Join(moduleDir(), "variables.tf"))
	must(t, err)
	contract, err := os.ReadFile(filepath.Join(filepath.Dir(moduleDir()), "_contract", "contract.json"))
	must(t, err)
	var engine struct {
		Variables    []struct{ Name string }
		EngineExtras []string `json:"engine_extras"`
	}
	must(t, json.Unmarshal(contract, &engine))
	for _, v := range engine.Variables {
		engine.EngineExtras = append(engine.EngineExtras, v.Name)
	}
	if len(engine.EngineExtras) == 0 {
		t.Fatal("the contract names no variable")
	}
	for name := range vars {
		if !strings.Contains(string(module), `variable "`+name+`"`) {
			t.Errorf("%s is no input of the module", name)
		}
		if slices.Contains(engine.EngineExtras, name) {
			t.Errorf("%s belongs to the engine", name)
		}
	}

	marked := map[string]string{}
	for k := range raw {
		marked[k] = "marker-of-" + k
	}
	vars, err = New().TfVars(providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: marked}}, nil)
	must(t, err)
	if len(vars) != len(tfInputs) {
		t.Fatalf("without a profile: %v", vars)
	}
	for input, v := range vars {
		if v != "marker-of-"+tfInputs[input] {
			t.Errorf("%s = %v", input, v)
		}
	}
}

// TestTheRangesAreTheModules: what the adapter plans for the machine and what
// the module writes into the document are the same when the owner says nothing.
func TestTheRangesAreTheModules(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(moduleDir(), "main.tf"))
	must(t, err)
	for ours, module := range map[string]string{
		defaultPodCIDR:     `format("10.%d.0.0/16", 42 + p)`,
		defaultServiceCIDR: `format("10.%d.0.0/16", 96 + p)`,
	} {
		second := regexp.MustCompile(`, (\d+) \+ p`).FindStringSubmatch(module)[1]
		if ours != "10."+second+".0.0/16" || !strings.Contains(string(b), module) {
			t.Errorf("the module does not give the first region %s", ours)
		}
	}
}

// TestPreflightLooksAndChangesNothing: before the plan the machine is looked
// at with the program of the pinned content, and nothing else is run on it.
func TestPreflightLooksAndChangesNothing(t *testing.T) {
	for _, index := range []bool{false, true} {
		m, r := newStandIn(t), newRegistry(t, "amd64", index)
		var said []string
		_, err := adapter(t, r).Preflight(context.Background(), providers.PreflightInput{Spec: m.spec(), Progress: func(s string) { said = append(said, s) }})
		must(t, err)
		if got := m.actions(); !reflect.DeepEqual(got, []string{"machine-check"}) {
			t.Fatalf("actions: %v", got)
		}
		if got := m.input(testFolder + "/sovereign-ops"); got != testProgram {
			t.Fatalf("the program brought: %q", got)
		}
		ran := m.commands()
		if ran[len(ran)-1] != "rm -rf -- "+testFolder {
			t.Fatalf("the folder stays: %v", ran)
		}
		if r.leaked != "" {
			t.Fatal("the pull token went to another host")
		}
		if !strings.Contains(strings.Join(said, "\n"), "disks (a): gets a file system") {
			t.Fatalf("the owner is not told what will change: %v", said)
		}
		var p map[string]any
		must(t, json.Unmarshal([]byte(m.input("machine-check")), &p))
		want := map[string]any{
			"installation": testID, "architecture": "amd64", "nodeIP": "127.0.0.1", "clusterCIDR": defaultPodCIDR, "serviceCIDR": defaultServiceCIDR,
			"disks":   []any{"/dev/disk/by-id/ata-one", "/dev/disk/by-path/pci-0"},
			"minimum": map[string]any{"cpus": 16.0, "memoryMiB": 65536.0, "rootGiB": 60.0, "disksGiB": 500.0},
		}
		if !reflect.DeepEqual(p, want) {
			t.Fatalf("the plan\n got %v\nwant %v", p, want)
		}
		checkPlanSchema(t, p)
	}
}

// checkPlanSchema holds the plan's fields to the contract of the program.
func checkPlanSchema(t *testing.T, p map[string]any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(moduleDir(), "..", "..", "..", "core", "cmd", "sovereign-ops", "internal", "firstboot", "given-machine.schema.json"))
	must(t, err)
	for k := range p {
		if !strings.Contains(string(b), `"`+k+`"`) {
			t.Errorf("the plan's field %s is not in the contract", k)
		}
	}
}

// TestAnUnfitServerIsRefused: the refusal of the look, and every state before
// it, ends the installation before anything is planned.
func TestAnUnfitServerIsRefused(t *testing.T) {
	cases := []struct {
		name string
		set  func(m *standIn, r *registry, s *providers.ProvisionSpec)
		want string
		runs bool // the look itself ran
	}{
		{"it does not fit", func(m *standIn, _ *registry, _ *providers.ProvisionSpec) {
			m.says["machine-check"] = failed("the machine does not fit, nothing was changed. ports (443): taken. To repair: stop it.")
		}, "ports (443): taken. To repair: stop it.", true},
		{"another host key", func(_ *standIn, _ *registry, s *providers.ProvisionSpec) {
			s.Creds.Raw[fieldHostKey] = "SHA256:" + strings.Repeat("b", 43)
		}, "and not the one given", false},
		{"another key", func(_ *standIn, _ *registry, s *providers.ProvisionSpec) {
			s.Creds.Raw[fieldKey], _ = newKey(t)
		}, "rejected the key", false},
		{"the key is gone from the record", func(_ *standIn, _ *registry, s *providers.ProvisionSpec) {
			delete(s.Creds.Raw, fieldKey)
		}, "is needed again", false},
		{"a user without rights", func(m *standIn, _ *registry, s *providers.ProvisionSpec) {
			m.noSudo, s.Creds.Raw[fieldUser] = true, "admin"
		}, "sudo without a password", false},
		{"no content for its processor", func(m *standIn, _ *registry, _ *providers.ProvisionSpec) {
			m.arch = "aarch64"
		}, "the server is arm64 and the node content 9.9.9 of this parent is built for amd64 alone", false},
		{"a processor nobody builds for", func(m *standIn, _ *registry, _ *providers.ProvisionSpec) {
			m.arch = "riscv64"
		}, "riscv64", false},
		{"other bytes than pinned", func(_ *standIn, r *registry, _ *providers.ProvisionSpec) {
			r.blobs[r.layer] = append([]byte(nil), r.blobs[r.layer]...)
			r.blobs[r.layer] = append(r.blobs[r.layer], 0)
		}, "other bytes than", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, r := newStandIn(t), newRegistry(t, "amd64", false)
			spec := m.spec()
			c.set(m, r, &spec)
			_, err := adapter(t, r).Preflight(context.Background(), providers.PreflightInput{Spec: spec})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Preflight = %v, want %q", err, c.want)
			}
			if (len(m.actions()) > 0) != c.runs {
				t.Fatalf("actions: %v", m.actions())
			}
		})
	}
}

func outputs() map[string]any {
	return map[string]any{outputDocument: map[string]any{"site-1": testDoc}}
}

// TestPostApplyBringsTheSovereignUp: fit, content, first boot, in that order,
// and the document's secrets on no command line.
func TestPostApplyBringsTheSovereignUp(t *testing.T) {
	m, r := newStandIn(t), newRegistry(t, "arm64", false)
	m.arch = "aarch64"
	spec := m.spec()
	spec.Creds.Raw[fieldUser] = "admin"
	_, err := adapter(t, r).PostApply(context.Background(), providers.PostApplyInput{Spec: spec, Outputs: outputs()})
	must(t, err)
	if got := m.actions(); !reflect.DeepEqual(got, []string{"machine-prepare", "machine-content", "run"}) {
		t.Fatalf("actions: %v", got)
	}
	if m.input("machine-content") != string(r.blobs[r.layer]) || m.input("run") != testDoc {
		t.Fatal("the content or the document did not arrive whole")
	}
	all := strings.Join(m.commands(), "\n")
	for _, secret := range []string{"a-secret-of-the-installation", "PRIVATE KEY"} {
		if strings.Contains(all, secret) {
			t.Fatalf("a secret on a command line: %s", all)
		}
	}
	for _, want := range []string{
		"sudo -n " + programOnMachine + " firstboot run --document-file=-",
		"sudo -n " + testFolder + "/sovereign-ops firstboot machine-content --want=" + testVersion + " --layer-sha256=" + strings.TrimPrefix(r.layer, "sha256:"),
	} {
		if !strings.Contains(all, want) {
			t.Errorf("not run: %s\n%s", want, all)
		}
	}
}

// TestPostApplyStops: nothing of the next step runs when a step did not end
// as it must.
func TestPostApplyStops(t *testing.T) {
	cases := []struct {
		name string
		set  func(m *standIn, in *providers.PostApplyInput)
		want string
		ran  []string
	}{
		{"no document from the engine", func(_ *standIn, in *providers.PostApplyInput) { in.Outputs = nil }, "nothing was changed", nil},
		{"the machine needs its restart", func(m *standIn, _ *providers.PostApplyInput) {
			m.says["machine-prepare"] = ok("restart-needed: restart the machine once")
		}, "needs one restart", []string{"machine-prepare"}},
		{"it does not fit any more", func(m *standIn, _ *providers.PostApplyInput) { m.says["machine-prepare"] = failed("disks: gone") }, "disks: gone", []string{"machine-prepare"}},
		{"a word nobody knows", func(m *standIn, _ *providers.PostApplyInput) { m.says["machine-prepare"] = ok("well") }, "not with ready", []string{"machine-prepare"}},
		{"the content breaks off", func(m *standIn, _ *providers.PostApplyInput) { m.brokenLayer = true }, "ended early", []string{"machine-prepare", "machine-content"}},
		{"the program dies", func(m *standIn, _ *providers.PostApplyInput) { m.says["machine-content"] = "" }, "gave no result", []string{"machine-prepare", "machine-content"}},
		{"the first boot fails", func(m *standIn, _ *providers.PostApplyInput) { m.says["run"] = failed("k3s did not start") }, "k3s did not start", []string{"machine-prepare", "machine-content", "run"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, r := newStandIn(t), newRegistry(t, "amd64", false)
			in := providers.PostApplyInput{Spec: m.spec(), Outputs: outputs()}
			c.set(m, &in)
			_, err := adapter(t, r).PostApply(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "a-secret") {
				t.Fatalf("PostApply = %v, want %q", err, c.want)
			}
			if got := m.actions(); !reflect.DeepEqual(got, c.ran) {
				t.Fatalf("actions: %v, want %v", got, c.ran)
			}
		})
	}
}

func recordOf(id string, kept bool) string {
	return fmt.Sprintf(`{"nodeIP":"192.0.2.10","installation":%q,"kept":%t}`, id, kept)
}

// TestWipe: only this deployment's cluster is taken off, the data stays and
// the owner reads how it goes, and the engine never sees his key.
func TestWipe(t *testing.T) {
	cases := []struct {
		name    string
		set     func(m *standIn, spec *providers.WipeSpec)
		removes bool
		clean   bool
		says    string
	}{
		{"installed", func(m *standIn, _ *providers.WipeSpec) { m.record, m.hasProgram = recordOf(testID, false), true }, true, true, `machine-remove --installation="` + testID + `" --erase-data`},
		{"broken off before the content", func(m *standIn, _ *providers.WipeSpec) { m.record = recordOf(testID, false) }, true, true, "removed"},
		{"never begun", func(*standIn, *providers.WipeSpec) {}, false, true, "nothing of this deployment"},
		{"another installation", func(m *standIn, _ *providers.WipeSpec) {
			m.record, m.hasProgram = recordOf("fedcba9876543210", false), true
		}, false, true, "nothing of this deployment"},
		{"removed before", func(m *standIn, _ *providers.WipeSpec) { m.record, m.hasProgram = recordOf(testID, true), true }, false, true, "nothing of this deployment"},
		{"something is left", func(m *standIn, _ *providers.WipeSpec) {
			m.record, m.hasProgram, m.says["machine-remove"] = recordOf(testID, false), true, failed("this is left of the cluster: /run/k3s")
		}, true, false, ""},
		{"no key", func(_ *standIn, s *providers.WipeSpec) { delete(s.Creds.Raw, fieldKey) }, false, false, ""},
		{"the server is away", func(_ *standIn, s *providers.WipeSpec) { s.Creds.Raw[fieldAddress] = "127.0.0.1:1" }, false, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, r := newStandIn(t), newRegistry(t, "amd64", false)
			p := adapter(t, r)
			var asked provisioner.Request
			destroys, actionsBefore := 0, 0
			p.destroy = func(_ context.Context, req provisioner.Request, _ chan<- provisioner.Event) error {
				asked, actionsBefore = req, len(m.actions())
				destroys++
				return nil
			}
			spec := providers.WipeSpec{DeploymentID: testID, SovereignFQDN: "sov.example.test", Creds: m.creds()}
			c.set(m, &spec)
			var said []string
			out, err := p.Wipe(context.Background(), spec, func(s string) { said = append(said, s) })
			must(t, err)
			if got := len(m.actions()) == 1; got != c.removes || out.VerifiedZeroOrphans != c.clean || (len(out.Errors) == 0) != c.clean {
				t.Fatalf("actions %v, result %+v", m.actions(), out)
			}
			if (len(out.KindsRead) == 1) != c.clean || (len(out.KindsNotRead) == 1) == c.clean || out.NotEmpty == c.clean {
				t.Fatalf("read %v, not read %v, not empty %v", out.KindsRead, out.KindsNotRead, out.NotEmpty)
			}
			if c.removes && !strings.HasSuffix(strings.Join(m.commands(), "\n")+"\n", "firstboot machine-remove --installation="+testID+"\n") && m.hasProgram {
				t.Fatalf("commands: %v", m.commands())
			}
			if strings.Contains(strings.Join(m.commands(), "\n"), "--erase-data") {
				t.Fatal("the owner's data was erased without his word")
			}
			if !strings.Contains(strings.Join(said, "\n"), c.says) {
				t.Fatalf("said %v, want %q", said, c.says)
			}
			if !c.clean {
				if destroys != 0 || out.TofuDestroyed || len(out.ResidualOrphans["servers"]) != 1 {
					t.Fatalf("the cluster is still there: %d destroys, result %+v", destroys, out)
				}
				return
			}
			if destroys != 1 || !out.TofuDestroyed || actionsBefore != len(m.actions()) {
				t.Fatalf("%d destroys, the first after %d of the actions %v, result %+v", destroys, actionsBefore, m.actions(), out)
			}
			if _, has := asked.Credentials[fieldKey]; has || asked.DeploymentID != testID {
				t.Fatalf("the engine's request: %v", asked.DeploymentID)
			}
		})
	}
	if _, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID}, nil); err == nil {
		t.Fatal("a wipe without a name")
	}
}

// A destroy that fails after the removal is reported, and the next wipe, which
// finds the cluster gone, runs it again.
func TestWipeAgainAfterAFailedDestroy(t *testing.T) {
	m := newStandIn(t)
	m.record, m.hasProgram = recordOf(testID, false), true
	p := adapter(t, newRegistry(t, "amd64", false))
	fails := errors.New("no state")
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { return fails }
	spec := providers.WipeSpec{DeploymentID: testID, SovereignFQDN: "sov.example.test", Creds: m.creds()}
	out, err := p.Wipe(context.Background(), spec, nil)
	must(t, err)
	if out.TofuDestroyed || !out.VerifiedZeroOrphans || len(out.Errors) != 1 {
		t.Fatalf("first wipe: %+v", out)
	}
	m.record, fails = recordOf(testID, true), nil
	out, err = p.Wipe(context.Background(), spec, nil)
	must(t, err)
	if !out.TofuDestroyed || len(out.Errors) != 0 || len(m.actions()) != 1 {
		t.Fatalf("second wipe: %+v, actions %v", out, m.actions())
	}
}

// TestWhatIsThere: not seen is never read as gone, and a refused key is told
// apart from a server that does not answer.
func TestWhatIsThere(t *testing.T) {
	ctx := context.Background()
	m, r := newStandIn(t), newRegistry(t, "amd64", false)
	p := adapter(t, r)
	live, err := p.HasLiveInfrastructure(ctx, testID, "", m.creds())
	if live || err != nil {
		t.Fatalf("an empty machine: %v %v", live, err)
	}
	m.record = recordOf(testID, false)
	if live, err = p.HasLiveInfrastructure(ctx, testID, "", m.creds()); !live || err != nil {
		t.Fatalf("an installed machine: %v %v", live, err)
	}
	list, err := p.ListServers(ctx, testID, "sov.example.test", m.creds())
	if err != nil || len(list) != 1 || list[0].PrivateIP != "192.0.2.10" {
		t.Fatalf("ListServers = %v, %v", list, err)
	}
	must(t, p.ValidateCreds(ctx, m.creds()))
	if accepted, err := p.ProbeKey(ctx, m.creds()); !accepted || err != nil {
		t.Fatalf("ProbeKey = %v, %v", accepted, err)
	}
	other := m.creds()
	other.Raw[fieldKey], _ = newKey(t)
	if accepted, err := p.ProbeKey(ctx, other); accepted || err != nil {
		t.Fatalf("ProbeKey of another key = %v, %v", accepted, err)
	}
	if live, err = p.HasLiveInfrastructure(ctx, testID, "", other); !live || err == nil {
		t.Fatalf("a machine that lets nobody in: %v %v", live, err)
	}
	gone := m.creds()
	gone.Raw[fieldAddress] = "127.0.0.1:1"
	if accepted, err := p.ProbeKey(ctx, gone); accepted || err == nil {
		t.Fatalf("ProbeKey of a silent server = %v, %v", accepted, err)
	}
}

// TestPinnedContent: without a pin there is nothing to install from.
func TestPinnedContent(t *testing.T) {
	t.Setenv(provisioner.EnvNodeContentDigest, "")
	t.Setenv(provisioner.EnvNodeContentVersion, "")
	if _, err := pinnedContent(); err == nil {
		t.Fatal("no pin was accepted")
	}
	t.Setenv(provisioner.EnvNodeContentDigest, "sha256:"+strings.Repeat("0", 64))
	t.Setenv(provisioner.EnvNodeContentVersion, testVersion)
	if c, err := pinnedContent(); err != nil || c.version != testVersion {
		t.Fatalf("pinnedContent = %v, %v", c, err)
	}
	// The pull login belongs to the registry the content is published in.
	t.Setenv(envPull, "pull-login")
	for from, want := range map[string][3]string{
		"":                                {"https://ghcr.io", "openova-io/openova/node-content", "pull-login"},
		"registry.example.test:5000/a/b":  {"https://registry.example.test:5000", "a/b", ""},
		"https://registry.example.test/a": {},
		"node-content":                    {},
		"registry.example.test/../a":      {},
	} {
		t.Setenv(envRepository, from)
		c, err := pinnedContent()
		if (err != nil) != (want[0] == "") {
			t.Fatalf("%q: %v", from, err)
		}
		if err == nil && [3]string{c.host, c.repo, c.password} != want {
			t.Fatalf("%q is read from %s, %s", from, c.host, c.repo)
		}
	}
}

// TestBucketName: a name every S3 store takes, and never another one for the
// same deployment.
func TestBucketName(t *testing.T) {
	for fqdn, want := range map[string]string{
		"Sov.example.test":                  "catalyst-sov-example-test-01234567",
		strings.Repeat("a", 44) + ".b.test": "catalyst-" + strings.Repeat("a", 44) + "-01234567",
	} {
		if got := New().BucketNameForDeployment(fqdn, testID); got != want || len(got) > 63 {
			t.Errorf("%s: %s, want %s", fqdn, got, want)
		}
	}
}

// TestTheEngineTakesTheRequest: the engine's own check lets a complete request
// through, and the store's keys reach its fields from the answers.
func TestTheEngineTakesTheRequest(t *testing.T) {
	old := provisioner.ProvidersDir
	provisioner.ProvidersDir = filepath.Dir(moduleDir())
	t.Cleanup(func() { provisioner.ProvidersDir = old })
	raw := owner(t)
	r := provisioner.Request{
		Provider: Name, SovereignFQDN: "sov.example.test", Region: "site-1", OrgName: "o", OrgEmail: "o@example.test", HarborRobotToken: "x",
		SSHPublicKey: "ssh-ed25519 AAAA", Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: "site-1"}},
		Credentials: raw, ObjectStorageBucket: New().BucketNameForDeployment("sov.example.test", testID),
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.ObjectStorageAccessKey != "a" || r.ObjectStorageSecretKey != "s" || r.ObjectStorageRegion != "r" {
		t.Fatal("the store's answers did not reach the engine's fields")
	}
}

// TestRegistered: the API lists the pack.
func TestRegistered(t *testing.T) {
	p, err := providers.Get(Name)
	if err != nil || p.Name() != Name || New().RegionLabel("home", "") != "given-server-home-rtz-prod" {
		t.Fatalf("Get = %v, %v", p, err)
	}
	if profile := packProfile(t); profile.Metadata.Name != Name {
		t.Fatalf("the profile names the pack %q", profile.Metadata.Name)
	}
}
