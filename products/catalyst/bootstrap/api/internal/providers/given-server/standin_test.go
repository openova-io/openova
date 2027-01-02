package givenserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	testID      = "0123456789abcdef"
	testVersion = "9.9.9"
	testProgram = "#!the first-boot program\n"
	testDoc     = `{"values":{"token":"a-secret-of-the-installation"}}`
	testFolder  = "/var/tmp/catalyst.AbCd1234"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// newKey is a private key as an owner has it in a file, and its signer.
func newKey(t *testing.T) (string, ssh.Signer) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	must(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	must(t, err)
	return string(pem.EncodeToMemory(block)), signer
}

// standIn is the owner's machine: a real SSH server whose shell knows the
// commands of this package and whose first-boot program answers what the test
// says.
type standIn struct {
	addr, hostKey string
	key           string // the private key it lets in
	arch          string
	record        string // the machine's record; "" = none
	hasProgram    bool   // the node content's program is on it
	noSudo        bool
	brokenLayer   bool              // machine-content reads half and ends
	says          map[string]string // action -> the result line
	// program, when set, is asked before says; "" leaves the answer to says.
	program func(action, input string) string
	mu      sync.Mutex
	ran     []string          // every command, in order
	got     map[string]string // action or file -> its standard input
}

func ok(evidence ...string) string {
	b, _ := json.Marshal(map[string]any{"command": "firstboot", "result": "success", "evidence": evidence, "error": ""})
	return string(b) + "\n"
}

func failed(text string, evidence ...string) string {
	b, _ := json.Marshal(map[string]any{"command": "firstboot", "result": "failed", "evidence": evidence, "error": text})
	return string(b) + "\n"
}

func newStandIn(t *testing.T) *standIn {
	t.Helper()
	outboundtest.StandIns(t)
	private, _ := newKey(t)
	_, host := newKey(t)
	s := &standIn{key: private, arch: "x86_64", hostKey: ssh.FingerprintSHA256(host.PublicKey()), got: map[string]string{}, says: map[string]string{
		"machine-check":   ok(`{"check":"disks","state":"will-change","subject":"a","reason":"gets a file system"}`, `{"check":"room","state":"ok"}`, "fits: the machine can be made fit"),
		"machine-prepare": ok("ready: the machine is fit"),
		"machine-content": ok("content-ready: " + testVersion),
		"run":             ok("complete"),
		"machine-remove":  ok(`{"check":"data","state":"stated","subject":"a","reason":"the data is still there","repair":"when it is not needed any more: machine-remove --installation=\"`+testID+`\" --erase-data"}`, "removed: the cluster is gone, the data is kept"),
	}}
	conf := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		in, err := ssh.ParsePrivateKey([]byte(s.key)) // a test may have given it another one
		if err != nil || !bytes.Equal(k.Marshal(), in.PublicKey().Marshal()) {
			return nil, fmt.Errorf("not this key")
		}
		return nil, nil
	}}
	conf.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	s.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c, conf)
		}
	}()
	return s
}

func (s *standIn) serve(c net.Conn, conf *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, conf)
	if err != nil {
		_ = c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for n := range chans {
		ch, creqs, err := n.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(false, nil)
					continue
				}
				_ = r.Reply(true, nil)
				var p struct{ Command string }
				_ = ssh.Unmarshal(r.Payload, &p)
				out, code := s.exec(p.Command, ch)
				_, _ = io.WriteString(ch, out)
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
				_ = ch.Close()
				return
			}
		}()
	}
}

func (s *standIn) exec(command string, stdin io.Reader) (string, uint32) {
	s.mu.Lock()
	s.ran = append(s.ran, command)
	s.mu.Unlock()
	keep := func(name string, n int64) {
		var b []byte
		if n > 0 {
			b, _ = io.ReadAll(io.LimitReader(stdin, n))
		} else {
			b, _ = io.ReadAll(stdin)
		}
		s.mu.Lock()
		s.got[name] = string(b)
		s.mu.Unlock()
	}
	bare, sudo := strings.CutPrefix(command, "sudo -n ")
	if sudo && s.noSudo {
		return "", 1
	}
	switch {
	case bare == "uname -m":
		return s.arch + "\n", 0
	case bare == "true", strings.HasPrefix(bare, "chmod 700 "+testFolder), bare == "rm -rf -- "+testFolder:
		return "", 0
	case bare == "mktemp -d /var/tmp/catalyst.XXXXXXXX":
		return testFolder + "\n", 0
	case strings.HasPrefix(bare, "cat > "):
		keep(strings.TrimPrefix(bare, "cat > "), 0)
		return "", 0
	case strings.HasPrefix(bare, "if ") && strings.Contains(bare, recordOnMachine):
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.record == "" {
			return "null\n", 0
		}
		return s.record, 0
	case bare == "test -x "+programOnMachine:
		if s.hasProgram {
			return "", 0
		}
		return "", 1
	}
	_, rest, found := strings.Cut(bare, "/sovereign-ops firstboot ")
	if !found {
		return "", 127
	}
	action, _, _ := strings.Cut(rest, " ")
	if action == "machine-content" && s.brokenLayer {
		keep(action, 10)
		return failed("the layer ended early"), 1
	}
	if action != "machine-remove" {
		keep(action, 0)
	}
	line := s.says[action]
	if s.program != nil {
		if own := s.program(action, s.input(action)); own != "" {
			line = own
		}
	}
	if strings.Contains(line, `"result":"failed"`) {
		return line, 1
	}
	return line, 0
}

