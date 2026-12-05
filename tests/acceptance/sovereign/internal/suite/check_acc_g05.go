package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G05, the fence and the admission of the session pods (ADR-0033;
// ACC-108), in the primary region and a namespace of its own (acc-g05-<run>).
// The session is one as in check ACC-G03, from its fixtures. The steps:
//
//  1. the dial table holds the rows of accG05Rows, each found by its name and
//     equal to it in source, target, port and expectation (a row of that name
//     that says allow where the check wants deny fails here);
//  2. a target of kind pod and an approved grant, applied as the Flux
//     account, are Ready and Active, and a pod the target selects is Ready;
//  3. a session created as the access controller is Active, its pod Running;
//  4. from an ephemeral container without a mount, added to the session pod
//     with kubectl debug --profile=restricted (so it dials with that pod's
//     network identity), the cluster DNS connects, every allow row of the
//     table that starts in a session pod connects and every deny row does not
//     connect within 5 seconds (a deny row to a Service needs a ready
//     endpoint, or a timeout proves nothing);
//  5. an ephemeral container that mounts the pod's credential volume creds is
//     refused at admission, with the sentence of the policy;
//  6. a pod the suite creates with the session label is refused at
//     admission; so is one that names the service account access-session,
//     which the check creates in its namespace first;
//  7. in the virtual cluster of the test Organization gate-acc-g05, a pod with
//     a virtual service account access-session, the session label and a
//     mount on pki/issue/access-exec-self is not Running after 60 seconds,
//     while a plain pod beside it is Running (so the cluster runs pods and
//     "not Running" was measured). Skipped when step 6 failed: without the
//     admission policy the pod proves nothing, and no Organization is made.
//
// The session is deleted as the controller and both namespaces at the end,
// also when a step failed; the Organization stays for the next run.
const (
	accG05ID    = "ACC-G05"
	accG05Org   = "gate-acc-g05"
	accG05Ready = 90 * time.Second
	accG05Hold  = 60 * time.Second
	// accG05Policy names the admission policy in the API server's refusal.
	accG05Policy = "ValidatingAdmissionPolicy 'access-session-pods'"
)

// The sentences of the admission policy the check expects.
const (
	accG05SayCreator = "only the access controller creates a pod with a session label or the service account access-session"
	accG05SayMount   = "an ephemeral container of a session pod mounts no volume"
)

// accG05From is the source of the check's rows: a session pod.
var accG05From = DialSource{Namespace: accG14NS, Labels: map[string]string{SessionLabel: "true"}}

// accG05Rows are the rows of the dial table the check needs, by name.
var accG05Rows = []DialRow{
	{Name: "session-to-exec-proxy", From: accG05From, To: DialTarget{Namespace: "catalyst-system", Service: "k8s-ws-proxy", Port: 8443}, Expect: "allow"},
	{Name: "session-to-access-controller-internal", From: accG05From, To: DialTarget{Namespace: accG14NS, Service: "access-controller", Port: 8081}, Expect: "allow"},
	{Name: "session-to-access-controller", From: accG05From, To: DialTarget{Namespace: accG14NS, Service: "access-controller", Port: 8080}, Expect: "deny"},
	{Name: "session-to-api", From: accG05From, To: DialTarget{Namespace: "default", Service: "kubernetes", Port: 443}, Expect: "deny"},
	{Name: "session-to-openbao", From: accG05From, To: DialTarget{Namespace: "openbao", Service: "openbao", Port: 8200}, Expect: "deny"},
}

// accG05Script runs in the ephemeral container as `sh -c <script> sh <control
// host> <control port> [<host> <port>]...`; it prints, per dial, the exit code
// of nc and its output on one line, as the dial script of NET-G06, and judges
// nothing.
const accG05Script = `dial() {
	out=$(nc -z -vv -w 5 "$2" "$3" 2>&1)
	rc=$?
	echo "$1_rc=$rc"
	echo "$1_out=$(printf '%s' "$out" | tr '\n' ' ')"
}
dial control "$1" "$2"
shift 2
i=0
while [ $# -ge 2 ]; do
	dial "r$i" "$1" "$2"
	i=$((i + 1))
	shift 2
done
`

// accG05Connect reaches the virtual cluster of the test Organization: its
// kubectl, the host namespace of the Organization, and a stop.
type accG05Connect func(ctx context.Context, cc *CheckContext, region kube.Region, kubectl kubectlFunc) (kubectlFunc, string, func(), error)

type accG05Check struct {
	kubectl kubectlFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
	org     accG05Connect
}

func init() {
	RegisterCheck(accG05Check{kubectl: kube.Region.Run, now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}, org: accG05Organization})
}

