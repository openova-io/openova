package pivot

// The tests of this file run ownership-pivot with the real OpenTofu and git
// against a stand-in OpenBao and a local back end in place of the bucket.
// Without both programs they skip, unless OPENTOFU_RUNTIME_TOOLS=required.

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
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releasebuild"
)

const (
	saJWT       = "eyJ.fixture-service-account-token.of-audience-openbao" //nolint:gosec // G101: a made-up token of the tests
	stateMarker = "pivot-plaintext-marker"
)

// stubBao is the Sovereign's OpenBao: the login of role sovereign-ops with
// the fixture service account token, KV version 2 below secret/, and the
// transit key tofu-state, whose data keys it wraps with AES-GCM under master.
type stubBao struct {
	mu        sync.Mutex
	master    []byte
	kv        map[string]map[string]interface{}
	noTransit bool
	logins    int
}

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	must(t, err)
	return k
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
		return nil, errors.New("short ciphertext")
	}
	return g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], nil)
}

// unwrap opens a data key the transit key wrapped: vault:v1: and the base64
// of the sealed key.
func unwrap(master []byte, wrapped string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(wrapped, "vault:v1:"))
	if err != nil {
		return nil, err
	}
	return open(master, raw)
}

func (b *stubBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(code int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	denied := map[string]interface{}{"errors": []string{"permission denied"}}
	var in map[string]interface{}
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch path := r.URL.Path; {
	case path == "/v1/auth/kubernetes/login" && in["role"] == "sovereign-ops" && in["jwt"] == saJWT:
		b.logins++
		answer(http.StatusOK, map[string]interface{}{"auth": map[string]interface{}{"client_token": baoTokenFix}})
	case r.Header.Get("X-Vault-Token") != baoTokenFix:
		answer(http.StatusForbidden, denied)
	case strings.HasPrefix(path, "/v1/secret/data/") && r.Method == http.MethodGet:
		if v, ok := b.kv[strings.TrimPrefix(path, "/v1/secret/data/")]; ok {
			answer(http.StatusOK, map[string]interface{}{"data": map[string]interface{}{"data": v}})
		} else {
			answer(http.StatusNotFound, map[string]interface{}{"errors": []string{}})
		}
	case strings.HasPrefix(path, "/v1/secret/data/"):
		b.kv[strings.TrimPrefix(path, "/v1/secret/data/")], _ = in["data"].(map[string]interface{})
		answer(http.StatusOK, map[string]interface{}{"data": map[string]interface{}{"version": 1}})
	case b.noTransit:
		answer(http.StatusForbidden, denied)
	case path == "/v1/transit/datakey/plaintext/"+transitKey:
		dk := make([]byte, 32)
		_, _ = rand.Read(dk)
		answer(http.StatusOK, map[string]interface{}{"data": map[string]interface{}{"plaintext": base64.StdEncoding.EncodeToString(dk),
			"ciphertext": "vault:v1:" + base64.StdEncoding.EncodeToString(seal(b.master, dk))}})
	case path == "/v1/transit/decrypt/"+transitKey:
		c, _ := in["ciphertext"].(string)
		if dk, err := unwrap(b.master, c); err == nil {
			answer(http.StatusOK, map[string]interface{}{"data": map[string]interface{}{"plaintext": base64.StdEncoding.EncodeToString(dk)}})
		} else {
			answer(http.StatusBadRequest, map[string]interface{}{"errors": []string{"cipher: message authentication failed"}})
		}
	default:
		answer(http.StatusNotFound, map[string]interface{}{"errors": []string{}})
	}
}

// realRig is one Sovereign of the real tests: the world's cluster, a stand-in
// OpenBao, a pack repository with one tag per case, and a local file as the
// bucket.
type realRig struct {
	w            *world
	bao          *stubBao
	tofu, tofurc string
	bucket, repo string
	bootstrap    []byte
	jwt          string
	plan         []byte // the last plan file tofu show read
}

// findTofu is TOFU, else the tofu-bin in TOFU_CLI_PATH, else tofu on PATH:
// the action opentofu/setup-opentofu installs as tofu a Node wrapper that
// reports exit code 2 as 0, and the test runs the binary it wraps.
func findTofu(t *testing.T) string {
	t.Helper()
	tofu := os.Getenv("TOFU")
	if d := os.Getenv("TOFU_CLI_PATH"); tofu == "" && d != "" {
		tofu, _ = exec.LookPath(filepath.Join(d, "tofu-bin"))
	}
	if tofu == "" {
		tofu, _ = exec.LookPath("tofu")
	}
	_, gerr := exec.LookPath("git")
	if tofu == "" || gerr != nil {
		if os.Getenv("OPENTOFU_RUNTIME_TOOLS") == "required" {
			t.Fatal("tofu or git is not on PATH, and OPENTOFU_RUNTIME_TOOLS=required")
		}
		t.Skip("tofu or git is not on PATH (set TOFU, or OPENTOFU_RUNTIME_TOOLS=required to fail)")
	}
	return tofu
}

// packModule is the source of the pack's module at v1.4.0, the bootstrap run's,
// which reads a file of its sibling folder _shared as the packs do; each other
// tag of packTags changes it in one way. The pack repository holds each as the
// release builder packs it, and nothing beside the pack, as pack-push writes it.
const packModule = `variable "huawei_access_key" { sensitive = true }
variable "huawei_secret_key" { sensitive = true }
variable "huawei_project_id" {}
variable "dynadot_key" { sensitive = true }
variable "regions" {}
locals { shared = trimspace(file("${path.module}/../_shared/marker.txt")) }
resource "terraform_data" "network" { input = local.shared }
resource "terraform_data" "nodes" {
  input            = "three"
  triggers_replace = ["generation-1"]
}
resource "terraform_data" "address" { input = "a" }
`

var packTags = []struct{ tag, from, to string }{
	{"v1.4.0", "", ""},
	{"in-place", "input = local.shared", `input = "${local.shared}-wider"`},
	{"destroy", `resource "terraform_data" "address" { input = "a" }`, ""},
	{"replace", "generation-1", "generation-2"},
	{"create", `"address" { input = "a" }`, `"address" { input = "a" }` + "\n" + `resource "terraform_data" "extra" { input = "b" }`},
	{"broken", `"three"`, "var.no_such_variable"},
	{"provider", "locals {", "terraform {\n  required_providers {\n    random = { source = \"hashicorp/random\" }\n  }\n}\nlocals {"},
}

func runProgram(t *testing.T, dir string, env []string, bin string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- git or tofu with the test's arguments
	cmd.Dir, cmd.Env = dir, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", bin, args, err, out)
	}
}

