package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G17, provider-identity on the local pack: mint, probe accepted,
// rotate, revoke, probe rejected (CLD-107). The check builds the command
// provider-identity from the tree under test (the module
// products/catalyst/bootstrap/api, as the API image builds it) and runs it on
// this host against the machine driver of the pack, the container engine at
// DOCKER_HOST or the default socket. The identity is the one of the
// Sovereign under test: its name and deployment come from
// flux-system/sovereign-variables of the primary region.
//
//  1. The Sovereign names itself (SOVEREIGN_FQDN, SOVEREIGN_DEPLOYMENT_ID).
//  2. The command builds.
//  3. mint exits 0 with the identity of that Sovereign (the module's name
//     prefix), a key id, and the key as the credentials access_key (the key
//     id) and secret_key (64 hexadecimal digits).
//  4. probe of that key exits 0 with {"accepted":true}.
//  5. rotate, signed with it, exits 0 with a second key of the same identity.
//  6. probe of the second key exits 0 with {"accepted":true}: a new key is
//     checked before the old one is revoked.
//  7. revoke of the first key, signed with the second, exits 0 with {}.
//  8. probe of the first key exits 3 with {"accepted":false}.
//  9. probe of the second key still exits 0 with {"accepted":true}.
//
// Every step also fails when standard error holds a secret of a key. A last
// step runs even when a step failed or the run was cancelled: it revokes
// every key the check made that is still live, the last one signed with
// itself, and probes each key the check made, which must exit 3. So the check
// leaves no key behind; a key whose mint answer was lost is not known to the
// check, and the pack's teardown (scripts/local-pack.sh down) finds its
// volume by the Sovereign's name prefix.
const cldG17ID = "CLD-G17"

const (
	cldG17Pack     = "local"
	cldG17Module   = "products/catalyst/bootstrap/api"
	cldG17Build    = 10 * time.Minute
	cldG17Call     = 3 * time.Minute
	cldG17Cleanup  = 3 * time.Minute
	cldG17Socket   = "unix:///var/run/docker.sock"
	cldG17Accepted = `{"accepted":true}`
	cldG17Rejected = `{"accepted":false}`
)

var cldG17Secret = regexp.MustCompile(`^[0-9a-f]{64}$`)

// cldG17Out is what one run of the command gave.
type cldG17Out struct {
	code           int
	stdout, stderr string
}

// cldG17Key is one key the command made.
type cldG17Key struct {
	Identity    string            `json:"identity"`
	KeyID       string            `json:"keyId"`
	Credentials map[string]string `json:"credentials"`
}

type cldG17Check struct {
	kubectl kubectlFunc
	// build builds the command from the tree at root into the file bin.
	build func(ctx context.Context, root, bin string) error
	// run runs the command once.
	run func(ctx context.Context, bin, verb string, stdin []byte) (cldG17Out, error)
	// socket is the address of the machine driver.
	socket func() string
}

func init() {
	RegisterCheck(cldG17Check{kubectl: kube.Region.Run, build: cldG17GoBuild, run: cldG17Exec, socket: cldG17DockerHost})
}

func (cldG17Check) ID() string { return cldG17ID }

// cldG17GoBuild builds the command as the API image does.
func cldG17GoBuild(ctx context.Context, root, bin string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/provider-identity")
	cmd.Dir = filepath.Join(root, filepath.FromSlash(cldG17Module))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build ./cmd/provider-identity in %s: %v: %s", cldG17Module, err, lastLine(out.String()))
	}
	return nil
}

// cldG17Exec runs the command with stdin as its standard input. The exit
// code of a command that ran is in the result, never an error.
func cldG17Exec(ctx context.Context, bin, verb string, stdin []byte) (cldG17Out, error) {
	cmd := exec.CommandContext(ctx, bin, verb, "--provider", cldG17Pack)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return cldG17Out{}, fmt.Errorf("provider-identity %s did not run: %v", verb, err)
	}
	return cldG17Out{code: cmd.ProcessState.ExitCode(), stdout: out.String(), stderr: errb.String()}, nil
}

// cldG17DockerHost is DOCKER_HOST when it names a Unix socket or a TCP
// address, else the default socket.
func cldG17DockerHost() string {
	if h := os.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") || strings.HasPrefix(h, "tcp://") {
		return h
	}
	return cldG17Socket
}

// cldG17Run is one run of the check: the command, the keys it made and
// which are live.
type cldG17Run struct {
	c      cldG17Check
	bin    string
	socket string
	made   []cldG17Key
	live   map[string]bool
}

