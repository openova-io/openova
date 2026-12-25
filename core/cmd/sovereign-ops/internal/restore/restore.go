// Package restore is the subcommand restore-drill: it proves that the
// offline backup of the state key opens the Sovereign's state without the
// Sovereign's OpenBao. It starts a scratch OpenBao in dev mode as a child
// process on the loopback, restores the backup into its transit engine as
// the key tofu-state, reads the state object of the base Workspace with
// OpenTofu through the bucket's back end, compares the number of resources
// with the number the cutover recorded, and stops the child. The drill only
// reads the bucket: no lock, no push, no apply.
package restore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const usage = "usage: restore-drill --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --expect-resources <n> [--region <name>] [--state-key <key>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"

const (
	// stateKey and transitKey are the object of the base Workspace's state
	// and the transit key that wraps its data keys, as ownership-pivot
	// writes them.
	stateKey   = "tofu-state/sovereign-base/terraform.tfstate"
	transitKey = "tofu-state"
	// probes is how often the drill asks the scratch OpenBao whether it is
	// up, one pause apart.
	probes = 50
	ports  = 5 // the ports the scratch OpenBao is started on before a taken one is an error
	pause  = 200 * time.Millisecond
)

type config struct {
	backup, bucket, endpoint, creds, region, key, cliConfig, bao, tofu string
	expect                                                             int
}

// runner runs OpenTofu in dir.
type runner interface {
	run(ctx context.Context, dir string, args ...string) (stdout, stderr []byte, code int, err error)
}

// child is the scratch OpenBao process.
type child struct {
	done <-chan struct{} // closed when the process has ended
	kill func()          // ends the process and waits for it
	pid  int
	log  string // the file of its output
}

type deps struct {
	start  func(bin, dir, addr, token string) (*child, error)
	tofu   runner
	client *http.Client
	pause  func(ctx context.Context) error
	listen func() (string, error) // a free loopback address
}

// names is what the value of a string flag names: text, a file or folder
// the drill reads, or a program it starts.
type names int

const (
	text names = iota
	path
	program
)

// stringFlag is a string flag of the drill, bound to a field of config.
type stringFlag struct {
	name, def, help string
	v               *string
	names           names
}

// stringFlags is every string flag of the drill, bound to cfg. Main makes
// every path of this table absolute, so a new path flag cannot stay
// relative.
func stringFlags(cfg *config) []stringFlag {
	return []stringFlag{
		{"key-backup", "", "the offline backup of the transit key tofu-state, as bao unwrap -field=backup wrote it", &cfg.backup, path},
		{"bucket", "", "the bucket of the Sovereign's state", &cfg.bucket, text},
		{"endpoint", "", "the S3 endpoint of the bucket", &cfg.endpoint, text},
		{"bucket-credentials", "", "the folder of the bucket's key pair (files access-key and secret-key)", &cfg.creds, path},
		{"region", "us-east-1", "the region of the bucket", &cfg.region, text},
		{"state-key", stateKey, "the object of the state in the bucket", &cfg.key, text},
		{"tofu-cli-config", "", "the OpenTofu CLI configuration (the provider mirror)", &cfg.cliConfig, path},
		{"bao", "bao", "the OpenBao binary", &cfg.bao, program},
		{"tofu", "tofu", "the OpenTofu binary", &cfg.tofu, program},
	}
}

// absolute makes the flag's path absolute against the caller's folder and
// refuses, with the flag's name, a path that is not there. A program named
// without a separator stays a lookup on PATH, as exec looks it up.
func (f stringFlag) absolute() error {
	if *f.v == "" || f.names == text || f.names == program && filepath.Base(*f.v) == *f.v {
		return nil
	}
	abs, err := filepath.Abs(*f.v)
	if err == nil {
		_, err = os.Stat(abs)
	}
	if err != nil {
		return fmt.Errorf("--%s: %w", f.name, err)
	}
	*f.v = abs
	return nil
}

