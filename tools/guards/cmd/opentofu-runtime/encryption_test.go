package main

// What the state encryption of the provider pod does (CLD-171): the
// TF_ENCRYPTION of the manifest, run by OpenTofu against a stand-in OpenBao
// that serves the two transit calls of the key provider openbao (data key and
// decrypt) and refuses every other token. Each case is one claim of the
// manifest's comment:
//
//	(i)   a new state is ciphertext, and a plan file too;
//	(ii)  the encryption is enforced, with no fallback (SOV-450): an
//	      unencrypted state, or a plan file written without the encryption,
//	      is refused, and nothing is written over the state;
//	(iii) a module that names the unencrypted method as its own state and plan
//	      method still writes ciphertext;
//	(iv)  with the token file absent, or its token refused, every run fails
//	      and writes nothing; once the file holds a good token the same run
//	      succeeds, with no other step.
//
// The configuration is the manifest's, with two strings replaced: the address
// of OpenBao by the stand-in's, and the token file by a file of the test. A
// replaced string that is not in the configuration exactly once fails the
// test. The state is in the local back end of a folder of the test: the s3
// back end of the ClusterProviderConfig cloud is judged by gate check CLD-G05.
//
// It needs OpenTofu (TOFU, else the tofu-bin in TOFU_CLI_PATH, else tofu on
// PATH; the provider pod runs 1.10). It
// skips without it, unless OPENTOFU_RUNTIME_TOOLS=required.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	baoAddress = "${OPENBAO_CLIENT_ADDRESS}"      // from the ConfigMap openbao-client-vars (SEC-330)
	baoToken   = "s.the-token-of-role-tofu-state" //nolint:gosec // G101: the stand-in OpenBao's made-up token
	stateKey   = "tofu-state"
	marker     = "cld-171-plaintext-marker"
	// keyMeta is where the state's meta holds the wrapped data key: the
	// address of the key provider, fixed for good (spike CLD-050, E13).
	keyMeta = "key_provider.openbao.sovereign"
)

// stubBao answers the key provider openbao of OpenTofu: a data key and its
// decryption, for the transit key stateKey and the token baoToken only.
type stubBao struct {
	mu       sync.Mutex
	keys     map[string][]byte // wrapped => data key
	refused  int
	datakeys int
}

// counts reads the two counters under the lock the handler writes them
// under: the handler runs on a goroutine of the server, and the tofu process
// in between orders nothing the race detector can see.
func (b *stubBao) counts() (refused, datakeys int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refused, b.datakeys
}

