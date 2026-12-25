package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

// The fake world: two servers and two agents, a k3s cluster read and written through a fake
// kubectl, nodes reached through a fake node-exec command, an OpenBao served over HTTP and a
// tofu state. Every call that changes something is logged, so a test can count the writes of
// a run; every child process the run starts is recorded with its argument list; a fault fires
// once on a call that matches it, before or after its effect, and its error echoes the call
// and its input, as a careless tool would, so that the redaction is tested on the worst case.

const (
	oldJoin   = "K10abc::server:oldpasswd1"
	unsealA   = "unsealkey-one-AAAA"
	unsealB   = "unsealkey-two-BBBB"
	rootValue = "root-value-XYZ123456"
	oneTime   = "otp-value-ABCDEFGHIJ"
	oldRoot   = "old-root-token-0001"
	oldSalt   = "old-salt-value-0001"
	region    = "r1"
)

var fullRun = []string{"-final-region", "-sign-on-verified"}

type fault struct {
	re    *regexp.Regexp
	after bool
	hit   bool
}

type fpod struct {
	version, typ      string
	sealed, migration bool
	unseals           int
}

// frot is the recovery-key rotation OpenBao holds in memory: a restart drops it.
type frot struct {
	nonce, newKey, vnonce string
	got                   []string
}

type countReader struct{ n byte }

func (c *countReader) Read(p []byte) (int, error) {
	for i := range p {
		c.n++
		p[i] = c.n
	}
	return len(p), nil
}

type world struct {
	t                *testing.T
	mu               sync.Mutex
	reg              string
	dir, policy, pgp string
	files            map[string]map[string]string
	snaps            map[string][]byte
	secrets          map[string]map[string]string
	configs          map[string]map[string]string
	pods             map[string]*fpod
	active, sts, hcl string
	deliver, encOn   bool
	encStage, k3sVer string
	handled          string
	tstate           map[string]map[string]any
	serial           int
	tokens           map[string]int
	broken           map[string]bool
	policies         map[string]string
	gr, roots, list  int
	kvExtra, keepOld bool
	rot              *frot
	rotN             int
	recKeys, recAll  []string
	orphans          []string
	faults           []*fault
	writes           []string
	argvs, nodeArgv  [][]string
	seen             map[string]string
	raft             []byte
	logs             strings.Builder
	last             string
	clock            time.Time
	rnd              countReader
	srv              *httptest.Server
	stage, ca        string
	served           int
	ports            []int
	sigc             chan<- os.Signal
	sigAt            *regexp.Regexp
	exited           chan int
	exitCode         int
	lockLeft         bool
}

func std64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func writeFixture(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func newWorld(t *testing.T) *world {
	base := t.TempDir()
	w := &world{t: t, reg: region, dir: filepath.Join(base, "work"), policy: filepath.Join(base, "policy.hcl"), pgp: filepath.Join(base, "pgp.b64"),
		files: map[string]map[string]string{
			"s1": {k3sConfig: "token: \"" + oldJoin + "\"\nwrite-kubeconfig-mode: \"0644\"\n", serverEnv: "K3S_TOKEN=" + oldJoin + "\n",
				serverUnit: "[Service]\nExecStart=/usr/local/bin/k3s server --token=" + oldJoin + " --agent-token=" + oldJoin + "\n", serverJoinFile: oldJoin + "\n"},
			"s2": {serverUnit: "[Service]\nExecStart=/usr/local/bin/k3s server\n", serverJoinFile: oldJoin + "\n"},
			"a1": {k3sConfig: "token: \"" + oldJoin + "\"\nserver: https://s1:6443\n", agentEnv: "K3S_TOKEN=" + oldJoin + "\nK3S_URL=https://s1:6443\n",
				agentUnit: "[Service]\nExecStart=/usr/local/bin/k3s agent\n"},
			"a2": {agentEnv: "K3S_TOKEN=" + oldJoin + "\n"},
		},
		snaps: map[string][]byte{},
		secrets: map[string]map[string]string{
			"openbao/openbao-unseal-keys":   {"unseal-keys-b64": std64(unsealA + "\n" + unsealB + "\n")},
			"openbao/openbao-root-token":    {"token": std64(oldRoot)},
			"openbao/openbao-init-trace":    {"trace": std64("x")},
			"openbao/openbao-recovery-seed": {"seed": std64("y")},
			"flux-system/bootstrap-seed":    {"OTHER": std64("keep")},
			"catalyst-infra/k3s-join":       {"token": std64(oldJoin)},
		},
		configs:  map[string]map[string]string{},
		pods:     map[string]*fpod{"openbao-0": {version: "2.3.1", typ: "shamir"}, "openbao-1": {version: "2.3.1", typ: "shamir"}},
		active:   "openbao-0",
		sts:      "quay.io/openbao/openbao:2.3.1",
		deliver:  true,
		encStage: "start",
		k3sVer:   "v1.33.10+k3s1",
		tstate:   map[string]map[string]any{},
		tokens:   map[string]int{oldRoot: 0},
		broken:   map[string]bool{},
		policies: map[string]string{},
		recKeys:  []string{unsealA, unsealB},
		seen:     map[string]string{},
		clock:    time.Unix(1700000000, 0),
		exited:   make(chan int, 1),
	}
	w.raft = raftSnapshot(t, map[string]string{"meta.json": "{}", "state.bin": "raft"}, fmt.Sprintf("%s  meta.json\n%s  state.bin\n", hexSum("{}"), hexSum("raft")))
	// The server speaks TLS on its TLS port, as at the kit's default stage; the client of the
	// deps trusts nothing, so only the listener CA read from the ConfigMap lets a request through.
	w.srv = httptest.NewTLSServer(http.HandlerFunc(w.serveBao))
	t.Cleanup(w.srv.Close)
	w.served = tlsPort
	w.ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: w.srv.Certificate().Raw}))
	writeFixture(t, w.policy, "path \"sys/policies/acl/*\" {\n  capabilities = [\"read\"]\n}\n")
	writeFixture(t, w.pgp, base64.StdEncoding.EncodeToString([]byte{0x99, 0x01, 0x02}))
	return w
}

func (w *world) args(extra ...string) []string {
	return append([]string{"-kubeconfig", "kc", "-region", w.reg, "-workdir", w.dir, "-node-exec", "nodex", "-tofu-dir", "infra",
		"-policy-file", w.policy, "-recovery-pgp-key", w.pgp}, extra...)
}

func (w *world) deps(out io.Writer) deps {
	return deps{run: w.run, forward: w.forward, sleep: func(d time.Duration) { w.clock = w.clock.Add(d) },
		now: func() time.Time { return w.clock }, rand: &w.rnd, hc: &http.Client{Timeout: time.Minute}, out: out,
		notify: func(c chan<- os.Signal) func() { w.sigc = c; return func() {} },
		exit:   func(code int) { w.exited <- code }}
}

func (w *world) writeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.writes)
}

// call runs the command with args and returns its exit code and the number of writes it made.
func (w *world) call(args []string) (int, int) {
	n := w.writeCount()
	var out, errb bytes.Buffer
	code := run(args, &errb, w.deps(&out))
	w.last = out.String() + errb.String()
	w.logs.WriteString(w.last)
	return code, w.writeCount() - n
}

func (w *world) exec(extra ...string) (int, int) { return w.call(w.args(extra...)) }

// callToEnd runs the command again after each pause for the new recovery key, with the key
// decrypted as the pause asks, and returns the exit code of the last run.
func (w *world) callToEnd(args []string) int {
	for i := 0; ; i++ {
		code, _ := w.call(args)
		if code != 3 || !strings.Contains(w.last, "decrypt it into") || i == 5 {
			return code
		}
		w.decrypt()
	}
}

func (w *world) runToEnd(extra ...string) int { return w.callToEnd(w.args(extra...)) }