// Main runs the drill with the flags of args.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	flags := stringFlags(&cfg)
	fs := flag.NewFlagSet("restore-drill", flag.ContinueOnError)
	fs.SetOutput(stderr)
	for _, f := range flags {
		fs.StringVar(f.v, f.name, f.def, f.help)
	}
	fs.IntVar(&cfg.expect, "expect-resources", -1, "the number of resources the cutover recorded (pivot.stateResources)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return nil, errors.New(usage)
	}
	for _, f := range []struct{ name, v string }{{"key-backup", cfg.backup}, {"bucket", cfg.bucket}, {"endpoint", cfg.endpoint}, {"bucket-credentials", cfg.creds}} {
		if f.v == "" {
			return nil, fmt.Errorf("--%s is required; %s", f.name, usage)
		}
	}
	if cfg.expect < 0 {
		return nil, fmt.Errorf("--expect-resources is required; %s", usage)
	}
	// OpenBao and OpenTofu run in the drill's own folder: every path means
	// the caller's file, so it is made absolute now, before anything starts.
	for _, f := range flags {
		if err := f.absolute(); err != nil {
			return nil, err
		}
	}
	return run(ctx, cfg, deps{start: startBao, tofu: execRunner{bin: cfg.tofu, cliConfig: cfg.cliConfig},
		client: &http.Client{Timeout: 10 * time.Second}, pause: sleep, listen: loopback})
}

func run(ctx context.Context, cfg config, d deps) (evidence []string, err error) {
	backup, err := readFile(cfg.backup, "the key backup")
	if err != nil {
		return nil, err
	}
	access, err := readFile(filepath.Join(cfg.creds, "access-key"), "the bucket's access key")
	if err != nil {
		return nil, err
	}
	secret, err := readFile(filepath.Join(cfg.creds, "secret-key"), "the bucket's secret key")
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "restore-drill-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	b, c, opened, err := openKey(ctx, cfg.bao, work, backup, d)
	if c != nil {
		defer func() {
			c.kill()
			evidence = append(evidence, fmt.Sprintf("the scratch OpenBao (pid %d) is stopped", c.pid))
		}()
	}
	evidence = append(evidence, opened...)
	if err != nil {
		return evidence, err
	}
	files := map[string]string{
		"bao-token":      b.token,
		"s3-credentials": s3Credentials(access, secret),
		"main.tf":        workspace(cfg, b.addr, filepath.Join(work, "bao-token"), filepath.Join(work, "s3-credentials")),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			return evidence, err
		}
	}
	where := "s3://" + cfg.bucket + "/" + cfg.key
	if _, err := tofu(ctx, d.tofu, work, where, "init", "-input=false", "-lock=false", "-no-color"); err != nil {
		return evidence, err
	}
	out, err := tofu(ctx, d.tofu, work, where, "state", "pull")
	if err != nil {
		return evidence, err
	}
	var st struct {
		Serial    int64              `json:"serial"`
		Lineage   string             `json:"lineage"`
		Resources *[]json.RawMessage `json:"resources"`
	}
	// OpenTofu pulls an absent object as nothing or as an empty document:
	// no lineage, serial 0, no resources.
	parsed := json.Unmarshal(out, &st) == nil
	if len(bytes.TrimSpace(out)) == 0 || parsed && st.Lineage == "" && st.Serial == 0 && (st.Resources == nil || len(*st.Resources) == 0) {
		return evidence, fmt.Errorf("the bucket holds no state at %s", where)
	}
	if !parsed || st.Lineage == "" || st.Resources == nil {
		return evidence, fmt.Errorf("the state at %s did not open to a state document (no lineage or no resources)", where)
	}
	evidence = append(evidence, fmt.Sprintf("the state at %s opens with the backup: serial %d, lineage %s, %d resources", where, st.Serial, st.Lineage, len(*st.Resources)))
	if len(*st.Resources) != cfg.expect {
		return evidence, fmt.Errorf("the state at %s holds %d resources, the cutover recorded %d", where, len(*st.Resources), cfg.expect)
	}
	return append(evidence, fmt.Sprintf("the number of resources matches the recorded %d", cfg.expect)), nil
}

