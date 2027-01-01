package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The OpenBao objects of SSH mode and the account a run logs in as on a machine.
//
// A run logs in to OpenBao with the projected token of its service account,
// mr-<machine namespace>, at the Kubernetes auth role machine-runner, and has
// a key pair of its own signed at the SSH role machine-ops: a user certificate
// for one principal, the name of the service account, valid for 30 minutes.
// The private key lives only in the memory of the run. A machine trusts the
// certificate authority of that role for the account catalyst-ops and lets it
// in only for the principal of its own namespace. The task enrol also logs in
// at the role workload, whose policy reads the subtree of the caller's own
// service account, to read the enrolment credential kept there (EnrolSecret).
const (
	OpenBaoAuthRole = "machine-runner"
	OpenBaoReadRole = "workload"
	OpenBaoSSHRole  = "machine-ops"
	SSHUser         = "catalyst-ops"
	PrincipalPrefix = "mr-"
	certTTL         = 30 * time.Minute
	certSkew        = 5 * time.Minute // how far the clock of OpenBao may run ahead of the runner's
	dialTimeout     = 30 * time.Second
	maxOutput       = 64 << 10
)

// errHostKeyMismatch is the host-key check refusing a key that is not pinned.
var errHostKeyMismatch = errors.New("host key not pinned")

// Principal is the SSH principal, and the service-account name, of the runs of
// the machines of one namespace.
func Principal(machineNamespace string) string { return PrincipalPrefix + machineNamespace }

// factsFile is the file the task facts stores.
type factsFile struct {
	HostKeys    []runresult.HostKey   `json:"hostKeys"`
	Fingerprint runresult.Fingerprint `json:"fingerprint"`
	OS          runresult.OS          `json:"os"`
}

// facts runs the task facts in SSH mode. A failed login or signature at OpenBao, or
// a machine that refuses the certificate, gives AuthFailed; a machine that cannot be
// reached gives Unreachable; a host key that is not pinned, or a fingerprint that is
// not the one of the inventory, gives IdentityMismatch and stores nothing.
func facts(ctx context.Context, cfg Config, env Env) taskResult {
	signer, validUntil, err := certificate(ctx, cfg, env)
	if err != nil {
		return notSigned(ctx, err)
	}
	return readFactsAs(ctx, cfg, env, signer, validUntil, cfg.PinnedHostKeys, TaskFacts)
}

// MessageLoginRefused begins the message of the outcome AuthFailed when the machine
// itself refused the login, and not OpenBao the signature of the certificate.
const MessageLoginRefused = "the machine at "

// notSigned is the result of a login or a signature at OpenBao that failed.
func notSigned(ctx context.Context, err error) taskResult {
	if ctx.Err() != nil {
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the certificate was signed"}
	}
	return taskResult{outcome: runresult.AuthFailed, message: "the certificate was not signed: " + err.Error()}
}

// readFactsAs logs in as catalyst-ops with the certificate, trusting only the pinned host
// keys, or the key offered when none is pinned, reads and stores the facts and writes the
// completion marker of the task.
func readFactsAs(ctx context.Context, cfg Config, env Env, signer ssh.Signer, validUntil time.Time, pins []runresult.HostKey, task string) taskResult {
	check := &hostKeyCheck{pins: pins}
	client, t := dial(ctx, cfg, env, signer, check)
	if t != nil {
		return *t
	}
	defer func() { _ = client.Close() }()
	if cfg.OSFamily == WindowsFamily {
		return windowsFactsAs(ctx, cfg, env, task, &scanSession{client: client}, check, certLead(validUntil), nil)
	}
	fp, osInfo := readFacts(ctx, sshCommander{client})
	if ctx.Err() != nil {
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the facts were read"}
	}
	if cfg.OSFamily == "" && osInfo.Family == "" {
		// No os-release: a machine of no declared family may be a Windows Server.
		id, err := readWinIdentity(ctx, envClock(env), &scanSession{client: client})
		if err == nil && (id.Build != "" || id.InstallationType != "") {
			return windowsFactsAs(ctx, cfg, env, task, &scanSession{client: client}, check, certLead(validUntil), &id)
		}
		if ctx.Err() != nil {
			return taskResult{outcome: runresult.Cancelled, message: "cancelled while the facts were read"}
		}
	}
	if FingerprintMismatch(cfg.ExpectedFingerprint, fp) {
		return taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + cfg.Address +
			" reports another fingerprint than the one the inventory knows"}
	}
	return factsDone(env, task, check, certLead(validUntil), fp, osInfo, "")
}

// certLead is the start of the message of a task done in SSH mode: the end of the
// certificate's validity.
func certLead(validUntil time.Time) string {
	return "certificate valid until " + validUntil.UTC().Format(time.RFC3339) + " (" + certTTL.String() + ")"
}

