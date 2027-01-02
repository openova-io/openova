// machine.go: the connection to the owner's machine and the actions of the
// first-boot program on it.

package givenserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
)

// dialTimeout is the time a server has to answer. One that gives no answer is
// given up after exactly this time, however it kept silent. Shorter in tests.
var dialTimeout = 30 * time.Second

// noAnswer is what a person reads about a server that gives no answer. A closed
// port, a machine that is silent and a port on which no SSH service answers read
// the same: what to look at is the same.
const noAnswer = "the server does not answer: check that it is switched on, that the address and the port are right, that its SSH service listens on that port, and that its firewall and its network let this installation in"

const (
	// maxOutput bounds what is kept of a command's output.
	maxOutput = 1 << 20
	// programOnMachine is where the node content puts the first-boot program,
	// recordOnMachine what that program changed on the machine
	// (core/cmd/sovereign-ops/internal/firstboot, machine.go).
	programOnMachine = "/usr/local/bin/sovereign-ops"
	recordOnMachine  = "/var/lib/catalyst/firstboot/machine.json"
)

// keepAlive lets the kernel ask an idle connection whether the machine is still
// there. One that died without a word fails after two minutes, so it ends the
// run and does not hang it.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 30 * time.Second, Count: 3}

// errRefusedKey is a machine that answered and does not let the key in. The
// handler of the credential check knows a refusal by the word "rejected".
var errRefusedKey = errors.New("the server rejected the key")

// login is how the owner lets the installation in.
type login struct {
	addr    string // host:port
	user    string
	hostKey string // SHA256:...
	signer  ssh.Signer
}

// machine is one open connection to the owner's machine.
type machine struct {
	c    *ssh.Client
	sudo string      // "" for root, else "sudo -n "
	stop func() bool // takes the connection off the run's context
}

// dial opens the connection, and is the one place of this package that does:
// the try, the look before the plan, the first boot, the wipe and every later
// look come through here. outbound checks the address that is dialled. Only the
// pinned host key is trusted.
func dial(ctx context.Context, l login) (*machine, error) {
	end := time.Now().Add(dialTimeout)
	d := outbound.Dialer(net.Dialer{Deadline: end, KeepAliveConfig: keepAlive})
	conn, err := d.DialContext(ctx, "tcp", l.addr)
	switch {
	case errors.Is(err, outbound.ErrUnknown):
		return nil, fmt.Errorf("the server was not reached: %w", err)
	case err != nil:
		// Also an address of this installation, which outbound refused: neither
		// the words nor the time may tell that one stands there. The log says it.
		return nil, silent(ctx, end, err)
	}
	unhook := context.AfterFunc(ctx, func() { _ = conn.Close() })
	_ = conn.SetDeadline(end)
	offered := ""
	c, chans, reqs, err := ssh.NewClientConn(conn, l.addr, &ssh.ClientConfig{
		User:    l.user,
		Auth:    []ssh.AuthMethod{ssh.PublicKeys(l.signer)},
		Timeout: dialTimeout,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if offered = ssh.FingerprintSHA256(key); offered != l.hostKey {
				return errors.New("another host key")
			}
			return nil
		},
		// A server shows one key of several. ed25519 comes first, as in the
		// client a person takes the fingerprint with.
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256},
	})
	if err != nil {
		unhook()
		_ = conn.Close()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case offered != "" && offered != l.hostKey:
			return nil, fmt.Errorf("the server at %s shows the host key %s and not the one given: if %s is what ssh-keygen -lf prints on the server itself, give that one; else another machine answers", l.addr, offered, offered)
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, fmt.Errorf("%w of the user %q at %s", errRefusedKey, l.user, l.addr)
		}
		// A server that showed its key, or whose SSH shares no algorithm with
		// this program, did answer.
		if _, spoke := errors.AsType[*ssh.AlgorithmNegotiationError](err); spoke || offered != "" {
			return nil, fmt.Errorf("the SSH session to %s did not open: %w", l.addr, err)
		}
		return nil, silent(ctx, end, err)
	}
	_ = conn.SetDeadline(time.Time{})
	m := &machine{c: ssh.NewClient(c, chans, reqs), stop: unhook}
	if l.user != "root" {
		m.sudo = "sudo -n "
	}
	return m, nil
}