// openKey starts the scratch OpenBao in work and restores the key backup into
// its transit engine as the key tofu-state. The caller stops the child it
// returns, which is nil when none started.
func openKey(ctx context.Context, bin, work, backup string, d deps) (bao, *child, []string, error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return bao{}, nil, nil, err
	}
	b, c, n, err := serve(ctx, bin, work, hex.EncodeToString(tok), d)
	if err != nil {
		return b, c, nil, err
	}
	evidence := []string{fmt.Sprintf("a scratch OpenBao in dev mode answers on %s after %d probes", strings.TrimPrefix(b.addr, "http://"), n)}
	if err := b.post(ctx, "sys/mounts/transit", map[string]string{"type": "transit"}); err != nil {
		return b, c, evidence, fmt.Errorf("mount the transit engine of the scratch OpenBao: %w", err)
	}
	if err := b.post(ctx, "transit/restore/"+transitKey, map[string]string{"backup": backup}); err != nil {
		return b, c, evidence, fmt.Errorf("restore the key backup: %w", err)
	}
	return b, c, append(evidence, "the key backup is restored as the transit key "+transitKey), nil
}

// serve starts the scratch OpenBao on a free loopback port and waits until it
// answers. OpenBao takes an address, not an open socket, so the port is free
// again between the choice and its own listen, and another process can take
// it there: an OpenBao that ended because its port was taken is started again
// on another one, at most ports times. Every other end is the caller's error.
func serve(ctx context.Context, bin, work, token string, d deps) (bao, *child, int, error) {
	for try := 1; ; try++ {
		addr, err := d.listen()
		if err != nil {
			return bao{}, nil, 0, fmt.Errorf("find a free loopback port: %w", err)
		}
		c, err := d.start(bin, work, addr, token)
		if err != nil {
			return bao{}, nil, 0, err
		}
		b := bao{addr: "http://" + addr, token: token, client: d.client}
		n, err := b.ready(ctx, c, d.pause)
		if err == nil || try == ports || !c.portTaken() {
			return b, c, n, err
		}
	}
}

// portTaken tells whether the child ended because another process held its
// address (EADDRINUSE, in the words of the Go runtime OpenBao is built with).
func (c *child) portTaken() bool {
	select {
	case <-c.done:
		return strings.Contains(tail(c.log), "address already in use")
	default:
		return false
	}
}

// s3Credentials is the shared credentials file of the bucket's key pair.
func s3Credentials(access, secret string) string {
	return "[default]\naws_access_key_id = " + access + "\naws_secret_access_key = " + secret + "\n"
}

// readFile reads a file of the drill's inputs; an error names the file and
// never holds its content.
func readFile(path, what string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a file the sovereign-admin names
	if err != nil {
		return "", fmt.Errorf("read %s: %w", what, err)
	}
	if s := strings.TrimSpace(string(b)); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("%s %s is empty", what, path)
}

