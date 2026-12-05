package suite

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g05Cluster answers kubectl for check ACC-G05: a session that is Active at
// once, an admission policy that refuses what access-session-pods refuses,
// and a virtual cluster; defect names what the cluster does wrong.
type g05Cluster struct {
	t       *testing.T
	now     time.Time
	defect  string
	session string   // the session the check created
	debug   []string // the arguments of kubectl debug
	log     []byte   // the log of the ephemeral container
	calls   []string
}

const g05UID = "0f1e2d3c-4b5a-4968-8776-655443322110"

// g05Refusal is what the API server answers for a request the policy refuses.
func g05Refusal(what, sentence string) error {
	return errors.New(`Error from server (Forbidden): ` + what + ` is forbidden: ValidatingAdmissionPolicy 'access-session-pods' with binding 'access-session-pods' denied request: ` + sentence)
}

// answers is the outcome of each dial from the session pod, <host>:<port>.
func (f *g05Cluster) answers() string {
	a := map[string]string{dialControlHost + ":53": "connected", "k8s-ws-proxy.catalyst-system.svc.cluster.local:8443": "connected",
		"access-controller.guacamole.svc.cluster.local:8081": "connected", "access-controller.guacamole.svc.cluster.local:8080": "timed-out",
		"kubernetes.default.svc.cluster.local:443": "timed-out", "openbao.openbao.svc.cluster.local:8200": "timed-out"}
	switch f.defect {
	case "the exec proxy is dropped":
		a["k8s-ws-proxy.catalyst-system.svc.cluster.local:8443"] = "timed-out"
	case "the API server answers":
		a["kubernetes.default.svc.cluster.local:443"] = "connected"
	case "the pod has no network":
		a[dialControlHost+":53"] = "timed-out"
	}
	out := ""
	for k, v := range a {
		out += k + "=" + v + "\n"
	}
	return out
}

