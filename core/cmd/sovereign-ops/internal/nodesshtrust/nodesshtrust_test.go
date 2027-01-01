package nodesshtrust

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// key returns an SSH public key line of type typ whose blob names name.
func key(typ, name string) string {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(name))) // #nosec G115 -- a key type name of a few bytes
	b.WriteString(name)
	_ = binary.Write(&b, binary.BigEndian, uint32(32))
	b.Write(bytes.Repeat([]byte{7}, 32))
	return typ + " " + base64.StdEncoding.EncodeToString(b.Bytes())
}

var caKey = key("ssh-ed25519", "ssh-ed25519")

func doc(keys ...string) map[string]string {
	if keys == nil {
		keys = []string{}
	}
	b, _ := json.Marshal(map[string][]string{Variable: keys})
	return map[string]string{Key: string(b)}
}

func TestParse(t *testing.T) {
	c, err := parse(nil, io.Discard)
	if err != nil || c != (config{"/host", "catalyst", "acc.guacamole.catalyst", "catalyst-infra", "machine-access"}) {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for _, args := range [][]string{
		{"extra"},
		{"--host", "host"},
		{"--namespace", ""},
		{"--name", ""},
		{"--no-such"},
	} {
		if _, err := parse(args, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%v: %v, want the usage", args, err)
		}
	}
	for _, args := range [][]string{
		{"--login", "root"},
		{"--login", "Catalyst"},
		{"--login", "a b"},
		{"--login", ""},
		{"--principal", "acc.guacamole.catalyst\nroot"},
		{"--principal", "a b"},
		{"--principal", ""},
	} {
		if _, err := parse(args, io.Discard); err == nil || err.Error() == usage {
			t.Errorf("%v: %v, want a refused name", args, err)
		}
	}
}

func TestKeys(t *testing.T) {
	keys, err := Keys(doc(caKey + " the-ca"))
	if err != nil || !reflect.DeepEqual(keys, []string{caKey}) {
		t.Fatalf("one key with a comment: %v %v", keys, err)
	}
	if _, err := Keys(doc()); !errors.Is(err, ops.ErrTransient) {
		t.Errorf("no key yet: %v, want transient", err)
	}
	blob := strings.Fields(caKey)[1]
	short := base64.StdEncoding.EncodeToString([]byte{0, 0})
	long := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 99, 's'})
	for name, data := range map[string]map[string]string{
		"no key":         {},
		"not json":       {Key: "{"},
		"no variable":    {Key: `{"other":[]}`},
		"not a list":     {Key: `{"ssh_ca_public_keys":"x"}`},
		"no blob":        doc("ssh-ed25519"),
		"bad type":       doc("rsa " + blob),
		"bad base64":     doc("ssh-ed25519 !!!"),
		"other type":     doc(key("ssh-rsa", "ssh-ed25519")),
		"short blob":     doc("ssh-ed25519 " + short),
		"length too big": doc("ssh-ed25519 " + long),
		"too many":       doc(caKey, caKey, caKey, caKey, caKey, caKey, caKey, caKey, caKey),
		"too long":       {Key: strings.Repeat(" ", maxDocumentLen+1)},
	} {
		if _, err := Keys(data); err == nil || errors.Is(err, ops.ErrTransient) {
			t.Errorf("%s: %v, want a lasting error", name, err)
		}
	}
}

// node is a node's root in a temporary directory, with the commands it runs
// and the signals it got.
type node struct {
	root    string
	calls   [][]string
	sshdOut string
	sshdErr error
	sshd    func(args []string) ([]byte, error) // answers in place of sshdOut and sshdErr; nil: nobody
	addErr  error
	signals []int
	sigErr  error
}

