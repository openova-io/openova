package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

const (
	pgRole  = "shop_1a2b3c4d"
	pgDB    = "shop_1a2b3c4d"
	pgPath  = "mounted/data/org-acme/shared/binding-db/e1"
	baoRel  = "org-acme/shared/binding-db/e1"
	ctxName = "org-acme/shop/db"
)

// ---- fake primary (what psql answers) ----

type dbState struct {
	inRecovery, roleExists, dbExists bool
	roleMissingLooks, stateLooks     int
	rolpassword, marker              string
	sessions                         int
	exitCode                         int
	exitStderr                       string
	applyLies                        bool
	applyStderr                      string // <V> stands for the verifier the script sends
	scripts, problems                []string
}

type fakeDB struct {
	mu sync.Mutex
	s  dbState
}

func (d *fakeDB) set(f func(*dbState)) { d.mu.Lock(); defer d.mu.Unlock(); f(&d.s) }

func (d *fakeDB) get() dbState {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.s
	s.scripts = append([]string(nil), d.s.scripts...)
	s.problems = append([]string(nil), d.s.problems...)
	return s
}

var (
	applyVerifier = regexp.MustCompile(`ALTER ROLE "([a-z0-9_]+)" WITH LOGIN PASSWORD '(SCRAM-SHA-256\$[^']+)';`)
	applyMarker   = regexp.MustCompile(`ALTER ROLE "([a-z0-9_]+)" SET catalyst\.binding_version = '([0-9]+)-([0-9a-f]{16})';`)
	applyVersion  = regexp.MustCompile(`newer than ([0-9]+)'`)
	markerVersion = regexp.MustCompile(`^([0-9]+)-`)
)

