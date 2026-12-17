package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

// The files the migration reads and edits on the nodes. A k3s installed by cloud-init
// keeps its join value in the systemd environment file, and sometimes as a flag of the
// unit; /etc/rancher/k3s/config.yaml may not exist yet.
const (
	k3sConfig      = "/etc/rancher/k3s/config.yaml"
	serverEnv      = "/etc/systemd/system/k3s.service.env"
	agentEnv       = "/etc/systemd/system/k3s-agent.service.env"
	serverUnit     = "/etc/systemd/system/k3s.service"
	agentUnit      = "/etc/systemd/system/k3s-agent.service"
	serverJoinFile = "/var/lib/rancher/k3s/server/token"
	snapshotDir    = "/var/lib/rancher/k3s/server/db/snapshots"
	sealDir        = "/var/lib/catalyst/seal"
	agentSelector  = "!node-role.kubernetes.io/control-plane"
	absentMark     = "SEC170-ABSENT"
	fieldManager   = "--field-manager=sec-170-migrate"
	adminPolicy    = "openbao-config-admin"
)

// deps are the outside world of a run; the tests replace them.
type deps struct {
	run     trustroot.Runner
	forward func(k trustroot.Kube, ns, pod string) (base string, stop func(), err error)
	sleep   func(time.Duration)
	now     func() time.Time
	rand    io.Reader
	hc      *http.Client
	out     io.Writer
	// notify delivers SIGINT and SIGTERM to c until the returned stop is called; exit ends
	// the process.
	notify func(c chan<- os.Signal) (stop func())
	exit   func(code int)
}

// config is what the sovereign-admin gives on the command line.
type config struct {
	kubeconfig, context, region, workdir, ns, nodeExec  string
	nodeQuote                                           bool
	kubectl, tofu, tofuDir, policyFile, pgpKey, kvMount string
	saltSecret, saltNS, keycloakRelease                 string
	finalRegion, signOnVerified, signOnFailed           bool
	tokenTTL                                            string
	sealGeneration                                      int
	wait                                                time.Duration
	serverAddr, agentAddr, sealAddr, saltAddr           string
}

// pause ends a run that waits for the sovereign-admin; the next run goes on from the same place.
type pause struct{ msg string }

func (p *pause) Error() string { return p.msg }

// state is the progress of one region, kept in the work directory so that a run stopped
// at a failure goes on from the last step that finished.
type state struct {
	Region   string          `json:"region"`
	Done     map[string]bool `json:"done"`
	Finished bool            `json:"finished"`
	// Waiting names the step at which the region waits for the sovereign-admin and holds nothing of
	// the cluster open: the other regions may be migrated meanwhile.
	Waiting string `json:"waiting,omitempty"`
	// EtcdSnapshot is the etcd snapshot the backup step left on the first server, as
	// <server>:<path>; the run deletes no copy of the old trust root and names this one at its end.
	EtcdSnapshot string `json:"etcdSnapshot,omitempty"`
}

// busy says whether s is a region that is being migrated and keeps the others waiting.
func (s *state) busy() bool { return !s.Finished && s.Waiting == "" }

type migration struct {
	cfg    config
	d      deps
	k      trustroot.Kube
	node   trustroot.Node
	st     *state
	hidden []string
}

// hide records values of the trust root that no log line or error may carry: a tool's
// error output (tofu prints the id it imports) can echo what it was given.
func (m *migration) hide(vs ...string) {
	for _, v := range vs {
		for _, c := range []string{v, strings.TrimSpace(v)} {
			if len(c) >= 8 {
				m.hidden = append(m.hidden, c, base64.StdEncoding.EncodeToString([]byte(c)))
			}
		}
	}
}

// hideJoin hides a join value and, of the full form K10<CA hash>::<user>:<password>, its
// password alone.
func (m *migration) hideJoin(v string) {
	v = strings.TrimSpace(v)
	m.hide(v)
	if i := strings.LastIndex(v, ":"); i >= 0 {
		m.hide(v[i+1:])
	}
}

// redact replaces every hidden value in s.
func (m *migration) redact(s string) string {
	for _, v := range m.hidden {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

func (m *migration) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(m.d.out, "[%s] %s\n", m.cfg.region, m.redact(fmt.Sprintf(format, a...)))
}

func (m *migration) path(name string) string {
	return filepath.Join(m.cfg.workdir, m.cfg.region+"-"+name)
}

func (m *migration) saltPath() string { return filepath.Join(m.cfg.workdir, "keycloak-salt") }

func (m *migration) statePath() string {
	return filepath.Join(m.cfg.workdir, "state-"+m.cfg.region+".json")
}

func readFile(p string) ([]byte, error) {
	return os.ReadFile(p) // #nosec G304 -- a file of the sovereign-admin's work directory or flags
}

func writeSecret(p string, data []byte) error { return os.WriteFile(p, data, 0o600) }

// shred overwrites a work file with zeros before it removes it; a missing file is fine.
func shred(p string) error {
	f, err := os.OpenFile(p, os.O_WRONLY, 0) // #nosec G304 -- a file of the work directory
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil {
		_, err = f.Write(make([]byte, fi.Size()))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("shred %s: %w", p, err)
	}
	return os.Remove(p)
}

// open takes the lock of the work directory and loads the state of the region. It refuses
// to start while another region of the cluster is migrated and not finished.
func (m *migration) open() (func(), error) {
	if err := os.MkdirAll(m.cfg.workdir, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Stat(m.cfg.workdir)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("work directory %s has mode %v; it holds secrets, so only its owner may read it (chmod 0700)", m.cfg.workdir, fi.Mode().Perm())
	}
	lock := filepath.Join(m.cfg.workdir, "lock")
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- the lock of the work directory
	if err != nil {
		return nil, fmt.Errorf("another run holds %s; remove it only when no run is going: %w", lock, err)
	}
	_ = f.Close()
	var gone sync.Once
	release := func() { gone.Do(func() { _ = os.Remove(lock) }) }
	others, err := m.states()
	if err != nil {
		release()
		return nil, err
	}
	if err := m.refuseOthers(others); err != nil {
		release()
		return nil, err
	}
	m.st = &state{Region: m.cfg.region, Done: map[string]bool{}}
	for _, s := range others {
		if s.Region == m.cfg.region {
			m.st = s
		}
	}
	if m.st.Done == nil {
		m.st.Done = map[string]bool{}
	}
	return release, nil
}

// refuseOthers refuses a run while another region of the cluster is being migrated. With
// -final-region it also refuses while another region has not finished, one that waits for its
// recovery key included: the final region shreds the salt file the regions share, and a region
// that has not finished still needs it.
func (m *migration) refuseOthers(others []*state) error {
	var unfinished []string
	for _, s := range others {
		if s.Region == m.cfg.region {
			continue
		}
		if s.busy() {
			return fmt.Errorf("region %s of this cluster is being migrated and has not finished; finish it first: two regions of one cluster are never migrated at once", s.Region)
		}
		if !s.Finished {
			unfinished = append(unfinished, s.Region)
		}
	}
	if m.cfg.finalRegion && len(unfinished) > 0 {
		return fmt.Errorf("-final-region is refused while another region of this cluster has not finished: %s (a region that waits for its recovery key has not finished); the final region shreds the salt file the regions share, and they still need it: finish them first and give -final-region to the region that finishes last", strings.Join(unfinished, ", "))
	}
	return nil
}

// states reads the state of every region of the work directory.
func (m *migration) states() ([]*state, error) {
	files, err := filepath.Glob(filepath.Join(m.cfg.workdir, "state-*.json"))
	if err != nil {
		return nil, err
	}
	var out []*state
	for _, p := range files {
		data, err := readFile(p)
		if err != nil {
			return nil, err
		}
		var s state
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("%s is not a state file: %w", p, err)
		}
		out = append(out, &s)
	}
	return out, nil
}

