package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The tokens the fake cluster mints for the check's own account: of the
// default audience and of the audience access-frame.
const (
	g20Plain = "eyJ0.plain20.c2ln"
	g20Other = "eyJ0.other20.c2ln"
)

// g20Cluster is a cluster with the frame renderer of check ACC-G20; what it
// does not answer itself the access controller of check ACC-G19 answers.
type g20Cluster struct {
	g19     g19Cluster
	defect  string
	scripts []string // the scripts the check ran against the renderer
	calls   []string
}

func (f *g20Cluster) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	f.calls = append(f.calls, r.ID+": "+cmd)
	switch {
	case cmd == "get deployment access-frame-renderer -n guacamole -o json":
		if f.defect == "no renderer" {
			return nil, errors.New(`[region-a] kubectl get deployment: exit status 1: Error from server (NotFound): deployments.apps "access-frame-renderer" not found`)
		}
		return []byte(f.renderer()), nil
	case cmd == "get deployment access-controller -n guacamole -o json":
		return []byte(f.controller()), nil
	case cmd == "get service access-frame-renderer -n guacamole -o json":
		typ, node := "ClusterIP", ""
		switch f.defect {
		case "load balancer":
			typ = "LoadBalancer"
		case "node port":
			node = `, "nodePort": 30090`
		}
		return []byte(`{"spec": {"type": "` + typ + `", "ports": [{"name": "http", "port": 8090, "targetPort": "http"` + node + `}]}}`), nil
	case strings.HasPrefix(cmd, "-n acc-g20-") && strings.HasSuffix(cmd, " create token acc-g20 --duration=10m"):
		return []byte(g20Plain + "\n"), nil
	case strings.HasPrefix(cmd, "-n acc-g20-") && strings.HasSuffix(cmd, " create token acc-g20 --duration=10m --audience=access-frame"):
		return []byte(g20Other + "\n"), nil
	case strings.HasPrefix(cmd, "create namespace acc-g20-"), strings.HasPrefix(cmd, "-n acc-g20-") && strings.HasSuffix(cmd, " create serviceaccount acc-g20"),
		strings.HasPrefix(cmd, "delete namespace acc-g20-"):
		return nil, nil
	case strings.HasPrefix(cmd, "-n guacamole exec -i pol-dial-") && strings.Contains(in, "access-frame-renderer"):
		f.scripts = append(f.scripts, in)
		return []byte(f.reply(in)), nil
	}
	return f.g19.kubectl(r, ctx, strings.NewReader(in), args...)
}

func (f *g20Cluster) renderer() string {
	image := "ghcr.io/openova-io/openova/access-frame-renderer@sha256:" + strings.Repeat("a", 64)
	if f.defect == "image by tag" {
		image = "ghcr.io/openova-io/openova/access-frame-renderer:latest"
	}
	caller := "--caller=system:serviceaccount:guacamole:access-controller"
	if f.defect == "other caller" {
		caller = "--caller=system:serviceaccount:guacamole:default"
	}
	ready := "1"
	if f.defect == "not ready" {
		ready = "0"
	}
	list, _ := json.Marshal([]string{"--address=:8090", "--recording-binding-dir=/bindings/recordings", caller})
	return `{"spec": {"replicas": 1, "template": {"spec": {"containers": [{"name": "renderer", "image": "` + image + `", "args": ` + string(list) + `}]}}},
		"status": {"readyReplicas": ` + ready + `}}`
}

func (f *g20Cluster) controller() string {
	var dep map[string]any
	_ = json.Unmarshal([]byte(f.g19.deployment()), &dep)
	spec := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	ct := spec["containers"].([]any)[0].(map[string]any)
	args := ct["args"].([]any)
	if f.defect != "no renderer url" {
		args = append(args, "--frame-renderer-url=http://access-frame-renderer.guacamole.svc.cluster.local:8090")
	}
	ct["args"] = append(args, "--frame-token-file=/var/run/secrets/access-frame/token")
	ct["volumeMounts"] = []any{map[string]any{"name": "frame-token", "mountPath": "/var/run/secrets/access-frame", "readOnly": true}}
	audience := "access-frame"
	if f.defect == "review-audience token" {
		audience = "access-review"
	}
	spec["volumes"] = []any{map[string]any{"name": "frame-token", "projected": map[string]any{"sources": []any{
		map[string]any{"serviceAccountToken": map[string]any{"audience": audience, "expirationSeconds": 600, "path": "token"}}}}}}
	b, _ := json.Marshal(dep)
	return string(b)
}

// reply is what the dial pod prints for a request to the renderer, as the
// real renderer answers it before it reads a byte, unless a defect says
// otherwise.
func (f *g20Cluster) reply(script string) string {
	if f.defect == "no reply" {
		return "rc=1\nnc: bad address 'access-frame-renderer.guacamole.svc.cluster.local'\n"
	}
	token := ""
	if m := g19Bearer.FindStringSubmatch(script); m != nil {
		token = m[1]
	}
	answer := func(status, auth, body string) string {
		head := "HTTP/1.0 " + status + "\r\nContent-Type: application/json\r\n"
		if auth != "" {
			head += "Www-Authenticate: " + auth + "\r\n"
		}
		return "rc=0\n" + head + "\r\n" + body + "\n"
	}
	switch {
	case token == "" && f.defect == "open without token", token == g20Plain && f.defect == "default audience accepted",
		token == g20Other && f.defect == "other account accepted":
		return answer("404 Not Found", "", `{"error":"no-recording","message":"m"}`)
	case token == "":
		return answer("401 Unauthorized", `Bearer realm="access-frame"`, `{"error":"unauthenticated","message":"m"}`)
	case token == g20Plain:
		return answer("401 Unauthorized", `Bearer realm="access-frame", error="invalid_token"`, `{"error":"unauthenticated","message":"m"}`)
	}
	return answer("403 Forbidden", "", `{"error":"forbidden","message":"m"}`)
}

