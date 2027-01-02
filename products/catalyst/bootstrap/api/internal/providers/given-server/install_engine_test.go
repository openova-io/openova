package givenserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/tofutest"
)

// The engine's own run against the stand-in of an owner's server: the request
// is admitted as the API admits it, the real OpenTofu plans and applies, and
// the server gets the document that was planned (INF-644).

const (
	otherID     = "fedcba9876543210"
	storeSecret = "the-secret-key-of-the-owners-store" //nolint:gosec // made up
)

// plannedModule stands in for the module's main.tf, which needs a provider
// from a registry. Its variables are the pack's own. The document names what
// the engine must have handed over, and its token is in no file of the test.
const plannedModule = `
resource "terraform_data" "made" { input = var.deployment_id }
locals {
  primary = var.regions[0].code
  address = { for r in var.regions : r.code => var.servers[r.code].address }
}
output "control_plane_ip" { value = local.address[local.primary] }
output "load_balancer_ip" { value = local.address[local.primary] }
output "console_load_balancer_ip" { value = "" }
output "control_plane_ips_per_region" { value = local.address }
output "first_boot_document" {
  sensitive = true
  value = { for r in var.regions : r.code => jsonencode({
    values = {
      token   = sha256("token of ${var.deployment_id}")
      node    = var.servers[r.code].node_ip
      storage = var.object_storage_endpoint
      class   = var.default_storage_class
    }
  }) }
}
`

func plannedToken(id string) string {
	sum := sha256.Sum256([]byte("token of " + id))
	return hex.EncodeToString(sum[:])
}

// vault keeps the keys of an installation, as the parent's secret store does.
type vault struct{ entries sync.Map }

func (v *vault) Seal(_ context.Context, id string, sealed []byte) error {
	v.entries.Store(id, sealed)
	return nil
}

func (v *vault) Open(_ context.Context, id string) ([]byte, error) {
	raw, held := v.entries.Load(id)
	if !held {
		return nil, provisioner.ErrNoKeptKeys
	}
	return raw.([]byte), nil
}

func (v *vault) Remove(_ context.Context, id string) error {
	v.entries.Delete(id)
	return nil
}

// noCloud refuses every request that goes over the standard client of this
// process: the clouds' SDKs and the engine's probes use it.
type noCloud struct{ asked sync.Map }

func (n *noCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	n.asked.Store(r.URL.Host, true)
	return nil, net.ErrClosed
}

// engine is a parent with the stand-in adapter of this pack.
type engine struct {
	t       *testing.T
	work    string // the engine's work folder
	tofu    string // the calls of OpenTofu, one per line
	adapter *Provider
	cloud   *noCloud
}

func newEngine(t *testing.T) *engine {
	t.Helper()
	root := t.TempDir()
	e := &engine{t: t, work: filepath.Join(root, "work"), tofu: filepath.Join(root, "tofu.calls"), cloud: &noCloud{}}
	tofutest.OnPath(t, tofutest.Find(t), `echo "$1" >> '`+e.tofu+`'`)

	module := filepath.Join(root, "modules", Name)
	must(t, os.MkdirAll(module, 0o700))
	variables, err := os.ReadFile(filepath.Join(moduleDir(), "variables.tf"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(module, "variables.tf"), variables, 0o600))
	must(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte(plannedModule), 0o600))
	pack, err := os.ReadFile(filepath.Join(moduleDir(), "pack.yaml"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(module, "pack.yaml"), pack, 0o600))

	dir, own, transport := provisioner.ProvidersDir, provisioner.OwnVariables, http.DefaultTransport
	provisioner.ProvidersDir = filepath.Dir(moduleDir())
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) { return upstream.Variables{}, false, nil }
	provisioner.SetKeyVault(&vault{})
	http.DefaultTransport = e.cloud
	t.Cleanup(func() {
		provisioner.ProvidersDir, provisioner.OwnVariables, http.DefaultTransport = dir, own, transport
	})

	r := newRegistry(t, "amd64", true)
	for name, value := range map[string]string{
		"CATALYST_TOFU_MODULE_PATH": module, "CATALYST_TOFU_WORKDIR": e.work,
		"CATALYST_API_PUBLIC_URL": "https://console.parent.example/sovereign", "CATALYST_EGRESS_CIDRS": "198.51.100.10/32",
		provisioner.EnvNodeContentDigest: r.pin, provisioner.EnvNodeContentVersion: testVersion,
	} {
		t.Setenv(name, value)
	}

	// The registered adapter, as the engine finds it, with the stand-ins.
	found, err := providers.Get(Name)
	must(t, err)
	e.adapter = found.(*Provider)
	before := *e.adapter
	*e.adapter = *adapter(t, r)
	e.adapter.destroy = before.destroy
	t.Cleanup(func() { *e.adapter = before })
	return e
}