func newNode(t *testing.T, passwd string) *node {
	t.Helper()
	n := &node{root: t.TempDir(), sshdOut: "port 22\ntrustedusercakeys " + CAFile + "\nauthorizedprincipalsfile " + PrincipalsDir + "/%u\nauthenticationmethods publickey\n"}
	for _, d := range []string{"etc/ssh/sshd_config.d", "run", "proc/1", "proc/4242"} {
		if err := os.MkdirAll(filepath.Join(n.root, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	n.file(t, "/etc/passwd", passwd)
	n.file(t, PIDFile, "4242\n")
	n.file(t, "/proc/4242/comm", "sshd\n")
	oldRun, oldSignal := run, signal
	run = func(_ context.Context, root, name string, args ...string) ([]byte, error) {
		if root != n.root {
			t.Errorf("%s runs in %s, not the node's root %s", name, root, n.root)
		}
		n.calls = append(n.calls, append([]string{name}, args...))
		if name == useradd {
			return []byte("useradd said no"), n.addErr
		}
		if n.sshd != nil {
			return n.sshd(args)
		}
		return []byte(n.sshdOut), n.sshdErr
	}
	signal = func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGHUP {
			t.Errorf("signal %v, want SIGHUP", sig)
		}
		n.signals = append(n.signals, pid)
		return n.sigErr
	}
	t.Cleanup(func() { run, signal = oldRun, oldSignal })
	return n
}

func (n *node) file(t *testing.T, path, body string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(n.root, path), []byte(body), 0o644) // #nosec G306 -- a file of the test's node, readable as the node's own
	if err != nil {
		t.Fatal(err)
	}
}

func (n *node) read(t *testing.T, path string) (string, fs.FileMode, bool) {
	t.Helper()
	to := filepath.Join(n.root, path)
	info, err := os.Stat(to)
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, false
	}
	b, err := os.ReadFile(to) // #nosec G304 -- a file of the test's node
	if err != nil {
		t.Fatal(err)
	}
	return string(b), info.Mode().Perm(), true
}

const passwd = "root:x:0:0:root:/root:/bin/bash\ncatalysts:x:1001:1001::/home/catalysts:/bin/sh\n" //nolint:gosec // G101: rows of a test /etc/passwd, no password among them

var dropIn = "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User catalyst\n  AuthenticationMethods publickey\n"

func TestTrustAFreshNode(t *testing.T) {
	n := newNode(t, passwd)
	other := key("ecdsa-sha2-nistp256", "ecdsa-sha2-nistp256")
	ev, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey, other})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{sshd, "-T", "-C", "user=catalyst,host=localhost,addr=127.0.0.1"},
		{useradd, "--create-home", "--shell", "/bin/bash", "--password", "*", "catalyst"},
		{sshd, "-T", "-C", "user=catalyst,host=localhost,addr=127.0.0.1"},
	}
	if !reflect.DeepEqual(n.calls, want) {
		t.Errorf("calls %q, want %q", n.calls, want)
	}
	for path, body := range map[string]string{
		CAFile:                      caKey + "\n" + other + "\n",
		PrincipalsDir + "/catalyst": "acc.guacamole.catalyst\n",
		DropIn:                      dropIn,
	} {
		got, mode, ok := n.read(t, path)
		if !ok || got != body || mode != 0o644 {
			t.Errorf("%s: %q %v %v, want %q 0644", path, got, mode, ok, body)
		}
	}
	if !reflect.DeepEqual(n.signals, []int{4242}) {
		t.Errorf("signals %v, want SIGHUP to 4242", n.signals)
	}
	for _, e := range []string{"login catalyst created", CAFile + " written", "sshd -T reads the trust for catalyst", "sshd 4242 reloads"} {
		if !strings.Contains(strings.Join(ev, "\n"), e) {
			t.Errorf("evidence %q lacks %q", ev, e)
		}
	}
	if info, err := os.Stat(filepath.Join(n.root, "run", "sshd")); err != nil || !info.IsDir() {
		t.Errorf("the privilege separation directory is not there for sshd -T: %v", err)
	}
}