func TestAccG20Check(t *testing.T) {
	if _, ok := registry[accG20ID]; !ok || accG20ID != "ACC-G20" {
		t.Fatalf("check %s is not registered", accG20ID)
	}
	root := filepath.Join("..", "..", "..", "..", "..") // the fixtures of this repository
	for defect, want := range map[string]string{
		"":                          "",
		"no renderer":               `ACC-G20.1: `,
		"image by tag":              `ACC-G20.1: the renderer's image "ghcr.io/openova-io/openova/access-frame-renderer:latest" is not pinned by digest`,
		"other caller":              "ACC-G20.1: the renderer answers [--caller=system:serviceaccount:guacamole:default], want --caller=system:serviceaccount:guacamole:access-controller alone",
		"not ready":                 "ACC-G20.1: the Deployment access-frame-renderer has 0 ready of 1 replicas, want 1 of 1",
		"no renderer url":           "ACC-G20.1: the access controller's arguments do not hold --frame-renderer-url=http://access-frame-renderer.guacamole.svc.cluster.local:8090",
		"review-audience token":     `ACC-G20.1: the controller's token /var/run/secrets/access-frame/token is of the audience "access-review", want access-frame`,
		"load balancer":             `ACC-G20.2: the Service access-frame-renderer is of type "LoadBalancer", want ClusterIP`,
		"node port":                 `ACC-G20.2: the port "http" of the Service access-frame-renderer has the node port 30090`,
		"open without token":        "ACC-G20.3: POST /v1/frame without a token gave HTTP 404",
		"default audience accepted": "ACC-G20.3: POST /v1/frame with a token of the default audience gave HTTP 404",
		"other account accepted":    "ACC-G20.3: POST /v1/frame with a token of the audience access-frame of acc-g20-",
		"no reply":                  "ACC-G20.3: the renderer's port 8090 gave no HTTP reply (rc=1)",
		"tool missing":              "ACC-G20.4: tools/list gave [access_session_add_finding access_session_get access_session_rule_matches",
		"fence open on upstream":    `ACC-G20.4: a frame of a session that does not exist gave isError true, error "not-found"; want the refusal "model-not-in-sovereign"`,
		"no agent":                  "ACC-G20.4: no review agent is configured",
	} {
		f := &g20Cluster{g19: g19Cluster{defect: defect}, defect: defect}
		if defect == "tool missing" {
			f.g19.defect = ""
		}
		c := accG20Check{kubectl: f.kubectl, now: func() time.Time { return time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) }}
		if defect == "tool missing" {
			c.kubectl = f.withoutFrame
		}
		r := runCheck(t, "none", c, &CheckContext{RepoRoot: root})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		record, _ := json.Marshal(r.run)
		switch {
		case want == "" && (got.Status != Pass || len(r.run.Steps) != 4):
			t.Errorf("%q: want PASS with 4 steps, got %s with %d steps: %v", defect, got.Status, len(r.run.Steps), failed)
		case want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", defect, want, got.Status, failed)
		case strings.Contains(calls, "create namespace acc-g20-") && !strings.Contains(calls, "region-a: delete namespace acc-g20-"):
			t.Errorf("%s: the namespace of the check is not deleted: %s", defect, calls)
		case strings.Contains(calls, "-n guacamole create -f -") && !strings.Contains(calls, "region-a: -n guacamole delete pod pol-dial-"):
			t.Errorf("%s: the dial pod is not deleted: %s", defect, calls)
		case strings.Contains(calls, "eyJ0") || strings.Contains(string(record), "eyJ0"):
			t.Errorf("%s: a token is in an argument or in the record:\n%s\n%s", defect, calls, record)
		}
		if (defect == "load balancer" || defect == "no renderer") && strings.Contains(calls, "create namespace") {
			t.Errorf("%s: the check created objects: %s", defect, calls)
		}
		if defect != "" {
			continue
		}
		if len(f.scripts) != 3 || len(f.g19.scripts) != 2 {
			t.Fatalf("a healthy cluster: want 3 requests to the renderer and 2 to the controller, got %d and %d", len(f.scripts), len(f.g19.scripts))
		}
		for i, part := range []string{"", "Authorization: Bearer " + g20Plain, "Authorization: Bearer " + g20Other} {
			s := f.scripts[i]
			if !strings.Contains(s, part) || (part == "" && strings.Contains(s, "Authorization")) {
				t.Errorf("request %d lacks %q, or has a token it should not have:\n%s", i+1, part, s)
			}
			for _, need := range []string{"'POST /v1/frame HTTP/1.0'", "'Host: access-frame-renderer.guacamole.svc.cluster.local:8090'",
				"| nc -w 10 access-frame-renderer.guacamole.svc.cluster.local 8090 2>&1)", `"digest":"sha256:00"`} {
				if !strings.Contains(s, need) {
					t.Errorf("request %d lacks %q:\n%s", i+1, need, s)
				}
			}
		}
		if !strings.Contains(f.g19.scripts[1], `"name":"access_session_frame","arguments":{"uid":"acc-g20-20261214t090000z-`) {
			t.Errorf("the frame call does not name a session of the run:\n%s", f.g19.scripts[1])
		}
	}
}

// withoutFrame is the cluster whose controller lists the review tools without
// access_session_frame.
func (f *g20Cluster) withoutFrame(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := f.kubectl(r, ctx, stdin, args...)
	return []byte(strings.Replace(string(out), `{"name":"access_session_frame","description":"d","inputSchema":{}},`, "", 1)), err
}
