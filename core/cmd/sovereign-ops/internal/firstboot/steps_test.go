package firstboot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner records every command; a command whose line ends with a key
// of fail fails that many times (a negative count: always).
type fakeRunner struct {
	mu      sync.Mutex
	cmds    []Cmd
	started []Cmd
	scripts []string
	fail    map[string]int
	logins  []string // what each --from-file=.dockerconfigjson held
}

func (f *fakeRunner) Run(_ context.Context, c Cmd) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, c)
	if c.Name == "sh" && len(c.Args) == 1 && strings.Contains(c.Args[0], "/firstboot/run/") {
		data, _ := os.ReadFile(c.Args[0])
		f.scripts = append(f.scripts, string(data))
	}
	for _, a := range c.Args {
		if p, ok := strings.CutPrefix(a, "--from-file=.dockerconfigjson="); ok {
			data, _ := os.ReadFile(p) // #nosec G304 -- the file the boot named to kubectl
			f.logins = append(f.logins, string(data))
		}
	}
	line := c.Name + " " + strings.Join(c.Args, " ")
	for k, n := range f.fail {
		if strings.HasSuffix(line, k) && n != 0 {
			f.fail[k] = n - 1
			return nil, errors.New("fake failure of " + k)
		}
	}
	switch {
	case c.Name == "sh" && c.Capture:
		return []byte("10.0.0.5\n"), nil
	case strings.Contains(line, "jsonpath="):
		return []byte(base64.StdEncoding.EncodeToString([]byte("SECRET-SA-TOKEN"))), nil
	case c.Capture:
		return []byte("kind: Namespace\n"), nil
	}
	return nil, nil
}

func (f *fakeRunner) Start(c Cmd) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, c)
	return nil
}

func (f *fakeRunner) count(suffix string) int {
	n := 0
	for _, c := range f.cmds {
		if strings.HasSuffix(c.Name+" "+strings.Join(c.Args, " "), suffix) {
			n++
		}
	}
	return n
}

const nodeKubeconfig = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0E=
    server: https://127.0.0.1:6443
  name: default
contexts:
- context: {cluster: default, user: default}
  name: default
current-context: default
kind: Config
users:
- name: default
  user:
    client-certificate-data: Q0VSVA==
    client-key-data: S0VZ