func (b *stubBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("X-Vault-Token") != baoToken {
		b.refused++
		answer(http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch r.URL.Path {
	case "/v1/transit/datakey/plaintext/" + stateKey:
		key, id := make([]byte, 32), make([]byte, 12)
		_, _ = rand.Read(key)
		_, _ = rand.Read(id)
		wrapped := "vault:v1:" + base64.StdEncoding.EncodeToString(id)
		b.keys[wrapped] = key
		b.datakeys++
		answer(http.StatusOK, map[string]any{"data": map[string]any{"plaintext": base64.StdEncoding.EncodeToString(key), "ciphertext": wrapped}})
	case "/v1/transit/decrypt/" + stateKey:
		c, _ := in["ciphertext"].(string)
		key, ok := b.keys[c]
		if !ok {
			answer(http.StatusBadRequest, map[string]any{"errors": []string{"invalid ciphertext"}})
			return
		}
		answer(http.StatusOK, map[string]any{"data": map[string]any{"plaintext": base64.StdEncoding.EncodeToString(key)}})
	default:
		answer(http.StatusNotFound, map[string]any{"errors": []string{}})
	}
}

// encryptionRig is one OpenTofu with the manifest's configuration pointed at
// a stand-in OpenBao and a token file of the test.
type encryptionRig struct {
	tofu, home, token, config string
	bao                       *stubBao
}

func newEncryptionRig(t *testing.T) *encryptionRig {
	t.Helper()
	tofu := os.Getenv("TOFU")
	// The action opentofu/setup-opentofu (the acceptance job's) installs as
	// tofu a Node wrapper that finds the binary through TOFU_CLI_PATH, which
	// the runs below do not pass, and reports exit code 2 as 0: the test runs
	// the binary it wraps, tofu-bin of that folder.
	if dir := os.Getenv("TOFU_CLI_PATH"); tofu == "" && dir != "" {
		if p, err := exec.LookPath(filepath.Join(dir, "tofu-bin")); err == nil {
			tofu = p
		}
	}
	if tofu == "" {
		if p, err := exec.LookPath("tofu"); err == nil {
			tofu = p
		}
	}
	if tofu == "" {
		if os.Getenv("OPENTOFU_RUNTIME_TOOLS") == "required" {
			t.Fatal("tofu is not on PATH and TOFU is empty, and OPENTOFU_RUNTIME_TOOLS=required")
		}
		t.Skip("tofu is not on PATH (set TOFU, or OPENTOFU_RUNTIME_TOOLS=required to fail)")
	}
	s, findings := read(tree(t))
	if findings == nil {
		findings = checkEncryption(s)
	}
	if len(findings) > 0 {
		t.Fatalf("the manifest's state encryption is not wired: %q", findings)
	}
	bao := &stubBao{keys: map[string][]byte{}}
	srv := httptest.NewServer(bao)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	rig := &encryptionRig{tofu: tofu, home: home, token: filepath.Join(home, "token"), bao: bao}
	file := tokenFile.FindStringSubmatch(s.encryption)[1]
	rig.config = change(t, change(t, s.encryption, baoAddress, srv.URL), `file("`+file+`")`, `file("`+rig.token+`")`)
	if err := os.WriteFile(filepath.Join(home, "tofurc"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return rig
}

// workspace is a folder with one terraform_data resource whose input is the
// variable marker, initialised without the encryption.
func (r *encryptionRig) workspace(t *testing.T, extra string) string {
	t.Helper()
	dir := t.TempDir()
	mod := "variable \"marker\" {\n  type = string\n}\n\nresource \"terraform_data\" \"unit\" {\n  input = var.marker\n}\n" + extra
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := r.run(t, dir, false, "init", "-input=false"); code != 0 {
		t.Fatalf("tofu init exits %d:\n%s", code, out)
	}
	return dir
}

// run runs tofu in dir, with the manifest's TF_ENCRYPTION when encrypted.
func (r *encryptionRig) run(t *testing.T, dir string, encrypted bool, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.tofu, append(args, "-no-color")...) // #nosec G204 -- the OpenTofu binary the test is given
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.home, "TF_CLI_CONFIG_FILE=" + filepath.Join(r.home, "tofurc"),
		"TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1", "TF_DATA_DIR=" + filepath.Join(dir, ".terraform")}
	if encrypted {
		cmd.Env = append(cmd.Env, "TF_ENCRYPTION="+r.config)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), out.String()
	}
	if err != nil {
		t.Fatalf("tofu %v did not run: %v", args, err)
	}
	return 0, out.String()
}

func (r *encryptionRig) apply(t *testing.T, dir string, encrypted bool, m string) (int, string) {
	t.Helper()
	return r.run(t, dir, encrypted, "apply", "-input=false", "-auto-approve", "-var", "marker="+m)
}

func (r *encryptionRig) writeToken(t *testing.T, token string) {
	t.Helper()
	if err := os.WriteFile(r.token, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readState(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate")) // #nosec G304 -- a file of the test's folder
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return b
}

// ciphertext fails unless the state of dir is OpenTofu's encrypted form with
// the data key wrapped under keyMeta, and holds neither resources nor any
// marker in the clear.
func ciphertext(t *testing.T, what string, b []byte, markers ...string) {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%s is not JSON (%v): %.200s", what, err, b)
	}
	var meta map[string]json.RawMessage
	_ = json.Unmarshal(doc["meta"], &meta)
	if _, ok := doc["encrypted_data"]; !ok || doc["resources"] != nil || meta[keyMeta] == nil {
		t.Errorf("%s is not ciphertext of the key provider %s: keys %v", what, keyMeta, keysOf(doc))
	}
	for _, m := range append(markers, marker) {
		if bytes.Contains(b, []byte(m)) {
			t.Errorf("%s holds %q in the clear", what, m)
		}
	}
}

func keysOf[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func plainState(t *testing.T, b []byte, m string) {
	t.Helper()
	if !bytes.Contains(b, []byte(`"resources"`)) || !bytes.Contains(b, []byte(m)) {
		t.Fatalf("the state written without the encryption is not the plain state with %q: %.200s", m, b)
	}
}

func TestEncryptionNewStateIsCiphertext(t *testing.T) {
	r := newEncryptionRig(t)
	r.writeToken(t, baoToken)
	dir := r.workspace(t, "")
	if code, out := r.apply(t, dir, true, marker+"-1"); code != 0 {
		t.Fatalf("apply exits %d:\n%s", code, out)
	}
	ciphertext(t, "the new state", readState(t, dir), marker+"-1")
	if code, out := r.run(t, dir, true, "plan", "-input=false", "-detailed-exitcode", "-var", "marker="+marker+"-1"); code != 0 {
		t.Errorf("plan over the encrypted state exits %d, want 0 (read back, no change):\n%s", code, out)
	}
	if code, out := r.run(t, dir, true, "plan", "-input=false", "-out=change.tfplan", "-var", "marker="+marker+"-2"); code != 0 {
		t.Fatalf("plan -out exits %d:\n%s", code, out)
	}
	plan, err := os.ReadFile(filepath.Join(dir, "change.tfplan")) // #nosec G304 -- a file of the test's folder
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(plan, []byte("PK")) || bytes.Contains(plan, []byte(marker)) {
		t.Errorf("the plan file is a plain plan (%d bytes, prefix %q)", len(plan), plan[:min(len(plan), 2)])
	}
	if code, _ := r.run(t, dir, false, "show", "change.tfplan"); code == 0 {
		t.Error("the plan file is read without the encryption")
	}
}

func TestEncryptionRefusesAnUnencryptedState(t *testing.T) {
	r := newEncryptionRig(t)
	r.writeToken(t, baoToken)
	for _, c := range []struct {
		name string
		args []string
	}{
		{"plan over the state", []string{"plan", "-input=false", "-var", "marker=" + marker + "-0"}},
		{"apply over the state", []string{"apply", "-input=false", "-auto-approve", "-var", "marker=" + marker + "-1"}},
		{"apply of a plain plan file", []string{"apply", "-input=false", "plain.tfplan"}},
		{"show of a plain plan file", []string{"show", "plain.tfplan"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := r.workspace(t, "")
			if code, out := r.apply(t, dir, false, marker+"-0"); code != 0 {
				t.Fatalf("the plain apply exits %d:\n%s", code, out)
			}
			if code, out := r.run(t, dir, false, "plan", "-input=false", "-out=plain.tfplan", "-var", "marker="+marker+"-1"); code != 0 {
				t.Fatalf("the plain plan -out exits %d:\n%s", code, out)
			}
			before := readState(t, dir)
			plainState(t, before, marker+"-0")
			code, out := r.run(t, dir, true, c.args...)
			if code == 0 {
				t.Fatalf("exits 0 with the encryption, want a refusal:\n%s", out)
			}
			if !strings.Contains(out, "unencrypted") {
				t.Errorf("fails, but not on the unencrypted payload:\n%s", out)
			}
			if s := readState(t, dir); !bytes.Equal(s, before) {
				t.Errorf("the unencrypted state was written: %.200s", s)
			}
		})
	}
}

func TestEncryptionAModuleCannotOptOut(t *testing.T) {
	r := newEncryptionRig(t)
	r.writeToken(t, baoToken)
	optOut := "\nterraform {\n  encryption {\n    method \"unencrypted\" \"plain\" {}\n    state {\n      method = method.unencrypted.plain\n    }\n    plan {\n      method = method.unencrypted.plain\n    }\n  }\n}\n"
	dir := r.workspace(t, optOut)
	if code, out := r.apply(t, dir, true, marker+"-1"); code != 0 {
		t.Fatalf("apply exits %d:\n%s", code, out)
	}
	ciphertext(t, "the state of a module with an unencrypted method of its own", readState(t, dir), marker+"-1")
}

func TestEncryptionFailsClosedAndRecovers(t *testing.T) {
	r := newEncryptionRig(t)
	fresh := r.workspace(t, "")
	existing := r.workspace(t, "")
	r.writeToken(t, baoToken)
	if code, out := r.apply(t, existing, true, marker+"-0"); code != 0 {
		t.Fatalf("the first apply exits %d:\n%s", code, out)
	}
	before := readState(t, existing)
	ciphertext(t, "the state of the existing Workspace", before, marker+"-0")
	_, datakeys := r.bao.counts()
	for _, c := range []struct {
		name, token string
		absent      bool
	}{{"the token file absent", "", true}, {"the token refused", "s.not-a-token-of-the-role", false}} {
		if c.absent {
			_ = os.Remove(r.token)
		} else {
			r.writeToken(t, c.token)
		}
		refused, _ := r.bao.counts()
		for _, dir := range []string{fresh, existing} {
			if code, out := r.apply(t, dir, true, marker+"-1"); code == 0 {
				t.Errorf("%s: apply exits 0:\n%s", c.name, out)
			}
		}
		if s := readState(t, fresh); len(s) != 0 {
			t.Errorf("%s: a new Workspace has a state: %.200s", c.name, s)
		}
		if s := readState(t, existing); !bytes.Equal(s, before) {
			t.Errorf("%s: the existing state was written: %.200s", c.name, s)
		}
		if now, _ := r.bao.counts(); !c.absent && now == refused {
			t.Errorf("%s: OpenBao saw no refused request; the run failed for another reason", c.name)
		}
	}
	if _, now := r.bao.counts(); now != datakeys {
		t.Errorf("OpenBao gave %d data keys while the token was absent or refused", now-datakeys)
	}
	r.writeToken(t, baoToken)
	for _, dir := range []string{fresh, existing} {
		if code, out := r.apply(t, dir, true, marker+"-1"); code != 0 {
			t.Fatalf("once the token file holds a good token, the same apply exits %d:\n%s", code, out)
		}
		ciphertext(t, "the state after the token file appeared", readState(t, dir), marker+"-0", marker+"-1")
	}
}
