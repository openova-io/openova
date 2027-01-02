package provisioner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// SOV-405. "local" stands for a pack that can mint (its methods never run: the
// command is fakeIdentity); tofu is the script of fakeTofuEnv.
func init() { providers.RegisterProvider("local", mintDouble{portDouble: portDouble{name: "local"}}) }

type mintDouble struct {
	portDouble
	providers.IdentityManager
}

const acctAK, acctSK, mintAK, mintSK = "ACCOUNTAK0405", "account-secret-0405-abc", "MINTEDAK0405", "minted-secret-0405-xyz"

// fakeIdentity answers as the command does, idempotent by requestId.
type fakeIdentity struct {
	answer         string // a mint answer other than the good one
	err, revokeErr error
	calls          []string          // the verb of each run
	live           map[string]string // the keys not revoked, by requestId
	maxLive        int
}

func (f *fakeIdentity) run(_ context.Context, verb, _ string, stdin []byte) ([]byte, error) {
	f.calls = append(f.calls, verb)
	var in struct{ RequestID, KeyID string }
	err := json.Unmarshal(stdin, &in)
	switch {
	case err != nil || verb == "revoke" && f.revokeErr != nil:
		return nil, errors.Join(err, f.revokeErr)
	case verb == "revoke":
		delete(f.live, strings.TrimPrefix(in.KeyID, "key-"))
		return []byte("{}"), nil
	case f.err != nil:
		return nil, f.err
	}
	if f.live == nil {
		f.live = map[string]string{}
	}
	f.live[in.RequestID] = "key-" + in.RequestID // a repeat replaces its key
	f.maxLive = max(f.maxLive, len(f.live))
	if f.answer != "" {
		return []byte(f.answer), nil
	}
	return json.Marshal(map[string]any{"identity": "sov-0405", "keyId": "key-" + in.RequestID,
		"credentials": map[string]string{"access_key": mintAK, "secret_key": mintSK, "runner_socket": "unix:///driver.sock"}})
}