`

var secrets = []string{"SECRET-K3S", "SECRET-AGENT", "SECRET-BEARER", "SECRET-SA-TOKEN"}

type logServer struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func newLogServer(t *testing.T, status int) *logServer {
	s := &logServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.body = append(s.body, string(data))
		s.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s
}

func put(t *testing.T, root, p, data string) {
	t.Helper()
	if err := writeFile(filepath.Join(root, p), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(root, p string) bool {
	_, err := os.Lstat(filepath.Join(root, p))
	return err == nil
}

// newTestBoot lays out a fake node: the values of one layout with known
// secrets, the files user data places, a node kubeconfig and cloud-init's
// own copies of the user data.
func newTestBoot(t *testing.T, logURL string, change func(Values)) (*boot, *fakeRunner, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	v, err := LoadValues(filepath.Join("testdata", "huawei-2-secondary", "values.json"))
	if err != nil {
		t.Fatal(err)
	}
	bearer := v.Str("kubeconfig_bearer_token")
	for _, k := range []string{"kubeconfig_put_block", "provider_prelude"} {
		v[k] = strings.ReplaceAll(v.Str(k), bearer, "SECRET-BEARER")
	}
	v["k3s_server_token"], v["k3s_agent_token"], v["kubeconfig_bearer_token"] = "SECRET-K3S", "SECRET-AGENT", "SECRET-BEARER"
	v["catalyst_api_url"], v["fail_mark_cmd"] = logURL, ""
	if change != nil {
		change(v)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, defaultValues, string(data))
	put(t, root, contentVersion, "v1\n")
	put(t, root, k3sKubeconfig, nodeKubeconfig)
	put(t, root, nodeLog, "boot log line\n")
	put(t, root, etcdBackup, etcdFile)
	for _, f := range append([]string{"sovereign-seal-profile.yaml"}, seedSecrets...) {
		put(t, root, catalystDir+"/"+f, "SECRET-SEED\n")
	}
	for _, f := range []string{"instance/user-data.txt", "instances/i-1/obj.pkl", "instance/cloud-config.txt", "a/b/c/user-data.txt", "scripts/keep.sh"} {
		put(t, root, "/var/lib/cloud/"+f, "SECRET-USERDATA\n")
	}
	f := &fakeRunner{fail: map[string]int{}}
	var log bytes.Buffer
	b := &boot{root: root, values: filepath.Join(root, defaultValues), r: f, log: &log,
		sleep: func(context.Context, time.Duration) error { return nil }, self: "/usr/local/bin/sovereign-ops",
		hostname: func() (string, error) { return "cp-test", nil }}
	return b, f, &log
}

// The node's resolver file holds the network's name servers and not the search
// domain of its DHCP, which the kubelet would hand to every Pod.
func TestResolverFileHoldsNoSearchDomain(t *testing.T) {
	const servers = "nameserver 192.0.2.53\nnameserver 192.0.2.54\n"
	const resolved = "/run/systemd/resolve/resolv.conf"
	for name, c := range map[string]struct {
		data string
		link bool
		log  string
	}{
		"servers and a search domain": {"# managed\n" + servers + "search dhcp.example\n", false, "stub off: 2 servers"},
		"no server known yet":         {"# managed\n", true, "stub off: 0 servers"},
		"no file":                     {"", true, "stub off: 0 servers"},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, log := newTestBoot(t, "", nil)
			if c.data != "" {
				put(t, b.root, resolved, c.data)
			}
			conf := filepath.Join(b.root, "/etc/resolv.conf")
			if err := os.MkdirAll(filepath.Dir(conf), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../run/systemd/resolve/stub-resolv.conf", conf); err != nil {
				t.Fatal(err)
			}
			for range 2 { // a second run finds the file of the first
				if err := b.resolver(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(log.String(), c.log) {
				t.Errorf("log %q lacks %q", log, c.log)
			}
			if n := f.count("restart systemd-resolved"); n != 2 {
				t.Errorf("systemd-resolved restarted %d times, want 2", n)
			}
			if target, err := os.Readlink(conf); c.link {
				// The n==0 fallback links the resolver's OWN uplink file (which
				// systemd-resolved fills once a server is known) so DNS
				// self-heals — never the now-disabled stub, whose file keeps
				// the DHCP search domain and no longer answers. The link target
				// is the absolute node path, so the test checks the string
				// rather than following it out of the fake root; the search-free
				// content via the symlink is asserted by the e2e counterpart
				// TestNodeResolver_NoSearchDomainReachesThePods, which rewrites
				// the target into its fake root.
				if err != nil || target != resolved {
					t.Errorf("link %q (%v), want the resolver's own file %s (never the disabled stub)", target, err, resolved)
				}
				return
			}
			st, err := os.Lstat(conf)
			if err != nil || st.Mode() != 0o644 {
				t.Fatalf("resolver file %v (%v), want a plain file of mode 0644", st, err)
			}
			got, _ := os.ReadFile(conf) // #nosec G304 -- a file of the test's own fake root
			if string(got) != servers {
				t.Errorf("resolver file %q, want %q", got, servers)
			}
		})
	}
}

func TestRunWholeBootOnFakeRoot(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, nil)
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	for _, s := range steps {
		if !exists(b.root, doneDir+"/"+s.name) {
			t.Errorf("step %s has no done mark", s.name)
		}
	}
	for _, p := range []string{"/etc/rancher/k3s/registries.yaml", "/var/lib/catalyst/cilium-values.yaml", "/var/lib/catalyst/variables.env",
		"/etc/cloud/cloud-init.disabled", "/var/lib/catalyst/cloud-init-complete", "/etc/systemd/resolved.conf.d/90-no-stub.conf", "/etc/resolv.conf",
		"/var/lib/cloud/a/b/c/user-data.txt", "/var/lib/cloud/scripts/keep.sh"} {
		if !exists(b.root, p) {
			t.Errorf("%s missing", p)
		}
	}
	// What today's shell removes: the seed files, the Flux bootstrap, the
	// kubeconfigs, cloud-init's user data down to depth 3; and the values.
	for _, p := range []string{catalystDir + "/cloud-credentials-secret.yaml", catalystDir + "/bootstrap-seed.env", catalystDir + "/k3s-join.yaml",
		catalystDir + "/flux-bootstrap.yaml", catalystDir + "/parent-bootstrap.kubeconfig", catalystDir + "/handover-peer.kubeconfig",
		"/var/lib/cloud/instance/user-data.txt", "/var/lib/cloud/instances/i-1/obj.pkl", "/var/lib/cloud/instance/cloud-config.txt", defaultValues} {
		if exists(b.root, p) {
			t.Errorf("%s left behind", p)
		}
	}
	if info, err := os.Stat(filepath.Join(b.root, "/var/lib/catalyst/cilium-values.yaml")); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("cilium values mode: %v %v", info, err)
	}
	cilium, _ := os.ReadFile(filepath.Join(b.root, "/var/lib/catalyst/cilium-values.yaml"))
	if bytes.Contains(cilium, []byte("NODE_IP_PLACEHOLDER")) {
		t.Error("cilium values still hold the placeholder")
	}
	if bytes.Contains(cilium, []byte("A_/")) || !bytes.Contains(cilium, []byte("container.apparmor.security.beta.kubernetes.io/cilium-agent: ")) {
		t.Error("cilium values still hold the short form of the AppArmor annotation prefix")
	}
	if n := f.count("/var/lib/catalyst/k3s-install.sh"); n != 1 {
		t.Errorf("k3s installed %d times, want 1", n)
	}
	var started []string
	for _, c := range f.started {
		started = append(started, strings.Join(c.Args[:2], " "))
	}
	if len(started) == 0 || started[0] != "firstboot log-push" {
		t.Errorf("started %v, want the log push first", started)
	}
	again := len(f.cmds)
	ev, err := runBoot(context.Background(), b, "v1")
	if err != nil || len(ev) != 1 || len(f.cmds) != again {
		t.Errorf("second run: %v %v, %d new commands", ev, err, len(f.cmds)-again)
	}
}

// The server's own timer uploads and cleans up its etcd snapshots from the first
// day; a systemd that refuses it does not end the boot.
func TestTheSnapshotTimerIsStarted(t *testing.T) {
	b, f, log := newTestBoot(t, "", nil)
	b.hostname = func() (string, error) { return "CP-Test", nil }
	if err := b.snapshotTimer(context.Background()); err != nil {
		t.Fatal(err)
	}
	service, err := os.ReadFile(filepath.Join(b.root, "/etc/systemd/system/etcd-snapshot-key.service"))
	if err != nil || !strings.Contains(string(service), "\nExecStart="+b.self+" etcd-snapshot-key --timer --host / --node cp-test\n") {
		t.Errorf("service %q, %v", service, err)
	}
	if !exists(b.root, "/etc/systemd/system/etcd-snapshot-key.timer") || f.count("systemctl enable --now etcd-snapshot-key.timer") != 1 || log.Len() != 0 {
		t.Errorf("not started: %s", log)
	}
	f.fail["etcd-snapshot-key.timer"] = 1
	if err := b.snapshotTimer(context.Background()); err != nil || !strings.Contains(log.String(), "is not started") {
		t.Errorf("a refused timer: %v, log %q", err, log)
	}
}

func TestEveryStepContinuesAfterAFailure(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	for i, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			b, f, log := newTestBoot(t, srv.URL, nil)
			b.before = func(name string) error {
				if name == s.name {
					return errors.New("power cut")
				}
				return nil
			}
			if _, err := runBoot(context.Background(), b, "v1"); err == nil || !strings.Contains(err.Error(), "step "+s.name) {
				t.Fatalf("first run: %v", err)
			}
			for j, o := range steps {
				if exists(b.root, doneDir+"/"+o.name) != (j < i) {
					t.Errorf("after a failure in %s: mark of %s is %v", s.name, o.name, j < i)
				}
			}
			b.before = nil
			if _, err := runBoot(context.Background(), b, "v1"); err != nil {
				t.Fatalf("second run: %v\n%s", err, log)
			}
			if n := f.count("/var/lib/catalyst/k3s-install.sh"); n != 1 {
				t.Errorf("k3s installed %d times over both runs, want 1", n)
			}
			if !exists(b.root, "/var/lib/catalyst/cloud-init-complete") {
				t.Error("second run did not complete")
			}
		})
	}
}

func TestCommandFailureMarksTheStepAndPushIsNotTheError(t *testing.T) {
	srv := newLogServer(t, http.StatusInternalServerError)
	b, f, _ := newTestBoot(t, srv.URL, nil)
	f.fail["/var/lib/catalyst/k3s-install.sh"] = -1
	_, err := runBoot(context.Background(), b, "v1")
	if err == nil || !strings.Contains(err.Error(), "k3s-install-FAILED") || strings.Contains(err.Error(), "push") {
		t.Fatalf("got %v", err)
	}
	if n := f.count("/var/lib/catalyst/k3s-install.sh"); n != 5 {
		t.Errorf("install tried %d times, want 5", n)
	}
	if !exists(b.root, catalystDir+"/k3s-install-FAILED") || exists(b.root, doneDir+"/k3s") || !exists(b.root, doneDir+"/prelude") {
		t.Error("marks after the failed install are wrong")
	}
	if len(srv.reqs) != 1 {
		t.Errorf("%d log pushes after the failure, want 1", len(srv.reqs))
	}
}

func TestFailUsesThePacksMarkCommand(t *testing.T) {
	b, f, _ := newTestBoot(t, "", func(v Values) { v["fail_mark_cmd"] = "sh /var/lib/catalyst/mark " })
	f.fail["k3s-install.sh"] = -1
	if _, err := runBoot(context.Background(), b, "v1"); err == nil {
		t.Fatal("no error")
	}
	if last := f.scripts[len(f.scripts)-1]; last != "sh /var/lib/catalyst/mark k3s-install-FAILED\n" {
		t.Errorf("mark script %q", last)
	}
	if exists(b.root, catalystDir+"/k3s-install-FAILED") {
		t.Error("fallback mark written although the mark command worked")
	}
}

// TestFailMarkIsTheProgramsPathWithoutTheCommand: user data of the new form
// names no mark command; a failure and the completion leave their marks at
// today's path on disk, and no mark script runs.
func TestFailMarkIsTheProgramsPathWithoutTheCommand(t *testing.T) {
	if failMarkDir != "/var/lib/catalyst" {
		t.Fatalf("the marks' folder is %s, want today's /var/lib/catalyst", failMarkDir)
	}
	srv := newLogServer(t, http.StatusOK)
	drop := func(v Values) { delete(v, "fail_mark_cmd") }
	b, f, _ := newTestBoot(t, srv.URL, drop)
	f.fail["k3s-install.sh"] = -1
	if _, err := runBoot(context.Background(), b, "v1"); err == nil || !strings.Contains(err.Error(), "k3s-install-FAILED") {
		t.Fatalf("got %v", err)
	}
	if !exists(b.root, "/var/lib/catalyst/k3s-install-FAILED") {
		t.Error("no failure mark at /var/lib/catalyst/k3s-install-FAILED")
	}
	b, f, log := newTestBoot(t, srv.URL, drop)
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if !exists(b.root, "/var/lib/catalyst/cloud-init-complete") {
		t.Error("no completion mark at /var/lib/catalyst/cloud-init-complete")
	}
	for _, s := range f.scripts {
		if strings.Contains(s, "nohup sh -c") {
			continue // the cloud's own log sender: it reads the completion mark, it leaves none
		}
		if strings.Contains(s, "FAILED") || strings.Contains(s, "cloud-init-complete") {
			t.Errorf("a mark script ran without a mark command: %q", s)
		}
	}
}

func TestContentMismatchIsRefusedBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, _ := newTestBoot(t, srv.URL, nil)
	put(t, b.root, contentVersion, "v0\n")
	_, err := runBoot(context.Background(), b, "v1")
	if err == nil || !strings.Contains(err.Error(), "node-content mismatch: image=v0 want=v1") || !strings.Contains(err.Error(), "node-content-FAILED") {
		t.Fatalf("got %v", err)
	}
	if len(f.cmds) != 0 || len(f.started) != 0 || exists(b.root, doneDir) || exists(b.root, "/etc/rancher/k3s/registries.yaml") {
		t.Errorf("something changed: %d commands, %d started", len(f.cmds), len(f.started))
	}
	if !exists(b.root, catalystDir+"/node-content-FAILED") || !exists(b.root, catalystDir+"/bootstrap-seed.env") {
		t.Error("refusal mark missing or seed touched")
	}
	if len(srv.body) != 1 || srv.body[0] != "boot log line\n" {
		t.Errorf("log push on refusal: %q", srv.body)
	}
}

func TestSecretsNeverInArgumentsOrLog(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, nil)
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatal(err)
	}
	var seen string
	for _, c := range append(f.cmds, f.started...) {
		seen += c.Name + " " + strings.Join(c.Args, " ") + "\n"
	}
	for _, s := range append(secrets, "SECRET-SEED", "SECRET-USERDATA") {
		if strings.Contains(seen, s) || strings.Contains(log.String(), s) {
			t.Errorf("%s in a command line or the log", s)
		}
	}
	// The environment handed to every command carries only these names, and
	// a secret only where the contract (section 4) lets today's template pass
	// it: to the k3s installer, the server token as K3S_TOKEN and the agent
	// token inside INSTALL_K3S_EXEC. Any other secret in any entry fails.
	allowed := map[string]bool{"KUBECONFIG": true, "NODE_IP": true, "NODE_EXTERNAL_IP": true,
		"INSTALL_K3S_VERSION": true, "K3S_TOKEN": true, "INSTALL_K3S_EXEC": true, "INSTALL_K3S_SKIP_SELINUX_RPM": true, "INSTALL_K3S_SKIP_DOWNLOAD": true}
	carries := map[string]string{"K3S_TOKEN": "SECRET-K3S", "INSTALL_K3S_EXEC": "SECRET-AGENT"}
	installer := 0
	for _, c := range append(f.cmds, f.started...) {
		isInstaller := c.Name == "sh" && len(c.Args) == 1 && strings.HasSuffix(c.Args[0], "/k3s-install.sh")
		if isInstaller {
			installer++
		}
		for _, e := range c.Env {
			name, val, _ := strings.Cut(e, "=")
			// The API server serves the policy that keeps a gateway Service free
			// of node ports from its first start.
			if name == "INSTALL_K3S_EXEC" && !strings.Contains(val, " --kube-apiserver-arg=feature-gates=MutatingAdmissionPolicy=true --kube-apiserver-arg=runtime-config=admissionregistration.k8s.io/v1beta1=true ") {
				t.Error("the k3s installer starts the API server without MutatingAdmissionPolicy")
			}
			if !allowed[name] {
				t.Errorf("%s: environment name %s is not one the contract allows", c.Name, name)
			}
			if _, secretName := carries[name]; secretName && !isInstaller {
				t.Errorf("%s handed to %s, not the k3s installer", name, c.Name)
			}
			for _, s := range append(secrets, "SECRET-SEED", "SECRET-USERDATA") {
				if strings.Contains(val, s) && (!isInstaller || carries[name] != s) {
					t.Errorf("%s in %s of the environment of %s", s, name, c.Name)
				}
			}
		}
	}
	if installer == 0 {
		t.Error("the k3s installer never ran, so its environment went unchecked")
	}
	posted := false
	srv.mu.Lock()
	for i, r := range srv.reqs {
		if r.URL.Path == channelPath {
			posted = r.Header.Get("Authorization") == "Bearer SECRET-BEARER" && strings.Contains(srv.body[i], "token: SECRET-SA-TOKEN")
		}
	}
	srv.mu.Unlock()
	if !posted {
		t.Error("the post-back did not send the account token with the bearer in its header")
	}
	pc, _ := os.ReadDir(filepath.Join(b.root, runDir))
	if len(pc) != 0 {
		t.Errorf("%d script files left", len(pc))
	}
}

func TestLogPush(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	root := t.TempDir()
	put(t, root, nodeLog, "line one\n")
	tg, ok := newLogTarget(Values{"catalyst_api_url": srv.URL + "/", "deployment_id": "dep-1", "kubeconfig_bearer_token": "tok"}, "cp-1")
	if !ok {
		t.Fatal("no target")
	}
	if err := pushLog(context.Background(), pushClient(), tg, filepath.Join(root, nodeLog)); err != nil {
		t.Fatal(err)
	}
	r := srv.reqs[0]
	if r.Method != http.MethodPut || r.URL.Path != "/api/v1/deployments/dep-1/cloudinit-log" || r.URL.Query().Get("node") != "cp-1" ||
		r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Content-Type") != "text/plain" || srv.body[0] != "line one\n" {
		t.Errorf("request %s %s %v body %q", r.Method, r.URL, r.Header, srv.body[0])
	}
	var log bytes.Buffer
	pushLoop(context.Background(), pushClient(), tg, filepath.Join(root, nodeLog), 0, 2, &log)
	if len(srv.reqs) != 3 {
		t.Errorf("%d requests, want 3", len(srv.reqs))
	}
	bad := newLogServer(t, http.StatusUnauthorized)
	tg.url = bad.URL + "/api/v1/deployments/dep-1/cloudinit-log?node=cp-1"
	if err := pushLog(context.Background(), pushClient(), tg, filepath.Join(root, nodeLog)); err == nil {
		t.Error("a 401 is no error")
	}
	pushLoop(context.Background(), pushClient(), tg, filepath.Join(root, nodeLog), 0, 1, &log)
	if strings.Contains(log.String(), "tok") {
		t.Error("token in the log")
	}
	if _, ok := newLogTarget(Values{"catalyst_api_url": srv.URL}, "cp-1"); ok {
		t.Error("a target without deployment and token")
	}
}

func TestRetryApply(t *testing.T) {
	f := &fakeRunner{fail: map[string]int{"apply -f /x.yaml": 2}}
	nop := func(context.Context, time.Duration) error { return nil }
	ev, err := retryApply(context.Background(), f, nop, "/", "/x.yaml", time.Minute, 30*time.Second)
	if err != nil || len(f.cmds) != 3 || !strings.Contains(ev[0], "try 3") {
		t.Errorf("%v %v %d", ev, err, len(f.cmds))
	}
	f = &fakeRunner{fail: map[string]int{"apply -f /x.yaml": -1}}
	if _, err := retryApply(context.Background(), f, nop, "/", "/x.yaml", time.Minute, 30*time.Second); err == nil || len(f.cmds) != 3 {
		t.Errorf("%v %d", err, len(f.cmds))
	}
}

func TestWithToken(t *testing.T) {
	out, err := withToken([]byte(nodeKubeconfig), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("client-")) || !bytes.Contains(out, []byte("token: tok")) || !bytes.Contains(out, []byte("server: https://127.0.0.1:6443")) {
		t.Errorf("%s", out)
	}
}

func TestMain(t *testing.T) {
	var stderr bytes.Buffer
	for _, args := range [][]string{nil, {"run"}, {"render"}, {"retry-apply"}, {"nope"}, {"run", "--bad"}} {
		if _, err := Main(context.Background(), args, &stderr); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", args, err)
		}
	}
	root := t.TempDir()
	dir := filepath.Join("testdata", "aws-6-secondary")
	if _, err := Main(context.Background(), []string{"render", "--values=" + filepath.Join(dir, "values.json"), "--root=" + root}, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, f := range derived {
		got, _ := os.ReadFile(filepath.Join(root, f.path))                // #nosec G304 -- a file the test rendered
		want, _ := os.ReadFile(filepath.Join(dir, filepath.Base(f.path))) // #nosec G304 -- a golden under testdata
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from its golden", f.path)
		}
	}
}