func TestTrustAgainChangesNothingAndSignals(t *testing.T) {
	n := newNode(t, passwd+"catalyst:x:1002:1002::/home/catalyst:/bin/bash\n")
	keys := []string{caKey}
	if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", keys); err != nil {
		t.Fatal(err)
	}
	n.calls = nil
	ev, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", keys)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.calls) != 2 || n.calls[0][0] != sshd || n.calls[1][0] != sshd {
		t.Errorf("calls %q, want sshd -T alone: the login exists", n.calls)
	}
	joined := strings.Join(ev, "\n")
	for _, e := range []string{"login catalyst exists", CAFile + " holds the right bytes", DropIn + " holds the right bytes"} {
		if !strings.Contains(joined, e) {
			t.Errorf("evidence %q lacks %q", ev, e)
		}
	}
	if strings.Contains(joined, " written") {
		t.Errorf("evidence %q: a file was rewritten", ev)
	}
	if !reflect.DeepEqual(n.signals, []int{4242, 4242}) {
		t.Errorf("signals %v, want one per run", n.signals)
	}
}

func TestTrustRewritesAChangedKeyOrMode(t *testing.T) {
	n := newNode(t, passwd)
	n.file(t, CAFile, "ssh-rsa old\n")
	if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := n.read(t, CAFile); got != caKey+"\n" {
		t.Errorf("CA file %q, want the new key", got)
	}
	if err := os.Chmod(filepath.Join(n.root, DropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey})
	if err != nil || !strings.Contains(strings.Join(ev, "\n"), DropIn+" written") {
		t.Errorf("a drop-in of mode 0600 is not rewritten: %q %v", ev, err)
	}
	if _, mode, _ := n.read(t, DropIn); mode != 0o644 {
		t.Errorf("drop-in mode %v, want 0644", mode)
	}
}

func TestTrustPutsTheFilesBackWhenSshdDoesNotReadThem(t *testing.T) {
	for name, set := range map[string]func(*node){
		"sshd -T fails": func(n *node) { n.sshdErr = errors.New("exit status 255") },
		"no trusted keys": func(n *node) {
			n.sshdOut = strings.Replace(n.sshdOut, "trustedusercakeys "+CAFile, "trustedusercakeys none", 1)
		},
		"other principals file": func(n *node) { n.sshdOut = strings.Replace(n.sshdOut, PrincipalsDir+"/%u", "none", 1) },
		"password still accepted": func(n *node) {
			n.sshdOut = strings.Replace(n.sshdOut, "authenticationmethods publickey", "authenticationmethods any", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, passwd)
			n.file(t, CAFile, "ssh-rsa old\n")
			set(n)
			if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
				t.Fatal("a configuration sshd does not read is accepted")
			}
			if got, mode, ok := n.read(t, CAFile); !ok || got != "ssh-rsa old\n" || mode != 0o644 {
				t.Errorf("CA file %q %v %v, want the old one back", got, mode, ok)
			}
			for _, path := range []string{PrincipalsDir + "/catalyst", DropIn} {
				if _, _, ok := n.read(t, path); ok {
					t.Errorf("%s is left behind", path)
				}
			}
			if len(n.signals) != 0 {
				t.Errorf("sshd signalled %v", n.signals)
			}
		})
	}
}

// The configuration of a distribution that reads no drop-in folder gets one
// Include in front, once, and the file as it was stays beside it.
func TestTrustANodeThatReadsNoDropIn(t *testing.T) {
	const own = "#Include /etc/ssh/sshd_config.d/*.conf\nPort 22\nMatch User deploy\n  Include /etc/ssh/sshd_config.d/*.conf\n"
	n := newNode(t, passwd)
	n.file(t, MainFile, own)
	if err := os.Chmod(filepath.Join(n.root, MainFile), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err != nil {
			t.Fatal(err)
		}
		if got, mode, _ := n.read(t, MainFile); got != "Include "+DropIn+"\n"+own || mode != 0o600 {
			t.Errorf("sshd_config %q %v, want one Include in front of the node's own lines and its mode", got, mode)
		}
		if got, mode, _ := n.read(t, KeptMain); got != own || mode != 0o600 {
			t.Errorf("the kept file %q %v, want the node's own", got, mode)
		}
	}

	// A distribution's update brings its own file again: the Include comes
	// back, and the first kept file stays.
	n.file(t, MainFile, "Port 2222\n")
	if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := n.read(t, MainFile); got != "Include "+DropIn+"\nPort 2222\n" {
		t.Errorf("sshd_config after an update %q", got)
	}
	if got, _, _ := n.read(t, KeptMain); got != own {
		t.Errorf("the kept file is replaced: %q", got)
	}
}

