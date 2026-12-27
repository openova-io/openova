package suite

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g03Cluster: the session starts 10 seconds after its create and its objects
// go 10 seconds after its delete; defect names what the cluster does wrong.
type g03Cluster struct {
	now, created, deleted time.Time
	defect, session       string
	rules, key            string // the ConfigMap access-review-rules of namespace guacamole; a private key as PEM
	calls                 []string
}

// g03UID is the UID of the session the check creates.
const g03UID = "0f1e2d3c-4b5a-4968-8776-655443322110"

// objects is the name of the session's objects: access-<session UID>, or with
// the defect "named by the session's name", the name the controller gave
// them before ACC-104 named them by the UID.
func (f *g03Cluster) objects() string {
	if f.defect == "named by the session's name" {
		return "access-s-"
	}
	return "access-" + g03UID
}

func (f *g03Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, r.ID+": "+cmd)
	in := []byte{}
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	up, gone := !f.created.IsZero() && f.now.Sub(f.created) >= 10*time.Second, !f.deleted.IsZero() && f.now.Sub(f.deleted) >= 10*time.Second && f.defect != "the pod stays"
	switch {
	case f.defect == "reads after the delete fail" && !f.deleted.IsZero() && strings.HasPrefix(cmd, "get "):
		return nil, errors.New(`Error from server (Forbidden): pods "access-x" is forbidden: cannot get resource "pods" in the namespace "guacamole"`)
	case strings.HasPrefix(cmd, "get accesstarget"):
		return []byte(`{"status": {"conditions": [{"type": "Ready", "status": "True", "reason": "Present", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get serviceaccount access-session"), strings.HasPrefix(cmd, "get pod acc-g03"):
		return []byte(`{"metadata": {"name": "x"}, "status": {"conditions": [{"type": "Ready", "status": "True", "reason": "r", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get accessgrant g03-grant"):
		return []byte(`{"status": {"phase": "Active"}}`), nil
	case strings.HasPrefix(cmd, "--as=system:serviceaccount:guacamole:access-controller create"):
		f.session, f.created = string(in), f.now
		return nil, nil
	case strings.HasPrefix(cmd, "--as=system:serviceaccount:guacamole:access-controller -n acc-g03-") && strings.Contains(cmd, " delete accesssession s-"):
		if f.deleted.IsZero() {
			f.deleted = f.now
		}
		return nil, nil
	case strings.HasPrefix(cmd, "get accesssession s-"):
		phase := map[bool]string{true: "Active", false: "Starting"}[up && f.defect != "the session never starts"]
		return []byte(`{"metadata": {"uid": "` + g03UID + `"}, "status": {"phase": "` + phase + `", "credentialID": "1a:2b"}}`), nil
	case strings.HasPrefix(cmd, "get pod/"+f.objects()) && up && !gone:
		volume := map[bool]string{true: `, {"name": "kube-api-access-x"}`, false: ""}[f.defect == "the pod has a token"]
		return []byte(`{"metadata": {"name": "access-s"}, "spec": {"automountServiceAccountToken": false, "volumes": [{"name": "creds"}` + volume + `]}, "status": {"phase": "Running"}}`), nil
	case strings.HasPrefix(cmd, "get secretproviderclass/"+f.objects()) && up && (!gone || f.defect == "the class stays"):
		objects := map[bool]string{true: `, "secretObjects": [{"secretName": "x"}]`, false: ""}[f.defect == "the class syncs a Secret"]
		return []byte(`{"metadata": {"name": "access-s"}, "spec": {"provider": "openbao"` + objects + `}}`), nil
	case strings.HasPrefix(cmd, "get ciliumnetworkpolicy/"+f.objects()) && up && (!gone || f.defect == "the policy stays"):
		return []byte(`{"metadata": {"name": "access-s"}}`), nil
	case strings.HasPrefix(cmd, "get ") && strings.Contains(cmd, " --ignore-not-found"):
		return nil, nil
	case strings.HasPrefix(cmd, "get "):
		return nil, errors.New("Error from server (NotFound): not found")
	case strings.Contains(cmd, " get secrets "):
		if strings.HasPrefix(cmd, "-n guacamole") && up && f.defect == "a Secret appears" {
			return []byte("u1 access-s-creds\n"), nil
		}
		return nil, nil
	case strings.Contains(cmd, " get configmaps,pods "), strings.Contains(cmd, " get accesssessions "):
		return []byte(f.objectsText(cmd)), nil
	case strings.HasPrefix(cmd, "--as="+accG13Flux+" apply"), strings.HasPrefix(cmd, "create namespace"), cmd == "create -f -", strings.HasPrefix(cmd, "delete namespace"):
		return nil, nil
	}
	return nil, errors.New("the fake cluster does not know: " + cmd)
}

// objectsText prints the ConfigMaps and Pods, or the sessions, of a namespace
// as kubectl does: every value as JSON, and of a Pod's spec only when asked.
func (f *g03Cluster) objectsText(cmd string) string {
	text := func(key, value string) string {
		b, _ := json.Marshal(map[string]string{key: value})
		return string(b)
	}
	switch {
	case !strings.HasPrefix(cmd, "-n guacamole"):
		return "{}"
	case strings.Contains(cmd, "accesssessions"):
		if f.defect == "a key in a session" {
			return text("message", f.key)
		}
		return `{"items": []}`
	}
	rules, annotations, spec := f.rules, "{}", "{}"
	switch f.defect {
	case "a key among the review rules":
		rules += "\n" + f.key
	case "a locked key among the review rules":
		rules += "\n" + strings.Replace(f.key, "-----\n", "-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC,00\n\n", 1)
	case "a key in an annotation":
		annotations = text("kubectl.kubernetes.io/last-applied-configuration", text("k", f.key))
	case "a key in a Pod":
		if strings.Contains(cmd, "{.spec}") {
			spec = text("value", f.key)
		}
	}
	return "ConfigMap/access-review-rules " + annotations + " " + text("rules.yaml", rules) + "\nPod/x {}  " + spec + "\n"
}

func TestAccG03Check(t *testing.T) {
	if _, ok := registry[accG03ID]; !ok || accG03ID != "ACC-G03" {
		t.Fatalf("check %s is not registered", accG03ID)
	}
	root := filepath.Join("..", "..", "..", "..", "..")
	rules, err := os.ReadFile(filepath.Clean(filepath.Join(root, "platform", "guacamole", "chart", "files", "review-rules.yaml")))
	if err != nil || !strings.Contains(string(rules), "PRIVATE KEY") {
		t.Fatalf("the review rules of the chart hold no pattern for a private key: %v", err)
	}
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key, holds := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "ACC-G03.3: a configmaps,pods of namespace guacamole holds a private key"
	for defect, want := range map[string]string{
		"":                                    "",
		"the session never starts":            "ACC-G03.2: not within 1m30s",
		"named by the session's name":         "ACC-G03.2: not within 1m30s",
		"the class syncs a Secret":            "ACC-G03.2: the mount class sets secretObjects",
		"the pod has a token":                 "ACC-G03.2: the session pod mounts a service-account token",
		"a Secret appears":                    "ACC-G03.3: the Secrets changed",
		"a key among the review rules":        holds,
		"a locked key among the review rules": holds,
		"a key in an annotation":              holds,
		"a key in a Pod":                      holds,
		"a key in a session":                  "ACC-G03.3: a accesssessions of namespace guacamole holds a private key",
		"the pod stays":                       "ACC-G03.4: not within 1m0s",
		"the class stays":                     "ACC-G03.4: not within 1m0s",
		"the policy stays":                    "ACC-G03.4: not within 1m0s",
		"reads after the delete fail":         "ACC-G03.4: not within 1m0s",
	} {
		f := &g03Cluster{now: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), defect: defect, rules: string(rules), key: key}
		c := accG03Check{kubectl: f.kubectl, now: func() time.Time { return f.now }, sleep: func(_ context.Context, d time.Duration) error { f.now = f.now.Add(d); return nil }}
		r := runCheck(t, "none", c, &CheckContext{RepoRoot: root})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		switch {
		case want == "" && (got.Status != Pass || len(r.run.Steps) != 4):
			t.Errorf("a healthy cluster: want PASS with 4 steps, got %s with %d steps: %v", got.Status, len(r.run.Steps), failed)
		case want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", defect, want, got.Status, failed)
		case !strings.Contains(calls, "region-a: delete namespace acc-g03-"):
			t.Errorf("%s: the namespace of the check is not deleted: %s", defect, calls)
		}
		for _, part := range []string{"grantRef:\n    name: g03-grant", "notAfter: \"2026-12-04T09:09:00Z\"", "namespace: acc-g03-", "email: g13-subject@example.org"} {
			if !strings.Contains(f.session, part) || strings.Contains(f.session, "${") {
				t.Errorf("%s: the session created lacks %q or is not filled in:\n%s", defect, part, f.session)
			}
		}
	}
}