// request is what the console sends for the stand-in.
func (s *standIn) request(id, fqdn string) provisioner.Request {
	given := s.creds().Raw
	maps.Copy(given, map[string]string{
		fieldNodeIP: "192.0.2.10", fieldEndpoint: "https://203.0.113.9", fieldRegion: "store-region",
		fieldBucket: "backups", fieldAccessKey: "an-access-key", fieldSecretKey: storeSecret,
	})
	return provisioner.Request{
		Provider: Name, DeploymentID: id, SovereignFQDN: fqdn, OrgName: "Example", OrgEmail: "owner@example.test",
		SSHPublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA owner@example.test",
		GHCRPullToken: "test-pull-token", HarborRobotToken: "test-robot-token", KubeconfigBearerToken: strings.Repeat("0123456789abcdef", 4),
		AdminCIDRs: []string{"192.0.2.0/28"}, Credentials: given,
		Region: "site-1", Regions: []provisioner.RegionSpec{{Provider: Name, CloudRegion: "site-1"}},
		ObjectStorageBucket: New().BucketNameForDeployment(fqdn, id),
	}
}

// install admits req as the API does, runs the engine on it and returns every
// event it sent.
func (e *engine) install(ctx context.Context, req provisioner.Request) (*provisioner.Result, string, error) {
	e.t.Helper()
	if _, err := provisioner.AdmitRequest(&req); err != nil {
		return nil, "", err
	}
	events := make(chan provisioner.Event, 4096)
	res, err := provisioner.New().Provision(ctx, req, events)
	close(events)
	var said strings.Builder
	for ev := range events {
		said.WriteString(ev.Phase + " " + ev.Level + " " + ev.Message + "\n")
	}
	return res, said.String(), err
}

func (e *engine) tofuCalls() []string {
	raw, err := os.ReadFile(e.tofu)
	if os.IsNotExist(err) {
		return nil
	}
	must(e.t, err)
	return strings.Fields(string(raw))
}

// nowhere fails when a secret of the installation is in said or in a file of
// the work folder.
func (e *engine) nowhere(said string, secrets ...string) {
	e.t.Helper()
	files := 0
	must(e.t, filepath.WalkDir(e.work, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path) //nolint:gosec // a file of the test
		if err != nil {
			return err
		}
		files++
		for _, secret := range secrets {
			if strings.Contains(string(raw), secret) {
				e.t.Errorf("a secret is in the file %s of the work folder", filepath.Base(path))
			}
		}
		return nil
	}))
	if files == 0 {
		e.t.Error("no file of the work folder was read")
	}
	for _, secret := range secrets {
		if strings.Contains(said, secret) {
			e.t.Error("a secret is in what the engine said")
		}
	}
}

func (s *standIn) secrets(id string) []string {
	out := []string{plannedToken(id), storeSecret}
	for _, l := range strings.Split(s.key, "\n") {
		if len(l) > 20 && !strings.HasPrefix(l, "-----") {
			out = append(out, l)
		}
	}
	return out
}

var wholeInstall = []string{"machine-check", "machine-prepare", "machine-content", "run"}

