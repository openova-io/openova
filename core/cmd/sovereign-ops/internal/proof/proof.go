// Package proof is the independence proof of the step egress-block-test,
// run under the deny-egress hold. The subcommand independence-proof has four
// phases: call-home dials every mothership host, none of which may answer;
// hold reads each region's hold back and gives the window length; probes runs
// the four probes of independence; region-verdict, after the hold, writes each
// region's result under its SOVEREIGN_REGION_KEY. independence-begin opens an
// attempt of the step: it removes every record the proof owns and names the
// attempt's run id. origin-login-drop, the last command of a step that passed,
// removes the login of the origin registry from the pull Secret of every
// region and records the attempt's success.
//
// Every record of the proof is stamped "<run>:<value>" with the run id of the
// attempt that wrote it, so the gate (SOV-G07) judges one attempt; the
// per-region verdicts of region-verdict are not, as the step's own verdict
// lines are not (check SOV-G02 reads them as they are). A probe records "pass"
// only when it ran and its object was accepted, made Ready and removed again;
// anything else is "fail:<reason>". A probe that did not pass is a record the
// gate judges, not a failure of the step: the phase probes fails only when it
// cannot read, record or hold.
package proof

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
)

// Kubectl runs kubectl against one region: kubeconfig "" is the region the
// step runs in. stdin carries every manifest, so no Secret data is ever an
// argument.
type Kubectl func(ctx context.Context, kubeconfig string, stdin []byte, args ...string) ([]byte, error)