// silent is the end of a try that got no answer. It waits until end, so the time
// it takes tells no more than the sentence does.
func silent(ctx context.Context, end time.Time, cause error) error {
	t := time.NewTimer(time.Until(end))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	}
	slog.Warn("given-server: the server does not answer", "err", cause)
	return &providers.NoAnswer{Text: noAnswer, Cause: cause}
}

func (m *machine) close() {
	m.stop()
	_ = m.c.Close()
}

// run runs one command in a session of its own. The output comes back also
// when the command failed.
func (m *machine) run(ctx context.Context, command string, stdin io.Reader) (stdout, stderr string, err error) {
	sess, err := m.c.NewSession()
	if err != nil {
		return "", "", fmt.Errorf("the connection to the server broke: %w", err)
	}
	defer func() { _ = sess.Close() }()
	var out, log tail
	sess.Stdout, sess.Stderr = &out, &log
	if stdin != nil {
		sess.Stdin = stdin
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case err = <-done:
		return out.String(), log.String(), err
	}
}

// tail keeps the end of what is written to it: the result line comes last.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - maxOutput; over > 0 {
		t.b = append([]byte(nil), t.b[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.ToValidUTF8(string(t.b), "") }

// architecture is the machine's own, in the words of the node content.
func (m *machine) architecture(ctx context.Context) (string, error) {
	out, log, err := m.run(ctx, "uname -m", nil)
	if err != nil {
		return "", fmt.Errorf("uname -m on the server: %w %s", err, lastLine(log))
	}
	switch a := strings.TrimSpace(out); a {
	case "x86_64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("the server has the processor architecture %q; a Sovereign runs on x86_64 and aarch64", a)
	}
}

// mayBeRoot fails when the user can not act as root without being asked.
func (m *machine) mayBeRoot(ctx context.Context) error {
	if m.sudo == "" {
		return nil
	}
	if _, log, err := m.run(ctx, "sudo -n true", nil); err != nil {
		return fmt.Errorf("the user can not use sudo without a password: let him (NOPASSWD in the sudo rules), or give root's key: %w %s", err, lastLine(log))
	}
	return nil
}

// record is the part of the machine's record this adapter reads.
type record struct {
	Installation string `json:"installation"`
	NodeIP       string `json:"nodeIP"`
	Kept         bool   `json:"kept"`
}

// record reads what the first-boot program changed; nil when it changed nothing.
func (m *machine) record(ctx context.Context) (*record, error) {
	if err := m.mayBeRoot(ctx); err != nil {
		return nil, err
	}
	out, log, err := m.run(ctx, fmt.Sprintf("if %[1]stest -e %[2]s; then %[1]scat %[2]s; else echo null; fi", m.sudo, recordOnMachine), nil)
	if err != nil {
		return nil, fmt.Errorf("read %s on the server: %w %s", recordOnMachine, err, lastLine(log))
	}
	var r *record
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return nil, fmt.Errorf("read %s on the server: %w", recordOnMachine, err)
	}
	return r, nil
}

// scratch is the name mktemp gives; nothing else is ever deleted by name.
var scratch = regexp.MustCompile(`^/var/tmp/catalyst\.[A-Za-z0-9]{8}$`)