func tf(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

// run answers a psql script as a CloudNativePG primary would: exit code, stdout, stderr.
func (d *fakeDB) run(script string) (int, string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := &d.s
	if !strings.HasPrefix(script, logOff) || !strings.HasSuffix(script, "\\q\n") {
		s.problems = append(s.problems, "a script does not turn logging off first or does not end with \\q")
		return 1, "", "psql: bad script\n"
	}
	s.scripts = append(s.scripts, script)
	if s.exitCode != 0 {
		return s.exitCode, "", s.exitStderr
	}
	lock := "pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('catalyst.binding_version:" + pgRole + "'))"
	switch {
	case strings.Contains(script, "pg_is_in_recovery()"):
		s.stateLooks++
		if !strings.Contains(script, "rolname = '"+pgRole+"'") || !strings.Contains(script, "d.datname = '"+pgDB+"'") {
			s.problems = append(s.problems, "the state script names another role or database")
		}
		role := s.roleExists && s.stateLooks > s.roleMissingLooks
		marker := ""
		if role {
			marker = s.marker
		}
		return 0, fmt.Sprintf("%s|%s|%s|%s|%s\n", tf(s.inRecovery), tf(role), tf(role && s.dbExists), tf(role && s.rolpassword != ""), marker), ""
	case strings.Contains(script, "WITH LOGIN PASSWORD"):
		v, m, n := applyVerifier.FindStringSubmatch(script), applyMarker.FindStringSubmatch(script), applyVersion.FindStringSubmatch(script)
		if v == nil || m == nil || n == nil || v[1] != pgRole || m[1] != pgRole || m[2] != n[1] || !strings.Contains(script, lock) ||
			!strings.Contains(script, "BEGIN;") || !strings.Contains(script, "COMMIT;") {
			s.problems = append(s.problems, "the apply script is not one locked transaction setting verifier and marker")
			return 3, "", "psql:<stdin>:1: ERROR:  syntax error\n"
		}
		version, _ := strconv.Atoi(n[1])
		if c := markerVersion.FindStringSubmatch(s.marker); c != nil {
			if cur, _ := strconv.Atoi(c[1]); cur > version {
				return 3, "", fmt.Sprintf("psql:<stdin>:13: ERROR:  role %s carries binding version %s, newer than %d\n"+
					"CONTEXT:  PL/pgSQL function inline_code_block line 5 at RAISE\n", pgRole, s.marker, version)
			}
		}
		if s.applyStderr != "" {
			return 3, "", strings.ReplaceAll(s.applyStderr, "<V>", v[2])
		}
		s.rolpassword, s.marker = v[2], m[2]+"-"+m[3]
		sum := sha256.Sum256([]byte(v[2]))
		if s.applyLies {
			sum = sha256.Sum256([]byte("another verifier"))
		}
		return 0, "\n" + hex.EncodeToString(sum[:]) + "\n", ""
	case strings.Contains(script, "WITH PASSWORD NULL"):
		if !strings.Contains(script, `ALTER ROLE "`+pgRole+`" WITH PASSWORD NULL;`) || !strings.Contains(script, `ALTER ROLE "`+pgRole+`" RESET catalyst.binding_version;`) ||
			!strings.Contains(script, "usename = '"+pgRole+"'") || !strings.Contains(script, lock) {
			s.problems = append(s.problems, "the remove script does not clear password and marker of the role under its lock")
		}
		n := 0 // a role that does not exist has no sessions
		if s.roleExists {
			s.rolpassword, s.marker, n = "", "", s.sessions
		}
		s.sessions = 0
		return 0, fmt.Sprintf("\n%d\n", n), ""
	}
	s.problems = append(s.problems, "an unknown script")
	return 3, "", "psql:<stdin>:1: ERROR:  unknown\n"
}

// ---- fake Kubernetes API (pod list and exec) ----

type fakePod struct {
	name, phase string
	deleting    bool
}

type kubeState struct {
	pods                        []fakePod
	listStatus                  int
	lists, closes, execs, calls int
	proto                       string
	problems                    []string
}

type fakeKube struct {
	mu sync.Mutex
	s  kubeState
	db *fakeDB
	// psql, when set, runs the script the exec carries instead of db: a real psql against a
	// real PostgreSQL (TestBindAgainstARealPostgreSQL).
	psql func(script string) (int, string, string)
}

func (k *fakeKube) set(f func(*kubeState)) { k.mu.Lock(); defer k.mu.Unlock(); f(&k.s) }

func (k *fakeKube) get() kubeState {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.s
	s.pods = append([]fakePod(nil), k.s.pods...)
	s.problems = append([]string(nil), k.s.problems...)
	return s
}

func (k *fakeKube) problem(format string, args ...any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.s.problems = append(k.s.problems, fmt.Sprintf(format, args...))
}

func (k *fakeKube) handler() http.Handler {
	exec := websocket.Server{Handshake: k.handshake, Handler: websocket.Handler(k.serveExec)}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.set(func(s *kubeState) { s.calls++ })
		switch r.URL.Path {
		case "/api/v1/namespaces/org-acme/pods":
			k.list(w, r)
		case "/api/v1/namespaces/org-acme/pods/pg-1/exec":
			exec.ServeHTTP(w, r)
		default:
			k.problem("unexpected Kubernetes call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

func (k *fakeKube) list(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.s.lists++
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer kube-token" ||
		r.URL.Query().Get("labelSelector") != "cnpg.io/cluster=pg,cnpg.io/instanceRole=primary" {
		k.s.problems = append(k.s.problems, "pod list "+r.Method+" "+r.URL.RawQuery+" auth "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if k.s.listStatus != http.StatusOK {
		w.WriteHeader(k.s.listStatus)
		_, _ = io.WriteString(w, `{"kind":"Status","status":"Failure"}`)
		return
	}
	items := []map[string]any{}
	for _, p := range k.s.pods {
		md := map[string]any{"name": p.name}
		if p.deleting {
			md["deletionTimestamp"] = "2026-12-01T00:00:00Z"
		}
		items = append(items, map[string]any{"metadata": md, "status": map[string]any{"phase": p.phase}})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "PodList", "items": items})
}

func (k *fakeKube) handshake(c *websocket.Config, r *http.Request) error {
	q := r.URL.Query()
	command := "psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres -t -A"
	if r.Header.Get("Authorization") != "Bearer kube-token" || q.Get("container") != "postgres" || q.Get("stdin") != "true" ||
		q.Get("stdout") != "true" || q.Get("stderr") != "true" || strings.Join(q["command"], " ") != command {
		k.problem("exec request %s", r.URL.RawQuery)
		return errors.New("refused")
	}
	if got := strings.Join(c.Protocol, ","); got != "v5.channel.k8s.io,v4.channel.k8s.io" {
		k.problem("exec offers protocols %q", got)
		return errors.New("refused")
	}
	k.mu.Lock()
	c.Protocol = []string{k.s.proto + ".channel.k8s.io"}
	k.mu.Unlock()
	return nil
}

// serveExec plays the exec stream of a kubelet: stdin on channel 0, stdout 1, stderr 2, the exit
// status 3, and on v5 the close of stdin as [255, 0]. It never fails the test itself (it may still
// run when the test ends); it records problems instead.
func (k *fakeKube) serveExec(ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()
	_ = ws.SetDeadline(time.Now().Add(10 * time.Second))
	k.set(func(s *kubeState) { s.execs++ })
	var in []byte
	if err := websocket.Message.Receive(ws, &in); err != nil {
		return
	}
	if len(in) == 0 || in[0] != 0 {
		k.problem("the first frame is not stdin")
		return
	}
	if ws.Config().Protocol[0] == "v5.channel.k8s.io" {
		var closing []byte
		if err := websocket.Message.Receive(ws, &closing); err != nil {
			return
		}
		if !bytes.Equal(closing, []byte{255, 0}) {
			k.problem("v5 stream does not close stdin with [255 0]: %v", closing)
			return
		}
		k.set(func(s *kubeState) { s.closes++ })
	} else {
		// v4 knows no close frame: anything after stdin is a frame the kubelet would misread.
		_ = ws.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		var extra []byte
		if err := websocket.Message.Receive(ws, &extra); err == nil {
			k.problem("v4 stream sent a frame after stdin: %v", extra)
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	}
	k.mu.Lock()
	runScript := k.db.run
	if k.psql != nil {
		runScript = k.psql
	}
	k.mu.Unlock()
	code, stdout, stderr := runScript(string(in[1:]))
	frames := [][]byte{{1}, {2}}
	if stdout != "" {
		frames = append(frames, append([]byte{1}, stdout...))
	}
	if stderr != "" {
		frames = append(frames, append([]byte{2}, stderr...))
	}
	status := `{"metadata":{},"status":"Success"}`
	if code != 0 {
		status = fmt.Sprintf(`{"metadata":{},"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"%d"}]}}`, code)
	}
	frames = append(frames, append([]byte{3}, status...))
	for _, f := range frames {
		if err := websocket.Message.Send(ws, f); err != nil {
			return
		}
	}
}

// ---- fake OpenBao (Kubernetes login, KV v2 metadata and data) ----

type baoVersion struct{ deleted, destroyed bool }

type baoState struct {
	jwt, rel                                 string // rel: the binding this server holds, empty: baoRel
	exists                                   bool
	current                                  int
	versions                                 map[int]baoVersion
	data                                     map[string]string
	racer, noVersion                         bool
	writes, logins, revoked, badReads, calls int
	problems                                 []string
}

type fakeBao struct {
	mu sync.Mutex
	s  baoState
}

func (b *fakeBao) rel() string {
	if b.s.rel != "" {
		return b.s.rel
	}
	return baoRel
}

func (b *fakeBao) set(f func(*baoState)) { b.mu.Lock(); defer b.mu.Unlock(); f(&b.s) }

func (b *fakeBao) get() baoState {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.s
	s.versions = map[int]baoVersion{}
	for n, v := range b.s.versions {
		s.versions[n] = v
	}
	if b.s.data != nil {
		s.data = map[string]string{}
		for k, v := range b.s.data {
			s.data[k] = v
		}
	}
	s.problems = append([]string(nil), b.s.problems...)
	return s
}

func (s *baoState) bump(data map[string]string) {
	s.current++
	s.exists = true
	s.versions[s.current] = baoVersion{}
	s.data = data
}

func (s *baoState) reset() {
	s.exists, s.current, s.versions, s.data = false, 0, map[int]baoVersion{}, nil
}

func (b *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := &b.s
	s.calls++
	reply := func(code int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
	const denied = `{"errors":["permission denied"]}`
	if r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login" {
		var in struct {
			Role string `json:"role"`
			JWT  string `json:"jwt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Role != "postgres-binding" || in.JWT != s.jwt {
			reply(http.StatusForbidden, denied)
			return
		}
		s.logins++
		reply(http.StatusOK, `{"auth":{"client_token":"t-1"}}`)
		return
	}
	if r.Header.Get("X-Vault-Token") != "t-1" {
		s.problems = append(s.problems, r.Method+" "+r.URL.Path+" without the login token")
		reply(http.StatusForbidden, denied)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/revoke-self":
		s.revoked++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/mounted/metadata/"+b.rel():
		if !s.exists {
			reply(http.StatusNotFound, `{"errors":[]}`)
			return
		}
		versions := map[string]any{}
		for n, v := range s.versions {
			deleted := ""
			if v.deleted {
				deleted = "2026-12-01T00:00:00Z"
			}
			versions[strconv.Itoa(n)] = map[string]any{"deletion_time": deleted, "destroyed": v.destroyed}
		}
		raw, _ := json.Marshal(map[string]any{"data": map[string]any{"current_version": s.current, "versions": versions}})
		reply(http.StatusOK, string(raw))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/mounted/data/"+b.rel():
		var in struct {
			Options struct {
				CAS *int `json:"cas"`
			} `json:"options"`
			Data map[string]string `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Content-Type") != "application/json" || in.Options.CAS == nil {
			s.problems = append(s.problems, "a write without JSON or without check-and-set")
			reply(http.StatusBadRequest, `{"errors":["bad request"]}`)
			return
		}
		if s.racer {
			s.racer = false
			s.bump(map[string]string{"password": "written by another writer"})
		}
		if *in.Options.CAS != s.current {
			reply(http.StatusBadRequest, `{"errors":["check-and-set parameter did not match the current version"]}`)
			return
		}
		s.bump(in.Data)
		s.writes++
		if s.noVersion {
			reply(http.StatusOK, `{"data":{}}`)
			return
		}
		reply(http.StatusOK, fmt.Sprintf(`{"data":{"version":%d}}`, s.current))
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/mounted/metadata/"+b.rel():
		s.reset()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/mounted/data/"+b.rel():
		s.badReads++
		reply(http.StatusForbidden, denied)
	default:
		s.problems = append(s.problems, "unexpected OpenBao call "+r.Method+" "+r.URL.Path)
		reply(http.StatusForbidden, denied)
	}
}

// ---- the rig ----

type bindRig struct {
	t               *testing.T
	db              *fakeDB
	kube            *fakeKube
	bao             *fakeBao
	baoURL, kubeURL string
	dir             string
}

func newBindRig(t *testing.T) *bindRig {
	t.Helper()
	old := bindPoll
	bindPoll = 5 * time.Millisecond
	t.Cleanup(func() { bindPoll = old })
	r := &bindRig{t: t, db: &fakeDB{s: dbState{roleExists: true, dbExists: true}}, bao: &fakeBao{s: baoState{jwt: "bao-jwt", versions: map[int]baoVersion{}}}}
	r.kube = &fakeKube{s: kubeState{pods: []fakePod{{name: "pg-1", phase: "Running"}}, listStatus: http.StatusOK, proto: "v5"}, db: r.db}
	bs := httptest.NewServer(r.bao)
	t.Cleanup(bs.Close)
	ks := httptest.NewTLSServer(r.kube.handler())
	t.Cleanup(ks.Close)
	r.baoURL, r.kubeURL, r.dir = bs.URL, ks.URL, t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ks.Certificate().Raw})
	for name, content := range map[string][]byte{"jwt": []byte("bao-jwt\n"), "kube-token": []byte("kube-token\n"), "ca.crt": ca} {
		if err := os.WriteFile(filepath.Join(r.dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// args are the flags of a run; an override "<drop>" leaves a flag out.
func (r *bindRig) args(verb string, over map[string]string) []string {
	m := map[string]string{
		"context": ctxName, "binding-path": pgPath, "cluster": "pg", "namespace": "org-acme", "database": pgDB, "role": pgRole,
		"host": "pg-rw.org-acme.svc.cluster.local", "port": "5432", "sslmode": "require", "provider": "cnpg",
		"openbao-addr": r.baoURL, "openbao-role": "postgres-binding", "openbao-jwt-file": filepath.Join(r.dir, "jwt"),
		"kube-api": r.kubeURL, "kube-token-file": filepath.Join(r.dir, "kube-token"), "kube-ca-file": filepath.Join(r.dir, "ca.crt"),
		"wait": "5s",
	}
	if verb == "remove" {
		for _, k := range []string{"host", "port", "sslmode", "provider"} {
			delete(m, k)
		}
	}
	for k, v := range over {
		if v == "<drop>" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := []string{verb}
	for _, k := range names {
		out = append(out, "--"+k+"="+m[k])
	}
	return out
}

// run runs the binder and fails the test on any protocol problem a fake saw, on a password or a
// verifier in the output, and on a read of the binding's keys.
func (r *bindRig) run(verb string, over map[string]string, extra ...string) (int, string) {
	r.t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), append(r.args(verb, over), extra...), &out)
	b, k, d := r.bao.get(), r.kube.get(), r.db.get()
	for _, p := range append(append(b.problems, k.problems...), d.problems...) {
		r.t.Errorf("fake saw: %s", p)
	}
	if b.badReads != 0 {
		r.t.Errorf("the binder read the binding's keys %d times", b.badReads)
	}
	if pw := b.data["password"]; pw != "" && strings.Contains(out.String(), pw) {
		r.t.Errorf("the output names the password: %q", out.String())
	}
	if strings.Contains(out.String(), "SCRAM-SHA-256$") {
		r.t.Errorf("the output names a verifier: %q", out.String())
	}
	return code, out.String()
}

func wantFingerprint(kv map[string]string) string {
	names := []string{}
	for k := range kv {
		if k != "password" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, k := range names {
		b.WriteString(k + "=" + kv[k] + "\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:16]
}

func wrote(version int, kv map[string]string) string {
	return fmt.Sprintf("POSTGRES-BINDING pass %s wrote binding version %d at %s and set the password of role %s (marker %d-%s)\n",
		ctxName, version, pgPath, pgRole, version, wantFingerprint(kv))
}

func countApply(scripts []string) int {
	n := 0
	for _, s := range scripts {
		if strings.Contains(s, "WITH LOGIN PASSWORD") {
			n++
		}
	}
	return n
}

// bound is a rig after one successful bind.
func bound(t *testing.T) *bindRig {
	t.Helper()
	r := newBindRig(t)
	if code, out := r.run("bind", nil); code != 0 {
		t.Fatalf("first bind: exit %d: %s", code, out)
	}
	return r
}

func TestBindWritesTheContractKeysAndSetsThePassword(t *testing.T) {
	r := newBindRig(t)
	code, out := r.run("bind", nil)
	b, k, d := r.bao.get(), r.kube.get(), r.db.get()
	if code != 0 || out != wrote(1, b.data) {
		t.Fatalf("exit %d, output %q, want %q", code, out, wrote(1, b.data))
	}
	want := map[string]string{"type": "postgresql", "provider": "cnpg", "host": "pg-rw.org-acme.svc.cluster.local", "port": "5432",
		"database": pgDB, "username": pgRole, "sslmode": "require", "ca.crt": ""}
	pw := b.data["password"]
	if len(b.data) != 9 || len(pw) != 43 {
		t.Errorf("binding holds %d keys, password of %d characters; want the 9 keys of v1 (ca.crt empty) and a 43-character password", len(b.data), len(pw))
	}
	for key, v := range want {
		if got, ok := b.data[key]; !ok || got != v {
			t.Errorf("key %s is %q, want %q", key, b.data[key], v)
		}
	}
	if !verifierMatches(t, d.rolpassword, pw) {
		t.Error("the role's verifier does not belong to the password in the binding")
	}
	if d.marker != "1-"+wantFingerprint(b.data) {
		t.Errorf("role marker %q, want 1-%s", d.marker, wantFingerprint(b.data))
	}
	if b.logins != 1 || b.writes != 1 || b.revoked != 1 || k.closes != 2 {
		t.Errorf("logins %d, writes %d, revoked %d, stdin closes %d; want 1, 1, 1 and 2", b.logins, b.writes, b.revoked, k.closes)
	}
	for _, s := range d.scripts {
		if strings.Contains(s, pw) {
			t.Error("a script sent to the database holds the password")
		}
	}
	if countApply(d.scripts) != 1 {
		t.Errorf("%d apply scripts, want 1", countApply(d.scripts))
	}

	code, out = r.run("bind", nil)
	keep := fmt.Sprintf("POSTGRES-BINDING pass %s kept binding version 1 at %s: role %s carries its password and marker\n", ctxName, pgPath, pgRole)
	if code != 0 || out != keep {
		t.Errorf("rerun: exit %d, output %q, want %q", code, out, keep)
	}
	if b2, d2 := r.bao.get(), r.db.get(); b2.writes != 1 || countApply(d2.scripts) != 1 || d2.rolpassword != d.rolpassword {
		t.Errorf("a rerun on a bound role wrote again (writes %d, apply scripts %d)", b2.writes, countApply(d2.scripts))
	}
}

// The consumer (bp-capability-probe) mounts every key its chart lists for postgres/v1 as one CSI
// object, and the OpenBao CSI provider fails the whole mount on a key the binding lacks: the
// binder writes exactly the keys the chart mounts.
func TestBindWritesEveryKeyTheProbeChartMounts(t *testing.T) {
	tpl, err := os.ReadFile(filepath.Join("..", "..", "..", "platform", "capability-probe", "chart", "templates", "_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`"postgres/v1" \(dict "probe" "postgres-v1" "keys" \(list ([^)]*)\)\)`).FindSubmatch(tpl)
	if row == nil {
		t.Fatal(`the probe chart's _helpers.tpl has no "postgres/v1" row with a list of keys`)
	}
	var mounted []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(row[1], -1) {
		mounted = append(mounted, string(m[1]))
	}
	r := newBindRig(t)
	if code, out := r.run("bind", nil); code != 0 {
		t.Fatalf("bind: exit %d: %s", code, out)
	}
	var written []string
	for key := range r.bao.get().data {
		written = append(written, key)
	}
	sort.Strings(mounted)
	sort.Strings(written)
	if strings.Join(written, " ") != strings.Join(mounted, " ") {
		t.Errorf("the binder writes %v, the probe chart mounts %v", written, mounted)
	}
}

// pgAddr is the PostgreSQL the binder's SQL runs against: the platform's image, user postgres
// trusted; the workflow build-capability-probe.yaml starts it and sets PROBE_TEST_PG_ADDR
// (host:port). Without it the test fails: a skip would pass with nothing tested.
func pgAddr(t *testing.T) (string, string) {
	t.Helper()
	addr := os.Getenv("PROBE_TEST_PG_ADDR")
	if addr == "" {
		t.Fatal("PROBE_TEST_PG_ADDR is not set: start a PostgreSQL that trusts user postgres and set it to its host:port")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("PROBE_TEST_PG_ADDR %q: %v", addr, err)
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Fatalf("no psql client: %v", err)
	}
	return host, port
}

// realPsql runs a script the way the binder's exec runs it in the primary (the same flags), as
// user on database db: exit code, stdout, stderr.
func realPsql(host, port, user, db, script string) (int, string, string) {
	cmd := exec.Command("psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", user, "-d", db, "-t", "-A")
	cmd.Env = append(os.Environ(), "PGHOST="+host, "PGPORT="+port, "PGCONNECT_TIMEOUT=10")
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		return ee.ExitCode(), stdout.String(), stderr.String()
	case err != nil:
		return 1, stdout.String(), "psql: " + err.Error() + "\n"
	}
	return 0, stdout.String(), stderr.String()
}

// TestBindAgainstARealPostgreSQL runs the binder's own SQL (state, apply, remove) in a real
// PostgreSQL: the verifier the role stores, the marker, the refusal of an older version and the
// end of the role's sessions are read back from the server, not from a fake.
func TestBindAgainstARealPostgreSQL(t *testing.T) {
	host, port := pgAddr(t)
	admin := func(sql string) string {
		t.Helper()
		code, out, errs := realPsql(host, port, "postgres", "postgres", sql)
		if code != 0 {
			t.Fatalf("psql exit %d: %s", code, errs)
		}
		return strings.TrimSpace(out)
	}
	drop := fmt.Sprintf("DROP DATABASE IF EXISTS \"%s\" WITH (FORCE);\nDROP ROLE IF EXISTS \"%s\";\n", pgDB, pgRole)
	admin(drop + fmt.Sprintf("CREATE ROLE \"%s\" LOGIN;\nCREATE DATABASE \"%s\" OWNER \"%s\";\n", pgRole, pgDB, pgRole))
	t.Cleanup(func() { _, _, _ = realPsql(host, port, "postgres", "postgres", drop) })
	role := func() (string, string) {
		t.Helper()
		f := strings.Split(admin(fmt.Sprintf("SELECT COALESCE(a.rolpassword, ''), COALESCE(array_to_string(r.rolconfig, ','), '') "+
			"FROM pg_catalog.pg_authid a JOIN pg_catalog.pg_roles r ON r.oid = a.oid WHERE a.rolname = '%s'", pgRole)), "|")
		if len(f) != 2 {
			t.Fatalf("role %s reads %q", pgRole, f)
		}
		return f[0], f[1]
	}

	r := newBindRig(t)
	r.kube.mu.Lock()
	r.kube.psql = func(script string) (int, string, string) { return realPsql(host, port, "postgres", "postgres", script) }
	r.kube.mu.Unlock()

	code, out := r.run("bind", nil)
	b := r.bao.get()
	verifier, config := role()
	if code != 0 || out != wrote(1, b.data) {
		t.Fatalf("bind: exit %d, output %q, want %q", code, out, wrote(1, b.data))
	}
	if !verifierMatches(t, verifier, b.data["password"]) {
		t.Error("the verifier the server holds does not belong to the password in the binding")
	}
	if want := markerGUC + "=1-" + wantFingerprint(b.data); config != want {
		t.Errorf("role settings %q, want %q", config, want)
	}

	code, out = r.run("bind", nil)
	keep := fmt.Sprintf("POSTGRES-BINDING pass %s kept binding version 1 at %s: role %s carries its password and marker\n", ctxName, pgPath, pgRole)
	if v, _ := role(); code != 0 || out != keep || r.bao.get().writes != 1 || v != verifier {
		t.Errorf("rerun: exit %d, output %q, writes %d, verifier changed %v; want %q", code, out, r.bao.get().writes, v != verifier, keep)
	}

	// A second writer set a newer version: the apply refuses and leaves the role as it is.
	admin(fmt.Sprintf("ALTER ROLE \"%s\" SET %s = '9-0000000000000000';", pgRole, markerGUC))
	code, out = r.run("bind", nil)
	// psql reading a script from stdin prints the error without a location prefix.
	want := fmt.Sprintf("POSTGRES-BINDING fail %s wrote binding version 2; setting the password of role %s failed (the next run rewrites it): "+
		"psql in pod pg-1 failed (exit code 3): ERROR: role %s carries binding version 9-0000000000000000, newer than 2\n", ctxName, pgRole, pgRole)
	if v, c := role(); code != 1 || out != want || v != verifier || c != markerGUC+"=9-0000000000000000" {
		t.Errorf("newer marker: exit %d, output %q, verifier changed %v, settings %q; want exit 1 and %q", code, out, v != verifier, c, want)
	}

	// remove ends the role's sessions, takes its password and its marker off and keeps the role
	// and its database.
	session := exec.Command("psql", "-X", "-q", "-U", pgRole, "-d", pgDB, "-c", "SELECT pg_catalog.pg_sleep(60)")
	session.Env = append(os.Environ(), "PGHOST="+host, "PGPORT="+port)
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Process.Kill() })
	waited := make(chan error, 1)
	go func() { waited <- session.Wait() }()
	for i := 0; admin(fmt.Sprintf("SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE usename = '%s'", pgRole)) != "1"; i++ {
		if i == 100 {
			t.Fatal("the session of the role did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	code, out = r.run("remove", nil)
	want = fmt.Sprintf("POSTGRES-BINDING pass %s took the password off role %s, ended 1 of its sessions and deleted %s; database %s stays\n", ctxName, pgRole, pgPath, pgDB)
	if code != 0 || out != want {
		t.Fatalf("remove: exit %d, output %q, want %q", code, out, want)
	}
	select {
	case err := <-waited:
		if err == nil {
			t.Error("the role's session ended cleanly, want it terminated")
		}
	case <-time.After(10 * time.Second):
		t.Error("the role's session still runs after remove")
	}
	v, c := role()
	kept := admin(fmt.Sprintf("SELECT count(*) FROM pg_catalog.pg_database WHERE datname = '%s'", pgDB))
	if v != "" || c != "" || kept != "1" || r.bao.get().exists {
		t.Errorf("after remove: verifier %q, settings %q, databases %s, binding exists %v; want none, none, 1, false", v, c, kept, r.bao.get().exists)
	}
}

// TestTwoLoginsOfOneContextAgainstARealPostgreSQL walks a move from the shared login to the login of
// one service account: both work side by side, what either creates is the owner's, so both reach it,
// and taking the first login away leaves the second one, its sessions and the data alone.
func TestTwoLoginsOfOneContextAgainstARealPostgreSQL(t *testing.T) {
	const login, path = "shop_9f8e7d6c", "org-acme/sa/ledger/binding-db/e2"
	host, port := pgAddr(t)
	as := func(user, db, sql string) string {
		t.Helper()
		code, out, errs := realPsql(host, port, user, db, sql)
		if code != 0 {
			t.Fatalf("psql as %s: exit %d: %s", user, code, errs)
		}
		return strings.TrimSpace(out)
	}
	drop := fmt.Sprintf("DROP DATABASE IF EXISTS \"%s\" WITH (FORCE);\nDROP ROLE IF EXISTS \"%s\";\nDROP ROLE IF EXISTS \"%s\";\n", pgDB, login, pgRole)
	as("postgres", "postgres", drop+fmt.Sprintf("CREATE ROLE \"%s\" LOGIN;\nCREATE DATABASE \"%s\" OWNER \"%s\";\nCREATE ROLE \"%s\" LOGIN;\n", pgRole, pgDB, pgRole, login))
	t.Cleanup(func() { _, _, _ = realPsql(host, port, "postgres", "postgres", drop) })

	rig := func() *bindRig {
		r := newBindRig(t)
		r.kube.mu.Lock()
		r.kube.psql = func(script string) (int, string, string) { return realPsql(host, port, "postgres", "postgres", script) }
		r.kube.mu.Unlock()
		return r
	}
	shared, own := rig(), rig()
	own.bao.set(func(s *baoState) { s.rel = path })
	// The wait has room for a first look on a busy machine: a look that the wait itself cuts short has seen
	// nothing, and then the cut is reported and not the state (waitReady).
	ownLogin := map[string]string{"binding-path": "mounted/data/" + path, "role": login, "owner": pgRole, "wait": "3s"}

	if code, out := shared.run("bind", nil); code != 0 {
		t.Fatalf("bind of the shared login: exit %d, output %q", code, out)
	}
	as(pgRole, pgDB, "CREATE TABLE before (id int);")

	// A login that is not a member of the owner yet is a state to wait for, not one to write a binding on.
	code, out := own.run("bind", ownLogin)
	if want := "role " + login + ", a member of role " + pgRole + ", does not exist yet"; code != 1 || !strings.Contains(out, want) || own.bao.get().writes != 0 {
		t.Fatalf("no membership: exit %d, output %q, writes %d; want exit 1 naming %q", code, out, own.bao.get().writes, want)
	}
	as("postgres", "postgres", fmt.Sprintf("GRANT \"%s\" TO \"%s\";", pgRole, login))
	if code, out = own.run("bind", ownLogin); code != 0 {
		t.Fatalf("bind of the account's login: exit %d, output %q", code, out)
	}
	if b := own.bao.get().data; b["username"] != login || b["database"] != pgDB || b["password"] == shared.bao.get().data["password"] {
		t.Errorf("the account's binding names login %q, database %q, or repeats the shared password", b["username"], b["database"])
	}
	if code, out = own.run("bind", ownLogin); code != 0 || own.bao.get().writes != 1 {
		t.Errorf("rerun: exit %d, output %q, writes %d; want the binding kept", code, out, own.bao.get().writes)
	}

	if got := as(login, pgDB, "SELECT session_user || ' ' || current_user;"); got != login+" "+pgRole {
		t.Errorf("a session of the account's login reads %q, want it to act as the owner", got)
	}
	as(login, pgDB, "INSERT INTO before VALUES (1); ALTER TABLE before ADD COLUMN note text; CREATE TABLE after (id int);")
	as(pgRole, pgDB, "INSERT INTO after VALUES (1); DROP TABLE after;")

	session := exec.Command("psql", "-X", "-q", "-U", login, "-d", pgDB, "-c", "SELECT pg_catalog.pg_sleep(60)")
	session.Env = append(os.Environ(), "PGHOST="+host, "PGPORT="+port)
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Process.Kill(); _ = session.Wait() })
	count := fmt.Sprintf("SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE usename = '%s'", login)
	for i := 0; as("postgres", "postgres", count) != "1"; i++ {
		if i == 100 {
			t.Fatal("the session of the account's login did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, out = shared.run("remove", nil); code != 0 || !strings.Contains(out, "ended 0 of its sessions") {
		t.Fatalf("remove of the shared login: exit %d, output %q", code, out)
	}
	got := as("postgres", "postgres", fmt.Sprintf("SELECT string_agg(rolname || ':' || (rolpassword IS NOT NULL), ' ' ORDER BY rolname) "+
		"FROM pg_catalog.pg_authid WHERE rolname IN ('%s', '%s')", login, pgRole))
	if want := pgRole + ":false " + login + ":true"; got != want {
		t.Errorf("passwords after the move: %q, want %q", got, want)
	}
	if n := as("postgres", "postgres", count); n != "1" || as(login, pgDB, "SELECT count(*) FROM before") != "1" {
		t.Errorf("after the move the account's login has %s sessions, want its 1 session and its data untouched", n)
	}
}

func TestBindRewritesEveryStateThatIsNotTheCurrentVersion(t *testing.T) {
	cases := []struct {
		name string
		edit func(*bindRig)
		over map[string]string
		want int
	}{
		{"password taken off", func(r *bindRig) { r.db.set(func(s *dbState) { s.rolpassword = "" }) }, nil, 2},
		{"marker of another fingerprint", func(r *bindRig) { r.db.set(func(s *dbState) { s.marker = "1-0000000000000000" }) }, nil, 2},
		{"marker reset", func(r *bindRig) { r.db.set(func(s *dbState) { s.marker = "" }) }, nil, 2},
		{"binding deleted with its metadata", func(r *bindRig) { r.bao.set(func(s *baoState) { s.reset() }) }, nil, 1},
		{"current version deleted", func(r *bindRig) { r.bao.set(func(s *baoState) { s.versions[1] = baoVersion{deleted: true} }) }, nil, 2},
		{"current version destroyed", func(r *bindRig) { r.bao.set(func(s *baoState) { s.versions[1] = baoVersion{destroyed: true} }) }, nil, 2},
		{"host changed", nil, map[string]string{"host": "pg-ro.org-acme.svc.cluster.local"}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := bound(t)
			before, oldFP := r.bao.get().data["password"], r.db.get().marker
			if tc.edit != nil {
				tc.edit(r)
			}
			code, out := r.run("bind", tc.over)
			b, d := r.bao.get(), r.db.get()
			if code != 0 || out != wrote(tc.want, b.data) {
				t.Fatalf("exit %d, output %q, want %q", code, out, wrote(tc.want, b.data))
			}
			if b.data["password"] == before || !verifierMatches(t, d.rolpassword, b.data["password"]) {
				t.Error("the rewrite did not give the role the new password of the binding")
			}
			if d.marker != fmt.Sprintf("%d-%s", tc.want, wantFingerprint(b.data)) {
				t.Errorf("marker %q after the rewrite", d.marker)
			}
			if tc.over != nil && (b.data["host"] != tc.over["host"] || d.marker[2:] == oldFP[2:]) {
				t.Errorf("host %q, marker %q (was %q): the changed key is not in the binding or its fingerprint", b.data["host"], d.marker, oldFP)
			}
		})
	}
}

func TestBindWaitsForAClusterThatIsNotReady(t *testing.T) {
	cases := []struct {
		name string
		edit func(*bindRig)
		want string
	}{
		{"role missing", func(r *bindRig) { r.db.set(func(s *dbState) { s.roleExists = false }) }, "role shop_1a2b3c4d does not exist yet"},
		{"database missing", func(r *bindRig) { r.db.set(func(s *dbState) { s.dbExists = false }) }, "database shop_1a2b3c4d owned by role shop_1a2b3c4d does not exist yet"},
		{"standby", func(r *bindRig) { r.db.set(func(s *dbState) { s.inRecovery = true }) }, "pod pg-1 is in recovery, not a primary"},
		{"no primary pod", func(r *bindRig) { r.kube.set(func(s *kubeState) { s.pods = nil }) }, "cluster pg has 0 running primary pods, want 1"},
		{"two primaries", func(r *bindRig) {
			r.kube.set(func(s *kubeState) { s.pods = append(s.pods, fakePod{name: "pg-2", phase: "Running"}) })
		}, "cluster pg has 2 running primary pods, want 1"},
		{"pending and terminating", func(r *bindRig) {
			r.kube.set(func(s *kubeState) {
				s.pods = []fakePod{{name: "pg-1", phase: "Pending"}, {name: "pg-2", phase: "Running", deleting: true}}
			})
		}, "cluster pg has 0 running primary pods, want 1"},
		{"no connections yet", func(r *bindRig) {
			r.db.set(func(s *dbState) {
				s.exitCode, s.exitStderr = 2, "psql: error: connection to server on socket \"/controller/run/.s.PGSQL.5432\" failed\n"
			})
		}, "the server in pod pg-1 does not accept connections yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newBindRig(t)
			tc.edit(r)
			code, out := r.run("bind", map[string]string{"wait": "500ms"})
			want := fmt.Sprintf("POSTGRES-BINDING fail %s not ready after 500ms: %s\n", ctxName, tc.want)
			if code != 1 || out != want {
				t.Fatalf("exit %d, output %q, want %q", code, out, want)
			}
			b, k, d := r.bao.get(), r.kube.get(), r.db.get()
			if k.lists < 2 || b.logins != 0 || b.writes != 0 || d.rolpassword != "" {
				t.Errorf("lists %d, logins %d, writes %d, verifier %q: want several looks and nothing written", k.lists, b.logins, b.writes, d.rolpassword)
			}
		})
	}
}

func TestBindDoesNotRetryAHardError(t *testing.T) {
	r := newBindRig(t)
	r.kube.set(func(s *kubeState) { s.listStatus = http.StatusForbidden })
	code, out := r.run("bind", nil)
	if want := "POSTGRES-BINDING fail " + ctxName + " listing the pods of cluster pg: HTTP 403\n"; code != 1 || out != want || r.kube.get().lists != 1 {
		t.Errorf("exit %d, output %q, %d lists; want %q after one list", code, out, r.kube.get().lists, want)
	}

	r = newBindRig(t)
	r.db.set(func(s *dbState) {
		s.exitCode, s.exitStderr = 3, "psql:<stdin>:1: ERROR:  permission denied for table pg_authid\n"
	})
	code, out = r.run("bind", nil)
	want := "POSTGRES-BINDING fail " + ctxName + " psql in pod pg-1 failed (exit code 3): psql:<stdin>:1: ERROR: permission denied for table pg_authid\n"
	if code != 1 || out != want || len(r.db.get().scripts) != 1 {
		t.Errorf("exit %d, output %q, %d scripts; want %q after one script", code, out, len(r.db.get().scripts), want)
	}
}

func TestBindProceedsOnceTheRoleAppears(t *testing.T) {
	r := newBindRig(t)
	r.db.set(func(s *dbState) { s.roleMissingLooks = 3 })
	code, out := r.run("bind", nil)
	if b := r.bao.get(); code != 0 || out != wrote(1, b.data) || r.db.get().stateLooks != 4 {
		t.Errorf("exit %d, output %q after %d looks; want a bind at the fourth look", code, out, r.db.get().stateLooks)
	}
}

func TestBindLeavesTheRoleWhenAnotherWriterWins(t *testing.T) {
	r := newBindRig(t)
	r.bao.set(func(s *baoState) { s.racer = true })
	code, out := r.run("bind", nil)
	want := "POSTGRES-BINDING fail " + ctxName + " another writer changed the binding since version 0 was read (check-and-set); the role is left as it was\n"
	if code != 1 || out != want {
		t.Fatalf("exit %d, output %q, want %q", code, out, want)
	}
	if d := r.db.get(); countApply(d.scripts) != 0 || d.rolpassword != "" {
		t.Error("the role was changed after the write lost the check-and-set")
	}

	r = bound(t)
	old := r.db.get().rolpassword
	r.db.set(func(s *dbState) { s.marker = "5-0123456789abcdef" })
	code, out = r.run("bind", nil)
	want = "POSTGRES-BINDING fail " + ctxName + " wrote binding version 2; setting the password of role " + pgRole +
		" failed (the next run rewrites it): psql in pod pg-1 failed (exit code 3): psql:<stdin>:13: ERROR: role " + pgRole +
		" carries binding version 5-0123456789abcdef, newer than 2\n"
	if code != 1 || out != want || r.db.get().rolpassword != old {
		t.Errorf("exit %d, output %q, want %q and the role's verifier kept", code, out, want)
	}
}

func TestBindLeavesTheRoleWhenTheWriteNamesNoNewVersion(t *testing.T) {
	r := newBindRig(t)
	r.bao.set(func(s *baoState) { s.noVersion = true })
	code, out := r.run("bind", nil)
	want := "POSTGRES-BINDING fail " + ctxName + " writing the binding returned version 0, want more than 0\n"
	if code != 1 || out != want {
		t.Fatalf("exit %d, output %q, want %q", code, out, want)
	}
	if b, d := r.bao.get(), r.db.get(); b.writes != 1 || countApply(d.scripts) != 0 || d.rolpassword != "" || d.marker != "" {
		t.Errorf("writes %d, apply scripts %d, marker %q: want the role untouched when the version is unknown", b.writes, countApply(d.scripts), d.marker)
	}

	r.bao.set(func(s *baoState) { s.noVersion = false })
	if code, out := r.run("bind", nil); code != 0 || out != wrote(2, r.bao.get().data) {
		t.Errorf("the next run: exit %d, output %q, want a rewrite at version 2", code, out)
	}
}

func TestBindReportsAFailedApplyWithoutTheVerifier(t *testing.T) {
	r := newBindRig(t)
	r.db.set(func(s *dbState) {
		s.applyStderr = "psql:<stdin>:9: ERROR:  invalid input near '<V>'\nLINE 1: ALTER ROLE \"" + pgRole + "\" WITH LOGIN PASSWORD '<V>';\n"
	})
	code, out := r.run("bind", nil)
	want := "POSTGRES-BINDING fail " + ctxName + " wrote binding version 1; setting the password of role " + pgRole +
		" failed (the next run rewrites it): psql in pod pg-1 failed (exit code 3): psql:<stdin>:9: ERROR: invalid input near '<verifier>'\n"
	if code != 1 || out != want {
		t.Errorf("exit %d, output %q, want %q", code, out, want)
	}

	r = newBindRig(t)
	r.db.set(func(s *dbState) { s.applyLies = true })
	code, out = r.run("bind", nil)
	want = "POSTGRES-BINDING fail " + ctxName + " wrote binding version 1; the password of role " + pgRole + " does not read back\n"
	if code != 1 || out != want {
		t.Errorf("exit %d, output %q, want %q", code, out, want)
	}
}

func TestBindStopsWhenOpenBaoRefusesTheLogin(t *testing.T) {
	cases := []struct {
		name string
		edit func(*bindRig)
		over map[string]string
		want string
	}{
		{"another token", func(r *bindRig) { r.bao.set(func(s *baoState) { s.jwt = "another-jwt" }) }, nil,
			"OpenBao login as role postgres-binding: POST auth/kubernetes/login: HTTP 403 permission denied"},
		{"another role", nil, map[string]string{"openbao-role": "other-role"},
			"OpenBao login as role other-role: POST auth/kubernetes/login: HTTP 403 permission denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newBindRig(t)
			if tc.edit != nil {
				tc.edit(r)
			}
			code, out := r.run("bind", tc.over)
			if want := "POSTGRES-BINDING fail " + ctxName + " " + tc.want + "\n"; code != 1 || out != want {
				t.Errorf("exit %d, output %q, want %q", code, out, want)
			}
			if b, d := r.bao.get(), r.db.get(); b.writes != 0 || d.rolpassword != "" {
				t.Error("a refused login still wrote")
			}
		})
	}
}

func TestBindSpeaksExecProtocolV4(t *testing.T) {
	r := newBindRig(t)
	r.kube.set(func(s *kubeState) { s.proto = "v4" })
	code, out := r.run("bind", nil)
	if b, k := r.bao.get(), r.kube.get(); code != 0 || out != wrote(1, b.data) || k.closes != 0 || k.execs != 2 {
		t.Errorf("exit %d, output %q, %d stdin closes over %d execs; want a bind with no v5 close frame", code, out, k.closes, k.execs)
	}
}

func TestRemoveTakesThePasswordOffAndDeletesTheBinding(t *testing.T) {
	r := bound(t)
	r.db.set(func(s *dbState) { s.sessions = 2 })
	code, out := r.run("remove", nil)
	want := fmt.Sprintf("POSTGRES-BINDING pass %s took the password off role %s, ended 2 of its sessions and deleted %s; database %s stays\n", ctxName, pgRole, pgPath, pgDB)
	if code != 0 || out != want {
		t.Fatalf("exit %d, output %q, want %q", code, out, want)
	}
	if b, d := r.bao.get(), r.db.get(); b.exists || d.rolpassword != "" || d.marker != "" || !d.dbExists || b.revoked != 2 {
		t.Errorf("binding exists %v, verifier %q, marker %q, database kept %v, revoked %d", b.exists, d.rolpassword, d.marker, d.dbExists, b.revoked)
	}

	for _, tc := range []struct {
		name string
		edit func(*bindRig)
	}{
		{"role already gone", func(r *bindRig) { r.db.set(func(s *dbState) { s.roleExists = false }) }},
		{"never bound", func(*bindRig) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBindRig(t)
			tc.edit(r)
			code, out := r.run("remove", nil)
			want := fmt.Sprintf("POSTGRES-BINDING pass %s took the password off role %s, ended 0 of its sessions and deleted %s; database %s stays\n", ctxName, pgRole, pgPath, pgDB)
			if code != 0 || out != want {
				t.Errorf("exit %d, output %q, want %q", code, out, want)
			}
		})
	}

	r = bound(t)
	r.kube.set(func(s *kubeState) { s.pods = nil })
	code, out = r.run("remove", map[string]string{"wait": "500ms"})
	want = "POSTGRES-BINDING fail " + ctxName + " not ready after 500ms: cluster pg has 0 running primary pods, want 1\n"
	if b := r.bao.get(); code != 1 || out != want || b.logins != 1 || !b.exists {
		t.Errorf("exit %d, output %q, logins %d, binding kept %v; want %q and the binding left", code, out, b.logins, b.exists, want)
	}
}

// The certificate of OpenBao's TLS listener is signed by a CA of the installation, which no
// system pool holds: both verbs verify it against --openbao-ca-file, and nothing skips the check.
func TestBindingVerifiesTheTLSListenerOfOpenBao(t *testing.T) {
	for _, verb := range []string{"bind", "remove"} {
		for _, tc := range []struct {
			name, caFile, want string
		}{
			{"the listener's CA", "openbao-ca.crt", ""},
			{"no CA file", "<drop>", "x509: certificate signed by unknown authority"},
			{"the CA of another server", "other-ca.crt", "x509: certificate signed by unknown authority"},
			{"a file without a certificate", "jwt", "holds no PEM certificate"},
			{"an absent file", "absent.crt", "reading the OpenBao CA: open "},
		} {
			t.Run(verb+"/"+tc.name, func(t *testing.T) {
				r := newBindRig(t)
				if verb == "remove" {
					r = bound(t)
				}
				ts := httptest.NewUnstartedServer(r.bao)
				ts.Config.ErrorLog = log.New(io.Discard, "", 0)
				ts.StartTLS()
				t.Cleanup(ts.Close)
				r.writeCA("openbao-ca.crt", ts.Certificate().Raw)
				r.writeCA("other-ca.crt", selfSigned(t))
				before := r.bao.get().logins
				over := map[string]string{"openbao-addr": ts.URL, "openbao-ca-file": tc.caFile}
				if tc.caFile != "<drop>" {
					over["openbao-ca-file"] = filepath.Join(r.dir, tc.caFile)
				}
				code, out := r.run(verb, over)
				if tc.want == "" {
					if code != 0 || !strings.HasPrefix(out, "POSTGRES-BINDING pass "+ctxName+" ") {
						t.Fatalf("exit %d, output %q, want a pass", code, out)
					}
					return
				}
				if code != 1 || !strings.HasPrefix(out, "POSTGRES-BINDING fail "+ctxName+" ") || !strings.Contains(out, tc.want) {
					t.Errorf("exit %d, output %q, want a failure that says %q", code, out, tc.want)
				}
				if got := r.bao.get().logins; got != before {
					t.Errorf("%d logins at a listener that was not verified", got-before)
				}
			})
		}
	}
}

func (r *bindRig) writeCA(name string, der []byte) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// selfSigned is a CA that signed no server of the test (httptest signs all of its servers with one).
func selfSigned(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, c, c, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestBindingRefusesBadFlagsBeforeAnyCall(t *testing.T) {
	cases := []struct {
		verb  string
		over  map[string]string
		extra []string
		label string
		want  string
	}{
		{"bind", map[string]string{"context": "Org/Shop"}, nil, "-", `--context "Org/Shop" is not a Context name`},
		{"bind", map[string]string{"namespace": "Org-Acme"}, nil, ctxName, `--namespace "Org-Acme" is not a namespace`},
		{"bind", map[string]string{"cluster": "pg_1"}, nil, ctxName, `--cluster "pg_1" is not a cluster name`},
		{"bind", map[string]string{"binding-path": "mounted/data/org-other/shared/binding-db/e1"}, nil, ctxName,
			`--binding-path "mounted/data/org-other/shared/binding-db/e1" is not mounted/data/org-acme/shared/binding-<alias>/e<n> or mounted/data/org-acme/sa/<service account>/binding-<alias>/e<n>`},
		{"remove", map[string]string{"binding-path": "mounted/data/org-acme/shared/binding-db/../e1"}, nil, ctxName,
			`--binding-path "mounted/data/org-acme/shared/binding-db/../e1" is not mounted/data/org-acme/shared/binding-<alias>/e<n> or mounted/data/org-acme/sa/<service account>/binding-<alias>/e<n>`},
		{"bind", map[string]string{"binding-path": "mounted/data/org-acme/sa/Bad_Account/binding-db/e1"}, nil, ctxName,
			`--binding-path "mounted/data/org-acme/sa/Bad_Account/binding-db/e1" is not mounted/data/org-acme/shared/binding-<alias>/e<n> or mounted/data/org-acme/sa/<service account>/binding-<alias>/e<n>`},
		{"bind", map[string]string{"binding-path": "mounted/data/org-acme/sa/binding-db/e1"}, nil, ctxName,
			`--binding-path "mounted/data/org-acme/sa/binding-db/e1" is not mounted/data/org-acme/shared/binding-<alias>/e<n> or mounted/data/org-acme/sa/<service account>/binding-<alias>/e<n>`},
		{"bind", map[string]string{"owner": "postgres"}, nil, ctxName, `--owner "postgres" is not a role name a Context may own`},
		{"bind", map[string]string{"role": "postgres"}, nil, ctxName, `--role "postgres" is not a role name a Context may own`},
		{"remove", map[string]string{"role": "pg_monitor"}, nil, ctxName, `--role "pg_monitor" is not a role name a Context may own`},
		{"bind", map[string]string{"role": "Shop"}, nil, ctxName, `--role "Shop" is not a role name a Context may own`},
		{"bind", map[string]string{"database": "template1"}, nil, ctxName, `--database "template1" is not a database name a Context may own`},
		{"remove", map[string]string{"database": "postgres"}, nil, ctxName, `--database "postgres" is not a database name a Context may own`},
		{"bind", map[string]string{"openbao-auth-path": "../sys"}, nil, ctxName, `--openbao-auth-path "../sys" is not a mount path`},
		{"bind", map[string]string{"openbao-role": "Bad_Role"}, nil, ctxName, `--openbao-role "Bad_Role" is not a role name`},
		{"bind", map[string]string{"kube-token-file": ""}, nil, ctxName, "--openbao-jwt-file, --kube-token-file and --kube-ca-file must not be empty"},
		{"bind", map[string]string{"wait": "0s"}, nil, ctxName, "--wait must be positive"},
		{"bind", map[string]string{"kube-api": "http://127.0.0.1:1"}, nil, ctxName, `--kube-api "http://127.0.0.1:1" is not an address (scheme://host[:port])`},
		{"remove", map[string]string{"openbao-addr": "https://bao:8200/v1"}, nil, ctxName, `--openbao-addr "https://bao:8200/v1" is not an address (scheme://host[:port])`},
		{"bind", map[string]string{"provider": ""}, nil, ctxName, "--provider must not be empty"},
		{"bind", map[string]string{"sslmode": "disable"}, nil, ctxName, `key sslmode is "disable", want require, verify-ca or verify-full`},
		{"bind", map[string]string{"sslmode": "verify-ca"}, nil, ctxName, "key sslmode is verify-ca and key ca.crt is missing or empty"},
		{"bind", map[string]string{"host": "bad host"}, nil, ctxName, `key host "bad host" is not a host name or an IP address`},
		{"bind", map[string]string{"nope": "1"}, nil, "-", "flag provided but not defined: -nope"},
		{"remove", nil, []string{"extra"}, "-", "unexpected argument extra"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			r := newBindRig(t)
			code, out := r.run(tc.verb, tc.over, tc.extra...)
			if want := "POSTGRES-BINDING fail " + tc.label + " usage: " + tc.want + "\n"; code != 1 || out != want {
				t.Errorf("exit %d, output %q, want %q", code, out, want)
			}
			if b, k := r.bao.get(), r.kube.get(); b.calls != 0 || k.calls != 0 {
				t.Errorf("%d OpenBao and %d Kubernetes calls before the flags were checked", b.calls, k.calls)
			}
		})
	}
}