// workspace is the OpenTofu folder of the drill: the back end and the
// encryption of the base Workspace, with the scratch OpenBao as key provider.
func workspace(cfg config, addr, tokenFile, credsFile string) string {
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
`, cfg.bucket, cfg.key, cfg.region, cfg.endpoint, credsFile, addr, tokenFile, transitKey)
}

// undecrypted is OpenTofu's word that the state did not decrypt: its OpenBao
// key provider could not decrypt the state's data key ("failed to decrypt
// ciphertext"), or no method decrypted the state ("decryption failed"). The
// drill has seen the scratch OpenBao answer, so it is the backup that does
// not open the state, not an OpenBao out of reach.
var undecrypted = regexp.MustCompile(`(?i)failed\s+to\s+decrypt|decryption\s+failed`)

// tofu runs OpenTofu in dir; a state that the key backup does not open at
// where fails with an error of its own.
func tofu(ctx context.Context, r runner, dir, where string, args ...string) ([]byte, error) {
	name := "tofu " + strings.Join(args[:min(2, len(args))], " ")
	out, errOut, code, err := r.run(ctx, dir, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if code != 0 && undecrypted.MatchString(strings.Join(plainLines(errOut), " ")) {
		return nil, fmt.Errorf("the key backup does not open the state at %s: %s: exit %d: %s", where, name, code, lastLines(errOut))
	}
	if code != 0 {
		return nil, fmt.Errorf("%s: exit %d: %s", name, code, lastLines(errOut))
	}
	return out, nil
}

type execRunner struct{ bin, cliConfig string }

// stopGrace is how long a run that stops waits for OpenTofu after the
// interrupt before it kills it: an interrupted destroy finishes the calls in
// flight and writes the state, and a killed one loses from the state what it
// destroyed since the last write.
const stopGrace = 2 * time.Minute

// command is OpenTofu in dir. A run that stops (Ctrl-C, SIGTERM) interrupts
// it once, and kills it only after stopGrace; its own process group keeps
// the terminal's Ctrl-C from reaching it as a second interrupt, which
// OpenTofu reads as exit at once.
func (e execRunner) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.bin, args...) // #nosec G204 -- tofu with arguments of this package, no credential among them
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1"}
	if e.cliConfig != "" {
		cmd.Env = append(cmd.Env, "TF_CLI_CONFIG_FILE="+e.cliConfig)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = stopGrace
	return cmd
}

func (e execRunner) run(ctx context.Context, dir string, args ...string) ([]byte, []byte, int, error) {
	cmd := e.command(ctx, dir, args...)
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

// startBao starts OpenBao in dev mode on addr with the root token token,
// passed in the environment and kept off the command line. The dev server
// keeps its storage in memory, so nothing of the key outlives the process.
func startBao(bin, dir, addr, token string) (*child, error) {
	log := filepath.Join(dir, "openbao.log")
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- a file of the drill's own folder
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	cmd := exec.Command(bin, "server", "-dev", "-dev-no-store-token", "-dev-listen-address="+addr) // #nosec G204 -- the OpenBao binary the sovereign-admin names
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BAO_DEV_ROOT_TOKEN_ID=" + token}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the scratch OpenBao (%s): %w", bin, err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return &child{done: done, pid: cmd.Process.Pid, log: log, kill: func() { _ = cmd.Process.Kill(); <-done }}, nil
}

func loopback() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

func sleep(ctx context.Context) error {
	t := time.NewTimer(pause)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// bao is the scratch OpenBao, with its root token.
type bao struct {
	addr, token string
	client      *http.Client
}

// ready asks the scratch OpenBao for its health until it answers, it ends,
// or probes questions went unanswered.
func (b bao) ready(ctx context.Context, c *child, wait func(context.Context) error) (int, error) {
	for n := 1; ; n++ {
		select {
		case <-c.done:
			return n, fmt.Errorf("the scratch OpenBao ended before it answered: %s", strings.ReplaceAll(tail(c.log), b.token, "[token]"))
		default:
		}
		if code, _, err := b.call(ctx, http.MethodGet, "sys/health", nil); err == nil && code == http.StatusOK {
			return n, nil
		}
		if n >= probes {
			return n, fmt.Errorf("the scratch OpenBao did not answer %s/v1/sys/health in %d probes", b.addr, probes)
		}
		if err := wait(ctx); err != nil {
			return n, err
		}
	}
}

func (b bao) post(ctx context.Context, path string, body interface{}) error {
	code, out, err := b.call(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(out, &e)
		return fmt.Errorf("OpenBao answered %d to %s: %s", code, path, strings.Join(e.Errors, "; "))
	}
	return nil
}

// call sends one request; an error names the path and never the body.
func (b bao) call(ctx context.Context, method, path string, body interface{}) (int, []byte, error) {
	var in io.Reader
	if body != nil {
		j, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		in = bytes.NewReader(j)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, in)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Vault-Token", b.token)
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

// tail is the end of the scratch OpenBao's output.
func tail(log string) string {
	b, err := os.ReadFile(log) // #nosec G304 -- a file of the drill's own folder
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return "no output"
	}
	return lastLines(b)
}

// colour is a terminal colour sequence.
var colour = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// plainLines are the lines of a program's output that hold text, without the
// terminal colours and the box lines of OpenTofu's diagnostics.
func plainLines(b []byte) []string {
	var lines []string
	for _, l := range strings.Split(colour.ReplaceAllString(string(b), ""), "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "│╷╵ ")); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// lastLines is the end of a program's output for an error sentence.
func lastLines(b []byte) string {
	lines := plainLines(b)
	return strings.Join(lines[max(0, len(lines)-12):], " | ")
}
