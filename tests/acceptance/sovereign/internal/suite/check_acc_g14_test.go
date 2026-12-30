package suite

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g14Cluster is a cluster with the access controller and the OpenBao roles of
// ACC-105 for check ACC-G14; defect names what it does wrong.
type g14Cluster struct {
	now     time.Time
	defect  string
	created map[string]time.Time // <namespace>/<pod>: the time of its create
	as      map[string]string    // <namespace>/<pod>: the identity that created it ("" the suite)
	objects []string             // the manifests of every create -f
	calls   []string
}

func (f *g14Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.calls = append(f.calls, r.ID+": "+strings.Join(args, " "))
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	cmd := strings.Join(args, " ")
	as := ""
	if strings.HasPrefix(cmd, "--as=") {
		as = strings.TrimPrefix(args[0], "--as=")
		cmd = strings.Join(args[1:], " ")
	}
	switch {
	case strings.HasPrefix(cmd, "get accesstarget"):
		return []byte(`{"status": {"conditions": [{"type": "Ready", "status": "True", "reason": "Present", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get serviceaccount access-session -n guacamole"):
		return []byte(`{"metadata": {"name": "access-session"}}`), nil
	case cmd == "get deployment access-controller -n guacamole -o json":
		agent := `{"name": "ACCESS_IMAGE_AGENT", "value": "registry.example/agent@sha256:a"}`
		if f.defect == "no image" {
			agent = `{"name": "OTHER", "value": "x"}`
		}
		pull := `, {"name": "ACCESS_SESSION_PULL_SECRETS", "value": "first,ghcr-pull"}`
		if f.defect == "no pull secret" {
			pull = ""
		}
		return []byte(`{"spec": {"template": {"spec": {"containers": [{"name": "sidecar", "env": [{"name": "ACCESS_IMAGE_AGENT", "value": "registry.example/wrong"}]},
			{"name": "controller", "env": [{"name": "ACCESS_IMAGE_GUACD", "value": "registry.example/guacd@sha256:b"}, ` + agent + pull + `]}]}}}}`), nil
	case strings.Contains(cmd, " get secrets -o jsonpath="):
		out := ""
		if strings.HasPrefix(cmd, "-n guacamole ") {
			out = "0b1e guacamole-tls\n"
			if f.defect == "secret created" && len(f.created) == 3 {
				out += "9f2a acc-g14-sync\n"
			}
		}
		return []byte(out), nil
	case strings.HasPrefix(cmd, "auth can-i create pods --as="+accG14Controller):
		if f.defect == "no grant" {
			return []byte("no\n"), errors.New("exit status 1")
		}
		return []byte("yes\n"), nil
	case cmd == "create -f -":
		f.objects = append(f.objects, in)
		if strings.Contains(in, "kind: Pod") {
			field := func(k string) string {
				return strings.TrimSpace(strings.SplitN(strings.SplitN(in, "\n  "+k+": ", 2)[1], "\n", 2)[0])
			}
			key := field("namespace") + "/" + field("name")
			f.created[key], f.as[key] = f.now, as
		}
		return nil, nil
	case strings.HasPrefix(cmd, "get pod acc-g14-"):
		name, ns := args[2], args[4] // get pod <name> -n <namespace> -o json
		phase := "Pending"
		up := f.now.Sub(f.created[ns+"/"+name]) >= 5*time.Second
		switch {
		case strings.HasSuffix(name, "-session") && ns == "guacamole" && f.defect != "session refused" && up,
			strings.HasSuffix(name, "-default") && f.defect == "default account mounts" && up,
			strings.HasSuffix(name, "-session") && ns != "guacamole" && f.defect == "any namespace mounts" && up:
			phase = "Running"
		}
		return []byte(`{"metadata": {"name": "` + name + `"}, "status": {"phase": "` + phase + `"}}`), nil
	case strings.HasPrefix(cmd, "get events -n "):
		name := strings.TrimSuffix(strings.SplitN(cmd, "involvedObject.name=", 2)[1], ",reason=FailedMount -o json")
		if f.defect == "no event" {
			return []byte(`{"items": []}`), nil
		}
		return []byte(`{"items": [{"reason": "FailedMount", "involvedObject": {"kind": "Pod", "name": "` + name +
			`"}, "message": "MountVolume.SetUp failed for volume \"creds\": permission denied"}]}`), nil
	case as == accG13Flux && strings.HasPrefix(cmd, "apply --server-side --field-manager="), strings.HasPrefix(cmd, "create namespace"), strings.HasPrefix(cmd, "delete namespace"),
		strings.HasPrefix(cmd, "-n guacamole delete "), as == accG14Controller && strings.HasSuffix(cmd, "create serviceaccount access-session"):
		return nil, nil
	}
	return nil, errors.New("the fake cluster does not know: " + strings.Join(args, " "))
}

func TestAccG14Check(t *testing.T) {
	if _, ok := registry[accG14ID]; !ok || accG14ID != "ACC-G14" {
		t.Fatalf("check %s is not registered", accG14ID)
	}
	root := filepath.Join("..", "..", "..", "..", "..") // the fixtures of this repository
	for defect, want := range map[string]string{
		"":                       "",
		"no grant":               `ACC-G14.2: the controller may not create pods in namespace guacamole 10s after the Role was bound (can-i: "no")`,
		"no image":               "ACC-G14.2: the container controller of the Deployment guacamole/access-controller has no ACCESS_IMAGE_AGENT",
		"no pull secret":         "ACC-G14.2: the container controller of the Deployment guacamole/access-controller has ACCESS_SESSION_PULL_SECRETS [], without ghcr-pull",
		"session refused":        "ACC-G14.2: the pod guacamole/acc-g14-",
		"default account mounts": "ACC-G14.3: the pod guacamole/acc-g14-",
		"any namespace mounts":   "ACC-G14.4: the pod acc-g14-",
		"no event":               "ACC-G14.3: the pod guacamole/acc-g14-",
		"secret created":         "ACC-G14.5: 1 Secret objects were created while the check ran: guacamole/acc-g14-sync",
	} {
		f := &g14Cluster{now: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), defect: defect, created: map[string]time.Time{}, as: map[string]string{}}
		c := accG14Check{kubectl: f.kubectl, now: func() time.Time { return f.now },
			sleep: func(_ context.Context, d time.Duration) error { f.now = f.now.Add(d); return nil },
			uid:   func() (string, error) { return "7c1d0e3a-5b2f-4c1e-9a0d-3f6b8e2c4d10", nil }}
		r := runCheck(t, "none", c, &CheckContext{RepoRoot: root})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		steps := map[string]int{"": 5, "no grant": 2, "no image": 2, "no pull secret": 2, "session refused": 2}
		if n, ok := steps[defect]; ok && len(r.run.Steps) != n {
			t.Errorf("%q: want %d steps, got %d: %v", defect, n, len(r.run.Steps), failed)
		}
		switch {
		case want == "" && (got.Status != Pass || len(failed) != 0):
			t.Errorf("a healthy cluster: want PASS, got %s: %v", got.Status, failed)
		case want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, want) })):
			t.Errorf("%q: want a failed step %q, got %s: %v", defect, want, got.Status, failed)
		case !strings.Contains(calls, "region-a: delete namespace acc-g14-"):
			t.Errorf("%q: the namespace of the check is not deleted: %s", defect, calls)
		}
		for _, kind := range []string{"pod/", "secretproviderclass/", "rolebinding/", "role/"} {
			if !strings.Contains(calls, "region-a: -n guacamole delete "+kind+"acc-g14-") {
				t.Errorf("%q: no delete of %sacc-g14-* in namespace guacamole: %s", defect, kind, calls)
			}
		}
		if defect != "" {
			continue
		}
		for name, as := range f.as {
			if want := map[bool]string{true: accG14Controller, false: ""}[strings.HasSuffix(name, "-session")]; as != want {
				t.Errorf("the pod %s was created as %q, want %q", name, as, want)
			}
		}
		all := strings.Join(f.objects, "\n---\n")
		if len(f.created) != 3 || strings.Contains(all, "${") {
			t.Errorf("want 3 pods and every fixture filled in, got %d pods:\n%s", len(f.created), all)
		}
		for _, part := range []string{"roleName: access-session-platform", "secretPath: pki/issue/access-exec\n",
			`uri_sans: "urn:openova:access:exec:acc-conformance:acc-conformance:main"`, `common_name: "session-7c1d0e3a-5b2f-4c1e-9a0d-3f6b8e2c4d10"`,
			"serviceAccountName: access-session", "serviceAccountName: default", "automountServiceAccountToken: false",
			"image: " + secProbeImage, "driver: secrets-store.csi.k8s.io", "verbs: [create]", "name: access-controller"} {
			if !strings.Contains(all, part) {
				t.Errorf("the created objects lack %q:\n%s", part, all)
			}
		}
		// The policy access-session-pods: the chart's images in the two session
		// pods, and a mount class of the session pod's own name in each namespace.
		own := ""
		for key := range f.as {
			if ns, name, _ := strings.Cut(key, "/"); ns == "guacamole" && strings.HasSuffix(name, "-session") {
				own = name
			}
		}
		for part, want := range map[string]int{"imagePullSecrets:\n    - name: ghcr-pull\n": 2, "image: registry.example/guacd@sha256:b\n": 2, "image: registry.example/agent@sha256:a\n": 2,
			"kind: SecretProviderClass\nmetadata:\n  name: " + own + "\n": 2, "secretProviderClass: " + own + "\n": 3} {
			if n := strings.Count(all, part); n != want {
				t.Errorf("the created objects hold %q %d times, want %d:\n%s", part, n, want, all)
			}
		}
		if !strings.Contains(calls, "-n guacamole delete secretproviderclass/"+own+" ") {
			t.Errorf("the mount class %s is not deleted: %s", own, calls)
		}
		if strings.Contains(all, "secretObjects:") {
			t.Errorf("a mount class names secretObjects:\n%s", all)
		}
		if n := strings.Count(calls, "region-a: --as="+accG14Controller+" -n acc-g14-"); n != 1 || !strings.Contains(calls, "create serviceaccount access-session") {
			t.Errorf("the service account access-session of the check's namespace is not created once as the controller: %s", calls)
		}
	}
}
