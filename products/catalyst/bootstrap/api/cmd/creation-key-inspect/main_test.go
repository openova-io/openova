package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	id       = "0123456789abcdef"
	cloud    = "aws" // the pack whose cloud lists the keys of a caller
	idField  = "aws_access_key"
	secField = "aws_secret_key"
	first    = "AKIAFIRSTKEY0001"
	other    = "AKIASECONDKEY002"
)

var half, otherHalf = strings.Repeat("aB3x", 10), strings.Repeat("Zq7/", 10)

// standIn names the folder of the stand-in for provider-identity: this test
// binary, run as that program.
const standIn = "CREATION_KEY_STAND_IN"

func TestMain(m *testing.M) {
	dir := os.Getenv(standIn)
	if dir == "" {
		provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
		os.Exit(m.Run())
	}
	in, _ := io.ReadAll(os.Stdin)
	_ = os.WriteFile(filepath.Join(dir, "asked"), in, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "args"), []byte(strings.Join(os.Args[1:], " ")), 0o600)
	if raw, err := os.ReadFile(filepath.Join(dir, "exit")); err == nil { //nolint:gosec // the folder of this test
		code, _ := strconv.Atoi(string(raw))
		_, _ = os.Stdout.Write(in)
		_, _ = os.Stderr.Write(in)
		os.Exit(code)
	}
	out, _ := os.ReadFile(filepath.Join(dir, "answer")) //nolint:gosec // the folder of this test
	_, _ = os.Stdout.Write(out)
	os.Exit(0)
}

type vault struct {
	entry string
	err   error
}

func (vault) Seal(context.Context, string, []byte) error { return errors.New("read only") }
func (vault) Remove(context.Context, string) error       { return errors.New("read only") }
func (v vault) Open(_ context.Context, asked string) ([]byte, error) {
	switch {
	case v.err != nil:
		return nil, v.err
	case v.entry == "" || asked != id:
		return nil, provisioner.ErrNoKeptKeys
	}
	return []byte(v.entry), nil
}

func put(t *testing.T, path string, value any) {
	t.Helper()
	raw, ok := value.(string)
	if !ok {
		enc, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(enc)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func pair(keyID, secret string) map[string]string {
	return map[string]string{idField: keyID, secField: secret}
}

// pod is the engine's Pod after the create of one deployment: its record and
// its work folder, neither of which holds the key, and the print of the key.
type pod struct{ root string }

func newPod(t *testing.T) pod {
	t.Helper()
	p := pod{root: t.TempDir()}
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", filepath.Join(p.root, "deployments"))
	t.Setenv("CATALYST_TOFU_WORKDIR", filepath.Join(p.root, "tofu"))
	t.Setenv(standIn, p.root)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	before, dir := asker, provisioner.CloudCredentialsDir()
	asker = self
	provisioner.SetCloudCredentialsDir(filepath.Join(p.root, "operator"))
	t.Cleanup(func() { asker = before; provisioner.SetCloudCredentialsDir(dir); provisioner.SetKeyVault(vault{}) })
	p.record(t, map[string]any{"provider": cloud, "regions": []any{map[string]any{"provider": cloud}},
		"credentials": pair(provisioner.RedactedMarker, provisioner.RedactedMarker)})
	put(t, p.work("tofu.auto.tfvars.json"), map[string]any{"region": "x", "org_name": "kept"})
	p.print(t, first, half)
	put(t, filepath.Join(p.root, "answer"), `{"user":"u","keys":[{"keyId":"`+first+`","active":true,"createdAt":"2025-11-20T00:00:00Z","note":"`+half+`"},{"keyId":"`+other+`","active":false}]}`)
	p.vault(t, pair(first, half))
	return p
}

func (p pod) work(name string) string { return filepath.Join(p.root, "tofu", id, name) }

func (p pod) record(t *testing.T, request map[string]any) {
	t.Helper()
	put(t, filepath.Join(p.root, "deployments", id+".json"), map[string]any{"id": id, "request": request})
}

func (p pod) print(t *testing.T, keyID, secret string) {
	t.Helper()
	put(t, p.work("cloud-access.json"), map[string]any{"provider": cloud, "fields": map[string]string{
		idField: providers.AccessPrint(idField, keyID), secField: providers.AccessPrint(secField, secret)}})
}

func (p pod) vault(t *testing.T, credentials map[string]string) {
	t.Helper()
	if credentials == nil {
		provisioner.SetKeyVault(vault{})
		return
	}
	raw, err := json.Marshal(map[string]any{"credentials": credentials})
	if err != nil {
		t.Fatal(err)
	}
	provisioner.SetKeyVault(vault{entry: string(raw)})
}

func (p pod) operator(t *testing.T, keyID, secret string) {
	t.Helper()
	for field, value := range pair(keyID, secret) {
		put(t, filepath.Join(p.root, "operator", provisioner.CredentialFileName(cloud, "", field)), value)
	}
}

func (p pod) asked() string {
	raw, _ := os.ReadFile(filepath.Join(p.root, "asked"))
	return string(raw)
}

func (p pod) run(t *testing.T) (int, string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"--provider", cloud}, strings.NewReader(`{"deploymentId":"`+id+`"}`), &out, &errs)
	for _, secret := range []string{half, otherHalf} {
		if strings.Contains(out.String()+errs.String(), secret) {
			t.Error("a secret half leaves the program")
		}
	}
	if code != 0 && (out.Len() != 0 || strings.Count(errs.String(), "\n") != 1) {
		t.Errorf("exit %d with %d bytes of output and the error %q", code, out.Len(), errs.String())
	}
	return code, out.String(), errs.String()
}