// bring puts the first-boot program into a folder of its own and returns its
// path and the act that takes the folder away again. write gives the program's
// bytes; it fails when they are not the pinned ones, and then nothing is run.
func (m *machine) bring(ctx context.Context, write func(io.Writer) error) (program string, drop func(), err error) {
	out, log, err := m.run(ctx, "mktemp -d /var/tmp/catalyst.XXXXXXXX", nil)
	dir := strings.TrimSpace(out)
	if err == nil && !scratch.MatchString(dir) {
		err = fmt.Errorf("mktemp named it %q", dir)
	}
	if err != nil {
		return "", nil, fmt.Errorf("make a folder below /var/tmp on the server: %w %s", err, lastLine(log))
	}
	drop = func() {
		// Also after a cancelled run the folder goes.
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialTimeout)
		defer cancel()
		_, _, _ = m.run(c, "rm -rf -- "+dir, nil)
	}
	r, w := io.Pipe()
	wrote := make(chan error, 1)
	go func() {
		err := write(w)
		_ = w.CloseWithError(err)
		wrote <- err
	}()
	program = dir + "/sovereign-ops"
	_, log, err = m.run(ctx, "cat > "+program, r)
	_ = r.CloseWithError(errors.New("the server stopped reading"))
	if werr := <-wrote; err == nil || ctx.Err() != nil {
		err = werr
	}
	if err == nil {
		_, log, err = m.run(ctx, "chmod 700 "+program, nil)
	}
	if err != nil {
		drop()
		return "", nil, fmt.Errorf("bring the first-boot program onto the server: %w %s", err, lastLine(log))
	}
	return program, drop, nil
}

// answer is the result line of the first-boot program (internal/ops).
type answer struct {
	Result   string   `json:"result"`
	Evidence []string `json:"evidence"`
	Error    string   `json:"error"`
}

// ended is the last line of the evidence: how the action ended.
func (a answer) ended() string {
	if len(a.Evidence) == 0 {
		return ""
	}
	return a.Evidence[len(a.Evidence)-1]
}

// finding is one line of the evidence of a look, a preparation or a removal
// (core/cmd/sovereign-ops/internal/firstboot/given-machine.schema.json).
type finding struct {
	Check, State, Subject, Reason, Repair string
}

// tell gives the owner what the action found, was told or will change. What
// is in order is counted alone.
func (a answer) tell(progress func(string)) {
	fine := 0
	for _, line := range a.Evidence {
		var f finding
		if json.Unmarshal([]byte(line), &f) != nil || f.Check == "" {
			continue
		}
		if f.State == "ok" {
			fine++
			continue
		}
		text := f.Check
		if f.Subject != "" {
			text += " (" + f.Subject + ")"
		}
		text += ": " + f.Reason
		if f.Repair != "" {
			text += ". " + f.Repair
		}
		progress(text)
	}
	if fine > 0 {
		progress(fmt.Sprintf("%d checks of the server are in order", fine))
	}
}

// act runs one action of the first-boot program as root. Its arguments are
// this package's own words and values its own patterns let through; anything
// else goes over the standard input.
func (m *machine) act(ctx context.Context, program string, args []string, stdin io.Reader) (answer, error) {
	for _, a := range append([]string{program}, args...) {
		if !plainWord.MatchString(a) {
			return answer{}, fmt.Errorf("the word %q does not go onto a command line", a)
		}
	}
	out, log, err := m.run(ctx, m.sudo+program+" firstboot "+strings.Join(args, " "), stdin)
	if ctx.Err() != nil {
		return answer{}, ctx.Err()
	}
	var a answer
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if jerr := json.Unmarshal([]byte(lines[len(lines)-1]), &a); jerr != nil || a.Result == "" {
		return a, fmt.Errorf("%s gave no result on the server: %v %s", args[0], err, lastLine(log))
	}
	if err != nil || a.Result != "success" {
		if a.Error == "" {
			a.Error = fmt.Sprint(err)
		}
		return a, fmt.Errorf("%s: %s", args[0], a.Error)
	}
	return a, nil
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9./_=:-]+$`)

// lastLine is the last line of a command's own words that is not empty.
func lastLine(log string) string {
	lines := bytes.Split([]byte(strings.TrimSpace(log)), []byte("\n"))
	slices.Reverse(lines)
	for _, l := range lines {
		if s := strings.TrimSpace(string(l)); s != "" {
			return "(" + s + ")"
		}
	}
	return ""
}
