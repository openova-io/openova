package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// EnrolSecret is the path, below the OpenBao mount mounted/, of the one-time
// credential of the enrolment of one machine: the account and password a
// sovereign-admin gave for a machine that was discovered, not provisioned. It
// lives in the subtree of the service account of the runs of the machine's
// namespace, machine-ops/sa/mr-<namespace>/, which the role workload lets that
// account alone read; the last element names the machine. The route that
// starts the enrolment writes a new version of it, the run reads that version
// once and the controller destroys it when the run is over, each with this
// path. It is stored nowhere else.
func EnrolSecret(machine Ref) string {
	return "machine-ops/sa/" + Principal(machine.Namespace) + "/enrol-" + machine.Name + "/e1"
}

// enrolStep is one step of the enrolment, run as root on the machine. The
// playbook enrol.yml has the same steps with the same commands.
type enrolStep struct {
	Name    string
	Command string
}

// The placeholders of the steps, replaced by the shell-quoted values.
const (
	enrolCAKey     = "{{ ca_public_key | quote }}"
	enrolPrincipal = "{{ principal | quote }}"
)

// enrolSteps give the machine the account catalyst-ops the way a provisioned
// machine has it: no password, sudo without one, and SSH logins only with a
// certificate of the user CA of OpenBao for the principal of the machine's
// namespace. The sshd settings apply to catalyst-ops alone, so the machine's
// other accounts and any CA it trusts already keep working; a configuration
// sshd does not accept is removed again before sshd is reloaded.
var enrolSteps = []enrolStep{
	{"Create the account catalyst-ops",
		"{ id -u catalyst-ops >/dev/null 2>&1 || useradd --create-home --shell /bin/bash catalyst-ops; } && usermod --password '*' catalyst-ops"},
	{"Let catalyst-ops use sudo without a password",
		"printf '%s\\n' 'catalyst-ops ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/catalyst-ops.new && chmod 0440 /etc/sudoers.d/catalyst-ops.new && visudo -cqf /etc/sudoers.d/catalyst-ops.new && mv /etc/sudoers.d/catalyst-ops.new /etc/sudoers.d/catalyst-ops"},
	{"Install the user CA key of OpenBao",
		"printf '%s\\n' " + enrolCAKey + " > /etc/ssh/catalyst_user_ca.pub && chmod 0644 /etc/ssh/catalyst_user_ca.pub"},
	{"Allow the principal of the namespace",
		"mkdir -p /etc/ssh/auth_principals && printf '%s\\n' " + enrolPrincipal + " > /etc/ssh/auth_principals/catalyst-ops && chmod 0644 /etc/ssh/auth_principals/catalyst-ops"},
	{"Configure and check sshd for catalyst-ops",
		"mkdir -p /etc/ssh/sshd_config.d && printf '%s\\n' 'Match User catalyst-ops' '  TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub' '  AuthorizedPrincipalsFile /etc/ssh/auth_principals/%u' '  AuthenticationMethods publickey' 'Match all' > /etc/ssh/sshd_config.d/00-catalyst-ops.conf && chmod 0644 /etc/ssh/sshd_config.d/00-catalyst-ops.conf && /usr/sbin/sshd -t && /usr/sbin/sshd -T -C user=catalyst-ops,host=localhost,addr=127.0.0.1 | grep -qix 'trustedusercakeys /etc/ssh/catalyst_user_ca.pub' || { rm -f /etc/ssh/sshd_config.d/00-catalyst-ops.conf; exit 1; }"},
	{"Reload sshd",
		"systemctl reload ssh.service 2>/dev/null || systemctl reload sshd.service 2>/dev/null || kill -HUP \"$(cat /run/sshd.pid)\""},
}

// enrolRedial are the waits before each login with the certificate after sshd
// was reloaded: a reload by signal ends before sshd reads its configuration.
var enrolRedial = []time.Duration{0, 2 * time.Second, 5 * time.Second}

// enrol runs the task enrol in SSH mode: it reads the one-time credential from
// OpenBao with a token of the role workload, logs in with it, configures the
// account catalyst-ops, and then reads the facts with a certificate signed
// with a token of the role machine-runner, as the task facts does, pinning the
// host key the machine offered to the password login. The password never
// appears in a message.
func enrol(ctx context.Context, cfg Config, env Env) taskResult {
	t, password := enrolRun(ctx, cfg, env)
	if password != "" {
		t.message = strings.ReplaceAll(t.message, password, "[redacted]")
	}
	return t
}