const want = `{"signedWith":"` + first + `","keys":[{"keyId":"` + first + `","active":true},{"keyId":"` + other + `","active":false}]}` + "\n"

// TestTheKeyIsFoundWhereTheEngineKeepsIt: the secret store until the
// deployment is ready, the parent's own access after it.
func TestTheKeyIsFoundWhereTheEngineKeepsIt(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, pod){
		"the secret store": func(*testing.T, pod) {},
		"the secret store, before another access of the parent": func(t *testing.T, p pod) { p.operator(t, other, otherHalf) },
		"the parent's access": func(t *testing.T, p pod) { p.vault(t, nil); p.operator(t, first, half) },
		"the parent's access, while the store is silent": func(t *testing.T, p pod) {
			provisioner.SetKeyVault(vault{err: errors.New("sealed")})
			p.operator(t, first, half)
		},
		"a pair of clouds, named by its cloud": func(t *testing.T, p pod) {
			p.record(t, map[string]any{"provider": cloud, "regions": []any{map[string]any{"provider": cloud}, map[string]any{"provider": "huawei"}}})
			raw, err := json.Marshal(map[string]any{"credentialsByProvider": map[string]any{cloud: pair(first, half)}})
			if err != nil {
				t.Fatal(err)
			}
			provisioner.SetKeyVault(vault{entry: string(raw)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t)
			prepare(t, p)
			code, out, errs := p.run(t)
			if code != 0 || out != want || errs != "" {
				t.Fatalf("exit %d, %q, %q", code, out, errs)
			}
			var in map[string]map[string]string
			if json.Unmarshal([]byte(p.asked()), &in) != nil || len(in) != 1 || len(in["credentials"]) != 2 ||
				in["credentials"][idField] != first || in["credentials"][secField] != half {
				t.Error("provider-identity did not get the two parts of the key alone")
			}
			if args, _ := os.ReadFile(filepath.Join(p.root, "args")); string(args) != "own-key-inspect --provider "+cloud {
				t.Errorf("provider-identity was called with %q", args)
			}
		})
	}
}

