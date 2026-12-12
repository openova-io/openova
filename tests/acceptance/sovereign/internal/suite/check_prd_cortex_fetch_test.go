package suite

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdG02Object reads a JSON text as an object; a broken text fails the test.
func prdG02Object(t *testing.T, text string) kube.Object {
	t.Helper()
	var o kube.Object
	if err := json.Unmarshal([]byte(text), &o); err != nil {
		t.Fatalf("the test object is not JSON: %v", err)
	}
	return o
}

// prdG02FencePolicy is the fetch fence the chart renders, with one part replaced.
func prdG02FencePolicy(replace ...string) string {
	p := `{"spec":{"podSelector":{"matchLabels":{"cortex.openova.io/role":"fetch"}},"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[
{"to":[{"namespaceSelector":{},"podSelector":{}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},
{"to":[{"ipBlock":{"cidr":"0.0.0.0/0","except":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","169.254.0.0/16","100.64.0.0/10","127.0.0.0/8"]}}],"ports":[{"protocol":"TCP","port":443}]},
{"to":[{"podSelector":{}}],"ports":[{"protocol":"TCP","port":9091}]}]}}`
	return strings.NewReplacer(replace...).Replace(p)
}

func TestPrdG02Fence(t *testing.T) {
	for _, tc := range []struct {
		name, policy, want string
	}{
		{"the chart's fence", prdG02FencePolicy(), ""},
		{"no Egress type", prdG02FencePolicy(`"policyTypes":["Ingress","Egress"]`, `"policyTypes":["Ingress"]`), "want Ingress and Egress"},
		{"an ingress rule", prdG02FencePolicy(`"ingress":[]`, `"ingress":[{}]`), "1 ingress rules"},
		{"another port", prdG02FencePolicy(`"port":9091`, `"port":8080`), "admits port 8080"},
		{"the API server's port", prdG02FencePolicy(`"port":9091`, `"port":6443`), "admits port 6443"},
		{"a rule with no port", prdG02FencePolicy(`,"ports":[{"protocol":"TCP","port":9091}]`, ``), "admits every port"},
		{"443 to every address", prdG02FencePolicy(`"to":[{"ipBlock"`, `"x":[{"ipBlock"`), "443 to every address"},
		{"443 to a pod", prdG02FencePolicy(`{"ipBlock":{"cidr":"0.0.0.0/0","except":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","169.254.0.0/16","100.64.0.0/10","127.0.0.0/8"]}}`, `{"podSelector":{}}`), "not an ipBlock"},
		{"the link-local range admitted", prdG02FencePolicy(`"169.254.0.0/16",`, ``), "without excepting 169.254.0.0/16"},
		{"no 443", prdG02FencePolicy(`"port":443`, `"port":53`), "no egress rule admits 443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := prdG02Fence(prdG02Object(t, tc.policy))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG02Fence: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG02Fence: %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// prdG02Job is a fetch Job as the product makes it, with one part replaced.
func prdG02Job(replace ...string) string {
	j := `{"metadata":{"name":"r-fetch-1"},"spec":{"backoffLimit":0,"activeDeadlineSeconds":300,"template":{"spec":{
"automountServiceAccountToken":false,"securityContext":{"runAsNonRoot":true},
"volumes":[{"name":"token","projected":{"sources":[{"serviceAccountToken":{"audience":"cortex-internal","path":"token"}}]}}],
"containers":[{"name":"fetch","args":["--url=https://git.example.com/a.git","--ref=main"],
"securityContext":{"readOnlyRootFilesystem":true,"allowPrivilegeEscalation":false,"privileged":false,"capabilities":{"drop":["ALL"]}},
"resources":{"limits":{"cpu":"500m","memory":"256Mi"}}}]}}}}`
	return strings.NewReplacer(replace...).Replace(j)
}

func TestPrdG02Sandbox(t *testing.T) {
	for _, tc := range []struct {
		name, job, want string
	}{
		{"the product's Job", prdG02Job(), ""},
		{"a retry", prdG02Job(`"backoffLimit":0`, `"backoffLimit":2`), "backoffLimit is not 0"},
		{"no backoffLimit", prdG02Job(`"backoffLimit":0,`, ``), "backoffLimit is not 0"},
		{"no deadline", prdG02Job(`"activeDeadlineSeconds":300,`, ``), "no activeDeadlineSeconds"},
		{"the API token", prdG02Job(`"automountServiceAccountToken":false,`, ``), "the API token is mounted"},
		{"the host network", prdG02Job(`"automountServiceAccountToken":false,`, `"automountServiceAccountToken":false,"hostNetwork":true,`), "hostNetwork"},
		{"a host path", prdG02Job(`"volumes":[`, `"volumes":[{"name":"h","hostPath":{"path":"/"}},`), "host path volume h"},
		{"a token for another audience", prdG02Job(`"cortex-internal"`, `"api"`), `audience "api"`},
		{"root", prdG02Job(`"securityContext":{"runAsNonRoot":true},`, ``), "may run as root"},
		{"a writable root", prdG02Job(`"readOnlyRootFilesystem":true`, `"readOnlyRootFilesystem":false`), "root filesystem is writable"},
		{"escalation", prdG02Job(`"allowPrivilegeEscalation":false`, `"allowPrivilegeEscalation":true`), "may escalate"},
		{"privileged", prdG02Job(`"privileged":false`, `"privileged":true`), "may escalate"},
		{"a capability", prdG02Job(`"drop":["ALL"]`, `"drop":["ALL"],"add":["NET_RAW"]`), "capabilities are not dropped"},
		{"no memory limit", prdG02Job(`,"memory":"256Mi"`, ``), "no CPU or memory limit"},
		{"an environment variable", prdG02Job(`"name":"fetch",`, `"name":"fetch","env":[{"name":"TOKEN","value":"x"}],`), "environment variables"},
		{"userinfo in a URL", prdG02Job(`https://git.example.com`, `https://u:secret@git.example.com`), "userinfo in the arguments"},
		{"no container", prdG02Job(`"containers":[{"name":"fetch"`, `"x":[{"name":"fetch"`), "no container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := prdG02Sandbox(prdG02Object(t, tc.job))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG02Sandbox: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG02Sandbox: %v, want an error with %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("prdG02Sandbox echoes the credential: %v", err)
			}
		})
	}
}

func TestPrdG02Failed(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		done       bool
		want       string
	}{
		{"failed by rule 3", `{"items":[{"id":"fenced","state":"error","documents":0,"lastError":"refused by rule 3: 10.96.0.1 is not a public address"}]}`, true, ""},
		{"still running", `{"items":[{"id":"fenced","state":"syncing","documents":0}]}`, false, `state "syncing"`},
		{"another reason", `{"items":[{"id":"fenced","state":"error","documents":0,"lastError":"refused by rule 6: a query"}]}`, true, "does not name rule 3"},
		{"no reason", `{"items":[{"id":"fenced","state":"error","documents":0}]}`, true, "does not name rule 3"},
		{"documents after a failure", `{"items":[{"id":"fenced","state":"error","documents":2,"lastError":"refused by rule 3: x"}]}`, true, "holds 2 documents"},
		{"no such source", `{"items":[{"id":"other","state":"error"}]}`, false, "lists no source fenced"},
		{"not JSON", `<html>`, false, "not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := prdG02Failed([]byte(tc.body), "fenced")
			if done != tc.done {
				t.Fatalf("prdG02Failed done %v, want %v", done, tc.done)
			}
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG02Failed: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG02Failed: %v, want an error with %q", err, tc.want)
			}
		})
	}
}
