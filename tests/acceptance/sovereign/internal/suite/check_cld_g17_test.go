package suite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g17Fake stands in for the command provider-identity on the local pack:
// an identity service in memory, with one fault at a time.
type g17Fake struct {
	mu     sync.Mutex
	fault  string
	keys   map[string]string // key id -> secret, the live keys
	ever   []string          // the secret of every key made, revoked ones too
	bin    string            // the file the build wrote
	cancel context.CancelFunc
	calls  []string
}

// build writes the file bin, as go build does; run refuses to run when it is
// gone.
func (f *g17Fake) build(_ context.Context, root, bin string) error {
	if f.fault == "build" {
		return errors.New("go build: the tree does not build")
	}
	if root == "" || !strings.HasSuffix(bin, "/provider-identity") {
		return fmt.Errorf("build of %q into %q", root, bin)
	}
	f.bin = bin
	return os.WriteFile(bin, []byte("the built command\n"), 0o600)
}

func (f *g17Fake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	if strings.Join(args, " ") != "get configmap sovereign-variables -n flux-system -o json" {
		return nil, fmt.Errorf("kubectl %v", args)
	}
	if f.fault == "no-variables" {
		return []byte(`{"data":{}}`), nil
	}
	return []byte(`{"data":{"SOVEREIGN_FQDN":"t1.omani.works","SOVEREIGN_DEPLOYMENT_ID":"0123456789abcdef"}}`), nil
}

func (f *g17Fake) key(identity string) (string, string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	id := fmt.Sprintf("lk%d", len(f.calls))
	f.keys[id] = hex.EncodeToString(b)
	f.ever = append(f.ever, f.keys[id])
	socket := "unix:///run/test.sock"
	if f.fault == "socket" {
		socket = "unix:///run/other.sock"
	}
	return id, `{"identity":"` + identity + `","keyId":"` + id + `","credentials":{"access_key":"` + id + `","secret_key":"` + f.keys[id] + `","runner_socket":"` + socket + `"}}`
}

func (f *g17Fake) run(ctx context.Context, bin, verb string, stdin []byte) (cldG17Out, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if bin != f.bin {
		return cldG17Out{}, errors.New("not the built binary")
	}
	if _, err := os.Stat(bin); err != nil {
		return cldG17Out{}, fmt.Errorf("provider-identity %s did not run: %v", verb, err)
	}
	if err := ctx.Err(); err != nil {
		return cldG17Out{}, err
	}
	f.calls = append(f.calls, verb)
	var in struct {
		Credentials   map[string]string
		DeploymentID  string
		SovereignFQDN string
		KeyID         string
		RequestID     string
	}
	if err := json.Unmarshal(stdin, &in); err != nil {
		return cldG17Out{code: 1, stderr: "provider-identity: bad input\n"}, nil
	}
	signer := in.Credentials["access_key"]
	live := signer != "" && f.keys[signer] == in.Credentials["secret_key"]
	identity := "catalyst-" + strings.ReplaceAll(in.SovereignFQDN, ".", "-") + "-" + in.DeploymentID[:min(8, len(in.DeploymentID))]
	switch verb {
	case "mint":
		if f.fault == "wrong-identity" {
			identity = "catalyst-other"
		}
		if in.Credentials["runner_socket"] != "unix:///run/test.sock" || in.RequestID == "" {
			return cldG17Out{code: 1, stderr: "provider-identity: mint: refused\n"}, nil
		}
		id, out := f.key(identity)
		stderr := ""
		if f.fault == "leaks" {
			stderr = "debug: " + f.keys[id] + "\n"
		}
		return cldG17Out{code: 0, stdout: out + "\n", stderr: stderr}, nil
	case "rotate":
		if f.fault == "rotate" || !live {
			return cldG17Out{code: 1, stderr: "provider-identity: rotate: refused\n"}, nil
		}
		if f.fault == "cancel" {
			f.cancel()
		}
		_, out := f.key(identity)
		return cldG17Out{code: 0, stdout: out + "\n"}, nil
	case "revoke":
		if !live {
			return cldG17Out{code: 1, stderr: "provider-identity: revoke: the key that signs the call is not accepted\n"}, nil
		}
		if f.fault != "revoke-noop" {
			delete(f.keys, in.KeyID)
		}
		return cldG17Out{code: 0, stdout: "{}\n"}, nil
	case "probe":
		if live || f.fault == "probe-lies" {
			return cldG17Out{code: 0, stdout: `{"accepted":true}` + "\n"}, nil
		}
		return cldG17Out{code: 3, stdout: `{"accepted":false}` + "\n"}, nil
	}
	return cldG17Out{code: 1}, nil
}