func newRealRig(t *testing.T) *realRig {
	t.Helper()
	root := t.TempDir()
	r := &realRig{tofu: findTofu(t), tofurc: filepath.Join(root, "tofurc"), bucket: filepath.Join(root, "bucket", "terraform.tfstate"),
		repo: filepath.Join(root, "pack"), jwt: filepath.Join(root, "jwt")}
	must(t, os.WriteFile(r.tofurc, nil, 0o600))
	must(t, os.WriteFile(r.jwt, []byte(saJWT+"\n"), 0o600))
	must(t, os.MkdirAll(filepath.Dir(r.bucket), 0o700))
	source, pack := filepath.Join(root, "source/infra/providers"), filepath.Join(r.repo, "infra/providers/huawei")
	must(t, os.MkdirAll(filepath.Dir(pack), 0o700))
	must(t, os.MkdirAll(filepath.Join(source, "_shared"), 0o700))
	must(t, os.WriteFile(filepath.Join(source, "_shared/marker.txt"), []byte(stateMarker+"\n"), 0o600))
	must(t, os.MkdirAll(filepath.Join(source, "huawei/workspaces"), 0o700))
	for name, body := range map[string]string{"seed.tf": "variable \"admin_seed\" {\n  sensitive = true\n}\n",
		"profile.yaml": packFile(t, "huawei", "profile.yaml"), "workspaces/base.yaml": baseFix, "workspaces/cloud-values.yaml": valuesFix} {
		must(t, os.WriteFile(filepath.Join(source, "huawei", name), []byte(body), 0o600))
	}
	// The pack repository, one commit and tag per case.
	genv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test"}
	runProgram(t, r.repo, genv, "git", "init", "-q")
	for _, p := range packTags {
		must(t, os.WriteFile(filepath.Join(source, "huawei/main.tf"), []byte(strings.Replace(packModule, p.from, p.to, 1)), 0o600))
		must(t, os.RemoveAll(pack))
		must(t, releasebuild.PackTree(filepath.Join(source, "huawei"), pack))
		runProgram(t, r.repo, genv, "git", "add", "-A")
		runProgram(t, r.repo, genv, "git", "commit", "-q", "--no-gpg-sign", "-m", p.tag)
		runProgram(t, r.repo, genv, "git", "tag", p.tag)
	}
	// The bootstrap run: the module of v1.4.0 applied with the bootstrap
	// key, its state in clear, as the custody bundle holds it.
	boot := filepath.Join(root, "bootstrap")
	runProgram(t, root, genv, "git", "clone", "-q", "--branch", "v1.4.0", r.repo, boot)
	mod := filepath.Join(boot, "infra/providers/huawei")
	must(t, os.WriteFile(filepath.Join(mod, "terraform.tfvars.json"), custodyTfvars(), 0o600))
	tenv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TF_CLI_CONFIG_FILE=" + r.tofurc, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1"}
	runProgram(t, mod, tenv, r.tofu, "init", "-input=false", "-no-color")
	runProgram(t, mod, tenv, r.tofu, "apply", "-input=false", "-auto-approve", "-no-color")
	var err error
	r.bootstrap, err = os.ReadFile(filepath.Join(mod, "terraform.tfstate")) // #nosec G304 -- the state of the test module
	must(t, err)
	if !bytes.Contains(r.bootstrap, []byte(stateMarker)) {
		t.Fatalf("the bootstrap state holds no %s in clear, so the test of the bucket proves nothing", stateMarker)
	}
	// The Sovereign.
	r.w = newWorld(t, "huawei", "supplied")
	r.w.cms["flux-system/sovereign-variables"]["GITOPS_REPO_URL"] = "file://" + r.repo
	r.w.cfg.backend = fmt.Sprintf("  backend \"local\" {\n    path = %q\n  }", r.bucket)
	r.w.cfg.cliConfig = r.tofurc
	r.bao = &stubBao{master: randomKey(t), kv: map[string]map[string]interface{}{}}
	srv := httptest.NewServer(r.bao)
	t.Cleanup(srv.Close)
	r.w.cfg.baoAddr = srv.URL
	files, _ := json.Marshal(map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString(r.bootstrap),
		"tofu.auto.tfvars.json": base64.StdEncoding.EncodeToString(custodyTfvars())})
	r.bao.kv[custodyPath] = map[string]interface{}{"deploymentId": deployment, "files": string(files)}
	r.bao.kv["catalyst/cloud/huawei/sovereign"] = map[string]interface{}{"credentials": map[string]interface{}{
		"access_key": ownKeyFix["access_key"], "secret_key": ownKeyFix["secret_key"], "project_id": ownKeyFix["project_id"]}}
	return r
}