// call runs verb with in, and refuses an answer whose standard error holds
// a secret of a key the check made or holds.
func (r *cldG17Run) call(ctx context.Context, verb string, in map[string]any, ev Evidence) (cldG17Out, error) {
	stdin, err := json.Marshal(in)
	if err != nil {
		return cldG17Out{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cldG17Call)
	defer cancel()
	out, err := r.c.run(ctx, r.bin, verb, stdin)
	if err != nil {
		return out, err
	}
	ev[verb+"_exit"] = out.code
	for _, k := range r.made {
		if s := k.Credentials["secret_key"]; s != "" && strings.Contains(out.stderr, s) {
			return out, fmt.Errorf("the standard error of %s holds the secret of the key %s", verb, k.KeyID)
		}
	}
	if out.code != 0 && out.code != 3 {
		ev[verb+"_stderr"] = strings.TrimSpace(out.stderr)
	}
	return out, nil
}

// signed is the input of a call signed with k, plus more.
func (r *cldG17Run) signed(k cldG17Key, more map[string]any) map[string]any {
	in := map[string]any{"credentials": k.Credentials}
	for key, v := range more {
		in[key] = v
	}
	return in
}

// key runs mint or rotate and judges its answer: exit 0, the identity
// want, a key id that is the access key, a secret of 64 hexadecimal digits.
func (r *cldG17Run) key(ctx context.Context, verb string, in map[string]any, want string, ev Evidence) (cldG17Key, error) {
	out, err := r.call(ctx, verb, in, ev)
	if err != nil {
		return cldG17Key{}, err
	}
	if out.code != 0 {
		return cldG17Key{}, fmt.Errorf("%s exited %d, want 0: %s", verb, out.code, strings.TrimSpace(out.stderr))
	}
	var k cldG17Key
	if err := json.Unmarshal([]byte(out.stdout), &k); err != nil {
		return cldG17Key{}, fmt.Errorf("the standard output of %s is not the key object: %v", verb, err)
	}
	if k.KeyID != "" && k.Credentials["secret_key"] != "" {
		r.made, r.live[k.KeyID] = append(r.made, k), true
	}
	ev[verb+"_identity"], ev[verb+"_key_id"] = k.Identity, k.KeyID
	switch {
	case k.Credentials["secret_key"] != "" && strings.Contains(out.stderr, k.Credentials["secret_key"]):
		return k, fmt.Errorf("the standard error of %s holds the secret of the key it made", verb)
	case k.Identity != want:
		return k, fmt.Errorf("%s made a key of the identity %q, want %q", verb, k.Identity, want)
	case k.KeyID == "" || k.Credentials["access_key"] != k.KeyID:
		return k, fmt.Errorf("%s answered the key id %q and the access key %q; want one non-empty id", verb, k.KeyID, k.Credentials["access_key"])
	case !cldG17Secret.MatchString(k.Credentials["secret_key"]):
		return k, fmt.Errorf("the secret of the key %s is not 64 hexadecimal digits", k.KeyID)
	case k.Credentials["runner_socket"] != r.socket:
		return k, fmt.Errorf("the key %s names the machine driver %q, want %q", k.KeyID, k.Credentials["runner_socket"], r.socket)
	}
	return k, nil
}

// probe runs probe with k and wants the exit code and the answer of
// accepted.
func (r *cldG17Run) probe(ctx context.Context, k cldG17Key, accepted bool, ev Evidence) error {
	out, err := r.call(ctx, "probe", r.signed(k, nil), ev)
	if err != nil {
		return err
	}
	code, answer := 3, cldG17Rejected
	if accepted {
		code, answer = 0, cldG17Accepted
	}
	ev["probe_key_id"], ev["probe_stdout"] = k.KeyID, strings.TrimSpace(out.stdout)
	if out.code != code || strings.TrimSpace(out.stdout) != answer {
		return fmt.Errorf("probe of the key %s exited %d with %q, want %d with %s: %s", k.KeyID, out.code, strings.TrimSpace(out.stdout), code, answer, strings.TrimSpace(out.stderr))
	}
	return nil
}

// revoke revokes the key id, signed with k.
func (r *cldG17Run) revoke(ctx context.Context, k cldG17Key, id string, ev Evidence) error {
	out, err := r.call(ctx, "revoke", r.signed(k, map[string]any{"keyId": id}), ev)
	if err != nil {
		return err
	}
	if out.code != 0 || strings.TrimSpace(out.stdout) != "{}" {
		return fmt.Errorf("revoke of the key %s exited %d with %q, want 0 with {}: %s", id, out.code, strings.TrimSpace(out.stdout), strings.TrimSpace(out.stderr))
	}
	delete(r.live, id)
	return nil
}

// cleanup revokes every key still live, each other key signed with the last
// live one and that one with itself, then probes every key made: each must
// be rejected.
func (r *cldG17Run) cleanup(ctx context.Context, ev Evidence) error {
	var signer cldG17Key
	for _, k := range r.made {
		if r.live[k.KeyID] {
			signer = k
		}
	}
	var faults []string
	if signer.KeyID != "" {
		for _, k := range r.made {
			if r.live[k.KeyID] && k.KeyID != signer.KeyID {
				if err := r.revoke(ctx, signer, k.KeyID, ev); err != nil {
					faults = append(faults, err.Error())
				}
			}
		}
		if err := r.revoke(ctx, signer, signer.KeyID, ev); err != nil {
			faults = append(faults, err.Error())
		}
	}
	for _, k := range r.made {
		if err := r.probe(ctx, k, false, ev); err != nil {
			faults = append(faults, err.Error())
		}
	}
	ev["keys_made"] = len(r.made)
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}

func (c cldG17Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to build provider-identity from")
	}
	// The folder of the built command is removed after the last step, which
	// runs the command: a deferred function runs after those registered later.
	dir, err := os.MkdirTemp("", "cld-g17-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	r := &cldG17Run{c: c, bin: filepath.Join(dir, "provider-identity"), socket: c.socket(), live: map[string]bool{}}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG17Cleanup)
		defer cancel()
		if len(r.made) == 0 {
			rec.Skip(cldG17ID+".10", "every key the check made is revoked and rejected", "the check made no key")
			return
		}
		checkStep(rec, cldG17ID, 10, "every key the check made is revoked and rejected (probe exits 3)", func(ev Evidence) error {
			return r.cleanup(ctx, ev)
		})
	}()

	var fqdn, deployment string
	region := cc.Regions[0]
	if !checkStep(rec, cldG17ID, 1, "the Sovereign of region "+region.ID+" names itself in flux-system/sovereign-variables", func(ev Evidence) error {
		raw, err := c.kubectl(region, ctx, nil, "get", "configmap", "sovereign-variables", "-n", "flux-system", "-o", "json")
		if err != nil {
			return err
		}
		var cm struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal(raw, &cm); err != nil {
			return fmt.Errorf("flux-system/sovereign-variables of region %s: %v", region.ID, err)
		}
		fqdn, deployment = cm.Data["SOVEREIGN_FQDN"], cm.Data["SOVEREIGN_DEPLOYMENT_ID"]
		ev["sovereign_fqdn"], ev["deployment_id"] = fqdn, deployment
		if fqdn == "" || len(deployment) < 8 {
			return fmt.Errorf("flux-system/sovereign-variables of region %s has SOVEREIGN_FQDN %q and SOVEREIGN_DEPLOYMENT_ID %q", region.ID, fqdn, deployment)
		}
		return nil
	}) {
		return nil
	}
	identity := "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + deployment[:8]

	if !checkStep(rec, cldG17ID, 2, "provider-identity builds from the tree ("+cldG17Module+"/cmd/provider-identity)", func(ev Evidence) error {
		bctx, cancel := context.WithTimeout(ctx, cldG17Build)
		defer cancel()
		ev["module"] = cldG17Module
		return c.build(bctx, cc.RepoRoot, r.bin)
	}) {
		return nil
	}

	run := NewRunID(time.Now())
	where := map[string]any{"deploymentId": deployment, "sovereignFqdn": fqdn}
	var k1, k2 cldG17Key
	steps := []struct {
		name string
		fn   func(ev Evidence) error
	}{
		{"mint exits 0 with a key of the identity " + identity, func(ev Evidence) error {
			in := map[string]any{"credentials": map[string]string{"runner_socket": r.socket}, "requestId": "cld-g17-mint-" + run}
			for k, v := range where {
				in[k] = v
			}
			k1, err = r.key(ctx, "mint", in, identity, ev)
			return err
		}},
		{"probe of the minted key exits 0 with " + cldG17Accepted, func(ev Evidence) error { return r.probe(ctx, k1, true, ev) }},
		{"rotate, signed with the first key, exits 0 with a second key of the same identity", func(ev Evidence) error {
			in := r.signed(k1, where)
			in["requestId"] = "cld-g17-rotate-" + run
			k2, err = r.key(ctx, "rotate", in, identity, ev)
			if err == nil && k2.KeyID == k1.KeyID {
				err = fmt.Errorf("rotate answered the key id of the first key, %s", k1.KeyID)
			}
			return err
		}},
		{"probe of the second key exits 0 with " + cldG17Accepted + " before the first is revoked", func(ev Evidence) error { return r.probe(ctx, k2, true, ev) }},
		{"revoke of the first key, signed with the second, exits 0 with {}", func(ev Evidence) error { return r.revoke(ctx, k2, k1.KeyID, ev) }},
		{"probe of the revoked first key exits 3 with " + cldG17Rejected, func(ev Evidence) error { return r.probe(ctx, k1, false, ev) }},
		{"probe of the second key still exits 0 with " + cldG17Accepted, func(ev Evidence) error { return r.probe(ctx, k2, true, ev) }},
	}
	for i, s := range steps {
		if !checkStep(rec, cldG17ID, 3+i, s.name, s.fn) {
			return nil
		}
	}
	return nil
}