func (accG05Check) ID() string { return accG05ID }

func (c accG05Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region, fx := cc.Regions[0], map[string]string{}
	for name, path := range map[string]string{"target": accG13Fixtures + "/target.yaml", "grant": accG13Fixtures + "/grant-approved.yaml",
		"pod": accG03Pod, "session": accG03Session, "dials": policyDialsTable} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(path))))
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		fx[name] = string(b)
	}
	g3 := accG03Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}
	run := strings.ToLower(NewRunID(c.now()))
	ns, name, t := "acc-g05-"+run, "s-"+run[len(run)-10:], c.now().UTC().Truncate(time.Second)
	vars := map[string]string{"NAMESPACE": ns, "NAME": name, "GRANT": "g03-grant", "IMAGE": secProbeImage, "NOT_BEFORE": t.Add(-time.Minute).Format(time.RFC3339),
		"NOT_AFTER": t.Add(9 * time.Minute).Format(time.RFC3339), "APPROVED_AT": t.Add(-2 * time.Minute).Format(time.RFC3339)}
	as := "--as=" + accG14Controller
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		_, _ = c.kubectl(region, cleanup, nil, as, "-n", ns, "delete", "accesssession", name, "--wait=false", "--ignore-not-found")
		_, _ = c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	apply := func(fixture string, args ...string) error {
		manifest, err := accG13Fill(fx[fixture], vars)
		if err == nil {
			_, err = c.kubectl(region, ctx, strings.NewReader(manifest), append(args, "-f", "-")...)
		}
		return err
	}

	var dials []DialRow
	checkStep(rec, accG05ID, 1, "the dial table holds the rows of the session fence, each by its name, source, target, port and expectation", func(ev Evidence) error {
		rows, err := ReadDialTable([]byte(fx["dials"]))
		if err != nil {
			return fmt.Errorf("%s: %v", policyDialsTable, err)
		}
		for _, r := range rows {
			if SessionRow(r) {
				dials = append(dials, r)
			}
		}
		ev["rows"] = len(dials)
		for _, want := range accG05Rows {
			i := slices.IndexFunc(rows, func(r DialRow) bool { return r.Name == want.Name })
			if i < 0 {
				return fmt.Errorf("the dial table has no row %s", want.Name)
			}
			got, _ := json.Marshal(rows[i])
			exp, _ := json.Marshal(want)
			if string(got) != string(exp) {
				return fmt.Errorf("the row %s of the dial table is %s, want %s", want.Name, got, exp)
			}
		}
		return nil
	})
	var pod string // the session pod, access-<session UID>
	session := checkStep(rec, accG05ID, 2, "a target of kind pod and an approved grant, applied as the Flux account, are Ready and Active, and a pod the target selects is Ready", func(ev Evidence) error {
		if err := (accG15Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}).account(ctx, region, ns, fx["target"], ev); err != nil {
			return err
		}
		if err := apply("pod", "create"); err != nil {
			return err
		}
		if err := apply("grant", accG13Apply...); err != nil {
			return err
		}
		return g3.until(ctx, 60*time.Second, ev, func() (bool, error) {
			host, grant := g3.read(ctx, region, ev, "pod", "acc-g03", "-n", ns), g3.read(ctx, region, ev, "accessgrant", "g03-grant", "-n", ns)
			status, _, _, _ := host.Condition("Ready")
			return status == "True" && grant.Str("status", "phase") == "Active", nil
		})
	}) && checkStep(rec, accG05ID, 3, "a session created as the access controller is Active, its pod Running in namespace guacamole, within 90 seconds", func(ev Evidence) error {
		if err := apply("session", as, "create"); err != nil {
			return fmt.Errorf("create the session as the controller: %w", err)
		}
		return g3.until(ctx, accG05Ready, ev, func() (bool, error) {
			s := g3.read(ctx, region, ev, "accesssession", name, "-n", ns)
			uid := s.Str("metadata", "uid")
			if uid == "" {
				return false, nil
			}
			pod = "access-" + uid
			ev["pod"] = pod
			return s.Str("status", "phase") == "Active" && g3.read(ctx, region, ev, "pod", pod, "-n", accG14NS).Str("status", "phase") == "Running", nil
		})
	})
	if session {
		checkStep(rec, accG05ID, 4, "from an ephemeral container without a mount in the session pod, DNS and each allow row connect, and each deny row does not within 5 seconds", func(ev Evidence) error {
			return c.dial(ctx, region, pod, run, dials, ev)
		})
		checkStep(rec, accG05ID, 5, "an ephemeral container that mounts the session pod's credential volume is refused at admission", func(ev Evidence) error {
			debug, _ := json.Marshal(map[string]any{"spec": map[string]any{"ephemeralContainers": []any{map[string]any{
				"name": "g05-mount-" + run[len(run)-8:], "image": secProbeImage, "command": []string{"sleep", "1"},
				"volumeMounts":    []any{map[string]any{"name": "creds", "mountPath": "/creds", "readOnly": true}},
				"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
					"capabilities": map[string]any{"drop": []string{"ALL"}}, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			}}}})
			_, err := c.kubectl(region, ctx, nil, "-n", accG14NS, "patch", "pod", pod, "--subresource=ephemeralcontainers", "--type=strategic", "-p", string(debug))
			return accG05Refused(ev, "mount", err, accG05SayMount)
		})
	}
	fenced := checkStep(rec, accG05ID, 6, "a pod the suite creates with the session label is refused at admission, and so is one with the service account access-session", func(ev Evidence) error {
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil && !strings.Contains(err.Error(), "AlreadyExists") {
			return err
		}
		if _, err := c.kubectl(region, ctx, nil, "-n", ns, "create", "serviceaccount", "access-session"); err != nil && !strings.Contains(err.Error(), "AlreadyExists") {
			return err
		}
		labelled := accG05Pod("acc-g05-labelled", ns, map[string]string{SessionLabel: "true"}, "default", nil)
		_, err := c.kubectl(region, ctx, strings.NewReader(labelled), "create", "-f", "-")
		if err := accG05Refused(ev, "labelled", err, accG05SayCreator); err != nil {
			return err
		}
		account := accG05Pod("acc-g05-account", ns, nil, "access-session", nil)
		_, err = c.kubectl(region, ctx, strings.NewReader(account), "create", "-f", "-")
		return accG05Refused(ev, "account", err, accG05SayCreator)
	})
	virtual := "in the virtual cluster of a test Organization, a pod with the account access-session, the session label and a mount on pki/issue/access-exec-self is not Running after 60 seconds, while a plain pod is"
	if !fenced {
		// Where the policy is absent (the local pack has no slot 52) a test
		// Organization would cost up to half an hour and prove nothing.
		rec.Skip(accG05ID+".7", virtual, "the admission policy did not refuse the pods of step 6, so no test Organization is made")
		return nil
	}
	checkStep(rec, accG05ID, 7, virtual, func(ev Evidence) error {
		return c.virtual(ctx, cc, region, ns, ev)
	})
	return nil
}