// recorder keeps the arguments and environment of each program, for the
// world's grep, and the plan file tofu show reads.
type recorder struct {
	r     *realRig
	inner runner
}

func (c recorder) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	c.r.w.tofuArgs = append(c.r.w.tofuArgs, args)
	c.r.w.envs = append(c.r.w.envs, env)
	if args[0] == "show" {
		c.r.plan, _ = os.ReadFile(args[len(args)-1]) // #nosec G304 -- the plan file of the test run
	}
	return c.inner.run(ctx, dir, env, stdin, args...)
}

func (r *realRig) run(t *testing.T) ([]string, error) {
	t.Helper()
	return r.w.runWith(deps{cluster: r.w, identity: identityFake{r.w},
		tofu: recorder{r, execRunner{bin: r.tofu, cliConfig: r.tofurc}},
		login: func(ctx context.Context) (store, string, error) {
			return baoLogin(ctx, &http.Client{Timeout: 10 * time.Second}, r.w.cfg.baoAddr, "sovereign-ops", r.jwt)
		}, git: r.w.git, peer: r.w.peerLogin, bringUp: r.w.upRegions(&r.w.upLog)})
}

func (r *realRig) object(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(r.bucket)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return b
}

// decryptObject opens an object of the bucket with master: the data key
// wrapped in the meta of the key provider openbao.sovereign, then the
// state, sealed with AES-GCM under the data key.
func decryptObject(master, obj []byte) ([]byte, error) {
	var doc struct {
		Meta          map[string]string `json:"meta"`
		EncryptedData []byte            `json:"encrypted_data"`
	}
	var meta struct {
		Ciphertext []byte `json:"ciphertext"`
	}
	if err := json.Unmarshal(obj, &doc); err != nil {
		return nil, err
	}
	metaJSON, err := base64.StdEncoding.DecodeString(doc.Meta["key_provider.openbao.sovereign"])
	if err == nil {
		err = json.Unmarshal(metaJSON, &meta)
	}
	if err != nil {
		return nil, fmt.Errorf("the meta of the key provider %q: %w", metaJSON, err)
	}
	dk, err := unwrap(master, string(meta.Ciphertext))
	if err != nil {
		return nil, fmt.Errorf("unwrap the data key: %w", err)
	}
	return open(dk, doc.EncryptedData)
}