// custody reads the custody file of the recovery key: its state and the key it holds, which
// the fake PGP encryption wraps as pgp(<key>).
func (w *world) custody() (string, string) {
	data, err := os.ReadFile(filepath.Join(w.dir, w.reg+"-recovery-keys.json")) // #nosec G304 -- a file of the test's work directory
	if err != nil {
		return err.Error(), ""
	}
	var c struct {
		State string
		Keys  []string `json:"keys_base64"`
	}
	if err := json.Unmarshal(data, &c); err != nil || len(c.Keys) != 1 {
		return fmt.Sprintf("custody file %q: %v", data, err), ""
	}
	raw, err := base64.StdEncoding.DecodeString(c.Keys[0])
	if err != nil {
		return err.Error(), ""
	}
	return c.State, strings.TrimSuffix(strings.TrimPrefix(string(raw), "pgp("), ")")
}

// decrypt does what the person running the tool does with gpg.
func (w *world) decrypt() {
	w.t.Helper()
	_, key := w.custody()
	if key == "" {
		w.t.Fatal("the custody file holds no key to decrypt")
	}
	writeFixture(w.t, filepath.Join(w.dir, w.reg+"-recovery-key"), key+"\n")
}

// checkCustody holds the end every lost answer must reach: one recovery key in force, the
// custody file verified and holding it, no rotation open and no decrypted key on disk.
func (w *world) checkCustody(t *testing.T) {
	t.Helper()
	state, key := w.custody()
	if state != "verified" || len(w.recKeys) != 1 || key != w.recKeys[0] || w.rot != nil {
		t.Errorf("custody %s with %q, keys in force %q, rotation open %v; want verified, one key, the same, none open", state, key, w.recKeys, w.rot != nil)
	}
	if _, err := os.Stat(filepath.Join(w.dir, w.reg+"-recovery-key")); !os.IsNotExist(err) {
		t.Errorf("the decrypted recovery key is not shredded: %v", err)
	}
}

func (w *world) forward(_ trustroot.Kube, _, pod string, port int) (string, func(), error) {
	w.ports = append(w.ports, port)
	if port != w.served {
		return "", nil, fmt.Errorf("port-forward to %s: nothing listens on port %d", pod, port)
	}
	return strings.TrimPrefix(strings.TrimPrefix(w.srv.URL, "https://"), "http://") + "/" + pod, func() {}, nil
}

func (w *world) trip(s string, after bool) error {
	for _, f := range w.faults {
		if !f.hit && f.after == after && f.re.MatchString(s) {
			f.hit = true
			return fmt.Errorf("injected failure; the tool echoes its call: %s", s)
		}
	}
	return nil
}

func (w *world) run(stdin io.Reader, stdout io.Writer, argv ...string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.argvs = append(w.argvs, slices.Clone(argv))
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	var desc string
	var write bool
	var do func(io.Writer) error
	switch argv[0] {
	case "kubectl":
		if len(argv) < 4 || argv[1] != "--kubeconfig" || argv[2] != "kc" {
			w.t.Errorf("kubectl without the sovereign-admin's kubeconfig: %q", argv)
			return fmt.Errorf("bad kubectl call")
		}
		a, ns := argv[3:], ""
		if a[0] == "-n" {
			ns, a = a[1], a[2:]
		}
		desc = "kubectl -n " + ns + " " + strings.Join(a, " ")
		write = a[0] == "apply" || a[0] == "delete" || a[0] == "annotate" || a[0] == "patch"
		do = func(out io.Writer) error { return w.onKube(ns, a, in, out) }
	case "nodex":
		desc = "node " + strings.Join(argv[1:], " ")
		write = nodeWrite(argv[2:])
		do = func(out io.Writer) error { return w.onNode(argv[1], argv[2:], in, out) }
	case "tofu":
		if argv[1] != "-chdir=infra" {
			w.t.Errorf("tofu outside the sovereign-admin's directory: %q", argv)
		}
		a := argv[2:]
		desc = "tofu " + strings.Join(a, " ")
		write = a[0] == "import" || (a[0] == "state" && (a[1] == "rm" || a[1] == "push"))
		do = func(out io.Writer) error { return w.onTofu(a, in, out) }
	default:
		w.t.Errorf("unexpected command %q", argv)
		return fmt.Errorf("unexpected command %s", argv[0])
	}
	if write {
		w.writes = append(w.writes, desc)
	}
	if w.sigAt != nil && w.sigAt.MatchString(desc) {
		// SIGINT arrives while the call runs: the run's handler releases the lock and ends the
		// process; the lock is looked at the moment the process would be gone.
		w.sigAt = nil
		w.sigc <- os.Interrupt
		w.exitCode = <-w.exited
		_, err := os.Stat(filepath.Join(w.dir, "lock"))
		w.lockLeft = err == nil
		return errors.New("killed by the signal")
	}
	if err := w.trip(desc+" "+string(in), false); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := do(&buf); err != nil {
		return err
	}
	if err := w.trip(desc+" "+string(in), true); err != nil {
		return err
	}
	_, err := stdout.Write(buf.Bytes())
	return err
}

func nodeWrite(a []string) bool {
	switch a[0] {
	case "install", "systemctl":
		return true
	case "sh":
		return !strings.Contains(a[2], absentMark)
	case "k3s":
		return a[1] == "etcd-snapshot" || (a[1] == "secrets-encrypt" && a[2] != "status")
	}
	return false
}

func (w *world) nodesJSON(names []string) []byte {
	var items []any
	for _, n := range names {
		ann := map[string]string{}
		if w.encOn {
			ann[trustroot.EncryptHashAnnotation] = w.encStage + "-h1"
		}
		items = append(items, map[string]any{"metadata": map[string]any{"name": n, "annotations": ann},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
				"nodeInfo": map[string]any{"kubeletVersion": "v1.33.10+k3s1"}}})
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return b
}