// TestEngine_InstallsOnAGivenServer: one request brings the whole Sovereign up.
// The server gets the planned document over the standard input of the first
// boot, the result carries the server's address for the names and the
// hand-over, no secret is left behind and no cloud is asked.
func TestEngine_InstallsOnAGivenServer(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	res, said, err := e.install(context.Background(), s.request(testID, "sov.example.test"))
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if got := s.actions(); !slices.Equal(got, wholeInstall) {
		t.Errorf("the server ran %q, want %q", got, wholeInstall)
	}
	var document struct{ Values map[string]string }
	must(t, json.Unmarshal([]byte(s.input("run")), &document))
	if want := map[string]string{"token": plannedToken(testID), "node": "192.0.2.10", "storage": "https://203.0.113.9", "class": "lvm-data"}; !maps.Equal(document.Values, want) {
		t.Errorf("the first boot got %v, want %v", document.Values, want)
	}
	if res.ControlPlaneIP != "127.0.0.1" || res.LoadBalancerIP != "127.0.0.1" || res.SovereignFQDN != "sov.example.test" {
		t.Errorf("the result: %+v", res)
	}
	if !strings.Contains(said, "the first boot of the Sovereign ended well") {
		t.Errorf("the page does not say how the first boot ended:\n%s", said)
	}
	written, err := json.Marshal(res)
	must(t, err)
	e.nowhere(said+string(written)+strings.Join(s.commands(), "\n"), s.secrets(testID)...)
	e.cloud.asked.Range(func(host, _ any) bool {
		t.Errorf("the engine asked %v", host)
		return true
	})
}

// TestEngine_InstallsWithoutAStoreOutside: an owner who gives none of the five
// values gets the whole Sovereign. The module is told of no store, so it takes
// the kit's own, and the removal asks for the server's key alone (INF-647).
func TestEngine_InstallsWithoutAStoreOutside(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	req := s.request(testID, "sov.example.test")
	maps.Copy(req.Credentials, noStore)
	_, said, err := e.install(context.Background(), req)
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if got := s.actions(); !slices.Equal(got, wholeInstall) {
		t.Errorf("the server ran %q, want %q", got, wholeInstall)
	}
	var document struct{ Values map[string]string }
	must(t, json.Unmarshal([]byte(s.input("run")), &document))
	if got := document.Values["storage"]; got != "" {
		t.Errorf("the module was told of the store %q", got)
	}
	e.cloud.asked.Range(func(host, _ any) bool {
		t.Errorf("the engine asked %v", host)
		return true
	})
	for _, f := range packProfile(t).Spec.Credentials.Fields {
		if f.Required && strings.HasPrefix(f.Key, "object_storage_") {
			t.Errorf("the owner is asked for %s", f.Key)
		}
	}
}

// TestEngine_RefusesTheServerAsItsOwnStore: at the API, and when a name leads to
// the server, in the look before the plan. Nothing ran on the server.
func TestEngine_RefusesTheServerAsItsOwnStore(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	req := s.request(testID, "sov.example.test")
	req.Credentials[fieldEndpoint] = "https://192.0.2.10:9000"
	if code, err := provisioner.AdmitRequest(&req); err == nil || code != http.StatusBadRequest || !strings.Contains(err.Error(), "is the server itself") {
		t.Errorf("the API answers %d, %v", code, err)
	}
	e.adapter.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.0.2.10")}, nil
	}
	req.Credentials[fieldEndpoint] = "https://store.example.test:9000"
	_, said, err := e.install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "is the server itself") {
		t.Fatalf("the run ended with %v", err)
	}
	if got := e.tofuCalls(); got != nil || s.commands() != nil {
		t.Errorf("OpenTofu ran %q, the server %q", got, s.commands())
	}
	for _, secret := range s.secrets(testID) {
		if strings.Contains(said+err.Error(), secret) {
			t.Error("a secret is in what the engine said")
		}
	}
}

// TestEngine_AFailedFirstBootSaysNoSecret: the run ends with the server's own
// reason and nothing of the document.
func TestEngine_AFailedFirstBootSaysNoSecret(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	s.says["run"] = failed("the cluster did not come up")
	_, said, err := e.install(context.Background(), s.request(testID, "sov.example.test"))
	if err == nil || !strings.Contains(err.Error(), "the cluster did not come up") || !strings.Contains(err.Error(), "post-apply") {
		t.Fatalf("the run ended with %v", err)
	}
	e.nowhere(said+err.Error(), s.secrets(testID)...)
}