// ExecKubectl is the Kubectl of a step: the kubectl binary of its container.
func ExecKubectl(ctx context.Context, kubeconfig string, stdin []byte, args ...string) ([]byte, error) {
	full := args
	if kubeconfig != "" {
		full = append([]string{"--kubeconfig", kubeconfig}, args...)
	}
	cmd := exec.CommandContext(ctx, "kubectl", full...) // #nosec G204 -- kubectl with the fixed verbs of this package
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Region is one cluster of the Sovereign: the primary, named "primary", or a
// secondary, named by its kubeconfig file.
type Region struct{ Name, Kubeconfig string }

// Regions returns the primary and then every secondary of dir, by name.
func Regions(dir string) []Region {
	out := []Region{{Name: "primary"}}
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	sort.Strings(files)
	for _, f := range files {
		out = append(out, Region{Name: strings.TrimSuffix(filepath.Base(f), ".yaml"), Kubeconfig: f})
	}
	return out
}

// Config is what independence-proof is run with.
type Config struct {
	FQDN, Run                   string
	VarsNamespace, VarsName     string
	StatusNamespace, StatusName string
	SecondaryDir, PullSecretNS  string
	CertNamespace               string
	CertTimeout, MailTimeout    time.Duration
	APIURL, TokenFile, PlanSlug string
	OrgTimeout, Interval        time.Duration
	// CleanupTimeout bounds the removal of what a probe created; the removal
	// runs on its own context, so it also runs when the step is cut.
	CleanupTimeout time.Duration
}

// Prober runs the probes. Dial and HTTP are the network of the step.
type Prober struct {
	Cfg     Config
	Kubectl Kubectl
	HTTP    *http.Client
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	// MailRoots are the authorities the mail server's certificate is checked
	// against; nil is the system's, as for the sign-in sender.
	MailRoots *x509.CertPool
	// Now and Sleep are the clock of every wait; nil is the real one.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	// left names what a clean-up could not remove; notes are the reasons a
	// probe gives beside its record.
	left, notes []string
}

// Keys are the status keys of the four probes, in the order they run.
var Keys = []string{"proof.certificate", "proof.mail", "proof.organization", "proof.inbound"}

var runRE = regexp.MustCompile(`^[a-z0-9]{1,24}$`)

const usage = "usage: independence-proof [--phase call-home|hold|probes|region-verdict] [--hosts <urls>] [--call-home-timeout <s>] [--regions <names>] [--duration <s>] [--new-failures <n>] [--fqdn <fqdn>] [--run <id>] [--status-namespace <ns>] [--status-configmap <name>] [--variables-namespace <ns>] [--variables-name <configmap>] [--secondary-kubeconfigs <dir>] [--pull-secret-namespace <ns>] [--cert-namespace <ns>] [--cert-timeout <d>] [--mail-timeout <d>] [--api-url <url>] [--token-file <file>] [--plan-slug <plan>] [--org-timeout <d>] [--interval <d>] [--cleanup-timeout <d>] [--failed-regions <file>] [--own-region-failures <file>]"

// phaseArgs are the flags of the phases.
type phaseArgs struct {
	phase, hosts, regions          string
	timeout, duration, newFailures int
	// failedRegions and ownFailures are the step's record files the phase
	// region-verdict reads.
	failedRegions, ownFailures string
}

// valid reports whether a phase has what it needs: hold and probes write the
// status ConfigMap and read the variables document; probes names the zone;
// region-verdict writes the status ConfigMap from the step's two record files.
func valid(c Config, a phaseArgs) bool {
	if !runRE.MatchString(c.Run) || a.timeout <= 0 || a.duration < 0 {
		return false
	}
	status := c.StatusNamespace != "" && c.StatusName != "" && c.VarsName != ""
	switch a.phase {
	case "call-home":
		return true
	case "hold":
		return status
	case "probes":
		return status && c.FQDN != ""
	case "region-verdict":
		return c.StatusNamespace != "" && c.StatusName != "" && a.failedRegions != "" && a.ownFailures != ""
	}
	return false
}

// Main is the subcommand independence-proof. The fqdn and the status
// ConfigMap default to the step's SOVEREIGN_FQDN, CUTOVER_NAMESPACE and
// STATUS_CONFIGMAP.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var c Config
	var a phaseArgs
	fs := flag.NewFlagSet("independence-proof", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&a.phase, "phase", "", "")
	fs.StringVar(&a.hosts, "hosts", "", "")
	fs.IntVar(&a.timeout, "call-home-timeout", 10, "")
	fs.StringVar(&a.regions, "regions", "", "")
	fs.IntVar(&a.duration, "duration", 0, "")
	fs.IntVar(&a.newFailures, "new-failures", -1, "")
	fs.StringVar(&c.FQDN, "fqdn", os.Getenv("SOVEREIGN_FQDN"), "")
	fs.StringVar(&c.Run, "run", strconv.FormatInt(time.Now().Unix(), 10), "")
	fs.StringVar(&c.VarsNamespace, "variables-namespace", "flux-system", "")
	fs.StringVar(&c.VarsName, "variables-name", "", "")
	fs.StringVar(&c.StatusNamespace, "status-namespace", os.Getenv("CUTOVER_NAMESPACE"), "")
	fs.StringVar(&c.StatusName, "status-configmap", os.Getenv("STATUS_CONFIGMAP"), "")
	fs.StringVar(&c.SecondaryDir, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	fs.StringVar(&c.PullSecretNS, "pull-secret-namespace", "flux-system", "")
	fs.StringVar(&c.CertNamespace, "cert-namespace", "cert-manager", "")
	fs.DurationVar(&c.CertTimeout, "cert-timeout", 5*time.Minute, "")
	fs.DurationVar(&c.MailTimeout, "mail-timeout", time.Minute, "")
	fs.StringVar(&c.APIURL, "api-url", "http://catalyst-api.catalyst-system.svc.cluster.local:8080", "")
	fs.StringVar(&c.TokenFile, "token-file", "/var/run/secrets/kubernetes.io/serviceaccount/token", "")
	fs.StringVar(&c.PlanSlug, "plan-slug", "s", "")
	fs.DurationVar(&c.OrgTimeout, "org-timeout", 10*time.Minute, "")
	fs.DurationVar(&c.Interval, "interval", 5*time.Second, "")
	fs.DurationVar(&c.CleanupTimeout, "cleanup-timeout", 20*time.Second, "")
	fs.StringVar(&a.failedRegions, "failed-regions", "", "")
	fs.StringVar(&a.ownFailures, "own-region-failures", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !valid(c, a) {
		return nil, errors.New(usage)
	}
	p := &Prober{Cfg: c, Kubectl: ExecKubectl, HTTP: &http.Client{Timeout: 30 * time.Second}, Dial: (&net.Dialer{}).DialContext}
	switch a.phase {
	case "call-home":
		p.HTTP = callHomeClient(time.Duration(a.timeout) * time.Second)
		return p.CallHome(ctx, strings.Fields(a.hosts))
	case "hold":
		return p.Hold(ctx, p.named(a.regions), a.duration)
	case "region-verdict":
		return p.Verdict(ctx, Regions(c.SecondaryDir), a.failedRegions, a.ownFailures), nil
	case "probes":
		return p.Probes(ctx, p.named(a.regions), a.newFailures)
	}
	return nil, errors.New(usage)
}

// errProbeFailed is the error of Run when a probe did not pass.
var errProbeFailed = errors.New("independence proof failed")

// Run runs the four probes, records them stamped with the attempt's run id in
// the status ConfigMap and fails with errProbeFailed when one did not pass. A
// probe that the cut of the step (its context) prevents records fail:cut; the
// record itself and every clean-up run on their own bounded context, so what
// could not be removed is named on the record leftBehind.
func (p *Prober) Run(ctx context.Context) ([]string, error) {
	vars, err := p.variables(ctx, "")
	if err != nil {
		return nil, err
	}
	probes := []func() string{
		func() string { return p.certificate(ctx, vars) },
		func() string { return p.mail(ctx, vars) },
		func() string { return p.organization(ctx) },
		func() string { return p.inbound(ctx) },
	}
	data := map[string]any{}
	var evidence, failed []string
	for i, k := range Keys {
		got := "fail:cut"
		if ctx.Err() == nil {
			got = probes[i]()
		}
		data[k] = p.stamp(got)
		evidence = append(evidence, k+"="+got)
		if got != "pass" {
			failed = append(failed, k+"="+got)
		}
	}
	evidence = append(evidence, p.notes...)
	if len(p.left) > 0 {
		data[LeftRecord] = p.stamp(strings.Join(p.left, ", "))
		evidence = append(evidence, "left behind: "+strings.Join(p.left, ", "))
	}
	rctx, cancel := p.cleanup(ctx)
	defer cancel()
	if err := p.record(rctx, data); err != nil {
		return evidence, err
	}
	if len(failed) > 0 {
		return evidence, fmt.Errorf("%w: %s", errProbeFailed, strings.Join(failed, ", "))
	}
	return evidence, nil
}

// stamp is a record's value with the attempt's run id.
func (p *Prober) stamp(v string) string { return p.Cfg.Run + ":" + v }

// cleanup is the context of a clean-up: it outlives the cut of the step and is
// bound by CleanupTimeout.
func (p *Prober) cleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), p.Cfg.CleanupTimeout)
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Prober) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// configMap returns the data of a ConfigMap of one region: nil when the
// ConfigMap is absent, an empty map when it holds no data.
func (p *Prober) configMap(ctx context.Context, kubeconfig, ns, name string) (map[string]string, error) {
	out, err := p.Kubectl(ctx, kubeconfig, nil, "-n", ns, "get", "configmap", name, "--ignore-not-found", "-o", "json")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &cm); err != nil {
		return nil, err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return cm.Data, nil
}