func (w *world) onKube(ns string, a []string, in []byte, out io.Writer) error {
	enc := func(v any) error { return json.NewEncoder(out).Encode(v) }
	switch {
	case a[0] == "get" && a[1] == "nodes" && a[2] == "-l" && a[3] == trustroot.ControlPlaneLabel:
		_, err := out.Write(w.nodesJSON([]string{"s1", "s2"}))
		return err
	case a[0] == "get" && a[1] == "nodes" && a[2] == "-l" && a[3] == agentSelector:
		_, err := out.Write(w.nodesJSON([]string{"a1", "a2"}))
		return err
	case a[0] == "get" && a[1] == "nodes" && a[2] == "--field-selector":
		_, err := out.Write(w.nodesJSON([]string{strings.TrimPrefix(a[3], "metadata.name=")}))
		return err
	case a[0] == "get" && a[1] == "secret" && slices.Contains(a, "--ignore-not-found"):
		d, ok := w.secrets[ns+"/"+a[2]]
		switch {
		case !ok:
			return nil
		case slices.Contains(a, "json"):
			return enc(map[string]any{"data": d})
		}
		_, err := fmt.Fprintf(out, "secret/%s\n", a[2])
		return err
	case a[0] == "get" && a[1] == "secret":
		d, ok := w.secrets[ns+"/"+a[2]]
		if !ok {
			return fmt.Errorf("Error from server (NotFound): secrets %q not found", a[2])
		}
		return enc(map[string]any{"data": d})
	case a[0] == "get" && a[1] == "statefulset" && a[4] == "json":
		return enc(map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "openbao", "image": w.sts}}}}}})
	case a[0] == "get" && a[1] == "statefulset":
		_, err := io.WriteString(out, "2")
		return err
	case a[0] == "get" && a[1] == "configmap" && a[2] == "sovereign-variables":
		_, err := io.WriteString(out, w.stage)
		return err
	case a[0] == "get" && a[1] == "configmap" && a[2] == listenerCAMap:
		_, err := io.WriteString(out, w.ca)
		return err
	case a[0] == "get" && a[1] == "configmap":
		_, err := io.WriteString(out, w.hcl)
		return err
	case a[0] == "get" && a[1] == "helmrelease":
		return enc(map[string]any{"status": map[string]any{"lastHandledReconcileAt": w.handled,
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}})
	case a[0] == "get" && a[1] == "externalsecrets":
		return enc(map[string]any{"items": []any{map[string]any{"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "SecretSynced"}}}}}})
	case a[0] == "exec":
		p := w.pods[a[1]]
		return enc(map[string]any{"type": p.typ, "initialized": true, "sealed": p.sealed, "version": p.version,
			"migration": p.migration, "ha_enabled": true, "is_self": a[1] == w.active})
	case a[0] == "apply":
		return w.apply(a, in)
	case a[0] == "patch" && a[1] == "secret":
		return w.patch(w.secrets[ns+"/"+a[2]], a)
	case a[0] == "delete" && a[1] == "secret":
		delete(w.secrets, ns+"/"+a[2])
		return nil
	case a[0] == "delete" && a[1] == "pod":
		p := w.pods[a[2]]
		if strings.Contains(w.sts, ":2.7.") {
			*p = fpod{version: "2.7.0", typ: "static", sealed: true, migration: true}
		} else {
			*p = fpod{version: p.version, typ: p.typ, sealed: true}
		}
		if w.active == a[2] {
			for _, n := range keysOf(w.pods) {
				if n != a[2] {
					w.active = n
				}
			}
		}
		return nil
	case a[0] == "annotate" && a[1] == "helmrelease":
		w.handled = strings.TrimPrefix(a[3], "reconcile.fluxcd.io/requestedAt=")
		return nil
	}
	w.t.Errorf("unexpected kubectl call %q", a)
	return fmt.Errorf("unexpected kubectl call")
}

// patch takes the JSON patch removes of a key of a Secret; as kubectl, it refuses the remove
// of a key the Secret does not hold.
func (w *world) patch(d map[string]string, a []string) error {
	var ops []struct{ Op, Path string }
	for _, x := range a {
		if p, ok := strings.CutPrefix(x, "-p="); ok {
			if err := json.Unmarshal([]byte(p), &ops); err != nil {
				return err
			}
		}
	}
	for _, o := range ops {
		k, ok := strings.CutPrefix(o.Path, "/data/")
		if _, has := d[k]; o.Op != "remove" || !ok || !has {
			return fmt.Errorf("the server rejected the patch %v", o)
		}
		delete(d, k)
	}
	return nil
}

func (w *world) apply(a []string, in []byte) error {
	if !slices.Contains(a, fieldManager) {
		w.t.Errorf("an apply without the migration's field manager: %q", a)
	}
	var obj struct {
		Kind     string
		Metadata struct{ Name, Namespace string }
		Data     map[string]string
	}
	if err := json.Unmarshal(in, &obj); err != nil {
		return err
	}
	key := obj.Metadata.Namespace + "/" + obj.Metadata.Name
	switch obj.Kind {
	case "Secret":
		if w.secrets[key] == nil {
			w.secrets[key] = map[string]string{}
		}
		for k, v := range obj.Data {
			w.secrets[key][k] = v
			raw, _ := base64.StdEncoding.DecodeString(v)
			switch key + "/" + k {
			case "catalyst-infra/k3s-join/token":
				w.seen["agentFull"] = string(raw)
			case "flux-system/bootstrap-seed/KEYCLOAK_CLIENT_SECRET_SALT":
				w.seen["salt"] = string(raw)
			}
		}
	case "ConfigMap":
		w.configs[key] = obj.Data
		if key == "flux-system/sovereign-seal-profile" && w.deliver {
			w.sts, w.hcl = "quay.io/openbao/openbao:2.7.0", obj.Data["stanza"]
		}
	default:
		w.t.Errorf("unexpected apply of a %s", obj.Kind)
	}
	return nil
}

func (w *world) onNode(node string, a []string, in []byte, out io.Writer) error {
	f := w.files[node]
	if f == nil {
		return fmt.Errorf("no node %s", node)
	}
	switch {
	case a[0] == "sh" && strings.Contains(a[2], absentMark):
		v, ok := f[a[len(a)-1]]
		if !ok {
			v = absentMark + "\n"
		}
		_, err := io.WriteString(out, v)
		return err
	case a[0] == "sh" && strings.Contains(a[2], "token rotate"):
		n := strings.TrimSuffix(string(in), "\n")
		w.seen["server"] = n
		// The shell on the node starts k3s with the value as its argument.
		w.nodeArgv = append(w.nodeArgv, []string{node, "k3s", "token", "rotate", "--new-token", n})
		for _, s := range []string{"s1", "s2"} {
			w.files[s][serverJoinFile] = "K10abc::server:" + n + "\n"
		}
		return nil
	case a[0] == "sh" && (strings.Contains(a[2], "mkdir -p") || strings.Contains(a[2], "chown 100:1000")):
		f[a[len(a)-1]] = string(in)
		if strings.Contains(a[2], "chown 100:1000") {
			w.seen["seal"] = string(in)
		}
		return nil
	case a[0] == "sha256sum":
		_, err := fmt.Fprintf(out, "%s  %s\n", hexSum(f[a[1]]), a[1])
		return err
	case a[0] == "stat":
		_, err := io.WriteString(out, "100:1000 400\n")
		return err
	case a[0] == "install", a[0] == "systemctl":
		return nil
	case a[0] == "k3s" && a[1] == "kubectl":
		_, err := io.WriteString(out, "ok")
		return err
	case a[0] == "k3s" && a[1] == "--version":
		_, err := fmt.Fprintf(out, "k3s version %s (abc)\ngo version go1.24.1\n", w.k3sVer)
		return err
	case a[0] == "k3s" && a[1] == "secrets-encrypt" && a[2] == "status":
		st := "Disabled"
		if w.encOn {
			st = "Enabled"
		}
		_, err := fmt.Fprintf(out, "Encryption Status: %s\nCurrent Rotation Stage: %s\nServer Encryption Hashes: All hashes match\n", st, w.encStage)
		return err
	case a[0] == "k3s" && a[1] == "secrets-encrypt" && a[2] == "enable":
		w.encOn = true
		return nil
	case a[0] == "k3s" && a[1] == "secrets-encrypt" && a[2] == "rotate-keys":
		w.encStage = "reencrypt_finished"
		return nil
	case a[0] == "k3s" && a[1] == "etcd-snapshot" && a[2] == "save":
		w.snaps[a[4]+"-"+node+"-1700000000"] = etcdSnapshot(bytes.Repeat([]byte("e"), 1024))
		return nil
	case a[0] == "ls":
		for _, n := range keysOf(w.snaps) {
			_, _ = fmt.Fprintln(out, n)
		}
		return nil
	case a[0] == "cat":
		v, ok := w.snaps[strings.TrimPrefix(a[1], snapshotDir+"/")]
		if !ok {
			return fmt.Errorf("cat: %s: no such file", a[1])
		}
		_, err := out.Write(v)
		return err
	}
	w.t.Errorf("unexpected node call %q", a)
	return fmt.Errorf("unexpected node call")
}

var addrRe = regexp.MustCompile(`^((?:module\.[a-z_]+\.)?)([a-z_]+)\.([a-z_0-9]+)(?:\["([^"]+)"\])?$`)

// onTofu imports as the random provider does: a random_password takes the id as its result,
// with special true and a bcrypt hash; a random_bytes takes the id as base64 and its bytes as
// hex. The plan reports a change unless the state holds the patched attributes.
func (w *world) onTofu(a []string, in []byte, out io.Writer) error {
	switch {
	case a[0] == "state" && a[1] == "list":
		for _, k := range keysOf(w.tstate) {
			_, _ = fmt.Fprintln(out, k)
		}
		return nil
	case a[0] == "state" && a[1] == "rm":
		delete(w.tstate, a[2])
		w.serial++
		return nil
	case a[0] == "import":
		if _, ok := w.tstate[a[2]]; ok {
			return fmt.Errorf("resource %s is already managed", a[2])
		}
		if strings.Contains(a[2], "random_bytes") {
			raw, err := base64.StdEncoding.DecodeString(a[3])
			if err != nil {
				return fmt.Errorf("the id of a random_bytes is not base64: %w", err)
			}
			w.tstate[a[2]] = map[string]any{"id": "none", "base64": a[3], "hex": hex.EncodeToString(raw), "length": len(raw)}
		} else {
			w.tstate[a[2]] = map[string]any{"id": "none", "result": a[3], "special": true, "length": len(a[3]), "bcrypt_hash": "$2a$10$fake"}
		}
		w.serial++
		return nil
	case a[0] == "state" && a[1] == "pull":
		var res []any
		for _, addr := range keysOf(w.tstate) {
			m := addrRe.FindStringSubmatch(addr)
			inst := map[string]any{"attributes": w.tstate[addr]}
			if m[4] != "" {
				inst["index_key"] = m[4]
			}
			r := map[string]any{"mode": "managed", "type": m[2], "name": m[3], "instances": []any{inst}}
			if m[1] != "" {
				r["module"] = strings.TrimSuffix(m[1], ".")
			}
			res = append(res, r)
		}
		return json.NewEncoder(out).Encode(map[string]any{"version": 4, "serial": w.serial, "lineage": "l1", "resources": res})
	case a[0] == "state" && a[1] == "push":
		var st struct {
			Serial    int `json:"serial"`
			Resources []struct {
				Module, Type, Name string
				Instances          []struct {
					IndexKey   string         `json:"index_key"`
					Attributes map[string]any `json:"attributes"`
				} `json:"instances"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(in, &st); err != nil {
			return err
		}
		w.tstate = map[string]map[string]any{}
		for _, r := range st.Resources {
			for _, i := range r.Instances {
				addr := r.Type + "." + r.Name
				if r.Module != "" {
					addr = r.Module + "." + addr
				}
				if i.IndexKey != "" {
					addr += `["` + i.IndexKey + `"]`
				}
				w.tstate[addr] = i.Attributes
			}
		}
		w.serial = st.Serial
		return nil
	case a[0] == "plan":
		for _, x := range a {
			addr, ok := strings.CutPrefix(x, "-target=")
			if !ok {
				continue
			}
			attrs := w.tstate[addr]
			good := attrs != nil
			if good && strings.Contains(addr, "random_bytes") {
				kp, _ := attrs["keepers"].(map[string]any)
				b64, _ := attrs["base64"].(string)
				raw, err := base64.StdEncoding.DecodeString(b64)
				good = kp["generation"] == "1" && err == nil && len(raw) > 0 && bytes.Count(raw, []byte{0}) != len(raw) && attrs["hex"] == hex.EncodeToString(raw)
			} else if good {
				res, _ := attrs["result"].(string)
				good = attrs["special"] == false && attrs["bcrypt_hash"] == nil && strings.Trim(res, "x") != ""
			}
			if !good {
				return fmt.Errorf("exit status 2")
			}
		}
		return nil
	}
	w.t.Errorf("unexpected tofu call %q", a)
	return fmt.Errorf("unexpected tofu call")
}

// serveBao answers one OpenBao call; a fault fires before the call takes effect, or after it
// took effect, in which case the answer is lost.
func (w *world) serveBao(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	pod, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/v1/")
	path = strings.TrimSuffix(path, "/")
	body, _ := io.ReadAll(r.Body)
	desc := r.Method + " " + path
	if r.Method != http.MethodGet && r.Method != "LIST" {
		w.writes = append(w.writes, "bao "+desc)
	}
	if err := w.trip(desc+" "+string(body), false); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	rec := httptest.NewRecorder()
	w.handleBao(rec, r, pod, path, body)
	if rec.Code < 300 {
		if err := w.trip(desc+" "+string(body), true); err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	for k, v := range rec.Header() {
		rw.Header()[k] = v
	}
	rw.WriteHeader(rec.Code)
	_, _ = rw.Write(rec.Body.Bytes())
}

func (w *world) handleBao(rw http.ResponseWriter, r *http.Request, pod, path string, body []byte) {
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	reply := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	fail := func(code int, msg string) {
		rw.WriteHeader(code)
		reply(map[string]any{"errors": []string{msg}})
	}
	data := func(v map[string]any) { reply(map[string]any{"data": v}) }
	tok := r.Header.Get("X-Vault-Token")
	if w.broken[tok] {
		http.Error(rw, "upstream unavailable", http.StatusBadGateway)
		return
	}
	if _, valid := w.tokens[tok]; !valid && !strings.HasPrefix(path, "sys/generate-root/") && path != "sys/unseal" {
		fail(http.StatusForbidden, "permission denied")
		return
	}
	key, _ := in["key"].(string)
	switch {
	case path == "sys/generate-root/attempt" && r.Method == http.MethodDelete:
		w.gr = 0
		rw.WriteHeader(http.StatusNoContent)
	case path == "sys/generate-root/attempt":
		reply(map[string]any{"nonce": "gr-1", "otp": oneTime, "started": true})
	case path == "sys/generate-root/update":
		if key != unsealA && key != unsealB {
			http.Error(rw, "bad key", http.StatusBadRequest)
			return
		}
		if w.gr++; w.gr < 2 {
			reply(map[string]any{"complete": false})
			return
		}
		w.roots++
		w.tokens[rootValue] = 0
		reply(map[string]any{"complete": true, "encoded_token": xorB64(rootValue, oneTime)})
	case path == "auth/token/lookup-self":
		reply(map[string]any{"data": map[string]any{"ttl": w.tokens[tok]}})
	case path == "auth/token/create-orphan":
		ttl := 86400
		if s, ok := in["ttl"].(string); ok {
			if d, err := time.ParseDuration(s); err == nil {
				ttl = int(d.Seconds())
			}
		}
		o := fmt.Sprintf("orphanvalue-%04d", len(w.orphans)+1)
		w.orphans = append(w.orphans, o)
		w.tokens[o] = ttl
		reply(map[string]any{"auth": map[string]any{"client_token": o}})
	case path == "auth/token/revoke-self":
		if !w.keepOld || tok != oldRoot {
			delete(w.tokens, tok)
		}
		rw.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(path, "sys/policies/acl/") && r.Method == http.MethodPut:
		w.policies[strings.TrimPrefix(path, "sys/policies/acl/")], _ = in["policy"].(string)
		rw.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(path, "sys/policies/acl/"):
		data(map[string]any{"policy": w.policies[strings.TrimPrefix(path, "sys/policies/acl/")]})
	case r.Method == "LIST" && path == "secret/metadata":
		w.list++
		keys := []string{"alpha", "dir/"}
		if w.kvExtra && w.list > 1 {
			keys = append(keys, "beta")
		}
		data(map[string]any{"keys": keys})
	case r.Method == "LIST" && path == "secret/metadata/dir":
		data(map[string]any{"keys": []string{"gamma"}})
	case path == "sys/storage/raft/snapshot":
		_, _ = rw.Write(w.raft)
	case path == "sys/unseal":
		p := w.pods[pod]
		if p == nil || (key != unsealA && key != unsealB) || in["migrate"] != true {
			http.Error(rw, "bad unseal", http.StatusBadRequest)
			return
		}
		if p.unseals++; p.unseals >= 2 {
			p.sealed, p.migration = false, false
		}
		reply(map[string]any{"sealed": p.sealed})
	case strings.HasPrefix(path, "sys/rotate/recovery/"):
		w.rotate(r.Method, strings.TrimPrefix(path, "sys/rotate/recovery/"), in, key, rw, data, fail)
	default:
		w.t.Errorf("unexpected OpenBao call %s %s", r.Method, path)
		http.Error(rw, "unexpected", http.StatusNotFound)
	}
}

// rotate is the recovery-key rotation of OpenBao 2.7 with require_verification
// (vault/logical_system_rotate.go, vault/rotate.go): the keys in force complete it, which
// returns the new key encrypted and a verification nonce; the key in force stays valid
// until the new key is presented back to verify; a cancel or a restart drops it.
func (w *world) rotate(method, op string, in map[string]any, key string, rw http.ResponseWriter, data func(map[string]any), fail func(int, string)) {
	switch {
	case op == "init" && method == http.MethodDelete:
		w.rot = nil
		rw.WriteHeader(http.StatusNoContent)
	case op == "init" && method == http.MethodGet:
		st := map[string]any{"started": w.rot != nil}
		if w.rot != nil {
			st["nonce"], st["verification_nonce"] = w.rot.nonce, w.rot.vnonce
		}
		data(st)
	case op == "init":
		pgp, _ := in["pgp_keys"].([]any)
		switch {
		case w.rot != nil:
			fail(http.StatusBadRequest, "rotation already in progress")
		case in["require_verification"] != true || len(pgp) != 1:
			fail(http.StatusBadRequest, "the fake takes only a verified rotation to one PGP key")
		default:
			w.rotN++
			w.rot = &frot{nonce: fmt.Sprintf("rr-%d", w.rotN)}
			data(map[string]any{"started": true, "nonce": w.rot.nonce})
		}
	case op == "update":
		switch {
		case w.rot == nil || in["nonce"] != w.rot.nonce || w.rot.vnonce != "":
			fail(http.StatusBadRequest, "no rotation with this nonce waits for keys")
		case !slices.Contains(w.recKeys, key) || slices.Contains(w.rot.got, key):
			w.rot.got = nil
			fail(http.StatusBadRequest, "recovery key verification failed: invalid key")
		default:
			w.rot.got = append(w.rot.got, key)
			if len(w.rot.got) < len(w.recKeys) {
				data(map[string]any{"started": true, "complete": false, "nonce": w.rot.nonce})
				return
			}
			w.rot.newKey = fmt.Sprintf("recovery-NEW-%04d", len(w.recAll)+1)
			w.rot.vnonce = "vn-" + w.rot.nonce
			w.recAll = append(w.recAll, w.rot.newKey)
			data(map[string]any{"complete": true, "nonce": w.rot.nonce, "verification_nonce": w.rot.vnonce,
				"keys_base64": []string{std64("pgp(" + w.rot.newKey + ")")}})
		}
	case op == "verify":
		if w.rot == nil || w.rot.vnonce == "" || in["nonce"] != w.rot.vnonce || key != w.rot.newKey {
			fail(http.StatusBadRequest, "rotation verification failed; incorrect key shares supplied")
			return
		}
		w.recKeys, w.rot = []string{w.rot.newKey}, nil
		data(map[string]any{"complete": true})
	default:
		w.t.Errorf("unexpected rotation call %s %s", method, op)
		fail(http.StatusNotFound, "unexpected")
	}
}

// secretValues lists every secret value the world holds or saw, raw.
func (w *world) secretValues() []string {
	vals := []string{unsealA, unsealB, rootValue, oneTime, oldRoot, oldSalt, "oldpasswd1"}
	vals = append(vals, w.orphans...)
	vals = append(vals, w.recAll...)
	for _, k := range []string{"server", "agentFull", "seal", "salt"} {
		if v := w.seen[k]; v != "" {
			vals = append(vals, v)
		}
	}
	if v := w.seen["server"]; v != "" {
		vals = append(vals, "K10abc::server:"+v)
	}
	if v := w.seen["agentFull"]; v != "" {
		vals = append(vals, strings.TrimPrefix(v, "K10abc::node:"))
	}
	return vals
}

// noLeak greps everything the runs printed for every secret value the world saw, raw, and the
// generated ones in base64.
func (w *world) noLeak(t *testing.T) {
	t.Helper()
	vals := w.secretValues()
	for _, v := range append(slices.Clone(w.recAll), w.seen["server"], w.seen["agentFull"], w.seen["seal"], w.seen["salt"]) {
		if v != "" {
			vals = append(vals, std64(v))
		}
	}
	logs := w.logs.String()
	for _, v := range vals {
		if strings.Contains(logs, v) {
			t.Errorf("the output carries a secret value %.12q...:\n%s", v, logs)
		}
	}
}

func TestMigratePausesResumesAndRepeatsAsNoOp(t *testing.T) {
	w := newWorld(t)
	if code, _ := w.exec("-final-region"); code != 3 || !strings.Contains(w.last, "decrypt it into") {
		t.Fatalf("first run: exit %d, want 3 (pause for the new recovery key):\n%s", code, w.last)
	}
	w.decrypt()
	if code, _ := w.exec("-final-region"); code != 3 || !strings.Contains(w.last, "-sign-on-verified") {
		t.Fatalf("second run: exit %d, want 3 (pause for the sign-on check):\n%s", code, w.last)
	}
	if code, _ := w.exec(fullRun...); code != 0 {
		t.Fatalf("third run: exit %d, want 0:\n%s", code, w.last)
	}
	if code, n := w.exec(fullRun...); code != 0 || n != 0 {
		t.Fatalf("a run after the end: exit %d with %d writes, want 0 and none:\n%s", code, n, w.last)
	}
	w.noLeak(t)
	w.checkCustody(t)
	server, agentFull := w.seen["server"], w.seen["agentFull"]
	serverFull := "K10abc::server:" + server
	agent := strings.TrimPrefix(agentFull, "K10abc::node:")
	switch {
	case len(server) < 32 || len(agent) < 32 || agentFull == agent:
		t.Fatalf("the join values are not new full values: server %d chars, agent %q", len(server), agentFull)
	case !w.encOn || w.encStage != "reencrypt_finished":
		t.Error("etcd encryption is not on and rotated")
	case w.files["s1"][serverJoinFile] != serverFull+"\n":
		t.Error("the server join file does not carry the new server value")
	case !strings.Contains(w.files["s1"][k3sConfig], serverFull) || !strings.Contains(w.files["s1"][k3sConfig], agent):
		t.Errorf("s1 config: %q", w.files["s1"][k3sConfig])
	case !strings.Contains(w.files["s1"][serverEnv], serverFull) || strings.Contains(w.files["s1"][serverUnit], oldJoin):
		t.Errorf("s1 env or unit keeps the old value: %q %q", w.files["s1"][serverEnv], w.files["s1"][serverUnit])
	case !strings.Contains(w.files["a1"][k3sConfig], agentFull) || !strings.Contains(w.files["a1"][agentEnv], agentFull) || !strings.Contains(w.files["a2"][agentEnv], agentFull):
		t.Errorf("an agent does not carry the agent value: %q %q %q", w.files["a1"][k3sConfig], w.files["a1"][agentEnv], w.files["a2"][agentEnv])
	case w.secrets["catalyst-infra/k3s-join"]["token"] != std64(agentFull):
		t.Error("k3s-join does not carry the agent value")
	case w.policies[adminPolicy] == "":
		t.Error("the policy of the config job is not written")
	case w.roots != 1 || len(w.tokens) != 0:
		t.Errorf("%d root tokens made, tokens left valid %q; want 1 and none (the old root token included)", w.roots, keysOf(w.tokens))
	case len(w.tstate) != 4:
		t.Errorf("tofu state: %v", keysOf(w.tstate))
	}
	for _, s := range trustroot.RemovedSecrets {
		if _, ok := w.secrets["openbao/"+s]; ok {
			t.Errorf("secret %s is left", s)
		}
	}
	for name, p := range w.pods {
		if p.version != "2.7.0" || p.typ != "static" || p.sealed || p.migration {
			t.Errorf("pod %s is not migrated: %+v", name, *p)
		}
	}
	// The second writers: what the migration does not own stays as it was.
	if w.secrets["flux-system/bootstrap-seed"]["OTHER"] != std64("keep") || len(w.secrets["catalyst-infra/k3s-join"]) != 1 {
		t.Error("a key another writer owns changed")
	}
	if !strings.Contains(w.files["s1"][k3sConfig], "write-kubeconfig-mode") || !strings.Contains(w.files["a1"][agentEnv], "K3S_URL=https://s1:6443") {
		t.Error("a line another writer owns changed")
	}
	for _, f := range []string{"server-token", "agent-token", "seal.key", "bao-token", "recovery-key", "keycloak-salt-old"} {
		if _, err := os.Stat(filepath.Join(w.dir, region+"-"+f)); !os.IsNotExist(err) {
			t.Errorf("work file %s is not shredded", f)
		}
	}
}

func dirState(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		data, err := os.ReadFile(f) // #nosec G304 -- a file of the test's work directory
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(f + "=" + hexSum(string(data)) + "\n")
	}
	return b.String()
}

func TestDryRunWritesNothing(t *testing.T) {
	w := newWorld(t)
	if code, n := w.exec("-dry-run"); code != 0 || n != 0 || !strings.Contains(w.last, "would run") {
		t.Fatalf("dry run: exit %d with %d writes, want 0 and none:\n%s", code, n, w.last)
	}
	if _, err := os.Stat(w.dir); !os.IsNotExist(err) {
		t.Fatalf("the dry run made the work directory: %v", err)
	}
	if code := w.runToEnd(fullRun...); code != 0 {
		t.Fatalf("run: exit %d:\n%s", code, w.last)
	}
	before := dirState(t, w.dir)
	if code, n := w.exec(append([]string{"-dry-run"}, fullRun...)...); code != 0 || n != 0 || !strings.Contains(w.last, "done") {
		t.Fatalf("dry run after the end: exit %d with %d writes:\n%s", code, n, w.last)
	}
	if after := dirState(t, w.dir); after != before {
		t.Fatalf("the dry run changed the work directory:\n%s\n%s", before, after)
	}
	w.faults = []*fault{{re: regexp.MustCompile(`tofu state list`)}}
	if code, n := w.exec("-dry-run"); code != 1 || n != 0 || !strings.Contains(w.last, "dry run:") {
		t.Fatalf("a dry run whose read fails: exit %d with %d writes, want 1:\n%s", code, n, w.last)
	}
	w.noLeak(t)
}

func TestAFailureHalfWayRunsAgain(t *testing.T) {
	cases := []struct {
		key   string
		after bool
	}{
		{`etcd-snapshot save`, false},
		{`secrets-encrypt rotate-keys`, true},
		{`token rotate`, true},
		{`node s1 sh -c set -e.*k3s\.service\.env`, false},
		{`restart k3s-agent`, false},
		{`kubectl -n catalyst-infra get secret k3s-join`, false},
		{`node a2 sh -c if \[ -e.*k3s-agent\.service\.env`, false},
		{`kubectl -n  apply.*"k3s-join"`, false},
		{`kubectl -n  apply.*sovereign-seal-profile`, true},
		{`delete pod openbao-1`, true},
		{`PUT sys/unseal`, false},
		{`POST sys/rotate/recovery/init`, true},
		{`POST sys/rotate/recovery/update`, false},
		{`POST sys/rotate/recovery/verify`, true},
		{`tofu import -input=false random_password\.k3s_agent_token`, false},
		{`tofu state push`, true},
		{`annotate helmrelease`, true},
	}
	for _, c := range cases {
		t.Run(c.key, func(t *testing.T) {
			w := newWorld(t)
			w.faults = []*fault{{re: regexp.MustCompile(c.key), after: c.after}}
			if code := w.runToEnd(fullRun...); code != 1 || !w.faults[0].hit {
				t.Fatalf("run with the fault: exit %d (fault hit %v), want 1:\n%s", code, w.faults[0].hit, w.last)
			}
			if code := w.runToEnd(fullRun...); code != 0 {
				t.Fatalf("the run again: exit %d, want 0:\n%s", code, w.last)
			}
			if code, n := w.exec(fullRun...); code != 0 || n != 0 {
				t.Fatalf("a run after the end: exit %d with %d writes:\n%s", code, n, w.last)
			}
			w.checkCustody(t)
			w.noLeak(t)
		})
	}
}

// The answer of the recovery-key rotation lost at each point: the run after it ends with one
// valid key in force and that key in custody.
func TestRecoveryRotationLostAnswer(t *testing.T) {
	cases := []struct {
		name, key      string
		after, restart bool
	}{
		{name: "after the request", key: `POST sys/rotate/recovery/update .*unsealkey-two`, after: true},
		{name: "after the custody write", restart: true},
		{name: "before the verification", key: `POST sys/rotate/recovery/verify`},
		{name: "after the verification", key: `POST sys/rotate/recovery/verify`, after: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			if c.key != "" {
				w.faults = []*fault{{re: regexp.MustCompile(c.key), after: c.after}}
			}
			code, _ := w.exec(fullRun...)
			if c.restart {
				if code != 3 {
					t.Fatalf("first run: exit %d, want the pause for the key:\n%s", code, w.last)
				}
				// A run without the decrypted key pauses again and starts no second rotation.
				if code, _ = w.exec(fullRun...); code != 3 || w.rotN != 1 {
					t.Fatalf("a run without the key: exit %d after %d rotations, want 3 after one:\n%s", code, w.rotN, w.last)
				}
				// OpenBao restarts: the rotation it held in memory is gone, the key in custody was
				// never in force.
				w.rot = nil
			}
			for i := 0; code != 0 && i < 6; i++ {
				if code == 3 && strings.Contains(w.last, "decrypt it into") {
					w.decrypt()
				}
				code, _ = w.exec(fullRun...)
			}
			if code != 0 || (c.key != "" && !w.faults[0].hit) {
				t.Fatalf("the runs after the lost answer end with exit %d:\n%s", code, w.logs.String())
			}
			w.checkCustody(t)
			w.noLeak(t)
		})
	}
	// The other regions of the cluster are migrated while one waits for its key.
	t.Run("another region while one waits", func(t *testing.T) {
		w := newWorld(t)
		if code, _ := w.exec("-sign-on-verified"); code != 3 || !strings.Contains(w.last, "decrypt it into") {
			t.Fatalf("r1: exit %d, want the pause for the key:\n%s", code, w.last)
		}
		w2 := newWorld(t)
		w2.dir = w.dir
		if code, _ := w2.call(setFlag(w2.args("-sign-on-verified"), "-region", "r2")); code != 3 || !strings.Contains(w2.last, "decrypt it into") {
			t.Fatalf("r2 while r1 waits: exit %d, want its own pause:\n%s", code, w2.last)
		}
		w.decrypt()
		if code, _ := w.exec("-sign-on-verified"); code != 0 {
			t.Fatalf("r1 after r2: exit %d:\n%s", code, w.last)
		}
		w.checkCustody(t)
	})
	// The run stops after the custody file says verified and before the state records the
	// step: the next run takes the key of the custody file as the one in force and starts no
	// rotation.
	t.Run("after the custody file is verified", func(t *testing.T) {
		w := newWorld(t)
		if code, _ := w.exec(fullRun...); code != 3 || !strings.Contains(w.last, "decrypt it into") {
			t.Fatalf("first run: exit %d, want the pause for the key:\n%s", code, w.last)
		}
		sp := filepath.Join(w.dir, "state-"+region+".json")
		paused, err := os.ReadFile(sp) // #nosec G304 -- a file of the test's work directory
		if err != nil {
			t.Fatal(err)
		}
		w.decrypt()
		for range 3 {
			w.faults = append(w.faults, &fault{re: regexp.MustCompile(`^LIST secret/metadata $`)})
		}
		if code, _ := w.exec(fullRun...); code == 0 {
			t.Fatalf("the run with the failing secrets step ended with exit 0:\n%s", w.last)
		}
		if state, _ := w.custody(); state != "verified" {
			t.Fatalf("custody %s after the verification, want verified", state)
		}
		writeFixture(t, sp, string(paused))
		w.faults = nil
		if code, _ := w.exec(fullRun...); code != 0 || w.rotN != 1 {
			t.Fatalf("the run after the lost state: exit %d after %d rotations, want 0 after one:\n%s", code, w.rotN, w.last)
		}
		w.checkCustody(t)
		w.noLeak(t)
	})
}

func TestNoSecretInAnyArgv(t *testing.T) {
	w := newWorld(t)
	if code := w.runToEnd(fullRun...); code != 0 {
		t.Fatalf("run: exit %d:\n%s", code, w.last)
	}
	server := w.seen["server"]
	if server == "" || w.seen["seal"] == "" || w.seen["salt"] == "" || len(w.recAll) == 0 {
		t.Fatalf("the run made no new value: %q", keysOf(w.seen))
	}
	vals := w.secretValues()
	for _, v := range slices.Clone(vals) {
		vals = append(vals, std64(v))
	}
	for _, argv := range w.argvs {
		line := strings.Join(argv, " ")
		for _, v := range vals {
			if strings.Contains(line, v) {
				t.Errorf("a secret value %.12q... is in the arguments of %.80q", v, line)
			}
		}
	}
	// The single allowed line: k3s takes the new server value only as an argument, so the
	// shell on the first server starts `k3s token rotate --new-token <value>` (docs/RUNBOOKS.md).
	want := [][]string{{"s1", "k3s", "token", "rotate", "--new-token", server}}
	if !slices.EqualFunc(w.nodeArgv, want, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.Errorf("processes on the nodes with a secret argument: %d, want the one rotation on s1", len(w.nodeArgv))
	}
}

func TestOldRootTokenRevokedBeforeItsSecretGoes(t *testing.T) {
	w := newWorld(t)
	w.keepOld = true
	if code := w.runToEnd(fullRun...); code != 1 || !strings.Contains(w.last, "still accepts the old root token") {
		t.Fatalf("run with a revocation that does not hold: exit %d, want 1:\n%s", code, w.last)
	}
	if _, ok := w.secrets["openbao/openbao-root-token"]; !ok {
		t.Fatal("the Secret of the old root token is deleted although OpenBao still accepts the token")
	}
	w.keepOld = false
	if code := w.runToEnd(fullRun...); code != 0 {
		t.Fatalf("run again: exit %d:\n%s", code, w.last)
	}
	if _, ok := w.secrets["openbao/openbao-root-token"]; ok {
		t.Error("the Secret of the old root token is left")
	}
	if _, ok := w.tokens[oldRoot]; ok {
		t.Error("OpenBao still accepts the old root token")
	}
	w.noLeak(t)
}

func TestFailedNodeEditLeavesNoTmp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "k3s.service.env")
	writeFixture(t, path, "K3S_TOKEN=old\n")
	m := &migration{node: trustroot.Node{Run: trustroot.Exec, Command: []string{"sh", "-c", `shift; exec "$@"`, "x"}}}
	err := m.editNodeFile("n1", path, func(string) (string, error) {
		// The file turns into a directory that holds a non-empty directory of the temporary
		// file's name: the written temporary file cannot be renamed over it.
		if err := os.Remove(path); err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Join(path, "k3s.service.env.tmp", "x"), 0o700); err != nil {
			return "", err
		}
		return "K3S_TOKEN=new-join-value\n", nil
	})
	if err == nil {
		t.Fatal("the edit succeeded although the rename failed")
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("a failed edit left %s.tmp with the join value: %v", path, err)
	}
}

func TestSaltKeptUntilSignOnVerified(t *testing.T) {
	for _, old := range []string{std64(oldSalt), ""} {
		t.Run(fmt.Sprintf("salt before the step %t", old != ""), func(t *testing.T) {
			w := newWorld(t)
			seed := w.secrets["flux-system/bootstrap-seed"]
			if old != "" {
				seed[saltKey] = old
			}
			if code := w.runToEnd("-final-region"); code != 3 || !strings.Contains(w.last, "-sign-on-verified") {
				t.Fatalf("run: exit %d, want the pause for sign-on:\n%s", code, w.last)
			}
			kept := filepath.Join(w.dir, region+"-keycloak-salt-old")
			if _, err := os.Stat(kept); err != nil || seed[saltKey] == old {
				t.Fatalf("the salt before the step is not kept (%v) or the new salt is not in place", err)
			}
			if code, _ := w.exec("-final-region", "-sign-on-failed"); code != 3 || !strings.Contains(w.last, "is back in secret") {
				t.Fatalf("-sign-on-failed: exit %d, want 3:\n%s", code, w.last)
			}
			if v, ok := seed[saltKey]; v != old || ok != (old != "") {
				t.Fatalf("the salt after -sign-on-failed: %q (present %v), want %q", v, ok, old)
			}
			if code, _ := w.exec("-final-region", "-sign-on-failed"); code != 1 || !strings.Contains(w.last, "nothing to put back") {
				t.Fatalf("-sign-on-failed again: exit %d, want 1:\n%s", code, w.last)
			}
			if code, _ := w.exec("-final-region"); code != 3 || !strings.Contains(w.last, "-sign-on-verified") {
				t.Fatalf("the step again: exit %d, want the pause for sign-on:\n%s", code, w.last)
			}
			if code, _ := w.exec(fullRun...); code != 0 {
				t.Fatalf("-sign-on-verified: exit %d:\n%s", code, w.last)
			}
			if _, err := os.Stat(kept); !os.IsNotExist(err) {
				t.Errorf("the salt before the step is not shredded after sign-on: %v", err)
			}
			if s := w.seen["salt"]; s == "" || s == oldSalt || seed[saltKey] != std64(s) {
				t.Errorf("the salt in force is not the new one")
			}
			w.noLeak(t)
		})
	}
}

func TestInterruptReleasesTheLock(t *testing.T) {
	w := newWorld(t)
	w.sigAt = regexp.MustCompile(`secrets-encrypt rotate-keys`)
	code, _ := w.exec(fullRun...)
	if w.exitCode != 130 || w.lockLeft || !strings.Contains(w.last, "interrupted by interrupt") {
		t.Fatalf("interrupted run: exit %d (run returned %d), lock left %v:\n%s", w.exitCode, code, w.lockLeft, w.last)
	}
	if code := w.runToEnd(fullRun...); code != 0 {
		t.Fatalf("the run after the interrupt: exit %d:\n%s", code, w.last)
	}
	w.noLeak(t)
}

// TestFinalRegionRefusedWhileAnotherRegionWaits: the final region shreds the salt file the
// regions of one cluster share, so -final-region is refused, before it changes anything, while
// another region has not finished, one that waits for its recovery key included.
func TestFinalRegionRefusedWhileAnotherRegionWaits(t *testing.T) {
	r1 := newWorld(t)
	if code, _ := r1.exec("-sign-on-verified"); code != 3 || !strings.Contains(r1.last, "decrypt it into") {
		t.Fatalf("r1: exit %d, want the pause for the key:\n%s", code, r1.last)
	}
	r3 := newWorld(t)
	r3.dir, r3.reg = r1.dir, "r3"
	if code := r3.runToEnd("-sign-on-verified"); code != 0 {
		t.Fatalf("r3 while r1 waits: exit %d:\n%s", code, r3.last)
	}
	salt := filepath.Join(r1.dir, "keycloak-salt")
	if _, err := os.Stat(salt); err != nil {
		t.Fatalf("the salt file after r3: %v", err)
	}
	r2 := newWorld(t)
	r2.dir, r2.reg = r1.dir, "r2"
	before := dirState(t, r1.dir)
	for _, extra := range [][]string{fullRun, append([]string{"-dry-run"}, fullRun...)} {
		code, n := r2.exec(extra...)
		if code != 1 || n != 0 || !strings.Contains(r2.last, "-final-region is refused while another region of this cluster has not finished: r1 (") {
			t.Fatalf("r2 %v while r1 waits: exit %d with %d writes, want 1, none and r1 named alone:\n%s", extra, code, n, r2.last)
		}
		if after := dirState(t, r1.dir); after != before {
			t.Fatalf("the refused run %v changed the work directory:\n%s\nwant\n%s", extra, after, before)
		}
	}
	if _, err := os.Stat(salt); err != nil {
		t.Fatalf("the salt file after the refused run: %v", err)
	}
	r1.decrypt()
	if code, _ := r1.exec("-sign-on-verified"); code != 0 {
		t.Fatalf("r1 after the key: exit %d:\n%s", code, r1.last)
	}
	r1.checkCustody(t)
	if code := r2.runToEnd(fullRun...); code != 0 {
		t.Fatalf("r2 with -final-region after r1 and r3: exit %d:\n%s", code, r2.last)
	}
	if _, err := os.Stat(salt); !os.IsNotExist(err) {
		t.Fatalf("the final region left the salt file: %v", err)
	}
	if want := "delete the etcd snapshot s1:" + snapshotDir + "/sec-170-r2-"; !strings.Contains(r2.last, want) {
		t.Fatalf("the last message names no etcd snapshot of the first server, want %q:\n%s", want, r2.last)
	}
	r2.checkCustody(t)
}

func setFlag(args []string, flag, v string) []string {
	out := slices.Clone(args)
	for i := range out {
		if out[i] == flag {
			out[i+1] = v
		}
	}
	return out
}

func TestRefusals(t *testing.T) {
	mkdir := func(w *world) {
		if err := os.MkdirAll(w.dir, 0o700); err != nil {
			w.t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		setup func(w *world)
		args  func(w *world) []string
		code  int
		want  string
		check func(t *testing.T, w *world)
	}{
		{name: "unexpected argument", args: func(w *world) []string { return append(w.args(), "extra") }, code: 2, want: "unexpected arguments"},
		{name: "unknown flag", args: func(w *world) []string { return append(w.args(), "-nope") }, code: 2},
		{name: "missing flags", args: func(*world) []string { return []string{"-region", region} }, code: 2, want: "missing -kubeconfig"},
		{name: "region", args: func(w *world) []string { return setFlag(w.args(), "-region", "R 1") }, code: 2, want: "is not a region name"},
		{name: "seal generation", args: func(w *world) []string { return w.args("-seal-key-generation", "0") }, code: 2, want: "-seal-key-generation must be"},
		{name: "wait", args: func(w *world) []string { return w.args("-wait", "0s") }, code: 2, want: "-wait positive"},
		{name: "both sign-on answers", args: func(w *world) []string { return w.args("-sign-on-verified", "-sign-on-failed") }, code: 2, want: "exclude each other"},
		{name: "armored pgp key", setup: func(w *world) { writeFixture(w.t, w.pgp, "-----BEGIN PGP PUBLIC KEY BLOCK-----\n") }, code: 2, want: "armored"},
		{name: "not a pgp key", setup: func(w *world) { writeFixture(w.t, w.pgp, std64("hello")) }, code: 2, want: "not an OpenPGP public key"},
		{name: "work directory open to others", setup: func(w *world) {
			mkdir(w)
			// The owner's bits and, refused by the run, read and search for group and others.
			if err := os.Chmod(w.dir, 0o700|0o055); err != nil {
				w.t.Fatal(err)
			}
		}, code: 1, want: "has mode"},
		{name: "lock held", setup: func(w *world) { mkdir(w); writeFixture(w.t, filepath.Join(w.dir, "lock"), "") }, code: 1, want: "another run holds"},
		{name: "another region unfinished", setup: func(w *world) {
			mkdir(w)
			writeFixture(w.t, filepath.Join(w.dir, "state-r2.json"), `{"Region":"r2","Done":{"backup":true}}`)
		}, code: 1, want: "region r2 of this cluster"},
		{name: "state file unreadable", setup: func(w *world) { mkdir(w); writeFixture(w.t, filepath.Join(w.dir, "state-r1.json"), "{") }, code: 1, want: "not a state file"},
		{name: "k3s too old", setup: func(w *world) { w.k3sVer = "v1.33.9+k3s1" }, code: 1, want: "needs v1.33.10"},
		{name: "salt secret missing", setup: func(w *world) { delete(w.secrets, "flux-system/bootstrap-seed") }, code: 1, want: "bootstrap-seed"},
		{name: "unseal-key secret missing", setup: func(w *world) { delete(w.secrets, "openbao/openbao-unseal-keys") }, code: 1, want: "unseal keys"},
		{name: "empty join file", setup: func(w *world) { w.files["s1"][serverJoinFile] = "" }, code: 1, want: "absent or empty"},
		{name: "agent without a join value", setup: func(w *world) { w.files["a2"][agentEnv] = "K3S_URL=https://s1:6443\n" }, code: 1, want: "carries its join value in none"},
		{name: "chart not delivered", setup: func(w *world) { w.deliver = false }, code: 3, want: "has not reached region"},
		{name: "kv key set changed", setup: func(w *world) { w.kvExtra = true }, code: 1, want: "key set of mount",
			check: func(t *testing.T, w *world) {
				if _, ok := w.secrets["openbao/openbao-unseal-keys"]; !ok {
					t.Error("the unseal keys were deleted although the key set changed")
				}
			}},
		{name: "work file gone after use", setup: func(w *world) {
			w.faults = []*fault{{re: regexp.MustCompile(`node s1 sh -c set -e.*k3s\.service\.env`)}}
			if code, _ := w.exec(fullRun...); code != 1 {
				w.t.Fatalf("the run with the fault: exit %d:\n%s", code, w.last)
			}
			if err := os.Remove(filepath.Join(w.dir, region+"-server-token")); err != nil {
				w.t.Fatal(err)
			}
		}, code: 1, want: "is gone after a step used it"},
		{name: "token lookup fails other than 403", setup: func(w *world) {
			mkdir(w)
			writeFixture(w.t, filepath.Join(w.dir, region+"-bao-token"), "brokenvalue-0001")
			w.broken["brokenvalue-0001"] = true
		}, code: 1, want: "validity is unknown", check: func(t *testing.T, w *world) {
			if w.roots != 0 {
				t.Errorf("%d root tokens made on an unknown lookup, want none", w.roots)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			if c.setup != nil {
				c.setup(w)
			}
			args := w.args(fullRun...)
			if c.args != nil {
				args = c.args(w)
			}
			n := w.writeCount()
			code := w.callToEnd(args)
			if code != c.code || !strings.Contains(w.last, c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, c.code, c.want, w.last)
			}
			if code == 2 && w.writeCount() != n {
				t.Errorf("a refused command line made %d writes", w.writeCount()-n)
			}
			if c.check != nil {
				c.check(t, w)
			}
			w.noLeak(t)
		})
	}
}