// factsDone stores the facts file, and any further file, writes the completion marker
// of the task (facts, or enrol after an enrolment) and returns its result; the message
// is lead, then note.
func factsDone(env Env, task string, check *hostKeyCheck, lead string, fp runresult.Fingerprint, osInfo runresult.OS,
	note string, more ...file) taskResult {
	keys := []runresult.HostKey{*check.seen}
	data, err := json.Marshal(factsFile{HostKeys: keys, Fingerprint: fp, OS: osInfo})
	if err != nil {
		return failed("the facts were not encoded: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.WorkDir, FileFacts), data, 0o600); err != nil {
		return failed("the facts were not written: %v", err)
	}
	if err := writeMarker(env, task); err != nil {
		return failed("the completion marker was not written: %v", err)
	}
	return taskResult{
		outcome: runresult.Succeeded,
		message: lead + note,
		files:   append([]file{{kind: KindFacts, name: FileFacts}}, more...),
		facts:   &runresult.Document{HostKeys: keys, Fingerprint: &fp, OS: &osInfo},
	}
}

// certificate logs in to OpenBao, signs a new key pair and returns its signer and
// the end of the certificate's validity.
func certificate(ctx context.Context, cfg Config, env Env) (ssh.Signer, time.Time, error) {
	hc := env.storeClient()
	baoToken, err := baoLogin(ctx, cfg, env, hc)
	if err != nil {
		return nil, time.Time{}, err
	}
	return sign(ctx, hc, cfg, baoToken)
}

// sign has a new key pair signed at the SSH role and returns its signer and the end of the
// certificate's validity.
func sign(ctx context.Context, hc *http.Client, cfg Config, baoToken string) (ssh.Signer, time.Time, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, time.Time{}, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, time.Time{}, err
	}
	principal := Principal(cfg.Machine.Namespace)
	var signed struct {
		Data struct {
			SignedKey string `json:"signed_key"`
		} `json:"data"`
	}
	body := map[string]string{
		"public_key":       strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
		"valid_principals": principal,
		"ttl":              certTTL.String(),
		"cert_type":        "user",
	}
	if err := openBao(ctx, hc, cfg.OpenBaoAddress, "/v1/ssh/sign/"+OpenBaoSSHRole, baoToken, body, &signed); err != nil {
		return nil, time.Time{}, err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(signed.Data.SignedKey))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("the signed key is not readable: %w", err)
	}
	cert, ok := key.(*ssh.Certificate)
	if !ok || cert.CertType != ssh.UserCert {
		return nil, time.Time{}, errors.New("the signed key is not a user certificate")
	}
	if len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != principal {
		return nil, time.Time{}, fmt.Errorf("the certificate is for %q, not for the principal %s", cert.ValidPrincipals, principal)
	}
	if cert.ValidBefore > math.MaxInt64 { // ssh.CertTimeInfinity: the run asked for minutes
		return nil, time.Time{}, errors.New("the certificate never expires")
	}
	if until := time.Unix(int64(cert.ValidBefore), 0); until.After(time.Now().Add(certTTL + certSkew)) {
		return nil, time.Time{}, fmt.Errorf("the certificate is valid until %s, longer than the %s asked", until.UTC().Format(time.RFC3339), certTTL)
	}
	keySigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, time.Time{}, err
	}
	signer, err := ssh.NewCertSigner(cert, keySigner)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("the certificate is not for the run's key: %w", err)
	}
	return signer, time.Unix(int64(cert.ValidBefore), 0), nil
}

// baoLogin logs in to OpenBao with the projected service-account token of the Job at the
// role machine-runner and returns the OpenBao token of the run.
func baoLogin(ctx context.Context, cfg Config, env Env, hc *http.Client) (string, error) {
	return baoLoginAt(ctx, cfg, env, hc, OpenBaoAuthRole)
}