// secret returns the data of a Secret of the region the step runs in: an
// error when it is absent.
func (p *Prober) secret(ctx context.Context, ns, name string) (map[string][]byte, error) {
	out, err := p.Kubectl(ctx, "", nil, "-n", ns, "get", "secret", name, "--ignore-not-found", "-o", "json")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, errors.New("it does not exist")
	}
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, err
	}
	return s.Data, nil
}

// variables reads the variables document of one region (kubeconfig "" is the
// region the step runs in). An absent document fails: its values are never
// read as empty.
func (p *Prober) variables(ctx context.Context, kubeconfig string) (map[string]string, error) {
	vars, err := p.configMap(ctx, kubeconfig, p.Cfg.VarsNamespace, p.Cfg.VarsName)
	if err == nil && vars == nil {
		err = errors.New("it does not exist")
	}
	if err != nil {
		return nil, fmt.Errorf("read the variables document %s/%s: %w", p.Cfg.VarsNamespace, p.Cfg.VarsName, err)
	}
	return vars, nil
}

// ready reports whether the object kubectl printed as JSON has the condition
// Ready True; gone reports an empty answer.
func ready(out []byte) bool {
	var o struct {
		Status struct {
			Conditions []struct{ Type, Status string } `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(out, &o) != nil {
		return false
	}
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" && c.Status == "True" {
			return true
		}
	}
	return false
}

// wait polls cond every Interval until it holds or timeout passes.
func (p *Prober) wait(ctx context.Context, timeout time.Duration, cond func() bool) bool {
	deadline := p.now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if p.now().After(deadline) || p.sleep(ctx, p.Cfg.Interval) != nil {
			return false
		}
	}
}

// certificate issues proof-<run>.<fqdn> from the wildcard issuer of the
// Sovereign's own zone, waits for Ready and deletes it with its Secret.
func (p *Prober) certificate(ctx context.Context, vars map[string]string) string {
	if vars["DNS_MODE"] == "upstream-managed" {
		return "fail:dns-upstream-managed"
	}
	issuer := vars["WILDCARD_CERT_ISSUER"]
	if issuer == "" {
		return "fail:no-wildcard-issuer"
	}
	name := "proof-" + p.Cfg.Run
	ns := p.Cfg.CertNamespace
	cert, _ := json.Marshal(map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]string{"bp.openova.io/independence-proof": p.Cfg.Run}},
		"spec": map[string]any{
			"secretName": name + "-tls",
			"dnsNames":   []string{name + "." + p.Cfg.FQDN},
			"issuerRef":  map[string]string{"name": issuer, "kind": "ClusterIssuer", "group": "cert-manager.io"},
		},
	})
	if _, err := p.Kubectl(ctx, "", cert, "apply", "-f", "-"); err != nil {
		// The apply may have arrived before it failed or was cut.
		p.removeCertificate(ctx, ns, name)
		return "fail:certificate-not-created"
	}
	ok := p.wait(ctx, p.Cfg.CertTimeout, func() bool {
		out, err := p.Kubectl(ctx, "", nil, "-n", ns, "get", "certificate", name, "--ignore-not-found", "-o", "json")
		return err == nil && ready(out)
	})
	removed := p.removeCertificate(ctx, ns, name)
	switch {
	case !ok:
		return "fail:certificate-not-ready"
	case !removed:
		return "fail:certificate-not-deleted"
	}
	return "pass"
}

// removeCertificate deletes the proof Certificate and its Secret on the
// clean-up context and names what it could not remove.
func (p *Prober) removeCertificate(ctx context.Context, ns, name string) bool {
	cctx, cancel := p.cleanup(ctx)
	defer cancel()
	removed := true
	for _, o := range [][2]string{{"certificate", name}, {"secret", name + "-tls"}} {
		if _, err := p.Kubectl(cctx, "", nil, "-n", ns, "delete", o[0], o[1], "--ignore-not-found"); err != nil {
			p.left = append(p.left, o[0]+" "+ns+"/"+o[1])
			removed = false
		}
	}
	return removed
}

// mail hands one message for postmaster@<fqdn> to the server the catalyst-api's
// sign-in sender uses, read by the one reader both share
// (mailsettings.Read): on a Sovereign with its own mail the address in
// catalyst-system/sovereign-smtp-credentials (mail.<fqdn>:587), on one with a
// relay the relay of the variables document. It sends the way the sender does
// (SendMail of core/services/shared/mailsettings): it greets with the domain of
// the sender address, starts TLS whenever the server offers it, with the
// certificate checked against the host name the sender checks, and logs in with
// the settings' user. A setting the sender refuses, or one the reader finds
// incomplete, fails with the reader's reason as note.
// With MAIL_MODE parent this Sovereign has no mail server: the parent sends its
// notices (ADR-0044), so nothing is dialed and the evidence says so.
func (p *Prober) mail(ctx context.Context, vars map[string]string) string {
	var relay map[string][]byte
	src := mailsettings.Source{
		Variables: func(context.Context) (map[string]string, error) { return vars, nil },
		Local: func(ctx context.Context) (map[string][]byte, error) {
			return p.secret(ctx, mailsettings.Namespace, mailsettings.ObjectName)
		},
		RelayKey: func(ctx context.Context, key string) (string, error) {
			if relay == nil {
				d, err := p.secret(ctx, mailsettings.Namespace, mailsettings.RelayObject)
				if err != nil {
					return "", err
				}
				relay = d
			}
			v, ok := relay[key]
			if !ok {
				return "", fmt.Errorf("no %s", key)
			}
			return string(v), nil
		},
		RelayAt: mailsettings.RelayMount,
	}
	got := mailsettings.Read(ctx, src, mailsettings.Defaults())
	switch {
	case got.Parent && vars["ORIGIN_PARENT_NOTIFY_URL"] == "":
		p.notes = append(p.notes, "proof.mail: MAIL_MODE is parent and ORIGIN_PARENT_NOTIFY_URL is empty")
		return "fail:mail-settings-incomplete"
	case got.Parent:
		p.notes = append(p.notes, "mail: through the parent")
		return "pass"
	case got.Refused != nil:
		p.notes = append(p.notes, "proof.mail: "+got.Refused.Error())
		return "fail:mail-settings-refused"
	case got.Incomplete != nil:
		p.notes = append(p.notes, "proof.mail: "+got.Incomplete.Error())
		return "fail:mail-settings-incomplete"
	}
	s := got.Settings
	ctx, cancel := context.WithTimeout(ctx, p.Cfg.MailTimeout)
	defer cancel()
	conn, err := p.Dial(ctx, "tcp", s.Addr())
	if err != nil {
		return "fail:mail-unreachable"
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		_ = conn.Close()
		return "fail:mail-unreachable"
	}
	defer func() { _ = c.Close() }()
	if err := c.Hello(s.From[strings.LastIndex(s.From, "@")+1:]); err != nil {
		return "fail:mail-refused"
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: s.Host, RootCAs: p.MailRoots, MinVersion: tls.VersionTLS12}); err != nil {
			return "fail:mail-tls"
		}
	}
	if s.User != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return "fail:mail-login-not-offered"
		}
		if err := c.Auth(smtp.PlainAuth("", s.User, s.Pass, s.Host)); err != nil {
			return "fail:mail-login-refused"
		}
	}
	if c.Mail(s.From) != nil || c.Rcpt("postmaster@"+p.Cfg.FQDN) != nil {
		return "fail:mail-refused"
	}
	w, err := c.Data()
	if err != nil {
		return "fail:mail-refused"
	}
	msg := "From: <" + s.From + ">\r\nTo: <postmaster@" + p.Cfg.FQDN + ">\r\nSubject: independence proof " + p.Cfg.Run +
		"\r\n\r\nThe Sovereign " + p.Cfg.FQDN + " accepted this message inside the egress hold.\r\n"
	if _, err := io.WriteString(w, msg); err != nil || w.Close() != nil {
		return "fail:mail-not-accepted"
	}
	_ = c.Quit()
	return "pass"
}

// deleted reports an answer of the internal route that accepted a DELETE.
func deleted(code int) bool {
	return code == http.StatusOK || code == http.StatusAccepted || code == http.StatusNoContent
}

// organization creates Organization proof-<run> through the internal route
// of the console API, in billing mode showback, waits for Ready, deletes it
// and waits until it is gone.
func (p *Prober) organization(ctx context.Context) string {
	token, err := os.ReadFile(p.Cfg.TokenFile) // #nosec G304 -- the token of the step's service account
	if err != nil {
		return "fail:no-token"
	}
	slug := "proof-" + p.Cfg.Run
	body, _ := json.Marshal(map[string]string{
		"slug": slug, "displayName": "Independence proof " + p.Cfg.Run, "ownerEmail": "postmaster@" + p.Cfg.FQDN,
		"planSlug": p.Cfg.PlanSlug, "billingMode": "showback", "tenantID": slug, "eventID": slug,
	})
	base := strings.TrimSuffix(p.Cfg.APIURL, "/") + "/api/v1/internal/organizations"
	call := func(ctx context.Context, method, url string, body []byte) int {
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			return 0
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := p.HTTP.Do(req) // #nosec G107 -- the console API of --api-url
		if err != nil {
			return 0
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	// remove deletes the proof Organization on the clean-up context; the
	// route answers 503 while it cannot act yet, so the DELETE is asked
	// again within CleanupTimeout.
	remove := func() int {
		cctx, cancel := p.cleanup(ctx)
		defer cancel()
		deadline := p.now().Add(p.Cfg.CleanupTimeout)
		for {
			code := call(cctx, http.MethodDelete, base+"/"+slug+"?tenant="+slug, nil) // the tenantID of the order
			if code != http.StatusServiceUnavailable || !p.now().Before(deadline) || p.sleep(cctx, p.Cfg.Interval) != nil {
				return code
			}
		}
	}
	if code := call(ctx, http.MethodPost, base, body); code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		// No answer: the create may still have arrived, so the proof
		// Organization is deleted all the same.
		if code == 0 && !deleted(remove()) {
			p.left = append(p.left, "organization "+slug)
		}
		return fmt.Sprintf("fail:organization-not-created-%d", code)
	}
	get := func() []byte {
		out, err := p.Kubectl(ctx, "", nil, "get", "organizations.orgs.openova.io", slug, "--ignore-not-found", "-o", "json")
		if err != nil {
			return []byte("error")
		}
		return bytes.TrimSpace(out)
	}
	ok := p.wait(ctx, p.Cfg.OrgTimeout, func() bool { return ready(get()) })
	code := remove()
	gone := deleted(code) && p.wait(ctx, p.Cfg.OrgTimeout, func() bool { return len(get()) == 0 })
	if !gone {
		p.left = append(p.left, "organization "+slug)
	}
	switch {
	case !ok:
		return "fail:organization-not-ready"
	case !gone:
		return fmt.Sprintf("fail:organization-not-deleted-%d", code)
	}
	return "pass"
}

// inbound holds when no region keeps the parent-bootstrap service account, no
// further region keeps handover-peer, whose login the parent held, and the
// cutover status names the Sovereign itself as the custody holder.
func (p *Prober) inbound(ctx context.Context) string {
	for _, r := range Regions(p.Cfg.SecondaryDir) {
		accounts := []string{"parent-bootstrap"}
		if r.Kubeconfig != "" {
			accounts = append(accounts, "handover-peer")
		}
		for _, account := range accounts {
			out, err := p.Kubectl(ctx, r.Kubeconfig, nil, "-n", "kube-system", "get", "serviceaccount", account, "--ignore-not-found", "-o", "name")
			if err != nil {
				return "fail:inbound-unreadable-" + r.Name
			}
			if len(bytes.TrimSpace(out)) > 0 {
				return "fail:" + account + "-in-" + r.Name
			}
		}
	}
	st, err := p.configMap(ctx, "", p.Cfg.StatusNamespace, p.Cfg.StatusName)
	if err != nil || st == nil {
		return "fail:custody-unreadable"
	}
	if h := st["custodyHolder"]; h != "self" {
		if h == "" {
			h = "unset"
		}
		return "fail:custody-holder-" + h
	}
	return "pass"
}
