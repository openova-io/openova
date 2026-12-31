// owners_machine_wipe_test.go: the wipe of a Sovereign on a machine that
// belongs to somebody else, through the engine and not the adapter alone.
package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	givenserver "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/given-server"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// omFake is the real adapter of the pack with every capability it states; only
// its Wipe is recorded instead of run, so no machine is needed.
type omFake struct{ *givenserver.Provider }

const omName = "omfake"

func (omFake) Name() string { return omName }

func (omFake) Wipe(ctx context.Context, spec providers.WipeSpec, say func(string)) (*providers.WipeResult, error) {
	return s5Fake{name: omName}.Wipe(ctx, spec, say)
}

func init() { providers.RegisterProvider(omName, omFake{givenserver.New()}) }

// The drain deletes every volume claim after it set the volumes to Delete. A
// provider whose volumes stay with the machine's owner is never drained; one
// that does not say so is drained once, right before its wipe.
func TestWipe_VolumesOfTheMachinesOwnerAreNotDrained(t *testing.T) {
	for provider, want := range map[string][]string{
		omName: {"wipe " + omName},
		s5A:    {"drain home", "wipe " + s5A},
	} {
		t.Run(provider, func(t *testing.T) {
			s5Reset()
			req := provisioner.Request{
				SovereignFQDN: "sov.example.test",
				Regions:       []provisioner.RegionSpec{{Provider: provider, CloudRegion: "ra"}},
			}
			calls := providergroup.Calls("dep-owner", req, t.TempDir(), nil, providergroup.CallCredentials)
			in := providergroup.WipeInput{
				DeploymentID: "dep-owner", FQDN: req.SovereignFQDN,
				Drain: func(context.Context) { s5Record("drain", "home", "dep-owner", nil) },
			}
			groups := providergroup.WipeAll(context.Background(), in, calls, func(string, string, string) {})
			if len(groups) != 1 || !groups[0].TofuDestroyed {
				t.Fatalf("reports: %+v", groups)
			}
			var got []string
			s5Mu.Lock()
			for _, c := range s5Seen {
				got = append(got, c.Op+" "+c.Provider)
			}
			s5Mu.Unlock()
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("calls = %v, want %v", got, want)
			}
		})
	}
}

// Every other pack is drained as before: only the pack of an owner's machine
// states that the volumes stay.
func TestOnlyThePackOfAnOwnersMachineKeepsItsVolumes(t *testing.T) {
	names := providers.Names()
	for _, cloud := range []string{"aws", "hetzner", "huawei", givenserver.Name} {
		if !slices.Contains(names, cloud) {
			t.Errorf("%s is not registered: %v", cloud, names)
		}
	}
	for _, name := range names {
		_, kept, err := providers.As[providers.KeptVolumes](name)
		_, fixed, _ := providers.As[providers.MachineNamer](name)
		if want := name == givenserver.Name || name == omName; err != nil || kept != want || fixed != want {
			t.Errorf("%s: keeps its volumes = %v, names its machine = %v (%v), want %v", name, kept, fixed, err, want)
		}
	}
}

// omKey is a fresh private key, as its owner gives it and as a signer.
func omKey(t *testing.T) (string, ssh.Signer) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), signer
}