// TestEngine_AnUnfitServerKeepsEverything: a server whose check fails is left
// as it was: nothing but the look ran, and nothing was planned.
func TestEngine_AnUnfitServerKeepsEverything(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	s.says["machine-check"] = failed("the server does not fit", `{"check":"disks","state":"refused","subject":"a","reason":"holds data","repair":"name an empty disk"}`)
	_, said, err := e.install(context.Background(), s.request(testID, "sov.example.test"))
	if err == nil {
		t.Fatal("a server that does not fit was installed")
	}
	if !strings.Contains(said+err.Error(), "name an empty disk") {
		t.Errorf("the repair is not said: %v\n%s", err, said)
	}
	if got := s.actions(); !slices.Equal(got, []string{"machine-check"}) {
		t.Errorf("the server ran %q", got)
	}
	if got := e.tofuCalls(); got != nil {
		t.Errorf("OpenTofu ran: %q", got)
	}
}

// TestEngine_RefusesItsOwnNetworks: a request that names the parent's own
// cluster or this machine opens no connection, at the API and in the engine.
func TestEngine_RefusesItsOwnNetworks(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	outboundtest.StandIns(t, own...)
	listener := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(listener.Addr)
	for where, address := range notAnotherMachine {
		req := s.request(testID, "sov.example.test")
		req.Credentials[fieldAddress] = address + ":" + port
		if code, err := provisioner.AdmitRequest(&req); err == nil || code != http.StatusBadRequest {
			t.Errorf("%s: the API answers %d, %v", where, code, err)
		}
		if _, err := provisioner.New().Provision(context.Background(), req, make(chan provisioner.Event, 64)); err == nil {
			t.Errorf("%s: the engine installed", where)
		}
	}
	listener.Untouched(t)
	if got := e.tofuCalls(); got != nil || s.commands() != nil {
		t.Errorf("OpenTofu ran %q, the server %q", got, s.commands())
	}
}

// TestEngine_AnotherHostKeyTheSecondTime: a retry that reaches another machine
// under the same address ends before a command, a document or a key goes there.
func TestEngine_AnotherHostKeyTheSecondTime(t *testing.T) {
	e, s, stranger := newEngine(t), newStandIn(t), newStandIn(t)
	s.says["machine-prepare"] = ok("restart-needed: once")
	req := s.request(testID, "sov.example.test")
	if _, _, err := e.install(context.Background(), req); err == nil || !strings.Contains(err.Error(), "needs one restart") {
		t.Fatalf("the first run ended with %v", err)
	}
	before := len(e.tofuCalls())
	req.Credentials[fieldAddress], stranger.key = stranger.addr, s.key
	_, said, err := e.install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "shows the host key "+stranger.hostKey+" and not the one given") {
		t.Fatalf("the run to a server with another host key ended with %v", err)
	}
	if got := stranger.commands(); got != nil {
		t.Errorf("commands ran on the other machine: %q", got)
	}
	if after := len(e.tofuCalls()); after != before {
		t.Errorf("OpenTofu ran %d times after the other host key", after-before)
	}
	e.nowhere(said+err.Error(), s.secrets(testID)...)
}

// TestEngine_GoesOnAfterABreak: a run that broke off after the disks were
// prepared is finished by the next one, which boots the same document.
func TestEngine_GoesOnAfterABreak(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	s.oneRecord(t) // the broken run leaves the record of its preparation on the server
	s.brokenLayer = true
	req := s.request(testID, "sov.example.test")
	if _, _, err := e.install(context.Background(), req); err == nil {
		t.Fatal("the broken run ended well")
	}
	if got, want := s.actions(), wholeInstall[:3]; !slices.Equal(got, want) {
		t.Fatalf("the broken run ran %q, want %q", got, want)
	}
	s.brokenLayer = false
	if _, said, err := e.install(context.Background(), req); err != nil {
		t.Fatalf("the second run: %v\n%s", err, said)
	}
	if got := s.actions()[3:]; !slices.Equal(got, wholeInstall) {
		t.Errorf("the second run ran %q, want %q", got, wholeInstall)
	}
	if !strings.Contains(s.input("run"), plannedToken(testID)) {
		t.Error("the second run did not boot the planned document")
	}
}