func (m *migration) save() error {
	data, err := json.MarshalIndent(m.st, "", "  ")
	if err != nil {
		return err
	}
	// Written aside and renamed: a run that ends on a signal in the middle of a save leaves
	// the state before or after it, never a torn file.
	tmp := m.statePath() + ".tmp"
	if err := writeSecret(tmp, data); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

// once runs fn unless mark is done, and records mark when fn succeeds.
func (m *migration) once(mark string, fn func() error) error {
	if m.st.Done[mark] {
		return nil
	}
	m.logf("%s", mark)
	if err := fn(); err != nil {
		return fmt.Errorf("%s: %w", mark, err)
	}
	m.st.Done[mark] = true
	return m.save()
}

func (m *migration) anyDone(prefix string) bool {
	for k, v := range m.st.Done {
		if v && strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// poll runs fn until it succeeds or the wait of the sovereign-admin runs out.
func (m *migration) poll(what string, fn func() error) error {
	end := m.d.now().Add(m.cfg.wait)
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if !m.d.now().Before(end) {
			return fmt.Errorf("%s not reached within %s: %w", what, m.cfg.wait, err)
		}
		m.d.sleep(5 * time.Second)
	}
}

// secretFile reads a work file, or makes it with gen when create allows. A file that a
// step already used and that is gone is never made again: the value is on the nodes.
func (m *migration) secretFile(p string, create bool, gen func() ([]byte, error)) ([]byte, error) {
	data, err := readFile(p)
	if err == nil {
		m.hide(string(data))
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !create {
		return nil, fmt.Errorf("work file %s is gone after a step used it; restore it from the sovereign-admin's copy before going on", p)
	}
	data, err = gen()
	if err != nil {
		return nil, err
	}
	m.hide(string(data))
	return data, writeSecret(p, data)
}

func (m *migration) token(n int) func() ([]byte, error) {
	return func() ([]byte, error) {
		s, err := randomToken(m.d.rand, n)
		return []byte(s), err
	}
}

// salt is the Keycloak client-secret salt, one per Sovereign, shared by the regions.
func (m *migration) salt() (string, error) {
	others, err := m.states()
	if err != nil {
		return "", err
	}
	create := !m.st.Done["kc-salt"]
	for _, s := range others {
		if s.Done["kc-salt"] {
			create = false
		}
	}
	data, err := m.secretFile(m.saltPath(), create, m.token(48))
	return string(data), err
}

// --- the cluster ---

func (m *migration) apply(manifest any) error {
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = m.k.In(data, "apply", "--server-side", "--force-conflicts", fieldManager, "-f", "-")
	return err
}

func secretManifest(ns, name string, data map[string]string) map[string]any {
	enc := map[string]string{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "namespace": ns}, "data": enc}
}

func (m *migration) exists(ns, kind, name string) (bool, error) {
	out, err := m.k.Out("-n", ns, "get", kind, name, "--ignore-not-found", "-o", "name")
	if err != nil {
		return false, fmt.Errorf("%s %s/%s could not be read, so it is unknown: %w", kind, ns, name, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

func (m *migration) names(selector string) ([]string, error) {
	nodes, err := trustroot.Nodes(m.k, selector)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Name
	}
	return out, nil
}

func (m *migration) servers() ([]string, error) {
	s, err := m.names(trustroot.ControlPlaneLabel)
	if err == nil && len(s) == 0 {
		err = errors.New("no control-plane node was read")
	}
	return s, err
}

func (m *migration) nodeReady(name string) error {
	out, err := m.k.Out("get", "nodes", "--field-selector", "metadata.name="+name, "-o", "json")
	if err != nil {
		return err
	}
	nodes, err := trustroot.ParseNodes(out)
	if err != nil {
		return err
	}
	if len(nodes) != 1 || !nodes[0].Ready {
		return fmt.Errorf("node %s is not Ready", name)
	}
	return nil
}

func (m *migration) readNodeFile(node, path string) (string, error) {
	out, err := m.node.Out(node, nil, "sh", "-c", `if [ -e "$1" ]; then cat "$1"; else echo `+absentMark+`; fi`, "sh", path)
	if err != nil {
		return "", fmt.Errorf("%s on %s could not be read, so it is unknown: %w", path, node, err)
	}
	if string(out) == absentMark+"\n" {
		return "", nil
	}
	return string(out), nil
}

func (m *migration) verifyNodeFile(node, path string, data []byte) error {
	out, err := m.node.Out(node, nil, "sha256sum", path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if f := strings.Fields(string(out)); len(f) == 0 || f[0] != hex.EncodeToString(sum[:]) {
		return fmt.Errorf("%s on %s does not read back as written", path, node)
	}
	return nil
}

// editNodeFile rewrites a file of a node through fn, keeping its mode and owner; a file that
// fn leaves as it is stays untouched.
func (m *migration) editNodeFile(node, path string, fn func(string) (string, error)) error {
	text, err := m.readNodeFile(node, path)
	if err != nil {
		return err
	}
	next, err := fn(text)
	if err != nil {
		return fmt.Errorf("%s on %s: %w", path, node, err)
	}
	if next == text {
		return nil
	}
	// The work copy holds a join value: every failure removes it (the trap), and a success
	// renames it, so no step leaves it on the node.
	script := `set -e; umask 077; trap 'rm -f "$1.tmp"' EXIT; mkdir -p "${1%/*}"; cat > "$1.tmp"; if [ -e "$1" ]; then chmod --reference="$1" "$1.tmp"; chown --reference="$1" "$1.tmp"; fi; mv "$1.tmp" "$1"`
	if _, err := m.node.Out(node, []byte(next), "sh", "-c", script, "sh", path); err != nil {
		return err
	}
	return m.verifyNodeFile(node, path, []byte(next))
}

func (m *migration) encStatus(node string) (trustroot.EncryptStatus, error) {
	out, err := m.node.Out(node, nil, "k3s", "secrets-encrypt", "status")
	if err != nil {
		return trustroot.EncryptStatus{}, err
	}
	return trustroot.ParseEncryptStatus(string(out))
}

// restartServer restarts k3s on one server and waits until its API answers and the node is
// Ready, so that the next server restarts only then.
func (m *migration) restartServer(node string) error {
	if _, err := m.node.Out(node, nil, "systemctl", "restart", "k3s"); err != nil {
		return err
	}
	if err := m.poll("k3s API on "+node, func() error {
		out, err := m.node.Out(node, nil, "k3s", "kubectl", "get", "--raw=/readyz")
		if err != nil {
			return err
		}
		if s := strings.TrimSpace(string(out)); s != "ok" {
			return fmt.Errorf("readyz answers %q", s)
		}
		return nil
	}); err != nil {
		return err
	}
	return m.poll("node "+node+" Ready", func() error { return m.nodeReady(node) })
}

// --- OpenBao ---

func (m *migration) unsealKeys() ([]string, error) {
	out, err := m.k.Out("-n", m.cfg.ns, "get", "secret", "openbao-unseal-keys", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("the unseal keys could not be read: %w", err)
	}
	var s struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, errors.New("the unseal-key Secret is not JSON")
	}
	raw, err := base64.StdEncoding.DecodeString(s.Data["unseal-keys-b64"])
	if err != nil {
		return nil, errors.New("the unseal-key Secret holds no readable unseal-keys-b64")
	}
	var keys []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keys = append(keys, l)
			m.hide(l)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the unseal-key Secret holds no key")
	}
	return keys, nil
}

// activePod names the active OpenBao server: the one that says it is, or the only one.
func (m *migration) activePod() (string, error) {
	pods, err := trustroot.BaoPods(m.k, m.cfg.ns)
	if err != nil {
		return "", err
	}
	for _, p := range pods {
		st, err := trustroot.PodStatus(m.k, m.cfg.ns, p)
		if err != nil {
			return "", err
		}
		if st.IsSelf {
			return p, nil
		}
	}
	if len(pods) == 1 {
		return pods[0], nil
	}
	return "", errors.New("no OpenBao server says it is the active one")
}

// withBao reaches pod through a port forward with the migration token, which lives at least
// minTTL more.
func (m *migration) withBao(pod string, minTTL time.Duration, fn func(b *bao) error) error {
	base, stop, err := m.d.forward(m.k, m.cfg.ns, pod)
	if err != nil {
		return err
	}
	defer stop()
	b := &bao{base: base, hc: m.d.hc}
	if err := m.baoToken(b, minTTL); err != nil {
		return err
	}
	return fn(b)
}

// baoToken loads the migration token of the work directory, or makes it: a root token from
// the unseal keys (OpenBao 2.3 serves generate-root without a token), an orphan token with
// the root policy and the sovereign-admin's TTL, and the root token revoked at once.
func (m *migration) baoToken(b *bao, minTTL time.Duration) error {
	p := m.path("bao-token")
	if data, err := readFile(p); err == nil {
		b.token = strings.TrimSpace(string(data))
		m.hide(b.token)
		ttl, err := b.lookupTTL()
		switch {
		case err == nil && (ttl == 0 || time.Duration(ttl)*time.Second >= minTTL):
			return nil
		case err == nil:
			// The token lives too short for the step: revoke it and make a new one.
			_ = b.revokeSelf()
		case !isForbidden(err):
			// Only OpenBao's 403 says the token is no longer valid; any other failure
			// leaves its validity unknown, so no new root token is made.
			return fmt.Errorf("the migration token of %s could not be looked up, so its validity is unknown: %w", p, err)
		}
		b.token = ""
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	keys, err := m.unsealKeys()
	if err != nil {
		return err
	}
	root, err := b.generateRoot(keys)
	if err != nil {
		return fmt.Errorf("no migration token: on OpenBao 2.7 make a root token with the recovery key and write it to %s: %w", p, err)
	}
	m.hide(root)
	b.token = root
	orphan, err := b.createOrphan(m.cfg.tokenTTL)
	m.hide(orphan)
	if err == nil {
		err = writeSecret(p, []byte(orphan))
	}
	if rerr := b.revokeSelf(); err == nil && rerr != nil {
		err = fmt.Errorf("the root token could not be revoked: %w", rerr)
	}
	if err != nil {
		return err
	}
	b.token = orphan
	return nil
}

// --- the steps ---

type step struct {
	name, mark string
	fn         func() error
}

// steps are the steps of a run in order, each with the mark that records it done; the
// check has none, it runs on every run.
func (m *migration) steps() []step {
	return []step{
		{"1 backup", "backup", m.backup},
		{"2 policy", "policy", m.policy},
		{"3 etcd encryption", "encryption", m.encryption},
		{"4 join tokens", "tokens", m.tokens},
		{"5 seal", "seal", m.seal},
		{"6 tofu import", "tofu", m.tofuImport},
		{"7 keycloak salt", "keycloak", m.keycloak},
		{"8 check", "", m.check},
	}
}

func (m *migration) migrate() error {
	for _, s := range m.steps() {
		m.logf("step %s", s.name)
		if err := s.fn(); err != nil {
			return fmt.Errorf("step %s: %w", s.name, err)
		}
	}
	return nil
}

// dryRun reads the work directory and the cluster and says what a run would do. It writes
// nothing: not the work directory, its lock or a state file, and no verb that changes the
// cluster, a node, OpenBao or the tofu state. A read that fails stops it with the error.
func (m *migration) dryRun() error {
	if fi, err := os.Stat(m.cfg.workdir); err == nil && fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("work directory %s has mode %v; it holds secrets, so only its owner may read it (chmod 0700)", m.cfg.workdir, fi.Mode().Perm())
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	others, err := m.states()
	if err != nil {
		return err
	}
	if err := m.refuseOthers(others); err != nil {
		return err
	}
	m.st = &state{Region: m.cfg.region, Done: map[string]bool{}}
	for _, s := range others {
		if s.Region == m.cfg.region && s.Done != nil {
			m.st = s
		}
	}
	servers, err := m.servers()
	if err != nil {
		return err
	}
	agents, err := m.names(agentSelector)
	if err != nil {
		return err
	}
	m.logf("servers: %s; agents: %s", strings.Join(servers, " "), strings.Join(agents, " "))
	if !m.st.Done["encryption"] {
		if err := m.k3sVersions(servers); err != nil {
			return err
		}
	}
	nodes, err := trustroot.Nodes(m.k, trustroot.ControlPlaneLabel)
	if err != nil {
		return err
	}
	if err := trustroot.CheckEncryptHashes(nodes); err != nil {
		m.logf("etcd encryption of Secrets: not in place (%v)", err)
	} else {
		m.logf("etcd encryption of Secrets: in place")
	}
	pod, err := m.activePod()
	if err != nil {
		return err
	}
	st, err := trustroot.PodStatus(m.k, m.cfg.ns, pod)
	if err != nil {
		return err
	}
	m.logf("openbao: active %s, seal %s, version %s, sealed %v", pod, st.Type, st.Version, st.Sealed)
	if !m.st.Done["seal-secrets"] {
		ok, err := m.exists(m.cfg.ns, "secret", "openbao-unseal-keys")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("secret %s/openbao-unseal-keys, from which the migration unseals OpenBao, does not exist", m.cfg.ns)
		}
	}
	ok, err := m.exists(m.cfg.saltNS, "secret", m.cfg.saltSecret)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("secret %s/%s, from which release %s reads the salt, does not exist", m.cfg.saltNS, m.cfg.saltSecret, m.cfg.keycloakRelease)
	}
	if _, err := m.tofuRun(nil, "state", "list"); err != nil {
		return err
	}
	for _, s := range m.steps() {
		switch {
		case s.mark == "":
			m.logf("step %s: runs on every run", s.name)
		case m.st.Done[s.mark]:
			m.logf("step %s: done", s.name)
		default:
			m.logf("step %s: would run", s.name)
		}
	}
	return nil
}

// backup takes the raft snapshot of OpenBao and the etcd snapshot of k3s off the cluster
// and reads both back; it also keeps the old server join value (an etcd restore needs it)
// and the key set of the KV mount.
func (m *migration) backup() error {
	return m.once("backup", func() error {
		servers, err := m.servers()
		if err != nil {
			return err
		}
		pod, err := m.activePod()
		if err != nil {
			return err
		}
		snap := m.path("openbao-raft.snap")
		if err := m.withBao(pod, time.Hour, func(b *bao) error {
			f, err := os.OpenFile(snap, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- a file of the work directory
			if err != nil {
				return err
			}
			err = b.stream("sys/storage/raft/snapshot", f)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			keys, err := b.kvKeys(m.cfg.kvMount)
			if err != nil {
				return err
			}
			data, err := json.Marshal(keys)
			if err != nil {
				return err
			}
			return writeSecret(m.path("kv-keys.json"), data)
		}); err != nil {
			return err
		}
		f, err := os.Open(snap) // #nosec G304 -- a file of the work directory
		if err != nil {
			return err
		}
		err = verifyRaftSnapshot(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("the raft snapshot %s does not read back: %w", snap, err)
		}
		name := fmt.Sprintf("sec-170-%s-%d", m.cfg.region, m.d.now().Unix())
		if _, err := m.node.Out(servers[0], nil, "k3s", "etcd-snapshot", "save", "--name", name); err != nil {
			return err
		}
		out, err := m.node.Out(servers[0], nil, "ls", "-1", snapshotDir)
		if err != nil {
			return err
		}
		file := ""
		for _, l := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(l, name) {
				file = strings.TrimSpace(l)
			}
		}
		if file == "" {
			return fmt.Errorf("k3s wrote no snapshot %s* in %s on %s", name, snapshotDir, servers[0])
		}
		data, err := m.node.Out(servers[0], nil, "cat", snapshotDir+"/"+file)
		if err != nil {
			return err
		}
		local := m.path("etcd-" + file)
		if err := writeSecret(local, data); err != nil {
			return err
		}
		back, err := readFile(local)
		if err != nil {
			return err
		}
		if err := verifyEtcdSnapshot(file, back); err != nil {
			return err
		}
		join, err := m.readNodeFile(servers[0], serverJoinFile)
		if err != nil {
			return err
		}
		if strings.TrimSpace(join) == "" {
			return fmt.Errorf("%s on %s is absent or empty", serverJoinFile, servers[0])
		}
		m.hideJoin(join)
		m.st.EtcdSnapshot = servers[0] + ":" + snapshotDir + "/" + file
		m.logf("backups: %s and %s", snap, local)
		return writeSecret(m.path("old-server-token"), []byte(strings.TrimSpace(join)))
	})
}

// policy writes the policy of the OpenBao config job, which the initialize block of the new
// chart writes only into an empty store.
func (m *migration) policy() error {
	return m.once("policy", func() error {
		data, err := readFile(m.cfg.policyFile)
		if err != nil {
			return err
		}
		text, err := extractPolicy(data)
		if err != nil {
			return err
		}
		pod, err := m.activePod()
		if err != nil {
			return err
		}
		return m.withBao(pod, time.Hour, func(b *bao) error { return b.putPolicy(adminPolicy, text) })
	})
}

// k3sVersions refuses servers whose k3s is older than the secretbox provider needs.
func (m *migration) k3sVersions(servers []string) error {
	for _, s := range servers {
		out, err := m.node.Out(s, nil, "k3s", "--version")
		if err != nil {
			return err
		}
		ok, v, err := versionAtLeast(string(out), [3]int{1, 33, 10})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("k3s on %s is %s; the migration needs v1.33.10 or later: upgrade k3s first", s, v)
		}
	}
	return nil
}

// encryption turns on the encryption of Secrets in etcd with the secretbox provider and
// re-encrypts every Secret under a fresh key.
func (m *migration) encryption() error {
	return m.once("encryption", func() error {
		servers, err := m.servers()
		if err != nil {
			return err
		}
		if err := m.k3sVersions(servers); err != nil {
			return err
		}
		for _, s := range servers {
			if err := m.once("enc-config-"+s, func() error {
				return m.editNodeFile(s, k3sConfig, func(text string) (string, error) {
					text, err := setTopLevelKey(text, "secrets-encryption", "true")
					if err != nil {
						return "", err
					}
					return setTopLevelKey(text, "secrets-encryption-provider", "secretbox")
				})
			}); err != nil {
				return err
			}
		}
		for _, s := range servers {
			if err := m.once("enc-restart-1-"+s, func() error { return m.restartServer(s) }); err != nil {
				return err
			}
		}
		if err := m.once("enc-enable", func() error {
			st, err := m.encStatus(servers[0])
			if err != nil || st.Enabled {
				return err
			}
			_, err = m.node.Out(servers[0], nil, "k3s", "secrets-encrypt", "enable")
			return err
		}); err != nil {
			return err
		}
		if err := m.once("enc-rotate", func() error {
			if _, err := m.node.Out(servers[0], nil, "k3s", "secrets-encrypt", "rotate-keys"); err != nil {
				return err
			}
			return m.poll("re-encryption", func() error {
				st, err := m.encStatus(servers[0])
				if err != nil {
					return err
				}
				if st.Stage != "reencrypt_finished" || !st.HashesMatch {
					return fmt.Errorf("stage %s, hashes match %v", st.Stage, st.HashesMatch)
				}
				return nil
			})
		}); err != nil {
			return err
		}
		for _, s := range servers {
			if err := m.once("enc-restart-2-"+s, func() error { return m.restartServer(s) }); err != nil {
				return err
			}
		}
		for _, s := range servers {
			st, err := m.encStatus(s)
			if err == nil {
				err = st.Finished()
			}
			if err != nil {
				return fmt.Errorf("etcd encryption on %s: %w", s, err)
			}
		}
		return nil
	})
}

// tokens replaces the server join value and gives the agents a separate agent join value.
func (m *migration) tokens() error {
	return m.once("tokens", func() error {
		servers, err := m.servers()
		if err != nil {
			return err
		}
		agents, err := m.names(agentSelector)
		if err != nil {
			return err
		}
		create := !m.anyDone("tok-")
		server, err := m.secretFile(m.path("server-token"), create, m.token(64))
		if err != nil {
			return err
		}
		agent, err := m.secretFile(m.path("agent-token"), create, m.token(64))
		if err != nil {
			return err
		}
		old, err := readFile(m.path("old-server-token"))
		if err != nil {
			return err
		}
		m.hideJoin(string(old))
		// A join value of the full form K10<CA hash>::<user>:<password> keeps the CA hash,
		// with which a joining node checks the cluster it joins.
		prefix := ""
		if o := strings.TrimSpace(string(old)); strings.HasPrefix(o, "K10") {
			if i := strings.Index(o, "::"); i > 0 {
				prefix = o[:i+2]
			}
		}
		full := func(user string, v []byte) string {
			if prefix == "" {
				return string(v)
			}
			return prefix + user + ":" + string(v)
		}
		serverFull, agentFull := full("server", server), full("node", agent)
		// The full forms reach the tools whole (an edit's input, the k3s-join manifest in
		// base64), so they are hidden whole, not only the password part.
		m.hide(serverFull, agentFull)
		if err := m.once("tok-rotate", func() error {
			_, err := m.node.Out(servers[0], append(append([]byte{}, server...), '\n'), "sh", "-c",
				`IFS= read -r n; K3S_TOKEN="$(cat `+serverJoinFile+`)" exec k3s token rotate --new-token "$n"`, "sh")
			return err
		}); err != nil {
			return err
		}
		for _, s := range servers {
			if err := m.once("tok-server-"+s, func() error {
				if err := m.editNodeFile(s, k3sConfig, func(text string) (string, error) {
					text, err := setTopLevelKey(text, "agent-token", strconv.Quote(string(agent)))
					if err != nil || !topLevelKey(text, "token") {
						return text, err
					}
					return setTopLevelKey(text, "token", strconv.Quote(serverFull))
				}); err != nil {
					return err
				}
				if err := m.editNodeFile(s, serverEnv, envEdit(serverFull, nil)); err != nil {
					return err
				}
				if err := m.editNodeFile(s, serverUnit, func(text string) (string, error) {
					return setUnitFlags(text, map[string]string{"token": serverFull, "agent-token": string(agent)})
				}); err != nil {
					return err
				}
				if _, err := m.node.Out(s, nil, "systemctl", "daemon-reload"); err != nil {
					return err
				}
				return m.restartServer(s)
			}); err != nil {
				return err
			}
		}
		for _, a := range agents {
			if err := m.once("tok-agent-"+a, func() error {
				found := false
				if err := m.editNodeFile(a, k3sConfig, func(text string) (string, error) {
					if !topLevelKey(text, "token") {
						return text, nil
					}
					found = true
					return setTopLevelKey(text, "token", strconv.Quote(agentFull))
				}); err != nil {
					return err
				}
				if err := m.editNodeFile(a, agentEnv, envEdit(agentFull, &found)); err != nil {
					return err
				}
				if err := m.editNodeFile(a, agentUnit, func(text string) (string, error) {
					// A unit that carries the flag counts, also when a run that stopped after
					// this edit wrote the value already.
					if unitFlag.MatchString(text) {
						found = true
					}
					return setUnitFlags(text, map[string]string{"token": agentFull})
				}); err != nil {
					return err
				}
				if !found {
					return fmt.Errorf("agent %s carries its join value in none of %s, %s and %s; set it by hand", a, k3sConfig, agentEnv, agentUnit)
				}
				if _, err := m.node.Out(a, nil, "systemctl", "daemon-reload"); err != nil {
					return err
				}
				if _, err := m.node.Out(a, nil, "systemctl", "restart", "k3s-agent"); err != nil {
					return err
				}
				return m.poll("node "+a+" Ready", func() error { return m.nodeReady(a) })
			}); err != nil {
				return err
			}
		}
		return m.once("tok-join", func() error {
			ok, err := m.exists("catalyst-infra", "secret", "k3s-join")
			if err != nil || !ok {
				return err
			}
			return m.apply(secretManifest("catalyst-infra", "k3s-join", map[string]string{"token": agentFull}))
		})
	})
}

// envEdit sets K3S_TOKEN in an environment file that has it; found records that it did.
func envEdit(value string, found *bool) func(string) (string, error) {
	return func(text string) (string, error) {
		if !envToken.MatchString(text) {
			return text, nil
		}
		if found != nil {
			*found = true
		}
		return setEnvToken(text, value), nil
	}
}

// pgpKey reads the sovereign-admin's PGP public key, to which the new recovery key is encrypted.
func (m *migration) pgpKey() (string, error) {
	data, err := readFile(m.cfg.pgpKey)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(data))
	if strings.HasPrefix(text, "-----BEGIN") {
		return "", errors.New("the recovery PGP key is armored; give the binary public key in base64 (gpg --export <key id> | base64 -w0)")
	}
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(raw) == 0 || raw[0]&0x80 == 0 {
		return "", errors.New("the recovery PGP key is not an OpenPGP public key in base64")
	}
	return text, nil
}