func writeScript(t *testing.T, path, body string) {
	f, err := os.Create(filepath.Clean(path))
	if err == nil {
		_, err = f.WriteString(body)
		err = errors.Join(err, f.Chmod(0o700), f.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
}

// fakeTofuEnv puts on PATH a tofu that writes its environment to env.<verb>,
// fails the verb $FAKE_TOFU_FAIL saying $FAKE_TOFU_SAYS and hangs at
// $FAKE_TOFU_HANG; the adapter passes the key to the module.
func fakeTofuEnv(t *testing.T) string {
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "tofu"), "#!/bin/sh\nenv > '"+dir+"'/env.$1\n[ \"$1\" = \"$FAKE_TOFU_HANG\" ] && exec sleep 30\n"+
		"[ \"$1\" = \"$FAKE_TOFU_FAIL\" ] && { echo \"Error: refused $FAKE_TOFU_SAYS\" >&2; exit 1; }\n[ \"$1\" = output ] && echo '{}'\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(EnvEgressCIDRs, cpsEgress)
	localWithKeys(t)
	withDouble(t, oneCloudRegion, func(spec providers.ProvisionSpec) (map[string]any, error) {
		return map[string]any{"cred_access_key": spec.Creds.Get("access_key"), "cred_secret_key": spec.Creds.Get("secret_key")}, nil
	})
	return dir
}

// localWithKeys gives the local pack, for this test, a profile that declares the
// key pair of an account: a cloud that has none marks nothing as its key.
func localWithKeys(t *testing.T) {
	t.Helper()
	before, dir := ProvidersDir, t.TempDir()
	links := func(from, to string) {
		entries, err := os.ReadDir(from)
		for _, e := range entries {
			if name := e.Name(); name != "local" && name != "profile.yaml" {
				err = errors.Join(err, os.Symlink(filepath.Join(from, name), filepath.Join(to, name)))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.Abs(before)
	if err != nil {
		t.Fatal(err)
	}
	links(real, dir)
	local := filepath.Join(dir, "local")
	if err := os.Mkdir(local, 0o700); err != nil {
		t.Fatal(err)
	}
	links(filepath.Join(real, "local"), local)
	profile, err := os.ReadFile(filepath.Clean(filepath.Join(real, "local", "profile.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	const fields = "    fields:\n"
	if strings.Count(string(profile), fields) != 1 {
		t.Fatal("the profile of the local pack has no list of credential fields")
	}
	with := strings.Replace(string(profile), fields, fields+"      - {key: access_key, label: Access key, secret: false, required: false}\n      - {key: secret_key, label: Secret key, secret: true, required: false}\n", 1)
	if err := os.WriteFile(filepath.Join(local, "profile.yaml"), []byte(with), 0o600); err != nil {
		t.Fatal(err)
	}
	ProvidersDir = dir
	t.Cleanup(func() { ProvidersDir = before })
}

func mintedRequest() Request {
	req := cpsRequest()
	req.Provider, req.Region, req.ControlPlaneSize, req.DeploymentID = "local", "local-1", "medium", "0405abcd0405abcd"
	req.Credentials = map[string]string{"access_key": acctAK, "secret_key": acctSK, "runner_socket": "unix:///driver.sock", "region": "local-1"}
	req.ObjectStorageAccessKey, req.ObjectStorageSecretKey, req.CloudCredentialMode = acctAK, acctSK, CredentialModeMinted
	return req
}

// provision runs Provision for at most 3s: events, variables, error; the events
// and the error must hold no value of either key.
func provision(t *testing.T, req Request, f *fakeIdentity) ([]Event, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p, events := &Provisioner{WorkDir: t.TempDir(), ModulePath: filepath.Join(ProvidersDir, "hetzner"), IdentityRun: f.run}, make(chan Event, 4096)
	_, err := p.Provision(ctx, req, events)
	close(events)
	var got []Event
	text := fmt.Sprint(err)
	for ev := range events {
		got, text = append(got, ev), text+"\n"+ev.Message
	}
	if holds(text, acctAK) || holds(text, acctSK) || holds(text, mintAK) || holds(text, mintSK) {
		t.Errorf("the error or the events hold a secret:\n%s", text)
	}
	vars, _ := os.ReadFile(filepath.Clean(filepath.Join(p.WorkDir, req.workdirKey(), "tofu.auto.tfvars.json")))
	return got, string(vars), err
}

// holds reports whether text holds value as it is, JSON escaped or base64.
func holds(text, value string) bool {
	quoted, _ := json.Marshal(value)
	return strings.Contains(text, value) || strings.Contains(text, string(quoted[1:len(quoted)-1])) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(value)))
}

// firstBoot renders the control-plane cloud-init with the string variables
// the local module binds (param = var.name): ${p}, ${jsonencode(p)}, ${base64encode(p)}.
func firstBoot(t *testing.T, vars string) string {
	var values map[string]any
	module, err := os.ReadFile(filepath.Join(ProvidersDir, "local", "main.tf"))
	tpl, err2 := os.ReadFile(filepath.Join(ProvidersDir, "_shared", "cloudinit-control-plane.tftpl"))
	if err := errors.Join(err, err2, json.Unmarshal([]byte(vars), &values)); err != nil {
		t.Fatal(err)
	}
	text := string(tpl)
	for _, m := range regexp.MustCompile(`(?m)^\s*(\w+)\s*=\s*var\.(\w+)\s*$`).FindAllStringSubmatch(string(module), -1) {
		if value, ok := values[m[2]].(string); ok {
			quoted, _ := json.Marshal(value)
			text = strings.NewReplacer("${"+m[1]+"}", value, "${jsonencode("+m[1]+")}", string(quoted),
				"${base64encode("+m[1]+")}", base64.StdEncoding.EncodeToString([]byte(value))).Replace(text)
		}
	}
	return text
}

// The variables, the environment of each tofu verb and the first-boot data by
// mode. Minted: the environment holds the minted key, never an account value.
// Supplied, named or empty: no command runs, the same variables, the account key
// in the environment. The variables hold no key in any mode (ADR-0080).
func TestCloudIdentity_TheChildByMode(t *testing.T) {
	tofu, supplied := fakeTofuEnv(t), ""
	for mode, runs := range map[string]string{"": "[]", CredentialModeSupplied: "[]", CredentialModeMinted: "[mint]"} {
		req, f, minted := mintedRequest(), &fakeIdentity{}, mode == CredentialModeMinted
		req.CloudCredentialMode = mode
		_, vars, err := provision(t, req, f)
		var env []byte
		for _, verb := range []string{"init", "plan", "apply", "output"} {
			b, rerr := os.ReadFile(filepath.Clean(filepath.Join(tofu, "env."+verb)))
			env, err = append(env, b...), errors.Join(err, rerr)
		}
		if err != nil || fmt.Sprint(f.calls) != runs || strings.Contains(vars, `"CLOUD_CREDENTIAL_MODE": "minted"`) != minted || !minted && supplied != "" && vars != supplied {
			t.Fatalf("mode %q: err %v, command runs %v, variables\n%s", mode, err, f.calls, vars)
		}
		if !minted {
			supplied = vars
		}
		for where, text := range map[string]string{"the variables": vars, "the environment of tofu": string(env), "the first-boot data": firstBoot(t, vars)} {
			account, own, child := holds(text, acctAK) || holds(text, acctSK), holds(text, mintAK) || holds(text, mintSK), where == "the environment of tofu"
			if account != (child && !minted) || own != (child && minted) {
				t.Errorf("mode %q: %s hold the account key %t, the minted key %t", mode, where, account, own)
			}
		}
	}
}

// A mint that fails, is refused or answers short refuses the create before
// tofu runs; a key it minted is revoked.
func TestCloudIdentity_AFailedMintRefusesTheCreate(t *testing.T) {
	tofu := fakeTofuEnv(t)
	for want, f := range map[string]*fakeIdentity{
		"the pack local cannot mint an identity (not supported)":               {err: fmt.Errorf("provider-identity mint: %w: no", providers.ErrNotSupported)},
		"the mint failed: provider-identity mint exited 1: refused [redacted]": {err: errors.New("provider-identity mint exited 1: refused " + acctSK)},
		"the mint failed: unexpected end of JSON input":                        {answer: " "},
		"the mint answered no key id":                                          {answer: `{"identity":"sov-0405","credentials":{"secret_key":"x"}}`},
		"the mint answered no credentials":                                     {answer: `{"identity":"sov-0405","keyId":"k1"}`},
	} {
		_, _, err := provision(t, mintedRequest(), f)
		_, ran := os.Stat(filepath.Join(tofu, "env.init"))
		if err == nil || err.Error() != "cloud identity: the create is refused, never continued with the account key: "+want || ran == nil || (len(f.calls) == 2) != strings.Contains(want, "no credentials") {
			t.Errorf("%s: err %v, command runs %v, tofu ran %t", want, err, f.calls, ran == nil)
		}
	}
}

// Every failure after the mint revokes the key, the end of the context among
// them; the last event names the revoked key and nothing holds a secret.
func TestCloudIdentity_EveryFailureAfterTheMintRevokes(t *testing.T) {
	for _, tc := range []struct{ name, fail, hang, env, want string }{
		{name: "the guard", env: acctSK, want: "the environment of tofu hold the account credential object_storage_secret_key in mode minted"},
		{name: "init", fail: "init", want: "tofu init: tofu init -input=false -no-color failed: exit status 1 | stderr: Error: refused [redacted] [redacted]"},
		{name: "plan", fail: "plan", want: "tofu plan: tofu plan"}, {name: "apply", fail: "apply", want: "tofu apply: tofu apply"},
		{name: "output", fail: "output", want: "read tofu outputs: exit status 1"}, {name: "the context ends", hang: "apply", want: "signal: interrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeTofuEnv(t)
			for key, value := range map[string]string{"FAKE_TOFU_FAIL": tc.fail, "FAKE_TOFU_HANG": tc.hang, "FAKE_TOFU_SAYS": mintSK + " " + mintAK, "CATALYST_STRAY": tc.env} {
				t.Setenv(key, value)
			}
			f := &fakeIdentity{}
			events, _, err := provision(t, mintedRequest(), f)
			if err == nil || !strings.Contains(err.Error(), tc.want) || fmt.Sprint(f.calls) != "[mint revoke]" || len(f.live) != 0 {
				t.Fatalf("err %v, command runs %v, live keys %v", err, f.calls, f.live)
			}
			if id := events[len(events)-1].CloudIdentity; id != (CloudIdentity{Identity: "sov-0405", KeyID: "key-0405abcd0405abcd.mint", Revoked: true}) {
				t.Errorf("the last event names %+v, not the revoked key", id)
			}
		})
	}
}

// A retry mints with the deployment's request id, so the command replaces the
// key the first create left (its revoke failed): one live key at most.
func TestCloudIdentity_ARetryNeverMintsTwice(t *testing.T) {
	fakeTofuEnv(t)
	t.Setenv("FAKE_TOFU_FAIL", "apply")
	f := &fakeIdentity{revokeErr: errors.New("provider-identity revoke exited 1: " + mintSK)}
	for range 2 {
		events, _, err := provision(t, mintedRequest(), f)
		if err == nil || !strings.Contains(events[len(events)-1].Message, "could not be revoked (provider-identity revoke exited 1: [redacted]); the wipe of this deployment retires it") {
			t.Fatalf("err %v, events %+v", err, events)
		}
	}
	if fmt.Sprint(f.calls) != "[mint revoke mint revoke]" || f.maxLive != 1 || f.live["0405abcd0405abcd.mint"] == "" {
		t.Errorf("command runs %v, live keys %v, at most %d", f.calls, f.live, f.maxLive)
	}
}

// Mode by pack: minted only on a pack that can mint, an unknown mode never.
func TestCloudIdentity_ModeByPack(t *testing.T) {
	for _, mode := range []string{"", CredentialModeSupplied, CredentialModeMinted, "rotated"} {
		for _, pack := range []string{"local", "huawei", "hetzner", "given-server"} {
			fe := RefuseCredentialMode(&Request{Provider: pack, CloudCredentialMode: mode})
			if refused := mode == "rotated" || mode == CredentialModeMinted && pack != "local"; (fe != nil) != refused || fe != nil && fe.Field != "cloudCredentialMode" {
				t.Errorf("mode %q on %s: %v, want refused %t", mode, pack, fe, refused)
			}
		}
	}
}

// The command gets the verb and the pack as arguments, the secret only on its
// standard input; exit 4 is not supported, another exit its first line.
func TestCloudIdentity_RunTheCommand(t *testing.T) {
	dir, saved := t.TempDir(), identityCommand
	t.Cleanup(func() { identityCommand = saved })
	identityCommand = filepath.Join(dir, "provider-identity")
	writeScript(t, identityCommand, "#!/bin/sh\necho \"$@\" > '"+dir+"'/args\ncat > '"+dir+"'/stdin\n"+
		"[ -n \"$FAKE_EXIT\" ] && { printf 'refused\\nmore\\n' >&2; exit $FAKE_EXIT; }\necho '{\"keyId\":\"k\"}'\n")
	out, err := runIdentityCommand(context.Background(), "mint", "local", []byte(acctSK))
	args, _ := os.ReadFile(filepath.Clean(filepath.Join(dir, "args")))
	stdin, _ := os.ReadFile(filepath.Clean(filepath.Join(dir, "stdin")))
	if err != nil || string(args) != "mint --provider local\n" || string(stdin) != acctSK || string(out) != "{\"keyId\":\"k\"}\n" {
		t.Fatalf("out %q err %v args %q stdin %q", out, err, args, stdin)
	}
	t.Setenv("FAKE_EXIT", "4")
	_, err4 := runIdentityCommand(context.Background(), "mint", "local", nil)
	t.Setenv("FAKE_EXIT", "1")
	if _, err1 := runIdentityCommand(context.Background(), "revoke", "local", nil); !errors.Is(err4, providers.ErrNotSupported) || err1 == nil || err1.Error() != "provider-identity revoke exited 1: refused" {
		t.Errorf("exit 4: %v; exit 1: %v", err4, err1)
	}
}