// baoLoginAt logs in to OpenBao with the projected service-account token of the Job at
// one Kubernetes auth role and returns the OpenBao token.
func baoLoginAt(ctx context.Context, cfg Config, env Env, hc *http.Client, role string) (string, error) {
	jwt, err := fs.ReadFile(os.DirFS(filepath.Dir(env.TokenFile)), filepath.Base(env.TokenFile))
	if err != nil {
		return "", fmt.Errorf("the service-account token was not read: %w", err)
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	body := map[string]string{"role": role, "jwt": strings.TrimSpace(string(jwt))}
	if err := openBao(ctx, hc, cfg.OpenBaoAddress, "/v1/auth/kubernetes/login", "", body, &login); err != nil {
		return "", err
	}
	if login.Auth.ClientToken == "" {
		return "", errors.New("the OpenBao login gave no token")
	}
	return login.Auth.ClientToken, nil
}

// openBao posts body to one path of OpenBao and decodes the answer into out.
func openBao(ctx context.Context, hc *http.Client, address, path, token string, body, out any) error {
	_, err := baoRequest(ctx, hc, http.MethodPost, address, path, token, body, out)
	return err
}

// baoRequest sends one request to OpenBao, body as JSON when it is not nil, and decodes
// a 2xx answer into out. It returns the status code of the answer, 0 when none came; an
// answer other than 2xx is an error that carries OpenBao's own words.
func baoRequest(ctx context.Context, hc *http.Client, method, address, path, token string, body, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(address, "/")+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("OpenBao %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxOutput))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("OpenBao %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(answer, &e)
		return resp.StatusCode, fmt.Errorf("OpenBao %s answered %d: %s", path, resp.StatusCode, strings.Join(e.Errors, "; "))
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return resp.StatusCode, fmt.Errorf("OpenBao %s: the answer is not readable: %w", path, err)
	}
	return resp.StatusCode, nil
}

// hostKeyCheck trusts only the pinned host keys, or, at a machine's first run when
// none is pinned, the key the machine offers. It records the key offered.
type hostKeyCheck struct {
	pins []runresult.HostKey
	seen *runresult.HostKey
}

func (h *hostKeyCheck) callback(_ string, _ net.Addr, key ssh.PublicKey) error {
	got := runresult.HostKey{Type: key.Type(), SHA256: ssh.FingerprintSHA256(key)}
	h.seen = &got
	if len(h.pins) == 0 {
		return nil
	}
	for _, p := range h.pins {
		if p.Type == got.Type && p.SHA256 == got.SHA256 {
			return nil
		}
	}
	return errHostKeyMismatch
}

// algorithms are the host-key algorithms to offer: those of the pinned key types, so
// that the machine shows a key that can match; all of them when none is pinned.
func (h *hostKeyCheck) algorithms() []string {
	var out []string
	for _, p := range h.pins {
		algos := []string{p.Type}
		if p.Type == ssh.KeyAlgoRSA {
			algos = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
		}
		for _, a := range algos {
			if !contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// dial opens the SSH connection as catalyst-ops with the certificate. It returns the
// result of the task when the connection did not open.
func dial(ctx context.Context, cfg Config, env Env, signer ssh.Signer, check *hostKeyCheck) (*ssh.Client, *taskResult) {
	return dialAs(ctx, cfg, env, SSHUser, []ssh.AuthMethod{ssh.PublicKeys(signer)}, "the certificate", check)
}

// dialAs opens the SSH connection as user with the auth methods; what names the credential
// in the message of a machine that refuses it.
func dialAs(ctx context.Context, cfg Config, env Env, user string, auth []ssh.AuthMethod, what string, check *hostKeyCheck) (*ssh.Client, *taskResult) {
	port := env.SSHPort
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(cfg.Address, strconv.Itoa(port))
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &taskResult{outcome: runresult.Cancelled, message: "cancelled while " + addr + " was reached"}
		}
		return nil, &taskResult{outcome: runresult.Unreachable, message: addr + " was not reached: " + err.Error()}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:              user,
		Auth:              auth,
		HostKeyCallback:   check.callback,
		HostKeyAlgorithms: check.algorithms(),
		Timeout:           dialTimeout,
	})
	if err != nil {
		_ = conn.Close()
		return nil, dialFailed(ctx, addr, what, check, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

// dialFailed gives the result of an SSH handshake that failed.
func dialFailed(ctx context.Context, addr, what string, check *hostKeyCheck, err error) *taskResult {
	switch {
	case ctx.Err() != nil:
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled while the SSH session to " + addr + " opened"}
	case errors.Is(err, errHostKeyMismatch) && check.seen != nil:
		return &taskResult{outcome: runresult.IdentityMismatch, message: fmt.Sprintf(
			"the machine at %s offered the host key %s %s, which is not pinned", addr, check.seen.Type, check.seen.SHA256)}
	case strings.Contains(err.Error(), "no common algorithm for host key"):
		return &taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + addr +
			" offers no host key of the pinned types: " + err.Error()}
	case strings.Contains(err.Error(), "unable to authenticate"):
		return &taskResult{outcome: runresult.AuthFailed, message: MessageLoginRefused + addr +
			" refused " + what + ": " + err.Error()}
	default:
		return &taskResult{outcome: runresult.Unreachable, message: "the SSH session to " + addr + " did not open: " + err.Error()}
	}
}

// sshCommander runs each command in a session of its own.
type sshCommander struct{ c *ssh.Client }

func (s sshCommander) output(ctx context.Context, command string) (string, error) {
	sess, err := s.c.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = sess.Close() }()
	var out capped
	sess.Stdout = &out
	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-done:
		return out.String(), err
	}
}

// capped keeps the first 64 KiB written to it.
type capped struct{ b []byte }

func (c *capped) Write(p []byte) (int, error) {
	if room := maxOutput - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (c *capped) String() string { return strings.ToValidUTF8(string(c.b), "") }