// enrolRun is enrol; it returns the password once it was read.
func enrolRun(ctx context.Context, cfg Config, env Env) (taskResult, string) {
	hc := &http.Client{Timeout: dialTimeout}
	// The credential is in the subtree of the run's own service account, which the
	// role workload reads; the role machine-runner does not.
	readToken, err := baoLoginAt(ctx, cfg, env, hc, OpenBaoReadRole)
	if err != nil {
		return notRead(ctx, err), ""
	}
	// The certificate is signed with the role machine-runner; both logins are done
	// before the machine is touched.
	token, err := baoLogin(ctx, cfg, env, hc)
	if err != nil {
		return notSigned(ctx, err), ""
	}
	var kv struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	// The version the run was made with: a later enrolment of the machine writes a
	// newer one, which this run never reads.
	read := "/v1/mounted/data/" + EnrolSecret(cfg.Machine) + "?version=" + strconv.FormatInt(cfg.EnrolVersion, 10)
	if _, err := baoRequest(ctx, hc, http.MethodGet, cfg.OpenBaoAddress, read, readToken, nil, &kv); err != nil {
		return notRead(ctx, err), ""
	}
	user, password := kv.Data.Data["username"], kv.Data.Data["password"]
	if user == "" || password == "" {
		return notRead(ctx, errors.New("it has no username or no password")), password
	}
	ca, err := caPublicKey(ctx, hc, cfg.OpenBaoAddress)
	if err != nil {
		if ctx.Err() != nil {
			return taskResult{outcome: runresult.Cancelled, message: "cancelled while the SSH CA key was read"}, password
		}
		return failed("the SSH CA key was not read: %v", err), password
	}
	check := &hostKeyCheck{pins: cfg.PinnedHostKeys}
	auth := []ssh.AuthMethod{ssh.Password(password), ssh.KeyboardInteractive(answer(password))}
	client, t := dialAs(ctx, cfg, env, user, auth, "the enrolment credential", check)
	if t != nil {
		return *t, password
	}
	t = configure(ctx, client, user, password, ca, Principal(cfg.Machine.Namespace))
	_ = client.Close()
	if t != nil {
		return *t, password
	}
	signer, validUntil, err := sign(ctx, hc, cfg, token)
	if err != nil {
		return notSigned(ctx, err), password
	}
	pins := []runresult.HostKey{*check.seen}
	var r taskResult
	for _, wait := range enrolRedial {
		select {
		case <-ctx.Done():
			return taskResult{outcome: runresult.Cancelled, message: "cancelled while sshd was reloaded"}, password
		case <-time.After(wait):
		}
		r = readFactsAs(ctx, cfg, env, signer, validUntil, pins, TaskEnrol)
		if r.outcome != runresult.Unreachable && r.outcome != runresult.AuthFailed {
			break
		}
	}
	if r.outcome == runresult.Succeeded {
		r.message = "enrolled as " + SSHUser + "; " + r.message
	}
	return r, password
}

// notRead is the result of a credential that was not read from OpenBao.
func notRead(ctx context.Context, err error) taskResult {
	if ctx.Err() != nil {
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the enrolment credential was read"}
	}
	return taskResult{outcome: runresult.AuthFailed, message: "the enrolment credential was not read: " + err.Error()}
}

// answer gives the password to every question of a keyboard-interactive login
// that hides the answer, and nothing to the others.
func answer(password string) ssh.KeyboardInteractiveChallenge {
	return func(_, _ string, questions []string, echos []bool) ([]string, error) {
		out := make([]string, len(questions))
		for i := range questions {
			if i < len(echos) && !echos[i] {
				out[i] = password
			}
		}
		return out, nil
	}
}

// caPublicKey reads the public key of the user CA of the SSH role, which
// OpenBao serves without a token, and returns it as one authorized-keys line.
func caPublicKey(ctx context.Context, hc *http.Client, address string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(address, "/")+"/v1/ssh/public_key", nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutput))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OpenBao /v1/ssh/public_key answered %d", resp.StatusCode)
	}
	key, _, _, rest, err := ssh.ParseAuthorizedKey(body)
	if err != nil {
		return "", fmt.Errorf("the key is not readable: %w", err)
	}
	if strings.TrimSpace(string(rest)) != "" {
		return "", errors.New("the answer has more than one key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
}

// configure runs the steps of the enrolment in order, with sudo and the
// password unless the credential is root's; it stops at the first step that
// fails and returns its result, or nil when every step ran.
func configure(ctx context.Context, c *ssh.Client, user, password, ca, principal string) *taskResult {
	values := strings.NewReplacer(enrolCAKey, shellWord(ca), enrolPrincipal, shellWord(principal))
	for _, s := range enrolSteps {
		out, err := asRoot(ctx, c, user, password, values.Replace(s.Command))
		if ctx.Err() != nil {
			return &taskResult{outcome: runresult.Cancelled, message: "cancelled while the step \"" + s.Name + "\" ran"}
		}
		if err != nil {
			return &taskResult{outcome: runresult.Failed, message: fmt.Sprintf("the step %q failed: %v: %s", s.Name, err, strings.TrimSpace(out))}
		}
	}
	return nil
}

// asRoot runs one command as root in a session of its own and returns its
// output and error output.
func asRoot(ctx context.Context, c *ssh.Client, user, password, command string) (string, error) {
	sess, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = sess.Close() }()
	line := "sh -c " + shellWord(command)
	if user != "root" {
		line = "sudo -S -p '' " + line
		sess.Stdin = strings.NewReader(password + "\n")
	}
	var stdout, stderr capped
	sess.Stdout, sess.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	go func() { done <- sess.Run(line) }()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-done:
		return stderr.String() + stdout.String(), err
	}
}