func TestCLDG17Check(t *testing.T) {
	for fault, want := range map[string]struct {
		reason  string
		cleanup string // the status of step 10: PASS, FAIL, or SKIP
		left    int    // live keys after the check
	}{
		"":               {"", Pass, 0},
		"no-variables":   {`has SOVEREIGN_FQDN ""`, Skip, 0},
		"build":          {"the tree does not build", Skip, 0},
		"wrong-identity": {`made a key of the identity "catalyst-other", want "catalyst-t1-omani-works-01234567"`, Pass, 0},
		"leaks":          {"the standard error of mint holds the secret of the key it made", Pass, 0},
		"rotate":         {"rotate exited 1, want 0", Pass, 0},
		"socket":         {`names the machine driver "unix:///run/other.sock", want "unix:///run/test.sock"`, Pass, 0},
		"probe-lies":     {`probe of the key lk1 exited 0 with "{\"accepted\":true}", want 3`, Fail, 0},
		"revoke-noop":    {`probe of the key lk1 exited 0 with "{\"accepted\":true}", want 3`, Fail, 2},
		"cancel":         {"context canceled", Pass, 0},
	} {
		t.Run(fault, func(t *testing.T) {
			f := &g17Fake{fault: fault, keys: map[string]string{}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.cancel = cancel
			c := cldG17Check{kubectl: f.kubectl, build: f.build, run: f.run, socket: func() string { return "unix:///run/test.sock" }}
			cc := &CheckContext{RepoRoot: "/tree", Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			res := r.run.Checks[0]
			if (want.reason == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want.reason) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want.reason)
			}
			var cleanup *Step
			for _, s := range r.run.Steps {
				if s.ID == cldG17ID+".10" {
					cleanup = s
				}
			}
			if cleanup == nil || cleanup.Status != want.cleanup {
				t.Fatalf("the cleanup step %+v, want %s", cleanup, want.cleanup)
			}
			if len(f.keys) != want.left {
				t.Fatalf("%d keys left %v, want %d; calls %v", len(f.keys), f.keys, want.left, f.calls)
			}
			if f.bin != "" {
				if _, err := os.Stat(filepath.Dir(f.bin)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the folder of the built command %s is still there: %v", filepath.Dir(f.bin), err)
				}
			}
			if fault != "no-variables" && fault != "build" && len(f.ever) == 0 {
				t.Fatal("the check made no key, so no secret was looked for")
			}
			for _, s := range r.run.Steps {
				for _, secret := range f.ever {
					if b, _ := json.Marshal(s); strings.Contains(string(b), secret) {
						t.Fatalf("step %s records a secret", s.ID)
					}
				}
			}
		})
	}
	if c, ok := registry[cldG17ID].(cldG17Check); !ok || c.kubectl == nil || c.build == nil || c.run == nil || c.socket == nil {
		t.Fatal("the registry must hold CLD-G17 with kubectl, the go build, the command's run and the socket")
	}
}

// TestCLDG17Socket: DOCKER_HOST when it is a Unix socket or a TCP address,
// else the default socket.
func TestCLDG17Socket(t *testing.T) {
	for host, want := range map[string]string{
		"":                     cldG17Socket,
		"unix:///run/x.sock":   "unix:///run/x.sock",
		"tcp://127.0.0.1:2375": "tcp://127.0.0.1:2375",
		"ssh://user@host":      cldG17Socket,
		"npipe:////./pipe/x":   cldG17Socket,
	} {
		t.Setenv("DOCKER_HOST", host)
		if got := cldG17DockerHost(); got != want {
			t.Errorf("DOCKER_HOST %q: %q, want %q", host, got, want)
		}
	}
}

// TestCLDG17Exec runs a real program as the command: the exit code is in
// the result, standard input reaches it, and a program that does not exist
// is an error.
func TestCLDG17Exec(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "provider-identity")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat\necho \"$1 $2 $3\" >&2\nexit 3\n"), 0o700); err != nil { //nolint:gosec // the stand-in must be executable
		t.Fatal(err)
	}
	out, err := cldG17Exec(context.Background(), bin, "probe", []byte(`{"credentials":{}}`))
	if err != nil || out.code != 3 || out.stdout != `{"credentials":{}}` || out.stderr != "probe --provider local\n" {
		t.Fatalf("the stand-in: %+v, %v", out, err)
	}
	if _, err := cldG17Exec(context.Background(), filepath.Join(t.TempDir(), "absent"), "probe", nil); err == nil {
		t.Fatal("a command that does not exist must be an error")
	}
}