func (f *g05Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, r.ID+": "+cmd)
	in := []byte{}
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	pod := "access-" + g05UID
	switch {
	case strings.HasPrefix(cmd, "get accesstarget"):
		return []byte(`{"status": {"conditions": [{"type": "Ready", "status": "True", "reason": "Present", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get serviceaccount access-session"), strings.HasPrefix(cmd, "get pod acc-g03"):
		return []byte(`{"metadata": {"name": "x"}, "status": {"conditions": [{"type": "Ready", "status": "True", "reason": "r", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get accessgrant g03-grant"):
		return []byte(`{"status": {"phase": "Active"}}`), nil
	case strings.HasPrefix(cmd, "--as="+accG14Controller+" create"):
		f.session = string(in)
		return nil, nil
	case strings.HasPrefix(cmd, "get accesssession s-"):
		phase := map[bool]string{true: "Starting", false: "Active"}[f.defect == "the session never starts"]
		return []byte(`{"metadata": {"uid": "` + g05UID + `"}, "status": {"phase": "` + phase + `"}}`), nil
	case strings.HasPrefix(cmd, "get pod "+pod+" -n guacamole"):
		status := `[]`
		if len(f.debug) > 0 && f.defect != "the debug container never ends" {
			status = `[{"name": "` + f.debug[6][len("--container="):] + `", "state": {"terminated": {"exitCode": 0}}}]`
		}
		return []byte(`{"status": {"phase": "Running", "ephemeralContainerStatuses": ` + status + `}}`), nil
	case strings.HasPrefix(cmd, "-n ") && strings.Contains(cmd, " get endpointslices "):
		n := map[bool]string{true: `[]`, false: `[{"conditions": {"ready": true}}]`}[f.defect == "no endpoint" && strings.HasPrefix(cmd, "-n openbao ")]
		return []byte(`{"items": [{"endpoints": ` + n + `}]}`), nil
	case strings.HasPrefix(cmd, "-n guacamole debug pod/"+pod+" "):
		f.debug = args
		at := slices.Index(args, "--")
		if at < 0 || args[at+1] != "sh" || args[at+2] != "-c" {
			f.t.Fatalf("kubectl debug does not run sh -c: %v", args)
		}
		dir := f.t.TempDir()
		hostFile(f.t, dir, "nc", 0o700, []byte(fakeNC))
		hostFile(f.t, dir, "answers", 0o600, []byte(f.answers()))
		c := exec.Command("sh")
		c.Args = append(c.Args, args[at+2:]...)
		c.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := c.Output()
		f.log = out
		return nil, err
	case strings.HasPrefix(cmd, "-n guacamole logs "+pod+" -c g05-dial-"):
		return f.log, nil
	case strings.HasPrefix(cmd, "-n guacamole patch pod "+pod+" --subresource=ephemeralcontainers"):
		if !strings.Contains(cmd, `"volumeMounts":[{"mountPath":"/creds","name":"creds","readOnly":true}]`) {
			f.t.Errorf("the ephemeral container does not mount creds: %s", cmd)
		}
		if f.defect == "the mount is admitted" {
			return nil, nil
		}
		return nil, g05Refusal(`pods "`+pod+`"`, accG05SayMount)
	case cmd == "create -f -" && strings.Contains(string(in), `"name":"acc-g05-labelled"`):
		if !strings.Contains(string(in), `"access.openova.io/session":"true"`) {
			f.t.Errorf("the labelled pod carries no session label: %s", in)
		}
		switch f.defect {
		case "the labelled pod is admitted":
			return nil, nil
		case "a webhook refuses the labelled pod":
			return nil, errors.New(`Error from server: admission webhook "validate.kyverno.svc-fail" denied the request: x`)
		}
		return nil, g05Refusal(`pods "acc-g05-labelled"`, accG05SayCreator)
	case cmd == "create -f -" && strings.Contains(string(in), `"name":"acc-g05-account"`):
		if !strings.Contains(string(in), `"serviceAccountName":"access-session"`) || strings.Contains(string(in), "access.openova.io/session\"") {
			f.t.Errorf("the account pod names another account or carries the label: %s", in)
		}
		switch f.defect {
		case "the account pod is admitted":
			return nil, nil
		case "another policy refuses the account pod with the same words":
			return nil, errors.New(`Error from server (Forbidden): pods "acc-g05-account" is forbidden: ValidatingAdmissionPolicy 'other' with binding 'other' denied request: ` + accG05SayCreator)
		}
		return nil, g05Refusal(`pods "acc-g05-account"`, accG05SayCreator)
	case strings.HasPrefix(cmd, "-n gate-acc-g05 get pod acc-g05-session-x-acc-g05-"):
		return []byte(map[bool]string{true: "Running", false: ""}[f.defect == "the host pod runs"]), nil
	case strings.HasPrefix(cmd, "--as="+accG13Flux+" apply"), strings.HasPrefix(cmd, "create namespace"), cmd == "create -f -",
		strings.HasPrefix(cmd, "delete namespace"), strings.Contains(cmd, " create serviceaccount access-session"),
		strings.HasPrefix(cmd, "--as="+accG14Controller+" -n acc-g05-") && strings.Contains(cmd, " delete accesssession s-"):
		return nil, nil
	}
	return nil, errors.New("the fake cluster does not know: " + cmd)
}

// vc is kubectl of the virtual cluster of the test Organization.
func (f *g05Cluster) vc(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, "vc: "+cmd)
	in := []byte{}
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	switch {
	case cmd == "create -f -" && strings.Contains(string(in), `"kind":"SecretProviderClass"`):
		return nil, errors.New(`error: resource mapping not found for name: "acc-g05": no matches for kind "SecretProviderClass"`)
	case cmd == "create -f -" && strings.Contains(string(in), `"name":"acc-g05-session"`):
		if !strings.Contains(string(in), `"serviceAccountName":"access-session"`) || !strings.Contains(string(in), `"secretProviderClass":"acc-g05"`) ||
			!strings.Contains(string(in), `"access.openova.io/session":"true"`) {
			f.t.Errorf("the virtual session-shaped pod lacks the account, the mount or the label: %s", in)
		}
		return nil, nil
	case strings.Contains(cmd, " get pod acc-g05-session "):
		return []byte(map[bool]string{true: "Running", false: "Pending"}[f.defect == "the virtual pod runs"]), nil
	case strings.Contains(cmd, " get pod acc-g05-plain "):
		return []byte(map[bool]string{true: "Pending", false: "Running"}[f.defect == "the virtual cluster runs no pod"]), nil
	case cmd == "create -f -", strings.HasPrefix(cmd, "create namespace"), strings.Contains(cmd, " create serviceaccount access-session"), strings.HasPrefix(cmd, "delete namespace"):
		return nil, nil
	}
	return nil, errors.New("the fake virtual cluster does not know: " + cmd)
}

func (f *g05Cluster) org(_ context.Context, _ *CheckContext, _ kube.Region, _ kubectlFunc) (kubectlFunc, string, func(), error) {
	if f.defect == "no Organization" {
		return nil, "", nil, errors.New("the Organization gate-acc-g05 is not done")
	}
	return f.vc, accG05Org, func() { f.calls = append(f.calls, "vc: stop") }, nil
}

// g05Root is a checkout with the fixtures of the check and the repository's
// dial table, changed by edit.
func g05Root(t *testing.T, edit func(string) string) string {
	t.Helper()
	repo, root := filepath.Join("..", "..", "..", "..", ".."), t.TempDir()
	for _, p := range []string{accG13Fixtures + "/target.yaml", accG13Fixtures + "/grant-approved.yaml", accG03Pod, accG03Session, policyDialsTable} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(repo, filepath.FromSlash(p))))
		if err != nil {
			t.Fatal(err)
		}
		if p == policyDialsTable {
			b = []byte(edit(string(b)))
		}
		hostFile(t, root, p, 0o600, b)
	}
	return root
}