// oneRecord gives the stand-in the rule of the real program: the record of the
// machine names one installation, and the look of another one is refused.
func (s *standIn) oneRecord(t *testing.T) {
	s.program = func(action, input string) string {
		if action != "machine-check" && action != "machine-prepare" {
			return ""
		}
		var w plan
		if err := json.Unmarshal([]byte(input), &w); err != nil || w.Installation == "" {
			t.Errorf("%s got no plan that names its installation: %v", action, err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		var on record
		if s.record != "" {
			_ = json.Unmarshal([]byte(s.record), &on)
		}
		if on.Installation != "" && on.Installation != w.Installation {
			return failed("the machine was made fit for another installation")
		}
		if action == "machine-prepare" {
			s.record = recordOf(w.Installation, false)
		}
		return ""
	}
}

// TestEngine_ASecondRequestForTheSameServer: each run tells the server which
// installation it is, so the second one is refused by the look, changes
// nothing there and plans nothing; its wipe leaves the first one alone.
func TestEngine_ASecondRequestForTheSameServer(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	s.oneRecord(t)
	if _, said, err := e.install(context.Background(), s.request(testID, "sov.example.test")); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	ran, planned := len(s.actions()), len(e.tofuCalls())
	second := s.request(otherID, "other.example.test")
	if _, _, err := e.install(context.Background(), second); err == nil || !strings.Contains(err.Error(), "another installation") {
		t.Fatalf("the second request ended with %v", err)
	}
	if got := s.actions()[ran:]; !slices.Equal(got, []string{"machine-check"}) {
		t.Errorf("the second request ran %q", got)
	}
	if got := len(e.tofuCalls()); got != planned {
		t.Error("the second request planned")
	}
	if out, err := e.adapter.Wipe(context.Background(), providers.WipeSpec{DeploymentID: otherID, SovereignFQDN: "other.example.test", Creds: providers.ProviderCreds{Raw: second.Credentials}}, nil); err != nil || out == nil {
		t.Fatalf("the wipe of the second: %v", err)
	}
	if slices.Contains(s.actions(), "machine-remove") {
		t.Error("the wipe of the second request removed the first installation")
	}
}

// TestEngine_ARemovalWhileItInstalls: the removal ends the run (the handler
// waits for it), nothing more is done on the server, and the removal finds
// what the run had begun and ends the state of OpenTofu too.
func TestEngine_ARemovalWhileItInstalls(t *testing.T) {
	e, s := newEngine(t), newStandIn(t)
	prepares, goOn := make(chan struct{}), make(chan struct{})
	t.Cleanup(sync.OnceFunc(func() { close(goOn) }))
	s.program = func(action, _ string) string {
		if action == "machine-prepare" {
			s.mu.Lock()
			s.record = recordOf(testID, false)
			s.mu.Unlock()
			close(prepares)
			<-goOn
		}
		return ""
	}
	ctx, end := context.WithCancel(context.Background())
	defer end()
	ended := make(chan error, 1)
	req := s.request(testID, "sov.example.test")
	go func() {
		_, _, err := e.install(ctx, req)
		ended <- err
	}()
	select {
	case <-prepares:
	case err := <-ended:
		t.Fatalf("the run ended before the server was prepared: %v", err)
	}
	end()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the run ended well")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not end")
	}
	out, err := e.adapter.Wipe(context.Background(), providers.WipeSpec{
		DeploymentID: testID, SovereignFQDN: req.SovereignFQDN, Creds: providers.ProviderCreds{Raw: req.Credentials},
		Recorded: providers.RecordedPlace{Regions: s.spec().Regions, Workdir: testID},
	}, nil)
	must(t, err)
	if !out.VerifiedZeroOrphans || !out.TofuDestroyed || len(out.Errors) != 0 {
		t.Errorf("the removal: %+v", out)
	}
	if got, want := s.actions(), []string{"machine-check", "machine-prepare", "machine-remove"}; !slices.Equal(got, want) {
		t.Errorf("the server ran %q, want %q", got, want)
	}
}
