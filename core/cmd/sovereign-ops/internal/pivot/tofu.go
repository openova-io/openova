package pivot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// stateKey is the Workspace sovereign-base's object in the Sovereign's bucket
// under the ClusterProviderConfig cloud; transitKey is the transit key of the
// Sovereign's OpenBao that encrypts every OpenTofu state and plan of it.
const (
	stateKey   = "tofu-state/sovereign-base/terraform.tfstate"
	transitKey = "tofu-state"
)

// runner runs one program in dir with env, args and stdin; err is set only
// when it could not run or was stopped.
type runner interface {
	run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) (stdout, stderr []byte, code int, err error)
}

// execRunner runs bin with an environment of its own: no variable of the
// Pod passes, so no AWS_ variable reaches OpenTofu's s3 back end and the
// bucket's key pair is read from the file the back end names. baoCA is the
// listener CA the openbao key provider trusts, set when the store is dialled
// over https.
type execRunner struct{ bin, cliConfig, baoCA string }

func (e execRunner) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, e.bin, args...) // #nosec G204 -- tofu or provider-identity with arguments of this package, no credential among them
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1", "GIT_TERMINAL_PROMPT=0"}, env...)
	if e.cliConfig != "" {
		cmd.Env = append(cmd.Env, "TF_CLI_CONFIG_FILE="+e.cliConfig)
	}
	if e.baoCA != "" {
		cmd.Env = append(cmd.Env, "BAO_CACERT="+e.baoCA)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		return out.Bytes(), errOut.Bytes(), exit.ExitCode(), nil
	}
	if err != nil {
		return nil, errOut.Bytes(), -1, fmt.Errorf("%s did not run: %w", filepath.Base(e.bin), err)
	}
	return out.Bytes(), errOut.Bytes(), 0, nil
}

// colour is a terminal colour sequence of OpenTofu's diagnostics.
var colour = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// lastLines is the end of a program's standard error, for an error sentence,
// without the terminal colours and the box lines of OpenTofu's diagnostics.
func lastLines(b []byte) string {
	var lines []string
	for _, l := range strings.Split(colour.ReplaceAllString(string(b), ""), "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "│╷╵ ")); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines[max(0, len(lines)-12):], " | ")
}

// tofu runs OpenTofu in dir and fails, with its last lines, on any exit code
// but those in ok.
func (p *pivot) tofuRun(ctx context.Context, dir string, ok []int, args ...string) ([]byte, int, error) {
	out, errOut, code, err := p.d.tofu.run(ctx, dir, p.env(), nil, args...)
	if err != nil {
		return nil, code, fmt.Errorf("tofu %s: %w", args[0], err)
	}
	for _, c := range ok {
		if code == c {
			return out, code, nil
		}
	}
	return nil, code, fmt.Errorf("tofu %s exited %d: %s", strings.Join(args[:min(2, len(args))], " "), code, lastLines(errOut))
}

// unitExternal is the external name of the Workspace of the bootstrap unit u,
// catalyst-infra/<u>: <namespace>-<name>, as of every unit Workspace.
func unitExternal(u string) string { return baseNS + "-" + u }

// unitKey is the key of the state of the bootstrap unit u: the
// ClusterProviderConfig cloud keeps the state of a Workspace at
// tofu-state/<external name>/terraform.tfstate.
func unitKey(u string) string { return "tofu-state/" + unitExternal(u) + "/terraform.tfstate" }

// backendHCL is the s3 back end of the state at key (stateKey for the
// Workspace sovereign-base), with the settings of the ClusterProviderConfig
// cloud, in the default workspace and with the key pair read from the file
// credsFile.
func backendHCL(k kit, key, credsFile string) string {
	return fmt.Sprintf(`terraform {
  backend "s3" {
    bucket                      = %q
    key                         = %q
    region                      = %q
    endpoints                   = { s3 = %q }
    use_path_style              = true
    skip_credentials_validation = true
    skip_region_validation      = true
    skip_requesting_account_id  = true
    skip_metadata_api_check     = true
    skip_s3_checksum            = true
    shared_credentials_files    = [%q]
  }
}
`, k.bucket, key, k.region, k.endpoint, credsFile)
}

// encryptionHCL encrypts every state and plan with a data key of the transit
// key tofu-state of the Sovereign's own OpenBao, as the provider pod's
// TF_ENCRYPTION does, and enforces it: with no unencrypted method, OpenTofu
// writes nothing when the key cannot be had. The token is read from
// tokenFile, never written here.
func encryptionHCL(addr, tokenFile string) string {
	return fmt.Sprintf(`terraform {
  encryption {
    key_provider "openbao" "sovereign" {
      address  = %q
      token    = trimspace(file(%q))
      key_name = %q
    }
    method "aes_gcm" "sovereign" {
      keys = key_provider.openbao.sovereign
    }
    state {
      method   = method.aes_gcm.sovereign
      enforced = true
    }
    plan {
      method   = method.aes_gcm.sovereign
      enforced = true
    }
  }
}
`, addr, tokenFile, transitKey)
}

// The files a run adds to an OpenTofu folder, named unlike a pack's files.
const (
	backendFile    = "ownership-pivot-backend.tf"
	encryptionFile = "ownership-pivot-encryption.tf"
)

// configure writes the back end of the state at key and the encryption into
// dir and inits it.
func (p *pivot) configure(ctx context.Context, dir, key string) error {
	backend := backendHCL(p.kit, key, filepath.Join(p.work, "s3-credentials"))
	if p.cfg.backend != "" {
		backend = "terraform {\n" + p.cfg.backend + "\n}\n"
	}
	if err := os.WriteFile(filepath.Join(dir, backendFile), []byte(backend), 0o600); err != nil {
		return fmt.Errorf("write the back end: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, encryptionFile), []byte(encryptionHCL(p.cfg.baoAddr, filepath.Join(p.work, "openbao-token"))), 0o600); err != nil {
		return fmt.Errorf("write the encryption: %w", err)
	}
	_, _, err := p.tofuRun(ctx, dir, []int{0}, "init", "-input=false", "-reconfigure")
	return err
}

// stateDir is the folder of state pull and push of the target t, made once
// per run.
func (p *pivot) stateDir(ctx context.Context, t target) (string, error) {
	dir := filepath.Join(p.work, t.dir)
	if !p.stateReady[t.dir] {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("make the state folder: %w", err)
		}
		if err := p.configure(ctx, dir, t.key); err != nil {
			return "", err
		}
	}
	if p.stateReady == nil {
		p.stateReady = map[string]bool{}
	}
	p.stateReady[t.dir] = true
	return dir, nil
}