func TestAccG05Check(t *testing.T) {
	if c, ok := registry[accG05ID].(accG05Check); !ok || c.org == nil || accG05ID != "ACC-G05" {
		t.Fatalf("check %s is not registered with its way to the Organization", accG05ID)
	}
	same := func(s string) string { return s }
	allowed := func(s string) string {
		return strings.Replace(s, `"port": 443}, "expect": "deny"},`+"\n  {\"name\": \"session-to-openbao\"", `"port": 443}, "expect": "allow"},`+"\n  {\"name\": \"session-to-openbao\"", 1)
	}
	port := func(s string) string {
		return strings.Replace(s, `"service": "access-controller", "port": 8081}, "expect": "allow"}`, `"service": "access-controller", "port": 8080}, "expect": "allow"}`, 1)
	}
	missing := func(s string) string {
		head := s[:strings.Index(s, `  {"name": "session-to-openbao"`)]
		return head[:strings.LastIndex(head, "},")] + "}\n ]}\n"
	}
	for _, c := range []struct {
		defect string
		table  func(string) string
		want   string
	}{
		{"", same, ""},
		{"a row says allow", allowed, "ACC-G05.1: the row session-to-api of the dial table is"},
		{"a row has another port", port, "ACC-G05.1: the row session-to-access-controller-internal of the dial table is"},
		{"a row is missing", missing, "ACC-G05.1: the dial table has no row session-to-openbao"},
		{"the session never starts", same, "ACC-G05.3: not within 1m30s"},
		{"the exec proxy is dropped", same, "ACC-G05.4: session-to-exec-proxy: want allow; the dial of k8s-ws-proxy.catalyst-system.svc.cluster.local:8443 timed-out"},
		{"the API server answers", same, "ACC-G05.4: session-to-api: want deny; the dial of kubernetes.default.svc.cluster.local:443 connected"},
		{"the pod has no network", same, "ACC-G05.4: session-to-exec-proxy: the dial Pod in guacamole did not connect"},
		{"no endpoint", same, "ACC-G05.4: the Service openbao/openbao has no ready endpoint"},
		{"the debug container never ends", same, "ACC-G05.4: the ephemeral container g05-dial-"},
		{"the mount is admitted", same, "ACC-G05.5: the mount request was admitted"},
		{"the labelled pod is admitted", same, "ACC-G05.6: the labelled request was admitted"},
		{"a webhook refuses the labelled pod", same, "ACC-G05.6: the labelled request was refused, but not by ValidatingAdmissionPolicy 'access-session-pods'"},
		{"the account pod is admitted", same, "ACC-G05.6: the account request was admitted"},
		{"another policy refuses the account pod with the same words", same, "ACC-G05.6: the account request was refused, but not by ValidatingAdmissionPolicy 'access-session-pods'"},
		{"the virtual pod runs", same, "ACC-G05.7: the session-shaped pod of the virtual cluster is Running"},
		{"the host pod runs", same, "ACC-G05.7: the session-shaped pod of the virtual cluster is Running"},
		{"the virtual cluster runs no pod", same, "ACC-G05.7: the plain pod of the virtual cluster is \"Pending\""},
		{"no Organization", same, "ACC-G05.7: the Organization gate-acc-g05 is not done"},
	} {
		f := &g05Cluster{t: t, now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC), defect: c.defect}
		chk := accG05Check{kubectl: f.kubectl, now: func() time.Time { return f.now }, sleep: func(_ context.Context, d time.Duration) error { f.now = f.now.Add(d); return nil }, org: f.org}
		r := runCheck(t, "none", chk, &CheckContext{RepoRoot: g05Root(t, c.table)})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		switch {
		case c.want == "" && (got.Status != Pass || len(r.run.Steps) != 7):
			t.Errorf("a healthy cluster: want PASS with 7 steps, got %s with %d steps: %v", got.Status, len(r.run.Steps), failed)
		case c.want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, c.want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", c.defect, c.want, got.Status, failed)
		case !strings.Contains(calls, "region-a: delete namespace acc-g05-") || !strings.Contains(calls, "--as="+accG14Controller+" -n acc-g05-"):
			t.Errorf("%s: the namespace or the session of the check is not deleted: %s", c.defect, calls)
		}
		last := r.run.Steps[len(r.run.Steps)-1]
		if strings.HasPrefix(c.want, "ACC-G05.6") != (last.ID == "ACC-G05.7" && last.Status == Skip && !strings.Contains(calls, "vc: ")) {
			t.Errorf("%s: step 7 must be skipped, with no call to a virtual cluster, exactly when step 6 failed: %s %s; %s", c.defect, last.ID, last.Status, calls)
		}
		if c.defect == "" {
			want := []string{"--image=" + secProbeImage, "--profile=restricted", "k8s-ws-proxy.catalyst-system.svc.cluster.local", "8443",
				"kubernetes.default.svc.cluster.local", "443", "openbao.openbao.svc.cluster.local", "8200"}
			for _, w := range want {
				if !slices.Contains(f.debug, w) {
					t.Errorf("kubectl debug lacks %q: %v", w, f.debug)
				}
			}
			for _, a := range f.debug {
				if strings.Contains(a, "volume") || strings.HasPrefix(a, "--target") {
					t.Errorf("the dial container mounts a volume or joins a container: %v", f.debug)
				}
			}
			if !strings.Contains(calls, "vc: delete namespace acc-g05-") || !strings.Contains(calls, "vc: stop") {
				t.Errorf("the virtual cluster's namespace is not deleted or its connection not stopped: %s", calls)
			}
			for _, part := range []string{"grantRef:\n    name: g03-grant", "namespace: acc-g05-", "email: g13-subject@example.org"} {
				if !strings.Contains(f.session, part) || strings.Contains(f.session, "${") {
					t.Errorf("the session created lacks %q or is not filled in:\n%s", part, f.session)
				}
			}
		}
	}
}

// TestAccG05Organization: without a console session the way to the virtual
// cluster says why, and the step fails.
func TestAccG05Organization(t *testing.T) {
	f := &g05Cluster{t: t}
	_, _, _, err := accG05Organization(context.Background(), &CheckContext{}, kube.Region{ID: "region-a"}, f.kubectl)
	if err == nil || !strings.Contains(err.Error(), "no console session") {
		t.Fatalf("want the refusal of the helper of a test Organization, got %v", err)
	}
}