func (s *standIn) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ran)
}

func (s *standIn) input(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got[name]
}

// actions are the actions of the first-boot program that ran, in order.
func (s *standIn) actions() []string {
	var out []string
	for _, c := range s.commands() {
		if _, rest, found := strings.Cut(c, "/sovereign-ops firstboot "); found {
			a, _, _ := strings.Cut(rest, " ")
			out = append(out, a)
		}
	}
	return out
}

// creds are what the owner of the stand-in gives.
func (s *standIn) creds() providers.ProviderCreds {
	return providers.ProviderCreds{Raw: map[string]string{
		fieldAddress: s.addr, fieldHostKey: s.hostKey, fieldKey: s.key, fieldDisks: "ata-one, /dev/disk/by-path/pci-0",
	}}
}

func (s *standIn) spec() providers.ProvisionSpec {
	return providers.ProvisionSpec{DeploymentID: testID, SovereignFQDN: "sov.example.test", Creds: s.creds(),
		Regions: []providers.RegionSpec{{Code: "site-1", CloudRegion: "site-1", Zone: "site-1a", ControlPlaneSize: "whole-server", WorkerSize: "whole-server"}}}
}

// registry is the registry of the node content: it wants a pull token and
// sends a reader of a layer to another host.
type registry struct {
	client *http.Client
	blobs  map[string][]byte
	pin    string
	layer  string
	leaked string // an Authorization header that reached the other host
	url    string
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

const testRepo = "copy/node-content"

func newRegistry(t *testing.T, arch string, index bool) *registry {
	t.Helper()
	r := &registry{blobs: map[string][]byte{}}
	put := func(b []byte) string { r.blobs[digest(b)] = b; return digest(b) }
	var layer bytes.Buffer
	z := gzip.NewWriter(&layer)
	w := tar.NewWriter(z)
	for _, f := range [][2]string{{"usr/local/bin/other", "x"}, {"./usr/local/bin/sovereign-ops", testProgram}, {"etc/node-content/version", testVersion}} {
		must(t, w.WriteHeader(&tar.Header{Name: f[0], Mode: 0o755, Size: int64(len(f[1])), Typeflag: tar.TypeReg}))
		_, err := io.WriteString(w, f[1])
		must(t, err)
	}
	must(t, w.Close())
	must(t, z.Close())
	r.layer = put(layer.Bytes())
	config := put([]byte(`{"os":"linux","architecture":"` + arch + `"}`))
	r.pin = put([]byte(fmt.Sprintf(`{"config":{"digest":%q},"layers":[{"mediaType":%q,"digest":%q}]}`, config, typeLayer, r.layer)))
	if index {
		r.pin = put([]byte(fmt.Sprintf(`{"manifests":[{"digest":%q,"platform":{"os":"linux","architecture":%q}},{"digest":%q,"platform":{"os":"unknown","architecture":"unknown"}}]}`, r.pin, arch, config)))
	}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.leaked += q.Header.Get("Authorization")
		_, _ = w.Write(r.blobs[strings.TrimPrefix(q.URL.Path, "/")])
	}))
	t.Cleanup(store.Close)
	// Another name than the registry's, so that it is another host.
	elsewhere := strings.Replace(store.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/token" {
			if q.URL.Query().Get("scope") != "repository:"+testRepo+":pull" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"token":"pull"}`)
			return
		}
		if q.Header.Get("Authorization") != "Bearer pull" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+q.Host+`/token",service="s"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		d := q.URL.Path[strings.LastIndex(q.URL.Path, "/")+1:]
		switch {
		case r.blobs[d] == nil || !strings.HasPrefix(q.URL.Path, "/v2/"+testRepo+"/"):
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(q.URL.Path, "/blobs/"):
			http.Redirect(w, q, elsewhere+"/"+d, http.StatusTemporaryRedirect)
		default:
			_, _ = w.Write(r.blobs[d])
		}
	}))
	t.Cleanup(srv.Close)
	r.client, r.url = srv.Client(), srv.URL
	return r
}

func (r *registry) content() (*content, error) {
	return &content{client: r.client, host: r.url, repo: testRepo, digest: r.pin, version: testVersion}, nil
}

// moduleDir is infra/providers/given-server of this repository.
func moduleDir() string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers", Name)
}

// packProfile is the cloud profile of the pack, as the engine reads it.
func packProfile(t *testing.T) *cloudprofile.Profile {
	t.Helper()
	profiles, err := cloudprofile.Load(filepath.Dir(moduleDir()))
	must(t, err)
	p, found := profiles[Name]
	if !found {
		t.Fatalf("no cloud profile %q", Name)
	}
	c := *p
	return &c
}

// adapter is the adapter against the stand-ins.
func adapter(t *testing.T, r *registry) *Provider {
	t.Helper()
	profile := packProfile(t)
	return &Provider{
		destroy: func(context.Context, provisioner.Request, chan<- provisioner.Event) error { return nil },
		content: r.content,
		profile: func(string) (*cloudprofile.Profile, error) { return profile, nil },
	}
}