func TestTrustPutsTheConfigurationBack(t *testing.T) {
	n := newNode(t, passwd)
	n.file(t, MainFile, "Port 22\n")
	n.sshd = n.reads(t, false)
	if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
		t.Fatal("a configuration sshd refuses is accepted")
	}
	if got, _, _ := n.read(t, MainFile); got != "Port 22\n" {
		t.Errorf("sshd_config %q, want the node's own back", got)
	}
	if _, _, ok := n.read(t, KeptMain); ok {
		t.Error("a kept file is left behind")
	}
	if _, _, ok := n.read(t, DropIn); ok {
		t.Error("the drop-in is left behind")
	}
}

func TestIncludesDropIn(t *testing.T) {
	for config, want := range map[string]bool{
		"Include /etc/ssh/sshd_config.d/*.conf\n":                   true,
		"# text\n\n  include \"/etc/ssh/sshd_config.d/*.conf\"\r\n": true,
		"Include=sshd_config.d/*.conf\n":                            true,
		"Include /etc/ssh/other.conf " + DropIn + "\n":              true,
		"": false,
		"#Include /etc/ssh/sshd_config.d/*.conf\n":                  false,
		"Include /etc/ssh/sshd_config.d/50-*.conf\n":                false,
		"Include /etc/crypto-policies/back-ends/*.config\nPort 1\n": false,
		"Match all\nInclude /etc/ssh/sshd_config.d/*.conf\n":        false,
	} {
		if got := includesDropIn(config); got != want {
			t.Errorf("%q: %v, want %v", config, got, want)
		}
	}
	n := newNode(t, passwd)
	n.file(t, MainFile, "Include /etc/ssh/sshd_config.d/*.conf\n")
	if files, err := include(n.root); err != nil || files != nil {
		t.Errorf("a node that reads the folder: %v %v, want nothing to write", files, err)
	}
}

func TestTrustFailures(t *testing.T) {
	t.Run("useradd fails", func(t *testing.T) {
		n := newNode(t, passwd)
		n.addErr = errors.New("exit status 1")
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil || !strings.Contains(err.Error(), "useradd said no") {
			t.Fatalf("%v, want the useradd output", err)
		}
		if _, _, ok := n.read(t, CAFile); ok {
			t.Error("a file is written for a login that is not there")
		}
	})
	t.Run("no passwd", func(t *testing.T) {
		n := newNode(t, passwd)
		if err := os.Remove(filepath.Join(n.root, "etc/passwd")); err != nil {
			t.Fatal(err)
		}
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
			t.Fatal("a node without /etc/passwd is accepted")
		}
	})
	t.Run("not a regular file", func(t *testing.T) {
		n := newNode(t, passwd)
		if err := os.Symlink("/etc/shadow", filepath.Join(n.root, DropIn)); err != nil {
			t.Fatal(err)
		}
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
			t.Fatal("a symbolic link is replaced")
		}
		for _, path := range []string{CAFile, PrincipalsDir + "/catalyst"} {
			if _, _, ok := n.read(t, path); ok {
				t.Errorf("%s is left behind", path)
			}
		}
	})
	t.Run("SIGHUP fails", func(t *testing.T) {
		n := newNode(t, passwd)
		n.sigErr = syscall.EPERM
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
			t.Fatal("a refused SIGHUP is a success")
		}
	})
	t.Run("pid file holds no pid", func(t *testing.T) {
		n := newNode(t, passwd)
		n.file(t, PIDFile, "x\n")
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil {
			t.Fatal("a pid file without a pid is accepted")
		}
	})
	t.Run("pid file names pid 1", func(t *testing.T) {
		n := newNode(t, passwd)
		n.file(t, PIDFile, "1\n")
		n.file(t, "/proc/1/comm", "sshd\n")
		if _, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey}); err == nil || len(n.signals) != 0 {
			t.Fatalf("error %v, signals %v; want an error and no SIGHUP to pid 1", err, n.signals)
		}
	})
}

