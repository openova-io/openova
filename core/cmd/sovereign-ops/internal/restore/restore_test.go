package restore

// The test binary is also the scratch OpenBao of the drill (run as
// "server -dev ...") and, for the wiring test, its OpenTofu (run as "init"
// or "state pull"). The tests of real OpenTofu skip without tofu on PATH,
// unless OPENTOFU_RUNTIME_TOOLS=required.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "server" && os.Args[2] == "-dev" {
		os.Exit(fakeServer(os.Args[3:]))
	}
	if len(os.Args) > 1 && (os.Args[1] == "init" || os.Args[1] == "state") {
		os.Exit(fakeTofu(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeServer is OpenBao in dev mode: fakeBao on the -dev-listen-address,
// with the root token of the environment, never of the command line. When it
// cannot listen it says so in the words of OpenBao 2.7.2 (InitListeners and
// its caller in internal/command/server.go), which the drill reads.
func fakeServer(args []string) int {
	token, addr := os.Getenv("BAO_DEV_ROOT_TOKEN_ID"), ""
	for _, a := range args {
		if token == "" || strings.Contains(a, token) {
			return 3
		}
		if v, ok := strings.CutPrefix(a, "-dev-listen-address="); ok {
			addr = v
		}
	}
	srv := &http.Server{Addr: addr, Handler: &fakeBao{token: token}, ReadHeaderTimeout: time.Second}
	err := srv.ListenAndServe()
	fmt.Println("Error parsing listener configuration.")
	fmt.Fprintln(os.Stderr, "Error initializing listener of type tcp:", err)
	return 4
}

// fakeTofu stands in for OpenTofu: it reads the CLI configuration of
// TF_CLI_CONFIG_FILE, as OpenTofu does in the folder it runs in, and records
// the name it was given in <name>.seen; init checks the folder the drill
// wrote, state pull asks the folder's OpenBao for a data key of the restored
// key with the folder's token and prints a state of two resources.
func fakeTofu(args []string) int {
	if cli := os.Getenv("TF_CLI_CONFIG_FILE"); cli != "" {
		if _, err := os.ReadFile(filepath.Clean(cli)); err != nil {
			fmt.Fprintln(os.Stderr, "the CLI configuration:", err)
			return 6
		}
		if err := os.WriteFile(cli+".seen", []byte(cli), 0o600); err != nil {
			return 6
		}
	}
	tf, err := os.ReadFile("main.tf")
	if err != nil {
		return 2
	}
	if args[0] == "init" {
		if bytes.Contains(tf, []byte(`backend "s3"`)) && bytes.Contains(tf, []byte(`key_provider "openbao" "sovereign"`)) {
			return 0
		}
		return 3
	}
	m := regexp.MustCompile(`address  = "([^"]+)"`).FindSubmatch(tf)
	tok, err := os.ReadFile("bao-token")
	if m == nil || err != nil {
		return 4
	}
	b := bao{addr: string(m[1]), token: string(tok), client: http.DefaultClient}
	if err := b.post(context.Background(), "transit/datakey/plaintext/"+transitKey, nil); err != nil {
		fmt.Fprintln(os.Stderr, "the key is not restored:", err)
		return 5
	}
	fmt.Print(`{"version":4,"serial":7,"lineage":"wiring-lineage","resources":[{"type":"a"},{"type":"b"}]}`)
	return 0
}

// fakeBao is the transit engine of OpenBao: a mount, the restore of a
// backup (the base64 of a 32-byte master key), and the data keys of key
// tofu-state, wrapped with AES-GCM under the master key.
type fakeBao struct {
	mu      sync.Mutex
	token   string
	master  []byte
	mounted bool
}

func (b *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(code int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code int, msg string) { answer(code, map[string][]string{"errors": {msg}}) }
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch path := r.URL.Path; {
	case path == "/v1/sys/health":
		answer(http.StatusOK, map[string]bool{"initialized": true, "sealed": false})
	case r.Header.Get("X-Vault-Token") != b.token:
		fail(http.StatusForbidden, "permission denied")
	case path == "/v1/sys/mounts/transit":
		b.mounted = true
		w.WriteHeader(http.StatusNoContent)
	case !b.mounted:
		fail(http.StatusNotFound, "no handler for route")
	case path == "/v1/transit/restore/"+transitKey:
		raw, err := base64.StdEncoding.DecodeString(in["backup"])
		if err != nil || len(raw) != 32 {
			fail(http.StatusBadRequest, "invalid backup")
			return
		}
		b.master = raw
		w.WriteHeader(http.StatusNoContent)
	case b.master == nil:
		fail(http.StatusBadRequest, "encryption key not found")
	case path == "/v1/transit/datakey/plaintext/"+transitKey:
		dk := make([]byte, 32)
		_, _ = rand.Read(dk)
		answer(http.StatusOK, map[string]interface{}{"data": map[string]string{"plaintext": base64.StdEncoding.EncodeToString(dk),
			"ciphertext": "vault:v1:" + base64.StdEncoding.EncodeToString(seal(b.master, dk))}})
	case path == "/v1/transit/decrypt/"+transitKey:
		raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(in["ciphertext"], "vault:v1:"))
		if dk, err := open(b.master, raw); err == nil {
			answer(http.StatusOK, map[string]interface{}{"data": map[string]string{"plaintext": base64.StdEncoding.EncodeToString(dk)}})
		} else {
			fail(http.StatusBadRequest, "cipher: message authentication failed")
		}
	default:
		fail(http.StatusNotFound, "no handler for route")
	}
}

// seal and open are AES-GCM under key, the nonce before the sealed bytes.
func seal(key, plain []byte) []byte {
	c, _ := aes.NewCipher(key)
	g, _ := cipher.NewGCM(c)
	nonce := make([]byte, g.NonceSize())
	_, _ = rand.Read(nonce)
	return g.Seal(nonce, nonce, plain, nil)
}

func open(key, sealed []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, _ := cipher.NewGCM(c)
	if len(sealed) < g.NonceSize() {
		return nil, fmt.Errorf("short ciphertext")
	}
	return g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], nil)
}