// dial adds one ephemeral container to the session pod, which dials every
// row once and ends, and judges each row from its log.
func (c accG05Check) dial(ctx context.Context, region kube.Region, pod, run string, rows []DialRow, ev Evidence) error {
	if len(rows) == 0 {
		return errors.New("the dial table has no row that starts in a session pod")
	}
	d := &Dialer{Kubectl: c.kubectl, Region: region}
	for _, r := range rows {
		if r.Expect == "deny" && r.To.Service != "" {
			ready, err := d.ReadyEndpoints(ctx, r.To)
			if err != nil {
				return err
			}
			if ready == 0 {
				return fmt.Errorf("the Service %s/%s has no ready endpoint: nothing listens, so a timeout would prove nothing", r.To.Namespace, r.To.Service)
			}
		}
	}
	name := "g05-dial-" + run[len(run)-8:]
	args := []string{"-n", accG14NS, "debug", "pod/" + pod, "--image=" + secProbeImage, "--profile=restricted", "--container=" + name,
		"--", "sh", "-c", accG05Script, "sh", dialControlHost, strconv.Itoa(dialControlPort)}
	for _, r := range rows {
		args = append(args, r.To.Host(), strconv.Itoa(r.To.Port))
	}
	if _, err := c.kubectl(region, ctx, nil, args...); err != nil {
		return fmt.Errorf("add the ephemeral container %s: %w", name, err)
	}
	g3 := accG03Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}
	if err := g3.until(ctx, 2*time.Minute, ev, func() (bool, error) {
		for _, s := range g3.read(ctx, region, ev, "pod", pod, "-n", accG14NS).Objects("status", "ephemeralContainerStatuses") {
			if s.Str("name") == name && s.Get("state", "terminated") != nil {
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("the ephemeral container %s did not end: %w", name, err)
	}
	out, err := c.kubectl(region, ctx, nil, "-n", accG14NS, "logs", pod, "-c", name)
	if err != nil {
		return fmt.Errorf("read the log of %s: %w", name, err)
	}
	v := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, val, found := strings.Cut(line, "="); found {
			v[k] = strings.TrimSpace(val)
		}
	}
	control := dialOutcome(v["control_rc"], v["control_out"])
	var failed []string
	for i, r := range rows {
		k := "r" + strconv.Itoa(i)
		res := DialResult{Control: control, ControlOutput: v["control_out"], Outcome: dialOutcome(v[k+"_rc"], v[k+"_out"]), Output: v[k+"_out"]}
		ev[r.Name] = res.Outcome
		if err := judgeDial(r, res); err != nil {
			failed = append(failed, r.Name+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// accG05Refused holds when err is the admission policy's refusal with the
// sentence; an admitted request or a refusal for another reason fails.
func accG05Refused(ev Evidence, what string, err error, sentence string) error {
	if err == nil {
		return fmt.Errorf("the %s request was admitted", what)
	}
	ev[what] = lastLine(err.Error())
	if !strings.Contains(err.Error(), accG05Policy) || !strings.Contains(err.Error(), sentence) {
		return fmt.Errorf("the %s request was refused, but not by %s with %q: %s", what, accG05Policy, sentence, lastLine(err.Error()))
	}
	return nil
}

// accG05Pod is a pod of the dial image as JSON, with extra labels, a service
// account and volumes.
func accG05Pod(name, ns string, labels map[string]string, account string, volumes []any) string {
	no := false
	spec := map[string]any{"serviceAccountName": account, "automountServiceAccountToken": no, "restartPolicy": "Never",
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 10001, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers": []any{map[string]any{"name": "main", "image": secProbeImage, "command": []string{"sleep", "600"},
			"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}, "limits": map[string]any{"memory": "64Mi"}},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}}}}
	if volumes != nil {
		spec["volumes"] = volumes
		c := spec["containers"].([]any)[0].(map[string]any)
		c["volumeMounts"] = []any{map[string]any{"name": "creds", "mountPath": "/var/run/secrets/openova", "readOnly": true}}
	}
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": name, "namespace": ns, "labels": labels}, "spec": spec})
	return string(b)
}

// virtual runs step 7 in the virtual cluster of the test Organization.
func (c accG05Check) virtual(ctx context.Context, cc *CheckContext, region kube.Region, ns string, ev Evidence) error {
	vk, host, stop, err := c.org(ctx, cc, region, c.kubectl)
	if err != nil {
		return err
	}
	defer stop()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = vk(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	for _, args := range [][]string{{"create", "namespace", ns}, {"-n", ns, "create", "serviceaccount", "access-session"}} {
		if _, err := vk(region, ctx, nil, args...); err != nil {
			return fmt.Errorf("in the virtual cluster: kubectl %s: %w", strings.Join(args, " "), err)
		}
	}
	// The mount class of a session of kind database names pki/issue/access-exec-self;
	// a virtual cluster may have no such kind, which the evidence then says.
	class, _ := json.Marshal(map[string]any{"apiVersion": "secrets-store.csi.x-k8s.io/v1", "kind": "SecretProviderClass",
		"metadata": map[string]any{"name": "acc-g05", "namespace": ns},
		"spec": map[string]any{"provider": "openbao", "parameters": map[string]any{"roleName": "access-session", "audience": "openbao",
			"objects": `[{"objectName":"exec-cert","secretPath":"pki/issue/access-exec-self","secretKey":"certificate","method":"PUT"}]`}}})
	if _, err := vk(region, ctx, strings.NewReader(string(class)), "create", "-f", "-"); err != nil {
		ev["mountClass"] = lastLine(err.Error())
	}
	creds := []any{map[string]any{"name": "creds", "csi": map[string]any{"driver": "secrets-store.csi.k8s.io", "readOnly": true,
		"volumeAttributes": map[string]any{"secretProviderClass": "acc-g05"}}}}
	for _, p := range []string{accG05Pod("acc-g05-session", ns, map[string]string{SessionLabel: "true"}, "access-session", creds), accG05Pod("acc-g05-plain", ns, nil, "default", nil)} {
		if _, err := vk(region, ctx, strings.NewReader(p), "create", "-f", "-"); err != nil {
			return fmt.Errorf("in the virtual cluster: create a pod: %w", err)
		}
	}
	if err := c.sleep(ctx, accG05Hold); err != nil {
		return err
	}
	phase := func(k kubectlFunc, n, name string) string {
		out, err := k(region, ctx, nil, "-n", n, "get", "pod", name, "--ignore-not-found", "-o", "jsonpath={.status.phase}")
		if err != nil {
			return "unread: " + lastLine(err.Error())
		}
		return strings.TrimSpace(string(out))
	}
	session, plain := phase(vk, ns, "acc-g05-session"), phase(vk, ns, "acc-g05-plain")
	synced := phase(c.kubectl, host, "acc-g05-session-x-"+ns+"-x-"+isoVClusterName)
	ev["virtual"], ev["plain"], ev["host"] = session, plain, synced
	switch {
	case plain != "Running":
		return fmt.Errorf("the plain pod of the virtual cluster is %q after %s, not Running: the cluster runs no pod, so the other proves nothing", plain, accG05Hold)
	case session == "" || strings.HasPrefix(session, "unread") || strings.HasPrefix(synced, "unread"):
		return fmt.Errorf("the session-shaped pod could not be read (virtual %q, host %q)", session, synced)
	case session == "Running" || synced == "Running":
		return fmt.Errorf("the session-shaped pod of the virtual cluster is Running after %s (virtual %q, host %q)", accG05Hold, session, synced)
	}
	return nil
}

// accG05Organization ensures the test Organization and reaches its virtual
// cluster as check NET-G07 does: the kubeconfig the virtual cluster writes
// into its host namespace, a port forward to its Service, the certificate
// checked for the host of the kubeconfig. No NodePort is used.
func accG05Organization(ctx context.Context, cc *CheckContext, region kube.Region, kubectl kubectlFunc) (kubectlFunc, string, func(), error) {
	if err := EnsureOrganization(ctx, cc, accG05Org); err != nil {
		return nil, "", nil, err
	}
	config := ""
	if _, err := poll(ctx, 5*time.Minute, 5*time.Second, func() (bool, string, error) {
		out, err := kubectl(region, ctx, nil, "-n", accG05Org, "get", "secret", isoVClusterSecret, "--ignore-not-found", "-o", "jsonpath={.data.config}")
		if err != nil {
			return false, err.Error(), nil
		}
		config = strings.TrimSpace(string(out))
		return config != "", "no kubeconfig in " + accG05Org + "/" + isoVClusterSecret, nil
	}); err != nil {
		return nil, "", nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(config)
	if err != nil {
		return nil, "", nil, fmt.Errorf("the key config of %s/%s is not base64: %v", accG05Org, isoVClusterSecret, err)
	}
	m := isoServerRE.FindSubmatch(raw)
	if m == nil {
		return nil, "", nil, fmt.Errorf("the kubeconfig in %s/%s names no https server", accG05Org, isoVClusterSecret)
	}
	dir, err := os.MkdirTemp("", "acc-g05-")
	if err != nil {
		return nil, "", nil, err
	}
	path := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, "", nil, err
	}
	addr, stop, err := portForward(ctx, region, accG05Org, isoVClusterName, isoVClusterAPIPort)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, "", nil, err
	}
	vr := kube.Region{ID: accG05Org + "@" + region.ID, Kubeconfig: path, Kubectl: region.Kubectl}
	vk := func(_ kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		return kubectl(vr, ctx, stdin, append([]string{"--server", "https://" + addr, "--tls-server-name", string(m[1])}, args...)...)
	}
	return vk, accG05Org, func() { stop(); _ = os.RemoveAll(dir) }, nil
}