// TestOnlyTheKeyOfTheCreationAsks: every other state is named by its exit code,
// and the cloud is not asked.
func TestOnlyTheKeyOfTheCreationAsks(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*testing.T, pod)
		code    int
	}{
		"no place holds it":          {func(t *testing.T, p pod) { p.vault(t, nil) }, exitNoKey},
		"half of it":                 {func(t *testing.T, p pod) { p.vault(t, map[string]string{idField: first}) }, exitNoKey},
		"the parent has another key": {func(t *testing.T, p pod) { p.vault(t, nil); p.operator(t, other, otherHalf) }, exitAnotherKey},
		"two halves of two keys":     {func(t *testing.T, p pod) { p.vault(t, pair(first, otherHalf)) }, exitAnotherKey},
		"no print":                   {func(t *testing.T, p pod) { put(t, p.work("cloud-access.json"), "{}") }, exitNoPrint},
		"half a print": {func(t *testing.T, p pod) {
			put(t, p.work("cloud-access.json"), map[string]any{"fields": map[string]string{idField: providers.AccessPrint(idField, first)}})
		}, exitNoPrint},
		"the store is silent": {func(*testing.T, pod) { provisioner.SetKeyVault(vault{err: errors.New("sealed")}) }, exitNoStore},
		"the store is silent, and the parent has another key": {func(t *testing.T, p pod) {
			provisioner.SetKeyVault(vault{err: errors.New("sealed")})
			p.operator(t, other, otherHalf)
		}, exitNoStore},
		"another cloud": {func(t *testing.T, p pod) { p.record(t, map[string]any{"provider": "huawei"}) }, exitFailed},
		"no record":     {func(_ *testing.T, p pod) { _ = os.RemoveAll(filepath.Join(p.root, "deployments")) }, exitFailed},
		"the record of another deployment": {func(t *testing.T, p pod) {
			put(t, filepath.Join(p.root, "deployments", id+".json"), map[string]any{"id": "fedcba9876543210", "request": map[string]any{"provider": cloud}})
		}, exitFailed},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t)
			c.prepare(t, p)
			if code, _, errs := p.run(t); code != c.code {
				t.Errorf("exit %d, want %d: %s", code, c.code, errs)
			}
			if p.asked() != "" {
				t.Error("the cloud was asked")
			}
		})
	}
}

// TestTheAnswerOfTheCloudPassesThrough: the exit code of provider-identity is
// this program's, and nothing that it printed is repeated with the key in it.
func TestTheAnswerOfTheCloudPassesThrough(t *testing.T) {
	for given, want := range map[string]int{"1": 1, "2": 1, "4": 4, "5": 5, "7": 7, "8": 8, "10": 10, "20": 1, "90": 1} {
		p := newPod(t)
		put(t, filepath.Join(p.root, "exit"), given)
		if code, _, errs := p.run(t); code != want || !strings.Contains(errs, "[redacted]") {
			t.Errorf("provider-identity ended with %s: exit %d, want %d (%s)", given, code, want, errs)
		}
	}
	p := newPod(t)
	put(t, filepath.Join(p.root, "answer"), `{"user":"`+half+`"}`)
	if code, _, _ := p.run(t); code != exitFailed {
		t.Errorf("an answer without keys: exit %d", code)
	}
	p = newPod(t)
	asker = filepath.Join(p.root, "not-there")
	if code, _, _ := p.run(t); code != exitFailed {
		t.Errorf("no program that asks: exit %d", code)
	}
}

func TestInputIsRefused(t *testing.T) {
	p := newPod(t)
	in := `{"deploymentId":"` + id + `"}`
	for _, c := range []struct {
		args []string
		in   string
	}{
		{nil, in}, {[]string{"--provider", cloud, "more"}, in}, {[]string{"--provider", "no-such"}, in},
		{[]string{"--provider", cloud}, ""}, {[]string{"--provider", cloud}, `{"deploymentId":"../` + id + `"}`},
		{[]string{"--provider", cloud}, `{"deploymentId":"` + id + `","credentials":{}}`},
	} {
		var out, errs bytes.Buffer
		if code := run(context.Background(), c.args, strings.NewReader(c.in), &out, &errs); code != exitFailed || out.Len() != 0 || p.asked() != "" {
			t.Errorf("%q with %q: exit %d, output %q", c.args, c.in, code, out.String())
		}
	}
}