func TestTrustWithoutARunningSshd(t *testing.T) {
	for name, set := range map[string]func(*testing.T, *node){
		"no pid file": func(t *testing.T, n *node) {
			if err := os.Remove(filepath.Join(n.root, PIDFile)); err != nil {
				t.Fatal(err)
			}
		},
		"a stale pid": func(t *testing.T, n *node) { n.file(t, "/proc/4242/comm", "bash\n") },
		"no such pid": func(t *testing.T, n *node) { n.file(t, PIDFile, "4343\n") },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, passwd)
			set(t, n)
			ev, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey})
			if err != nil {
				t.Fatal(err)
			}
			if len(n.signals) != 0 {
				t.Errorf("signals %v to no sshd", n.signals)
			}
			if last := ev[len(ev)-1]; !strings.Contains(last, "the next one reads the files") {
				t.Errorf("evidence %q", last)
			}
		})
	}
}

func cluster(t *testing.T, status int, data any) *[]string {
	t.Helper()
	var asked []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Method != http.MethodGet {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		asked = append(asked, r.URL.Path)
		w.WriteHeader(status)
		if body, ok := data.(string); ok {
			_, _ = io.WriteString(w, body)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := serviceAccount
	serviceAccount = dir
	t.Cleanup(func() { serviceAccount = old })
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	return &asked
}

func TestMainTrustsTheKeysOfTheConfigMap(t *testing.T) {
	asked := cluster(t, http.StatusOK, doc(caKey+" the-ca"))
	n := newNode(t, passwd)
	ev, err := Main(context.Background(), []string{"--host", n.root, "--login", "ops", "--principal", "acc.guacamole.ops", "--namespace", "ns", "--name", "cm"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/api/v1/namespaces/ns/configmaps/cm"}; !reflect.DeepEqual(*asked, want) {
		t.Errorf("asked %v, want %v", *asked, want)
	}
	if got, _, _ := n.read(t, CAFile); got != caKey+"\n" {
		t.Errorf("CA file %q", got)
	}
	if got, _, _ := n.read(t, PrincipalsDir+"/ops"); got != "acc.guacamole.ops\n" {
		t.Errorf("principals %q", got)
	}
	if len(ev) == 0 || len(n.signals) != 1 {
		t.Errorf("evidence %q signals %v", ev, n.signals)
	}
}

func TestMainReadFailures(t *testing.T) {
	for name, c := range map[string]struct {
		status    int
		data      any
		transient bool
	}{
		"not published": {http.StatusNotFound, "{}", true},
		"no key yet":    {http.StatusOK, doc(), true},
		"refused":       {http.StatusForbidden, "{}", true},
		"server error":  {http.StatusBadGateway, "{}", true},
		"not json":      {http.StatusOK, "{", true},
		"bad request":   {http.StatusBadRequest, "{}", false},
		"not a key":     {http.StatusOK, doc("ssh-ed25519 AAAA"), false},
		"no access key": {http.StatusOK, map[string]string{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cluster(t, c.status, c.data)
			n := newNode(t, passwd)
			_, err := Main(context.Background(), []string{"--host", n.root}, io.Discard)
			if err == nil || errors.Is(err, ops.ErrTransient) != c.transient {
				t.Fatalf("%v, want transient %v", err, c.transient)
			}
			if len(n.calls) != 0 {
				t.Errorf("the node is touched: %q", n.calls)
			}
			if _, _, ok := n.read(t, CAFile); ok {
				t.Error("a CA file is written")
			}
		})
	}
	t.Run("no answer", func(t *testing.T) {
		cluster(t, http.StatusOK, doc(caKey))
		t.Setenv("KUBERNETES_SERVICE_PORT", "1")
		if _, err := Main(context.Background(), []string{"--host", t.TempDir()}, io.Discard); !errors.Is(err, ops.ErrTransient) {
			t.Fatalf("%v, want transient", err)
		}
	})
	t.Run("outside a Pod", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		if _, err := Main(context.Background(), []string{"--host", t.TempDir()}, io.Discard); err == nil || errors.Is(err, ops.ErrTransient) {
			t.Fatalf("%v, want a lasting error", err)
		}
	})
}