// The credential check tells a server that does not let the key in apart from
// one that does not answer.
func TestValidateCredentials_OwnersServerRejectsTheKey(t *testing.T) {
	outboundtest.StandIns(t)
	_, host := omKey(t)
	conf := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, errors.New("not this one")
	}}
	conf.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _, _, _ = ssh.NewServerConn(c, conf)
			_ = c.Close()
		}
	}()
	key, _ := omKey(t)
	for address, want := range map[string]struct {
		code int
		says string
	}{
		l.Addr().String(): {http.StatusOK, "credentials rejected"},
		"127.0.0.1:1":     {http.StatusServiceUnavailable, "could not reach"},
	} {
		body, err := json.Marshal(map[string]any{"provider": givenserver.Name, "credentials": map[string]string{
			"server_address": address, "server_host_key": ssh.FingerprintSHA256(host.PublicKey()),
			"server_key": key, "server_disks": "/dev/disk/by-id/nvme-EXAMPLE",
			"object_storage_endpoint": "https://s3.example.test", "object_storage_region": "r", "object_storage_bucket": "b",
			"object_storage_access_key": "a", "object_storage_secret_key": "s",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if code, got := postValidate(t, string(body)); code != want.code || got.Valid || !strings.Contains(got.Message, want.says) {
			t.Errorf("%s: got %d %+v, want %d %q", address, code, got, want.code, want.says)
		}
	}
}

// omWipe asks the handler for the wipe of a deployment of the real pack whose
// recorded server does not answer. extra is laid over the key in the body.
func omWipe(t *testing.T, extra map[string]string) (*Handler, *store.Store, *fakePDM, *Deployment, int, string) {
	t.Helper()
	outboundtest.StandIns(t)
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	key, _ := omKey(t)
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	pool := &fakePDM{}
	h := NewWithStoreAndKubeconfigsDir(silentLogger(), pool, st, t.TempDir())
	dep := s5Dep("1a2b3c4d5e6f7a8b", false)
	dep.Request.Provider = givenserver.Name
	dep.Request.Regions = []provisioner.RegionSpec{{Provider: givenserver.Name, CloudRegion: "site-1"}}
	dep.Request.SovereignDomainMode = "pool"
	dep.pdmPoolDomain, dep.pdmSubdomain = "pool.example", dep.ID
	dep.Request.Credentials = map[string]string{
		"server_address":  "127.0.0.1:1",
		"server_host_key": "SHA256:" + strings.Repeat("a", 43),
		"server_key":      provisioner.RedactedMarker,
		"server_disks":    "/dev/disk/by-id/nvme-EXAMPLE",
		// Every installation has a store outside its machine.
		"object_storage_endpoint":   "https://s3.example.test",
		"object_storage_region":     "r",
		"object_storage_bucket":     "b",
		"object_storage_access_key": provisioner.RedactedMarker,
		"object_storage_secret_key": provisioner.RedactedMarker,
	}
	h.deployments.Store(dep.ID, dep)
	h.persistDeployment(dep)
	creds := map[string]string{"server_key": key, "object_storage_access_key": "a", "object_storage_secret_key": "s"}
	for k, v := range extra {
		creds[k] = v
	}
	body, err := json.Marshal(map[string]any{"credentials": creds})
	if err != nil {
		t.Fatal(err)
	}
	w := callWipeDeployment(h, dep.ID, "", string(body))
	return h, st, pool, dep, w.Code, w.Body.String()
}

// The server is away: its cluster stands, so the parent forgets nothing.
func TestWipe_OwnersServerAwayKeepsTheRecordAndTheName(t *testing.T) {
	h, st, pool, dep, code, answer := omWipe(t, nil)
	if code != http.StatusAccepted {
		t.Fatalf("status %d: %s", code, answer)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	report := reportOf(t, dep)
	if report["tofuDestroyed"] != false || report["recordRetained"] != true {
		t.Errorf("report %v", report)
	}
	if _, ok := h.deployments.Load(dep.ID); !ok {
		t.Error("the API no longer knows the deployment")
	}
	if rec, err := st.Load(dep.ID); err != nil || rec.Status != "failed" {
		t.Errorf("stored record: %+v, %v", rec.Status, err)
	}
	if got := pool.snapshotReleases(); len(got) != 0 {
		t.Errorf("the pool name was released: %v", got)
	}
}

// Another address or another host key than the recorded one is another machine:
// refused before anything is done, and the answer holds no value.
func TestWipe_AnotherServerThanTheRecordedOneIsRefused(t *testing.T) {
	for field, value := range map[string]string{
		"server_address":  "192.0.2.77",
		"server_host_key": "SHA256:" + strings.Repeat("b", 43),
	} {
		t.Run(field, func(t *testing.T) {
			_, _, _, dep, code, answer := omWipe(t, map[string]string{field: value})
			if code != http.StatusBadRequest || !strings.Contains(answer, `"field":"`+field+`"`) || !strings.Contains(answer, "another machine") {
				t.Fatalf("status %d: %s", code, answer)
			}
			if strings.Contains(answer, value) || strings.Contains(answer, "PRIVATE KEY") {
				t.Errorf("the answer holds a given value: %s", answer)
			}
			dep.mu.Lock()
			defer dep.mu.Unlock()
			if dep.Status != "failed" || dep.lastWipeReport != nil {
				t.Errorf("a wipe began: status %q, report %v", dep.Status, dep.lastWipeReport)
			}
		})
	}
	// The recorded values, given again, are no other machine.
	_, _, _, dep, code, answer := omWipe(t, map[string]string{"server_address": " 127.0.0.1:1 "})
	if code != http.StatusAccepted {
		t.Fatalf("the recorded address: status %d: %s", code, answer)
	}
	waitForWipeDone(t, dep, 60*time.Second)
}