// TestRealStateLeavesOnlyEncrypted: the object in the bucket is ciphertext
// under a data key of the Sovereign's own transit key; it opens with that
// master key to the bootstrap state and fails with any other; a second run
// pushes nothing.
func TestRealStateLeavesOnlyEncrypted(t *testing.T) {
	r := newRealRig(t)
	_, err := r.run(t)
	must(t, err)
	obj := r.object(t)
	for _, clear := range []string{stateMarker, `"resources"`, "terraform_data"} {
		if bytes.Contains(obj, []byte(clear)) {
			t.Errorf("the object in the bucket holds %q in clear", clear)
		}
	}
	plain, err := decryptObject(r.bao.master, obj)
	if err != nil {
		t.Fatalf("the object does not open with the Sovereign's transit key: %v\n%.400s", err, obj)
	}
	got, _ := parseState(plain)
	want, _ := parseState(r.bootstrap)
	if got == nil || got.Lineage != want.Lineage || len(got.Resources) != 3 || !bytes.Contains(plain, []byte(stateMarker)) {
		t.Fatalf("the object opens to another state: %.300s", plain)
	}
	if _, err := decryptObject(randomKey(t), obj); err == nil {
		t.Fatal("the object opens with another master key")
	}
	if st := r.w.status(); r.bao.logins != 5 || st["pivot.plan-gate"] != "done" || st[keyStateLineage] != want.Lineage ||
		!strings.HasPrefix(st[keyPlanSummary], "add=0 change=0 destroy=0 revision=v1.4.0") {
		t.Fatalf("%d logins, not one per sub-step, or the status %v", r.bao.logins, st)
	}
	ev, err := r.run(t)
	must(t, err)
	if !bytes.Equal(r.object(t), obj) {
		t.Error("the second run wrote the object again")
	}
	for _, e := range ev {
		if !strings.Contains(e, ": done before; ") {
			t.Errorf("the second run did %q", e)
		}
	}
}

// TestRealNoKeyNothingPushed: when the transit key cannot be used, or the
// login is refused, the run fails and the bucket holds nothing; when the key
// is back, the run pushes ciphertext.
func TestRealNoKeyNothingPushed(t *testing.T) {
	r := newRealRig(t)
	r.bao.noTransit = true
	_, err := r.run(t)
	if err == nil || !strings.HasPrefix(err.Error(), "state-push: ") || !strings.Contains(err.Error(), "nothing is pushed in clear") || len(r.object(t)) != 0 {
		t.Fatalf("want a failed state-push and an empty bucket, got %v and %d bytes", err, len(r.object(t)))
	}
	good := r.jwt
	r.jwt = filepath.Join(t.TempDir(), "another-jwt")
	must(t, os.WriteFile(r.jwt, []byte("eyJ.another"), 0o600))
	r.bao.noTransit = false
	if _, err := r.run(t); err == nil || !strings.Contains(err.Error(), "log in to OpenBao with the service account") || len(r.object(t)) != 0 {
		t.Fatalf("want a refused login and an empty bucket, got %v and %d bytes", err, len(r.object(t)))
	}
	r.jwt = good
	_, err = r.run(t)
	must(t, err)
	if _, err := decryptObject(r.bao.master, r.object(t)); err != nil {
		t.Fatalf("the object after the key came back: %v", err)
	}
}