// seal moves OpenBao from the Shamir unseal key in a Secret to the static seal key in a
// node file, then replaces the recovery key and deletes the Secrets of the old trust root.
func (m *migration) seal() error {
	return m.once("seal", func() error {
		pgp, err := m.pgpKey()
		if err != nil {
			return err
		}
		servers, err := m.servers()
		if err != nil {
			return err
		}
		key, err := m.secretFile(m.path("seal.key"), !m.anyDone("seal-"), func() ([]byte, error) {
			b := make([]byte, 32)
			_, err := io.ReadFull(m.d.rand, b)
			return b, err
		})
		if err != nil {
			return err
		}
		if len(key) != 32 {
			return fmt.Errorf("seal key %s has %d bytes, not 32", m.path("seal.key"), len(key))
		}
		id := keyID(key)
		file := sealDir + "/openbao-seal-" + id + ".key"
		for _, s := range servers {
			if err := m.once("seal-files-"+s, func() error {
				if _, err := m.node.Out(s, nil, "install", "-d", "-o", "100", "-g", "1000", "-m", "0700", sealDir); err != nil {
					return err
				}
				if _, err := m.node.Out(s, key, "sh", "-c", `set -e; umask 077; trap 'rm -f "$1.tmp"' EXIT; cat > "$1.tmp"; chown 100:1000 "$1.tmp"; chmod 0400 "$1.tmp"; mv "$1.tmp" "$1"`, "sh", file); err != nil {
					return err
				}
				if err := m.verifyNodeFile(s, file, key); err != nil {
					return err
				}
				out, err := m.node.Out(s, nil, "stat", "-c", "%u:%g %a", file)
				if err != nil {
					return err
				}
				if got := strings.TrimSpace(string(out)); got != "100:1000 400" {
					return fmt.Errorf("%s on %s has owner and mode %q, not 100:1000 400", file, s, got)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if err := m.once("seal-profile", func() error {
			return m.apply(map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "sovereign-seal-profile", "namespace": "flux-system"},
				"data":     map[string]string{"kind": "static-node-file", "stanza": sealStanza(id)}})
		}); err != nil {
			return err
		}
		pods, err := trustroot.BaoPods(m.k, m.cfg.ns)
		if err != nil {
			return err
		}
		var rest []string
		for _, p := range pods {
			if !m.st.Done["seal-pod-"+p] {
				rest = append(rest, p)
			}
		}
		if len(rest) > 0 {
			if err := m.delivered(id); err != nil {
				return err
			}
			// The token outlives the restarts: after them only the recovery key makes one.
			active, err := m.activePod()
			if err != nil {
				return err
			}
			if err := m.withBao(active, 4*time.Hour, func(*bao) error { return nil }); err != nil {
				return err
			}
			order, err := m.standbysFirst(rest)
			if err != nil {
				return err
			}
			for _, p := range order {
				if err := m.once("seal-pod-"+p, func() error { return m.migratePod(p) }); err != nil {
					return err
				}
			}
		}
		if err := m.once("seal-recovery", func() error { return m.recovery(pgp) }); err != nil {
			return err
		}
		if err := m.once("seal-secrets", func() error {
			pod, err := m.activePod()
			if err != nil {
				return err
			}
			var now []string
			if err := m.withBao(pod, time.Minute, func(b *bao) error {
				var err error
				now, err = b.kvKeys(m.cfg.kvMount)
				return err
			}); err != nil {
				return err
			}
			data, err := readFile(m.path("kv-keys.json"))
			if err != nil {
				return err
			}
			var before []string
			if err := json.Unmarshal(data, &before); err != nil {
				return err
			}
			if strings.Join(before, "\n") != strings.Join(now, "\n") {
				return fmt.Errorf("the key set of mount %s is not the one of the backup (%d keys before, %d now); the old Secrets stay", m.cfg.kvMount, len(before), len(now))
			}
			if err := m.withBao(pod, time.Minute, m.revokeOldRoot); err != nil {
				return err
			}
			for _, s := range trustroot.RemovedSecrets {
				if _, err := m.k.Out("-n", m.cfg.ns, "delete", "secret", s, "--ignore-not-found"); err != nil {
					return err
				}
			}
			return trustroot.CheckSecretsAbsent(m.k, m.cfg.ns)
		}); err != nil {
			return err
		}
		return m.once("seal-revoke", m.revokeToken)
	})
}

// revokeToken revokes the migration token and shreds its file. A token that OpenBao refuses
// (403) is revoked already; a file that is gone was shredded already.
func (m *migration) revokeToken() error {
	p := m.path("bao-token")
	data, err := readFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pod, err := m.activePod()
	if err != nil {
		return err
	}
	base, stop, err := m.d.forward(m.k, m.cfg.ns, pod)
	if err != nil {
		return err
	}
	defer stop()
	b := &bao{base: base, token: strings.TrimSpace(string(data)), hc: m.d.hc}
	if err := b.revokeSelf(); err != nil && !isForbidden(err) {
		return err
	}
	return shred(p)
}

func isForbidden(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusForbidden
}

// revokeOldRoot revokes the root token that the chart before the static seal kept in Secret
// openbao-root-token, and proves it: OpenBao must refuse a call with the token (403). The
// Secret is deleted only after this. A Secret that is gone, or holds no token, has nothing
// to revoke; a token revoked already is refused, which is the proof.
func (m *migration) revokeOldRoot(b *bao) error {
	out, err := m.k.Out("-n", m.cfg.ns, "get", "secret", "openbao-root-token", "--ignore-not-found", "-o", "json")
	if err != nil {
		return fmt.Errorf("the old root token could not be read: %w", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil
	}
	var s struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return errors.New("the Secret of the old root token is not JSON")
	}
	raw, err := base64.StdEncoding.DecodeString(s.Data["token"])
	if err != nil {
		return errors.New("the Secret of the old root token holds no readable token")
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return nil
	}
	m.hide(tok)
	old := &bao{base: b.base, token: tok, hc: b.hc}
	if err := old.revokeSelf(); err != nil && !isForbidden(err) {
		return fmt.Errorf("the old root token could not be revoked: %w", err)
	}
	_, err = old.lookupTTL()
	switch {
	case err == nil:
		return errors.New("OpenBao still accepts the old root token after its revocation; its Secret stays")
	case !isForbidden(err):
		return fmt.Errorf("the revocation of the old root token could not be proved, so its Secret stays: %w", err)
	}
	m.logf("the old root token is revoked: OpenBao refuses it")
	return nil
}

// custody is the work file in which the run keeps the new recovery key, encrypted to the
// sovereign-admin's PGP key, from the moment OpenBao made it. State "pending" is a rotation that
// waits for its verification, under VerificationNonce; "verified" is the key in force.
type custody struct {
	State             string   `json:"state"`
	VerificationNonce string   `json:"verification_nonce,omitempty"`
	Keys              []string `json:"keys_base64"`
}

func (m *migration) writeCustody(p string, c custody) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeSecret(p, data)
}

// recovery replaces the recovery key with OpenBao's verified rotation (2.7:
// require_verification, then sys/rotate/recovery/verify). The run starts the rotation with
// the keys in force, writes the new key, encrypted, to its custody file and pauses; the
// sovereign-admin decrypts it into the key file; the next run presents it to the verification, and
// only that ends the key in force. A rotation that OpenBao holds unverified and the custody
// file does not name (its answer was lost, or OpenBao restarted) is cancelled and started
// again: until a verification succeeds the key in force stays valid. When the verification
// succeeded but its answer was lost, OpenBao refuses the old keys; the run then proves that
// the key in the key file is the one in force and records it.
func (m *migration) recovery(pgp string) error {
	cp, kp := m.path("recovery-keys.json"), m.path("recovery-key")
	var c *custody
	if data, err := readFile(cp); err == nil {
		c = &custody{}
		if err := json.Unmarshal(data, c); err != nil {
			return fmt.Errorf("%s is not a custody file of the recovery key: %w", cp, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if c != nil && c.State == "verified" {
		return m.custodyVerified(cp, kp, *c)
	}
	keys, err := m.unsealKeys()
	if err != nil {
		return err
	}
	pod, err := m.activePod()
	if err != nil {
		return err
	}
	return m.withBao(pod, time.Minute, func(b *bao) error {
		st, err := b.rotateStatus()
		if err != nil {
			return err
		}
		if c != nil && st.Started && st.VerificationNonce != "" && st.VerificationNonce == c.VerificationNonce {
			key, err := m.newKey(kp)
			if err != nil {
				return m.waitKey(cp, kp, err)
			}
			if err := b.rotateVerify(key, c.VerificationNonce); err != nil {
				return fmt.Errorf("the verification of the key in %s failed, and the key in force stays valid: %w; decrypt the key of %s into %s again and run again: the next run presents the key in %s to the same verification, and only when OpenBao no longer holds that rotation does it start a new one, with a new key to decrypt", kp, err, cp, kp, kp)
			}
			return m.custodyVerified(cp, kp, *c)
		}
		if st.Started {
			m.logf("a recovery-key rotation that no custody file holds waits for its verification: it is cancelled and started again; the key in force stays valid")
			if err := b.rotateCancel(); err != nil {
				return err
			}
		}
		r, err := b.rotateStart(keys, pgp)
		if err == nil {
			if err := m.writeCustody(cp, custody{State: "pending", VerificationNonce: r.VerificationNonce, Keys: r.Keys}); err != nil {
				return err
			}
			if err := shred(kp); err != nil {
				return err
			}
			return m.waitKey(cp, kp, nil)
		}
		if !isRefusedKey(err) {
			return err
		}
		// The keys of the Secret are no longer the recovery key: a verification succeeded
		// and its answer was lost. The key in the key file must be the one in force.
		if c == nil {
			return fmt.Errorf("OpenBao refuses the unseal keys as recovery keys and %s holds no new key: %w", cp, err)
		}
		if err := b.rotateCancel(); err != nil {
			return err
		}
		key, kerr := m.newKey(kp)
		if kerr != nil {
			return m.waitKey(cp, kp, kerr)
		}
		if _, err := b.rotateStart([]string{key}, pgp); err != nil {
			return fmt.Errorf("neither the unseal keys nor the key in %s is accepted as the recovery key: %w", kp, err)
		}
		if err := b.rotateCancel(); err != nil {
			return err
		}
		return m.custodyVerified(cp, kp, *c)
	})
}

// newKey reads the decrypted new recovery key from the key file.
func (m *migration) newKey(kp string) (string, error) {
	data, err := readFile(kp)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("%s is empty", kp)
	}
	m.hide(key)
	return key, nil
}

// waitKey pauses the region until the sovereign-admin decrypted the new key. The region holds
// nothing of the cluster open meanwhile, so the other regions may be migrated.
func (m *migration) waitKey(cp, kp string, why error) error {
	if why != nil && !errors.Is(why, os.ErrNotExist) {
		return why
	}
	m.st.Waiting = "seal-recovery"
	if err := m.save(); err != nil {
		return err
	}
	return &pause{fmt.Sprintf("the new recovery key, encrypted to the PGP key, is in %s: store it offline, decrypt it into %s (jq -r '.keys_base64[0]' %s | base64 -d | gpg -d > %s, mode 0600) and run this command again; OpenBao keeps the key in force until the run presents the new key, and the other regions may be migrated meanwhile", cp, kp, cp, kp)}
}

// custodyVerified records that the key of the custody file is the recovery key in force.
func (m *migration) custodyVerified(cp, kp string, c custody) error {
	c.State, c.VerificationNonce = "verified", ""
	if err := m.writeCustody(cp, c); err != nil {
		return err
	}
	if err := shred(kp); err != nil {
		return err
	}
	m.st.Waiting = ""
	m.logf("the new recovery key is verified and in force; it is in %s, encrypted to the PGP key: store it offline", cp)
	return nil
}

// delivered holds that the OpenBao chart with the static seal reached the region: the
// StatefulSet runs 2.7 and the seal config names the new key. Until then the run pauses.
func (m *migration) delivered(id string) error {
	out, err := m.k.Out("-n", m.cfg.ns, "get", "statefulset", "openbao", "-o", "json")
	if err != nil {
		return err
	}
	var sts struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name  string `json:"name"`
						Image string `json:"image"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(out, &sts); err != nil {
		return fmt.Errorf("statefulset openbao is not JSON: %w", err)
	}
	image := ""
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == "openbao" {
			image = c.Image
		}
	}
	hcl, err := m.k.Out("-n", m.cfg.ns, "get", "configmap", "openbao-seal-config", "--ignore-not-found", "-o", `jsonpath={.data.seal\.hcl}`)
	if err != nil {
		return err
	}
	if strings.Contains(image, ":2.7.") && strings.Contains(string(hcl), `seal "static"`) && strings.Contains(string(hcl), id) {
		return nil
	}
	return &pause{fmt.Sprintf("the OpenBao chart with the static seal has not reached region %s: the StatefulSet runs %q and ConfigMap %s/openbao-seal-config names no static seal key %s. "+
		"Deliver the chart to the region with seal.stanza from ConfigMap flux-system/sovereign-seal-profile, wait until both show, then run this command again; "+
		"the StatefulSet updates on delete, so no server restarts before that run", m.cfg.region, image, m.cfg.ns, id)}
}

// standbysFirst orders pods with the standby servers first and the active one last.
func (m *migration) standbysFirst(pods []string) ([]string, error) {
	var standby, active []string
	for _, p := range pods {
		st, err := trustroot.PodStatus(m.k, m.cfg.ns, p)
		if err != nil {
			return nil, err
		}
		if st.IsSelf {
			active = append(active, p)
		} else {
			standby = append(standby, p)
		}
	}
	return append(standby, active...), nil
}

// migratePod restarts one server on OpenBao 2.7 and migrates its seal with the old keys.
func (m *migration) migratePod(p string) error {
	st, err := trustroot.PodStatus(m.k, m.cfg.ns, p)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(st.Version, "2.7.") {
		if _, err := m.k.Out("-n", m.cfg.ns, "delete", "pod", p, "--wait=true", "--timeout=5m"); err != nil {
			return err
		}
	}
	if err := m.poll(p+" on OpenBao 2.7", func() error {
		s, err := trustroot.PodStatus(m.k, m.cfg.ns, p)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(s.Version, "2.7.") {
			return fmt.Errorf("version is %s", s.Version)
		}
		st = s
		return nil
	}); err != nil {
		return err
	}
	if st.Sealed {
		keys, err := m.unsealKeys()
		if err != nil {
			return err
		}
		base, stop, err := m.d.forward(m.k, m.cfg.ns, p)
		if err != nil {
			return err
		}
		err = (&bao{base: base, hc: m.d.hc}).unsealMigrate(keys)
		stop()
		if err != nil {
			return err
		}
	}
	return m.poll(p+" migrated", func() error {
		s, err := trustroot.PodStatus(m.k, m.cfg.ns, p)
		if err != nil {
			return err
		}
		return s.Migrated()
	})
}

// importItem is one value to put into the tofu state. No value is ever an argument of tofu:
// the import takes a placeholder of the value's length (the provider reads the length from
// the id), and the patch of the state, pushed on stdin, writes the value and the attributes
// the import leaves at their defaults over it.
type importItem struct {
	addr, placeholder string
	attrs             map[string]any
	gone              []string
}

// passwordItem is a random_password: its import sets result to the id and a bcrypt hash of
// it; the patch sets the result and clears the hash, which no module of the Sovereign reads.
func passwordItem(addr, v string) importItem {
	p := strings.Repeat("x", len(v))
	return importItem{addr, p, map[string]any{"special": false, "result": v, "bcrypt_hash": nil}, []string{p}}
}

// bytesItem is a random_bytes: its import sets base64 to the id and hex to its bytes.
func bytesItem(addr string, key []byte, generation int) importItem {
	zero := make([]byte, len(key))
	p := base64.StdEncoding.EncodeToString(zero)
	return importItem{addr, p, map[string]any{"keepers": map[string]any{"generation": strconv.Itoa(generation)},
		"base64": base64.StdEncoding.EncodeToString(key), "hex": hex.EncodeToString(key)}, []string{p, hex.EncodeToString(zero)}}
}

func (m *migration) tofuRun(stdin []byte, args ...string) ([]byte, error) {
	var b strings.Builder
	var in io.Reader
	if stdin != nil {
		in = strings.NewReader(string(stdin))
	}
	err := m.d.run(in, &b, append([]string{m.cfg.tofu, "-chdir=" + m.cfg.tofuDir}, args...)...)
	return []byte(b.String()), err
}

// tofuImport records the new tier-0 values in the state of the infrastructure, so that the
// next plan of the new module keeps them, then shreds the work copies.
func (m *migration) tofuImport() error {
	return m.once("tofu", func() error {
		if err := m.once("tofu-import", func() error {
			var items []importItem
			for _, f := range []struct{ file, tpl string }{{"server-token", m.cfg.serverAddr}, {"agent-token", m.cfg.agentAddr}} {
				v, err := m.secretFile(m.path(f.file), false, nil)
				if err != nil {
					return err
				}
				items = append(items, passwordItem(strings.ReplaceAll(f.tpl, "{region}", m.cfg.region), string(v)))
			}
			key, err := m.secretFile(m.path("seal.key"), false, nil)
			if err != nil {
				return err
			}
			items = append(items, bytesItem(strings.ReplaceAll(m.cfg.sealAddr, "{region}", m.cfg.region), key, m.cfg.sealGeneration))
			if m.cfg.finalRegion {
				salt, err := m.salt()
				if err != nil {
					return err
				}
				items = append(items, passwordItem(m.cfg.saltAddr, salt))
			}
			listed, err := m.tofuRun(nil, "state", "list")
			if err != nil {
				return err
			}
			have := map[string]bool{}
			for _, l := range strings.Split(string(listed), "\n") {
				have[strings.TrimSpace(l)] = true
			}
			plan := []string{"plan", "-refresh=false", "-input=false", "-detailed-exitcode"}
			for _, it := range items {
				if have[it.addr] {
					if _, err := m.tofuRun(nil, "state", "rm", it.addr); err != nil {
						return err
					}
				}
				if _, err := m.tofuRun(nil, "import", "-input=false", it.addr, it.placeholder); err != nil {
					return err
				}
				st, err := m.tofuRun(nil, "state", "pull")
				if err != nil {
					return err
				}
				patched, err := patchState(st, it.addr, it.attrs, it.gone)
				if err != nil {
					return err
				}
				if _, err := m.tofuRun(patched, "state", "push", "-"); err != nil {
					return err
				}
				plan = append(plan, "-target="+it.addr)
			}
			if _, err := m.tofuRun(nil, plan...); err != nil {
				return fmt.Errorf("the plan of the imported values is not empty (exit status 2 means it would replace them): %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		return m.once("tofu-shred", func() error {
			for _, n := range []string{"server-token", "agent-token", "seal.key"} {
				if err := shred(m.path(n)); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// keycloak puts the client-secret salt where the Keycloak release reads it and waits for the
// release to reconcile; the sovereign-admin then checks sign-on through every client.
func (m *migration) keycloak() error {
	if m.cfg.signOnFailed && m.st.Done["keycloak"] {
		return errors.New("-sign-on-failed: sign-on of this region was verified and the salt before the step is shredded; restore the snapshots of step 1 to go back")
	}
	return m.once("keycloak", func() error {
		if m.cfg.signOnFailed {
			return m.restoreSalt()
		}
		if err := m.once("kc-salt", func() error {
			salt, err := m.salt()
			if err != nil {
				return err
			}
			if err := m.keepOldSalt(); err != nil {
				return err
			}
			if err := m.apply(secretManifest(m.cfg.saltNS, m.cfg.saltSecret, map[string]string{saltKey: salt})); err != nil {
				return err
			}
			return m.reconcileKeycloak()
		}); err != nil {
			return err
		}
		if !m.cfg.signOnVerified {
			return &pause{fmt.Sprintf("the salt is in place and release %s reconciled; the salt in force before it is kept in %s. Sign on through every Keycloak client of region %s (each console and application that signs on through Keycloak), then run this command again with -sign-on-verified; if a sign-on fails, run it again with -sign-on-failed to put the salt before it back", m.cfg.keycloakRelease, m.oldSaltPath(), m.cfg.region)}
		}
		if err := shred(m.oldSaltPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		m.logf("sign-on is verified: the salt before the step is shredded from %s", m.oldSaltPath())
		if m.cfg.finalRegion {
			return shred(m.saltPath())
		}
		return nil
	})
}

const saltKey = "KEYCLOAK_CLIENT_SECRET_SALT"

func (m *migration) oldSaltPath() string { return m.path("keycloak-salt-old") }

// keepOldSalt copies the salt in force before the step, or the mark of its absence, to the
// work directory once, so that a failed sign-on can put it back without a restore of etcd.
func (m *migration) keepOldSalt() error {
	if _, err := os.Stat(m.oldSaltPath()); err == nil {
		return nil
	}
	out, err := m.k.Out("-n", m.cfg.saltNS, "get", "secret", m.cfg.saltSecret, "-o", "json")
	if err != nil {
		return fmt.Errorf("secret %s/%s, from which release %s reads the salt, could not be read: %w", m.cfg.saltNS, m.cfg.saltSecret, m.cfg.keycloakRelease, err)
	}
	var s struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return fmt.Errorf("secret %s/%s is not JSON", m.cfg.saltNS, m.cfg.saltSecret)
	}
	old := absentMark
	if v, ok := s.Data[saltKey]; ok {
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return fmt.Errorf("secret %s/%s holds no readable salt", m.cfg.saltNS, m.cfg.saltSecret)
		}
		old = string(raw)
		m.hide(old)
	}
	if err := writeSecret(m.oldSaltPath(), []byte(old)); err != nil {
		return err
	}
	m.logf("the salt in force before this step is kept in %s until sign-on is verified", m.oldSaltPath())
	return nil
}

// restoreSalt puts the salt before the step back after a failed sign-on and reconciles
// Keycloak; the next run without -sign-on-failed applies the new salt again.
func (m *migration) restoreSalt() error {
	if !m.st.Done["kc-salt"] {
		return errors.New("-sign-on-failed: the new salt is not in place in this region; there is nothing to put back")
	}
	data, err := readFile(m.oldSaltPath())
	if err != nil {
		return fmt.Errorf("-sign-on-failed: the salt before the step is not in %s: %w", m.oldSaltPath(), err)
	}
	old := string(data)
	m.hide(old)
	if old == absentMark {
		_, err = m.k.Out("-n", m.cfg.saltNS, "patch", "secret", m.cfg.saltSecret, "--type=json", `-p=[{"op":"remove","path":"/data/`+saltKey+`"}]`)
	} else {
		err = m.apply(secretManifest(m.cfg.saltNS, m.cfg.saltSecret, map[string]string{saltKey: old}))
	}
	if err != nil {
		return err
	}
	if err := m.reconcileKeycloak(); err != nil {
		return err
	}
	m.st.Done["kc-salt"] = false
	if err := m.save(); err != nil {
		return err
	}
	return &pause{fmt.Sprintf("the salt before the step is back in secret %s/%s and release %s reconciled; etcd was not restored. Sign-on works as before the step; find why it failed with the new salt, then run this command again without -sign-on-failed to apply the new salt again", m.cfg.saltNS, m.cfg.saltSecret, m.cfg.keycloakRelease)}
}

// reconcileKeycloak asks Flux to reconcile the Keycloak release and waits until it did.
func (m *migration) reconcileKeycloak() error {
	at := m.d.now().UTC().Format(time.RFC3339Nano)
	if _, err := m.k.Out("-n", m.cfg.saltNS, "annotate", "helmrelease", m.cfg.keycloakRelease, "reconcile.fluxcd.io/requestedAt="+at, "--overwrite"); err != nil {
		return err
	}
	return m.poll("release "+m.cfg.keycloakRelease+" reconciled", func() error { return m.reconciled(at) })
}

func (m *migration) reconciled(at string) error {
	out, err := m.k.Out("-n", m.cfg.saltNS, "get", "helmrelease", m.cfg.keycloakRelease, "-o", "json")
	if err != nil {
		return err
	}
	var hr struct {
		Status struct {
			LastHandledReconcileAt string `json:"lastHandledReconcileAt"`
			Conditions             []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &hr); err != nil {
		return err
	}
	if hr.Status.LastHandledReconcileAt != at {
		return errors.New("the reconcile request is not handled yet")
	}
	for _, c := range hr.Status.Conditions {
		if c.Type == "Ready" {
			if c.Status == "True" {
				return nil
			}
			return fmt.Errorf("condition Ready is %s: %s", c.Status, c.Message)
		}
	}
	return errors.New("no Ready condition")
}

// check runs the trust-root check of check-live-trust-root and waits until every
// ExternalSecret synced again. It runs on every run, also on a finished region.
func (m *migration) check() error {
	var failed []string
	for _, r := range trustroot.Check(m.k, m.cfg.ns, &m.node) {
		if r.Err != nil {
			failed = append(failed, r.Name+": "+r.Err.Error())
			continue
		}
		m.logf("ok   %s", r.Name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("trust-root check failed:\n  %s", strings.Join(failed, "\n  "))
	}
	if err := m.poll("every ExternalSecret synced", m.externalSecretsSynced); err != nil {
		return err
	}
	m.st.Finished = true
	if err := m.save(); err != nil {
		return err
	}
	node := m.st.EtcdSnapshot
	if node == "" {
		node = fmt.Sprintf("%s/sec-170-%s-* on the first server", snapshotDir, m.cfg.region)
	}
	m.logf("migrated. The run deletes none of the copies it made of the old trust root: once the cluster is accepted, delete the etcd snapshot %s (and its upload, where k3s sends its snapshots to S3), which holds the old unseal key in plain text, and the work files %s-* but %s-recovery-keys.json, among them the local copy of that snapshot and old-server-token, the value an etcd restore needs; %s-recovery-keys.json is the only copy of the new recovery key: keep it", node, filepath.Join(m.cfg.workdir, m.cfg.region), m.cfg.region, m.cfg.region)
	return nil
}

func (m *migration) externalSecretsSynced() error {
	out, err := m.k.Out("get", "externalsecrets", "-A", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
					Reason string `json:"reason"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return err
	}
	var bad []string
	for _, it := range list.Items {
		ok := false
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" && c.Reason == "SecretSynced" {
				ok = true
			}
		}
		if !ok {
			bad = append(bad, it.Metadata.Namespace+"/"+it.Metadata.Name)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("ExternalSecrets not synced: %s", strings.Join(bad, ", "))
	}
	return nil
}