// fakeS3 is the bucket: objects are the files below dir; it answers reads
// and records every other request, refused.
type fakeS3 struct {
	mu     sync.Mutex
	dir    string
	writes []string
	reads  int
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writes = append(s.writes, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+bucket), "/")
	if key == "" {
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>%s</Name><KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`, bucket)
		return
	}
	b, err := os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(key)))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
		return
	}
	s.reads++
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("ETag", `"fixture"`)
	if r.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}

// counts is the bucket's reads and refused writes, read under the lock the
// requests take.
func (s *fakeS3) counts() (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads, append([]string(nil), s.writes...)
}

const (
	bucket = "sovereign-state"
	marker = "restore-drill-plaintext-marker"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func key32(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	must(t, err)
	return k
}

func self(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	must(t, err)
	return bin
}

// inputs writes the drill's input files below t's folder: the backup of
// master and the bucket's key pair.
func inputs(t *testing.T, backup string) (string, string) {
	t.Helper()
	root := t.TempDir()
	creds := filepath.Join(root, "creds")
	must(t, os.MkdirAll(creds, 0o700))
	must(t, os.WriteFile(filepath.Join(creds, "access-key"), []byte("fixture-access\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(creds, "secret-key"), []byte("fixture-secret\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(root, "tofu-state.backup"), []byte(backup+"\n"), 0o600))
	return filepath.Join(root, "tofu-state.backup"), creds
}

func b64(k []byte) string { return base64.StdEncoding.EncodeToString(k) }

func findTofu(t *testing.T) string {
	t.Helper()
	tofu := os.Getenv("TOFU")
	if tofu == "" {
		tofu, _ = exec.LookPath("tofu")
	}
	if tofu == "" {
		if os.Getenv("OPENTOFU_RUNTIME_TOOLS") == "required" {
			t.Fatal("tofu is not on PATH, and OPENTOFU_RUNTIME_TOOLS=required")
		}
		t.Skip("tofu is not on PATH (set TOFU, or OPENTOFU_RUNTIME_TOOLS=required to fail)")
	}
	return tofu
}

// rig is a Sovereign's bucket after the cutover: the state of two
// resources, encrypted by real OpenTofu with the key master, as the object
// of the base Workspace in the fake S3.
type rig struct {
	tofu, object string
	master       []byte
	s3           *fakeS3
	url          string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{tofu: findTofu(t), master: key32(t), s3: &fakeS3{dir: filepath.Join(t.TempDir(), "objects")}}
	r.object = filepath.Join(r.s3.dir, filepath.FromSlash(stateKey))
	must(t, os.MkdirAll(filepath.Dir(r.object), 0o700))
	setup := httptest.NewServer(&fakeBao{token: "setup-token", master: r.master, mounted: true})
	defer setup.Close()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "bao-token"), []byte("setup-token"), 0o600))
	hcl := regexp.MustCompile(`(?s)  backend "s3" \{.*?\n  \}\n`).ReplaceAllString(workspace(config{}, setup.URL, filepath.Join(dir, "bao-token"), ""),
		fmt.Sprintf("  backend \"local\" {\n    path = %q\n  }\n", r.object))
	hcl += "resource \"terraform_data\" \"a\" {\n  input = \"" + marker + "\"\n}\nresource \"terraform_data\" \"b\" {\n  input = 2\n}\n"
	must(t, os.WriteFile(filepath.Join(dir, "main.tf"), []byte(hcl), 0o600))
	for _, args := range [][]string{{"init", "-input=false", "-no-color"}, {"apply", "-auto-approve", "-input=false", "-no-color"}} {
		_, errOut, code, err := execRunner{bin: r.tofu}.run(context.Background(), dir, args...)
		if err != nil || code != 0 {
			t.Fatalf("tofu %s: %v %d %s", args[0], err, code, lastLines(errOut))
		}
	}
	b, err := os.ReadFile(r.object)
	must(t, err)
	if !bytes.Contains(b, []byte("encrypted_data")) || bytes.Contains(b, []byte(marker)) {
		t.Fatal("the fixture state is not encrypted, so the drill would prove nothing")
	}
	srv := httptest.NewServer(r.s3)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

func (r *rig) drill(t *testing.T, backup string, expect int) ([]string, error) {
	t.Helper()
	backupFile, creds := inputs(t, backup)
	return Main(context.Background(), []string{"--key-backup", backupFile, "--bucket", bucket, "--endpoint", r.url,
		"--bucket-credentials", creds, "--expect-resources", strconv.Itoa(expect), "--bao", self(t), "--tofu", r.tofu}, io.Discard)
}

// stopped is whether the scratch OpenBao of the evidence is gone.
func stopped(t *testing.T, evidence []string) {
	t.Helper()
	m := regexp.MustCompile(`OpenBao \(pid (\d+)\) is stopped`).FindStringSubmatch(strings.Join(evidence, "\n"))
	if m == nil {
		t.Fatalf("no stopped OpenBao in the evidence %q", evidence)
	}
	pid, _ := strconv.Atoi(m[1])
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("the scratch OpenBao (pid %d) still runs: %v", pid, err)
	}
}

// readOnly is whether the drill left the object as it found it.
func (r *rig) readOnly(t *testing.T, before os.FileInfo, body []byte) {
	t.Helper()
	after, err := os.Stat(r.object)
	must(t, err)
	b, err := os.ReadFile(r.object)
	must(t, err)
	if !after.ModTime().Equal(before.ModTime()) || !bytes.Equal(b, body) {
		t.Error("the drill changed the state object")
	}
	if _, writes := r.s3.counts(); len(writes) != 0 {
		t.Errorf("the drill wrote to the bucket: %q", writes)
	}
}

func TestDrillOpensTheStateAndLeavesTheObject(t *testing.T) {
	r := newRig(t)
	before, err := os.Stat(r.object)
	must(t, err)
	body, err := os.ReadFile(r.object)
	must(t, err)
	ev, err := r.drill(t, b64(r.master), 2)
	if err != nil {
		t.Fatalf("drill: %v (evidence %q)", err, ev)
	}
	if reads, _ := r.s3.counts(); !strings.Contains(strings.Join(ev, "\n"), "2 resources") || reads == 0 {
		t.Errorf("the evidence does not report the read state: %q", ev)
	}
	r.readOnly(t, before, body)
	stopped(t, ev)
}

func TestDrillFailsOnWrongKey(t *testing.T) {
	r := newRig(t)
	before, err := os.Stat(r.object)
	must(t, err)
	body, err := os.ReadFile(r.object)
	must(t, err)
	other := b64(key32(t))
	ev, err := r.drill(t, other, 2)
	if err == nil || !strings.Contains(err.Error(), "the key backup does not open the state at s3://") {
		t.Fatalf("want the state not to open with another key, got %v", err)
	}
	if strings.Contains(err.Error(), other) {
		t.Error("the error holds the key backup")
	}
	r.readOnly(t, before, body)
	stopped(t, ev)
}

func TestDrillFailsOnResourceCountMismatch(t *testing.T) {
	r := newRig(t)
	ev, err := r.drill(t, b64(r.master), 3)
	if err == nil || !strings.Contains(err.Error(), "holds 2 resources, the cutover recorded 3") {
		t.Fatalf("want a count mismatch, got %v", err)
	}
	stopped(t, ev)
}

func TestDrillFailsWhenTheBucketHoldsNoState(t *testing.T) {
	r := newRig(t)
	must(t, os.Remove(r.object))
	_, err := r.drill(t, b64(r.master), 2)
	if err == nil || !strings.Contains(err.Error(), "holds no state") {
		t.Fatalf("want an absent state to fail the drill, got %v", err)
	}
}

// TestMainRunsTheDrillThroughEveryPart runs Main with the test binary as
// OpenBao and as OpenTofu: the OpenTofu folder names the scratch OpenBao,
// whose key the backup restored, and the token the drill wrote.
func TestMainRunsTheDrillThroughEveryPart(t *testing.T) {
	backup, creds := inputs(t, b64(key32(t)))
	ev, err := Main(context.Background(), []string{"--key-backup", backup, "--bucket", bucket, "--endpoint", "http://127.0.0.1:1",
		"--bucket-credentials", creds, "--expect-resources", "2", "--bao", self(t), "--tofu", self(t)}, io.Discard)
	if err != nil {
		t.Fatalf("drill: %v (evidence %q)", err, ev)
	}
	for _, want := range []string{"answers on 127.0.0.1:", "restored as the transit key tofu-state", "lineage wiring-lineage, 2 resources", "matches the recorded 2"} {
		if !strings.Contains(strings.Join(ev, "\n"), want) {
			t.Errorf("the evidence %q lacks %q", ev, want)
		}
	}
	stopped(t, ev)
}

func TestMainNeedsEveryInput(t *testing.T) {
	full := []string{"--key-backup", "b", "--bucket", "s", "--endpoint", "e", "--bucket-credentials", "c", "--expect-resources", "1"}
	for i := 0; i < len(full); i += 2 {
		args := append(append([]string{}, full[:i]...), full[i+2:]...)
		if _, err := Main(context.Background(), args, io.Discard); err == nil || !strings.Contains(err.Error(), full[i]+" is required") {
			t.Errorf("without %s: %v", full[i], err)
		}
	}
	if _, err := Main(context.Background(), append(full, "extra"), io.Discard); err == nil || err.Error() != usage {
		t.Errorf("with an extra argument: %v", err)
	}
}

// callerFolder is the folder a person runs the drill from, made the working
// folder of the test: the key backup, the bucket's key pair, the OpenTofu
// CLI configuration, and bin, where bao, tofu, drill-bao and drill-tofu are
// the test binary; bin is first on PATH. It returns the folder as
// os.Getwd names it.
func callerFolder(t *testing.T) string {
	t.Helper()
	backup, _ := inputs(t, b64(key32(t)))
	dir := filepath.Dir(backup)
	must(t, os.WriteFile(filepath.Join(dir, "mirror.tfrc"), []byte("provider_installation {\n  direct {}\n}\n"), 0o600))
	bin := filepath.Join(dir, "bin")
	must(t, os.MkdirAll(bin, 0o700))
	for _, name := range []string{"bao", "tofu", "drill-bao", "drill-tofu"} {
		must(t, os.Symlink(self(t), filepath.Join(bin, name)))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(dir)
	wd, err := os.Getwd()
	must(t, err)
	return wd
}

// TestMainReadsEveryPathAgainstTheCallersFolder runs Main from the caller's
// folder with relative paths: OpenBao and OpenTofu run in the drill's own
// folder, yet every path means the caller's file, and a program named
// without a separator is found on PATH.
func TestMainReadsEveryPathAgainstTheCallersFolder(t *testing.T) {
	for _, tc := range []struct{ name, bao, tofu string }{
		{"relative programs", "bin/bao", "./bin/tofu"},
		{"programs on PATH", "drill-bao", "drill-tofu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := callerFolder(t)
			ev, err := Main(context.Background(), []string{"--key-backup", "tofu-state.backup", "--bucket", bucket, "--endpoint", "http://127.0.0.1:1",
				"--bucket-credentials", "creds", "--tofu-cli-config", "mirror.tfrc", "--expect-resources", "2", "--bao", tc.bao, "--tofu", tc.tofu}, io.Discard)
			if err != nil {
				t.Fatalf("drill: %v (evidence %q)", err, ev)
			}
			want := filepath.Join(caller, "mirror.tfrc")
			if seen, err := os.ReadFile(filepath.Clean(want + ".seen")); err != nil || string(seen) != want {
				t.Errorf("OpenTofu was given the CLI configuration %q (%v), want %s", seen, err, want)
			}
			stopped(t, ev)
		})
	}
}

// TestMainRefusesAPathThatIsNotThere gives, for each path flag of the
// table, a path that is not there: Main names the flag and the path of the
// caller's folder, and makes no work folder and starts nothing.
func TestMainRefusesAPathThatIsNotThere(t *testing.T) {
	caller := callerFolder(t)
	good := map[string]string{"key-backup": "tofu-state.backup", "bucket-credentials": "creds", "tofu-cli-config": "mirror.tfrc", "bao": "bin/bao", "tofu": "drill-tofu"}
	tested := 0
	for _, f := range stringFlags(&config{}) {
		if f.names == text {
			continue
		}
		if _, ok := good[f.name]; !ok {
			t.Fatalf("--%s names a path, and the test gives it no value", f.name)
		}
		tested++
		missing := "missing"
		if f.names == program {
			missing = "./missing"
		}
		args := []string{"--bucket", bucket, "--endpoint", "http://127.0.0.1:1", "--expect-resources", "2"}
		for name, v := range good {
			if name == f.name {
				v = missing
			}
			args = append(args, "--"+name, v)
		}
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		ev, err := Main(context.Background(), args, io.Discard)
		want := "--" + f.name + ": stat " + filepath.Join(caller, "missing") + ": "
		if err == nil || !strings.HasPrefix(err.Error(), want) || ev != nil {
			t.Errorf("a missing --%s: want %q, got %v (evidence %q)", f.name, want, err, ev)
		}
		if made, err := os.ReadDir(tmp); err != nil || len(made) != 0 {
			t.Errorf("a missing --%s made %v (%v)", f.name, made, err)
		}
	}
	if tested != len(good) {
		t.Errorf("the table names %d path flags, want %d", tested, len(good))
	}
}

// fakeRunner is OpenTofu whose state pull prints pull and whose init exits
// with initCode, printing initErr when it is set.
type fakeRunner struct {
	pull     string
	initCode int
	initErr  string
}

func (f fakeRunner) run(_ context.Context, _ string, args ...string) ([]byte, []byte, int, error) {
	if args[0] == "state" {
		return []byte(f.pull), nil, 0, nil
	}
	if f.initErr != "" {
		return nil, []byte(f.initErr), f.initCode, nil
	}
	return nil, []byte("Error: the backend did not initialise"), f.initCode, nil
}

// TestDrillNamesABackupThatDoesNotOpenTheState: OpenTofu's word that the
// state did not decrypt, wrapped over lines and boxed, fails the drill with
// an error of its own; the drill stops its OpenBao and removes its folder.
func TestDrillNamesABackupThatDoesNotOpenTheState(t *testing.T) {
	for name, stderr := range map[string]string{
		"the key provider": "╷\n│ Error: Error refreshing state\n│\n│ Unable to fetch encryption key data; key_provider.openbao.sovereign\n│ failed with error: failed to decrypt ciphertext (check if the configuration\n│ valid and OpenBao server accessible)\n╵\n",
		"every method":     "Error: decryption failed for all provided methods:\nattempted decryption failed for state\n",
	} {
		t.Run(name, func(t *testing.T) {
			var work string
			d := realDeps(fakeRunner{initCode: 1, initErr: stderr})
			d.start = func(bin, dir, addr, token string) (*child, error) {
				work = dir
				return startBao(bin, dir, addr, token)
			}
			file, creds := inputs(t, b64(key32(t)))
			ev, err := run(context.Background(), config{backup: file, bucket: bucket, endpoint: "http://127.0.0.1:1", creds: creds, key: stateKey,
				bao: self(t), expect: 2}, d)
			if err == nil || !strings.Contains(err.Error(), "the key backup does not open the state at s3://"+bucket+"/"+stateKey+": tofu init -input=false: exit 1") {
				t.Fatalf("want the backup named as the one that does not open the state, got %v", err)
			}
			stopped(t, ev)
			if _, err := os.Stat(work); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the drill left its folder %s: %v", work, err)
			}
		})
	}
}

func TestDrillStopsWhenInitFails(t *testing.T) {
	ev, err := unit(t, b64(key32(t)), 2, realDeps(fakeRunner{pull: `{"serial":3,"lineage":"l","resources":[{},{}]}`, initCode: 1}))
	if err == nil || !strings.Contains(err.Error(), "tofu init -input=false: exit 1") || !strings.Contains(err.Error(), "did not initialise") {
		t.Fatalf("want the failed init, got %v", err)
	}
	stopped(t, ev)
}

func unit(t *testing.T, backup string, expect int, d deps) ([]string, error) {
	t.Helper()
	file, creds := inputs(t, backup)
	return run(context.Background(), config{backup: file, bucket: bucket, endpoint: "http://127.0.0.1:1", creds: creds, key: stateKey,
		bao: self(t), expect: expect}, d)
}

func realDeps(r runner) deps {
	return deps{start: startBao, tofu: r, client: http.DefaultClient, pause: sleep, listen: loopback}
}

func TestDrillComparesThePulledState(t *testing.T) {
	two := `{"serial":3,"lineage":"l","resources":[{},{}]}`
	for _, c := range []struct {
		name, pull string
		expect     int
		want       string
	}{
		{"match", two, 2, ""},
		{"more recorded", two, 3, "holds 2 resources, the cutover recorded 3"},
		{"fewer recorded", two, 1, "holds 2 resources, the cutover recorded 1"},
		{"empty", " \n", 2, "holds no state"},
		{"empty document", `{"version":4}`, 0, "holds no state"},
		{"not JSON", "garbage", 2, "did not open to a state document"},
		{"a field of another type", `{"serial":"three","lineage":"l","resources":[]}`, 0, "did not open to a state document"},
		{"no lineage", `{"serial":3,"resources":[{},{}]}`, 2, "did not open to a state document"},
		{"no resources", `{"serial":3,"lineage":"l"}`, 2, "did not open to a state document"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev, err := unit(t, b64(key32(t)), c.expect, realDeps(fakeRunner{pull: c.pull}))
			if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			stopped(t, ev)
		})
	}
}

func TestDrillFailsOnABackupOpenBaoRefuses(t *testing.T) {
	ev, err := unit(t, "bm90LWEta2V5", 0, realDeps(fakeRunner{}))
	if err == nil || !strings.Contains(err.Error(), "restore the key backup: OpenBao answered 400") || strings.Contains(err.Error(), "bm90LWEta2V5") {
		t.Fatalf("want a refused restore without the backup in the error, got %v", err)
	}
	stopped(t, ev)
}

func TestDrillFailsOnAnEmptyOrMissingInput(t *testing.T) {
	file, creds := inputs(t, "")
	for name, cfg := range map[string]config{
		"empty backup":   {backup: file, creds: creds},
		"missing backup": {backup: file + ".none", creds: creds},
		"missing creds":  {backup: inputsBackup(t), creds: creds + ".none"},
	} {
		if _, err := run(context.Background(), cfg, deps{}); err == nil {
			t.Errorf("%s: the drill ran", name)
		}
	}
}

func inputsBackup(t *testing.T) string {
	file, _ := inputs(t, b64(key32(t)))
	return file
}

func TestDrillFailsWhenOpenBaoDoesNotStart(t *testing.T) {
	file, creds := inputs(t, b64(key32(t)))
	_, err := run(context.Background(), config{backup: file, creds: creds, bao: filepath.Join(t.TempDir(), "no-bao")}, realDeps(fakeRunner{}))
	if err == nil || !strings.Contains(err.Error(), "start the scratch OpenBao") {
		t.Fatalf("want a failed start, got %v", err)
	}
}

// TestDrillStopsAskingAnOpenBaoThatNeverAnswers counts the probes with an
// injected pause: no real time passes.
func TestDrillStopsAskingAnOpenBaoThatNeverAnswers(t *testing.T) {
	file, creds := inputs(t, b64(key32(t)))
	pauses, killed := 0, false
	d := deps{client: http.DefaultClient, listen: func() (string, error) { return "127.0.0.1:1", nil },
		pause: func(context.Context) error { pauses++; return nil },
		start: func(_, dir, _, _ string) (*child, error) {
			return &child{done: make(chan struct{}), kill: func() { killed = true }, log: filepath.Join(dir, "none")}, nil
		}}
	_, err := run(context.Background(), config{backup: file, creds: creds}, d)
	if err == nil || !strings.Contains(err.Error(), "did not answer") || pauses != probes-1 || !killed {
		t.Fatalf("want %d probes and a killed child, got %v after %d pauses (killed %v)", probes, err, pauses, killed)
	}
}

// TestDrillReportsAnOpenBaoThatEnded: the error carries the child's last
// lines without the root token.
func TestDrillReportsAnOpenBaoThatEnded(t *testing.T) {
	file, creds := inputs(t, b64(key32(t)))
	var token string
	d := deps{client: http.DefaultClient, listen: func() (string, error) { return "127.0.0.1:1", nil },
		pause: func(context.Context) error { t.Fatal("paused after the child ended"); return nil },
		start: func(_, dir, _, tok string) (*child, error) {
			token = tok
			log := filepath.Join(dir, "openbao.log")
			must(t, os.WriteFile(log, []byte("Root Token: "+tok+"\nError: listen tcp: address in use\n"), 0o600))
			done := make(chan struct{})
			close(done)
			return &child{done: done, kill: func() {}, log: log}, nil
		}}
	_, err := run(context.Background(), config{backup: file, creds: creds}, d)
	if err == nil || !strings.Contains(err.Error(), "ended before it answered") || !strings.Contains(err.Error(), "address in use") || strings.Contains(err.Error(), token) {
		t.Fatalf("want the end of the output without the token, got %v", err)
	}
}

// TestDrillStartsAgainWhenItsPortWasTaken: a scratch OpenBao that ended
// because another process took its port between the choice and its listen is
// started again on another port, a bounded number of times; an end for another
// reason is not.
func TestDrillStartsAgainWhenItsPortWasTaken(t *testing.T) {
	const taken = "Error initializing listener of type tcp: listen tcp 127.0.0.1:1: bind: address already in use\n"
	for _, tc := range []struct {
		name string
		logs []string
		want string
	}{
		{"taken once", []string{taken, "Error: no such flag\n"}, "no such flag"},
		{"taken every time", []string{taken, taken, taken, taken, taken, "one start too many\n"}, "address already in use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, creds := inputs(t, b64(key32(t)))
			asked, starts := 0, 0
			d := deps{client: http.DefaultClient,
				listen: func() (string, error) { asked++; return fmt.Sprintf("127.0.0.1:%d", asked), nil },
				pause:  func(context.Context) error { t.Fatal("paused after the child ended"); return nil },
				start: func(_, dir, addr, _ string) (*child, error) {
					if addr != fmt.Sprintf("127.0.0.1:%d", asked) || starts >= len(tc.logs) {
						t.Fatalf("start %d on %s", starts+1, addr)
					}
					log := filepath.Join(dir, "openbao.log")
					must(t, os.WriteFile(log, []byte(tc.logs[starts]), 0o600))
					starts++
					done := make(chan struct{})
					close(done)
					return &child{done: done, kill: func() {}, log: log}, nil
				}}
			_, err := run(context.Background(), config{backup: file, creds: creds}, d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
			if want := min(len(tc.logs), ports); starts != want || asked != want {
				t.Errorf("%d starts on %d ports, want %d", starts, asked, want)
			}
		})
	}
}

// TestDrillStartsTheRealProcessAgainOnAFreePort: the process the drill starts
// ends on an address another server holds, and the drill opens the state with
// the one it starts next, on a free address. The holder answers, so a probe
// that reaches it before the process has ended does not wait on it.
func TestDrillStartsTheRealProcessAgainOnAFreePort(t *testing.T) {
	holder := httptest.NewServer(http.NotFoundHandler())
	defer holder.Close()
	d := realDeps(fakeRunner{pull: `{"serial":3,"lineage":"l","resources":[{},{}]}`})
	var given []string
	d.listen = func() (string, error) {
		addr := holder.Listener.Addr().String()
		if len(given) > 0 {
			var err error
			if addr, err = loopback(); err != nil {
				return "", err
			}
		}
		given = append(given, addr)
		return addr, nil
	}
	ev, err := unit(t, b64(key32(t)), 2, d)
	if err != nil {
		t.Fatalf("after %d starts, on %v: %v", len(given), given, err)
	}
	if len(given) < 2 || !strings.Contains(strings.Join(ev, "\n"), "answers on "+given[len(given)-1]+" after") {
		t.Errorf("want an answer on the address given after the held one, got %v and %v", given, ev)
	}
	stopped(t, ev)
}