// driftAdded gives the plan that the real tofu made one resource changed at the
// cloud, which the module's own resources never have.
type driftAdded struct{ runner }

func (d driftAdded) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	out, e, code, err := d.runner.run(ctx, dir, env, stdin, args...)
	if args[0] == "show" {
		out = bytes.Replace(out, []byte("{"), []byte(`{"resource_drift":[{"address":"terraform_data.network","type":"terraform_data",`+
			`"change":{"actions":["update"],"before":{"input":"a"},"after":{"input":"b","id":"x"}}}],`), 1)
	}
	return out, e, code, err
}

// TestRealWatch plans the first cloud with the real tofu on the sealed state and
// reads the schema of its providers in the same folder, with a back end, an
// encryption and variables as a Sovereign has them.
func TestRealWatch(t *testing.T) {
	r := newRealRig(t)
	_, err := r.run(t)
	must(t, err)
	obj := r.object(t)
	w := watchAfterPivot(r.w)
	w.cms["catalyst-infra/sovereign-base-inputs"] = map[string]string{plainInputsKey: `{"huawei_project_id":"p","regions":[]}`}
	ev, err := watch(context.Background(), w.cfg, deps{cluster: w, leases: w, identity: identityFake{r.w},
		tofu: driftAdded{recorder{r, execRunner{bin: r.tofu, cliConfig: r.tofurc}}},
		login: func(ctx context.Context) (store, string, error) {
			return baoLogin(ctx, &http.Client{Timeout: 10 * time.Second}, w.cfg.baoAddr, "sovereign-ops", r.jwt)
		}, git: w.git, peer: w.peerLogin, now: func() time.Time { return w.now }, identityBin: "provider-identity", lookPath: w.lookPath}, "cloud-watch-1")
	must(t, err)
	got := w.want(cloudwatch.First, cloudwatch.NoChange, "")
	if stood := got.Begins[0].Stood["terraform_data.network"]; len(stood) != 1 || stood["input"] == "" {
		t.Errorf("the record does not say what stood when the watch began: %+v, %q", got, ev)
	}
	if !bytes.Equal(r.object(t), obj) {
		t.Error("the watch changed the object in the bucket")
	}
}

// TestRealPlanGate is the plan gate with real plans: the running revision
// moves to a tag of each case, and the gate plans it on the pushed state.
func TestRealPlanGate(t *testing.T) {
	r := newRealRig(t)
	_, err := r.run(t)
	must(t, err)
	obj := r.object(t)
	cases := []struct {
		tag, want string
		pass      bool
	}{
		{"in-place", "add=0 change=1 destroy=0", true},
		{"destroy", "terraform_data.address would be destroyed", false},
		{"replace", "terraform_data.nodes would be replaced", false},
		{"create", "terraform_data.extra would be created", false},
		{"broken", "the plan is not known: tofu plan -input=false exited 1", false},
		{"v1.4.0", "add=0 change=0 destroy=0", true},
	}
	for _, c := range cases {
		t.Run(c.tag, func(t *testing.T) {
			r.w.cms["flux-system/sovereign-release"]["GITOPS_REVISION"] = c.tag
			ev, err := r.run(t)
			if c.pass && (err != nil || !strings.Contains(r.w.status()[keyPlanSummary], c.want)) {
				t.Fatalf("want a pass with %q, got %v, status %v", c.want, err, r.w.status())
			}
			if !c.pass && (err == nil || !strings.HasPrefix(err.Error(), "plan-gate: refused, nothing applied") || !strings.Contains(err.Error(), c.want) ||
				r.w.status()["pivot.plan-gate"] != "") {
				t.Fatalf("want the refusal %q and no mark, got %v (%q), status %v", c.want, err, ev, r.w.status())
			}
		})
	}
	if !bytes.Equal(r.object(t), obj) {
		t.Error("a plan gate changed the object in the bucket")
	}
	// An unencrypted plan file is a zip archive; this one opens to it only
	// with the Sovereign's transit key.
	if plain, err := decryptObject(r.bao.master, r.plan); err != nil || !bytes.HasPrefix(plain, []byte("PK")) || bytes.HasPrefix(r.plan, []byte("PK")) {
		t.Errorf("the plan file is not a plan sealed under the transit key (%v): %.200q", err, r.plan)
	}
}
