package suite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const accessGrantName = "rbac-ctl-access-x"

// accessAPI answers the routes journey J11 calls, as catalyst-api does after
// CTL-210: the grant answers 201 with the grant (202 with its one target when
// accepted), and each write carries the change identifier the test sets.
type accessAPI struct {
	mu                sync.Mutex
	calls             []string
	accepted          bool   // the grant is committed and not applied yet: 202
	grantID, revokeID string // the Catalyst-Change-Id of each answer; "" sends none
	revokeFails       int    // the revoke answers 503 this many times first
	noName            bool   // the grant answers 201 with no grant name
	revoked           bool
}

func (f *accessAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sovereigns/dep-1/rbac/assign":
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"tier":"viewer"`) || !strings.Contains(string(b), `@acceptance.invalid"`) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.grantID != "" {
			w.Header().Set("Catalyst-Change-Id", f.grantID)
		}
		if f.accepted {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"changeId":"` + f.grantID + `","state":"committed","targets":[{"kind":"UserAccess","name":"` + accessGrantName + `"}]}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		if f.noName {
			_, _ = w.Write([]byte(`{"applied":"created","assigned":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"userAccess":{"name":"` + accessGrantName + `"},"applied":"created","assigned":true}`))
	case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/deployments/dep-1/admin/user-access/"+accessGrantName:
		if f.revokeFails > 0 {
			f.revokeFails--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.revokeID != "" {
			w.Header().Set("Catalyst-Change-Id", f.revokeID)
		}
		f.revoked = true
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// accessKubectl plays kubectl for journey J11: the live grant carries its
// change once applied and its file in Git change file; the controller has
// bound it unless unbound; after the revoke the grant, its bindings and the
// file are gone, except what left names.
type accessKubectl struct {
	mu      sync.Mutex
	calls   []string
	file    string // the change identifier in the grant's file
	stale   bool   // the live grant never carries the change of the answer
	unbound bool   // the controller makes no binding
	revoked func() bool
	left    map[string]bool // "grant", "binding", "file" that stay after the revoke
}

func (k *accessKubectl) run(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	line := r.ID + ": " + strings.Join(args, " ")
	k.calls = append(k.calls, line)
	gone := k.revoked()
	switch {
	case args[0] == "wait" && strings.HasPrefix(args[2], "--for=jsonpath=") && k.stale:
		return nil, errors.New("timed out waiting for the condition")
	case args[0] == "wait":
		return nil, nil
	case strings.Contains(line, "exec deploy/catalyst-api") && strings.Contains(line, "-w '%{http_code}'"):
		if gone && !k.left["file"] {
			return []byte("404"), nil
		}
		return []byte("200"), nil
	case strings.Contains(line, "exec deploy/catalyst-api"):
		return []byte("kind: UserAccess\nmetadata:\n  annotations:\n    catalyst.openova.io/change-id: " + k.file + "\n"), nil
	case strings.Contains(line, "create --dry-run=client"):
		b, _ := io.ReadAll(stdin)
		_, id, _ := strings.Cut(string(b), "change-id: ")
		return []byte(strings.TrimSpace(id)), nil
	case strings.Contains(line, "get rolebindings,clusterrolebindings -A -l access.openova.io/useraccess="+accessGrantName+" -o name"):
		if (!gone && !k.unbound) || (gone && k.left["binding"]) {
			return []byte("clusterrolebinding.rbac.authorization.k8s.io/ua-" + accessGrantName + "\n"), nil
		}
		return nil, nil
	case strings.Contains(line, "get useraccess -o jsonpath={range .items[?(@.spec.user.keycloakSubject==\"ca"):
		if !gone {
			return []byte(accessGrantName + "\n"), nil
		}
		return nil, nil
	case strings.Contains(line, "get useraccess "+accessGrantName+" --ignore-not-found"):
		if !gone || k.left["grant"] {
			return []byte("useraccess.access.openova.io/" + accessGrantName), nil
		}
		return nil, nil
	}
	return nil, errors.New("unexpected kubectl call: " + line)
}

func runAccessFromGit(t *testing.T, f *accessAPI, k *accessKubectl) *runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	k.revoked = func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.revoked
	}
	c := accessFromGitCheck{kubectl: k.run, waits: accessFromGitWaits{bind: 300 * time.Millisecond, gone: 300 * time.Millisecond, every: 10 * time.Millisecond}}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}})
}

// A grant answered 201 (applied) or 202 (committed, not applied yet) passes
// when the live grant and its file carry the grant's change, a binding
// appears, the revoke is a commit of its own and nothing remains.
func TestAccessFromGitPassesWhenGrantAndRevokeAreCommitsAndNothingRemains(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		f, k := &accessAPI{accepted: accepted, grantID: "GRANT", revokeID: "REVOKE"}, &accessKubectl{file: "GRANT"}
		r := runAccessFromGit(t, f, k)
		if got := stepStatuses(r, accessFromGitID); strings.Join(got, ",") != "CTL-G11.1 PASS,CTL-G11.2 PASS,CTL-G11.3 PASS,CTL-G11.4 PASS,CTL-G11.5 PASS" {
			t.Fatalf("accepted=%v: steps %v, failures %v", accepted, got, failedSteps(r))
		}
		calls := joined(f.calls)
		if !strings.Contains(calls, "POST /api/v1/sovereigns/dep-1/rbac/assign") || !strings.Contains(calls, "DELETE /api/v1/deployments/dep-1/admin/user-access/"+accessGrantName) {
			t.Fatalf("accepted=%v: API calls:\n%s", accepted, calls)
		}
		kc := joined(k.calls)
		for _, want := range []string{
			"region-a: wait useraccess/" + accessGrantName + " --for=jsonpath={.metadata.annotations.catalyst\\.openova\\.io/change-id}=GRANT",
			"/api/v1/repos/openova/sovereign-regions/raw/clusters/$SOVEREIGN_FQDN/intent/access/" + accessGrantName + ".yaml",
			"region-a: get rolebindings,clusterrolebindings -A -l access.openova.io/useraccess=" + accessGrantName + " -o name",
			"region-a: get useraccess " + accessGrantName + " --ignore-not-found",
		} {
			if !strings.Contains(kc, want) {
				t.Fatalf("accepted=%v: kubectl calls lack %q:\n%s", accepted, want, kc)
			}
		}
		if ev := evidenceOf(r, "CTL-G11.5"); ev["leftover"] != 0 {
			t.Fatalf("accepted=%v: evidence of step 5: %v; want the leftover count 0", accepted, ev)
		}
	}
}

func TestAccessFromGitFailsWhenTheFileIsNotTheChangeOfTheGrant(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE"}, &accessKubectl{file: "OTHER"}
	r := runAccessFromGit(t, f, k)
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], `carries change "GRANT" and its file in Git change "OTHER"`) {
		t.Fatalf("failures %v; want the one of step 2", failed)
	}
	if got := stepStatuses(r, accessFromGitID); strings.Join(got, ",") != "CTL-G11.1 PASS,CTL-G11.2 FAIL,CTL-G11.4 PASS,CTL-G11.5 PASS" {
		t.Fatalf("steps %v; want the grant revoked after the failure of step 2", got)
	}
}

func TestAccessFromGitFailsWhenTheLiveGrantNeverCarriesTheChange(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE"}, &accessKubectl{file: "GRANT", stale: true}
	r := runAccessFromGit(t, f, k)
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "does not carry change GRANT") {
		t.Fatalf("failures %v; want the one of step 2", failed)
	}
}

func TestAccessFromGitFailsWhenNoBindingAppears(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE"}, &accessKubectl{file: "GRANT", unbound: true}
	r := runAccessFromGit(t, f, k)
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], "0 bindings labelled access.openova.io/useraccess="+accessGrantName) {
		t.Fatalf("failures %v; want the one of step 3", failed)
	}
}

func TestAccessFromGitFailsWhenAWriteMakesNoCommitOfItsOwn(t *testing.T) {
	for _, tc := range []struct {
		f    *accessAPI
		want string
	}{
		{&accessAPI{revokeID: "REVOKE"}, "with no Catalyst-Change-Id: the route did not commit"},
		{&accessAPI{grantID: "GRANT"}, "the revoke answered no Catalyst-Change-Id"},
		{&accessAPI{grantID: "GRANT", revokeID: "GRANT"}, `the revoke answered change "GRANT", the change of the grant`},
	} {
		r := runAccessFromGit(t, tc.f, &accessKubectl{file: "GRANT"})
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], tc.want) {
			t.Fatalf("failures %v; want one naming %q", failed, tc.want)
		}
		if !tc.f.revoked {
			t.Fatalf("the check left its grant: %v", tc.f.calls)
		}
	}
}

// A grant, a binding or the file left after the revoke fails step 5 and
// names what is left.
func TestAccessFromGitFailsNamingWhatRemains(t *testing.T) {
	for what, want := range map[string]string{"grant": "UserAccess " + accessGrantName, "binding": "clusterrolebinding.rbac.authorization.k8s.io/ua-" + accessGrantName,
		"file": "intent/access/" + accessGrantName + ".yaml (HTTP 200)"} {
		f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE"}, &accessKubectl{file: "GRANT", left: map[string]bool{what: true}}
		r := runAccessFromGit(t, f, k)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], want) {
			t.Fatalf("%s left: failures %v; want step 5 naming %q", what, failed, want)
		}
		if ev := evidenceOf(r, "CTL-G11.5"); ev["leftover"] != 1 {
			t.Fatalf("%s left: evidence %v; want the leftover count 1", what, ev)
		}
	}
}

// A revoke refused in step 4 is tried again at the end, whatever the steps gave.
func TestAccessFromGitRevokesAtTheEndAGrantStepFourDidNotRevoke(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE", revokeFails: 1}, &accessKubectl{file: "GRANT"}
	r := runAccessFromGit(t, f, k)
	if got := stepStatuses(r, accessFromGitID); strings.Join(got, ",") != "CTL-G11.1 PASS,CTL-G11.2 PASS,CTL-G11.3 PASS,CTL-G11.4 FAIL,CTL-G11.6 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if !f.revoked {
		t.Fatalf("the check left its grant: %v", f.calls)
	}
}

// The first 12 characters of the user, all the API keeps of it in the
// grant's name, differ between two runs of one second that differ only in
// their random tag, and are characters the name keeps as they are.
func TestAccessFromGitUsesAUserUniqueToTheRunInTheGrantName(t *testing.T) {
	a, b := accessFromGitUser("20261203T101500Z-abcd"), accessFromGitUser("20261203T101500Z-abce")
	if a[:12] == b[:12] || strings.Trim(a[:12], "abcdefghijklmnopqrstuvwxyz0123456789") != "" || !strings.HasSuffix(a, "@acceptance.invalid") {
		t.Fatalf("users %q and %q; want the first 12 characters lower-case letters and digits that differ, in the domain acceptance.invalid", a, b)
	}
}

// A revoke refused at step 4 and again at the end (503: the grant's file is
// not applied yet) is tried again until the API accepts it.
func TestAccessFromGitRevokesAtTheEndUntilTheRevokeIsAccepted(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE", revokeFails: 3}, &accessKubectl{file: "GRANT", stale: true}
	r := runAccessFromGit(t, f, k)
	if got := stepStatuses(r, accessFromGitID); strings.Join(got, ",") != "CTL-G11.1 PASS,CTL-G11.2 FAIL,CTL-G11.4 FAIL,CTL-G11.6 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if !f.revoked {
		t.Fatalf("the check left its grant: %v", f.calls)
	}
}

// A grant whose answer named no grant is found by the run's user in the
// first region and revoked at the end.
func TestAccessFromGitRevokesAtTheEndTheGrantsOfItsUserWhenTheAnswerNamedNone(t *testing.T) {
	f, k := &accessAPI{grantID: "GRANT", revokeID: "REVOKE", noName: true}, &accessKubectl{file: "GRANT"}
	r := runAccessFromGit(t, f, k)
	if got := stepStatuses(r, accessFromGitID); strings.Join(got, ",") != "CTL-G11.1 FAIL,CTL-G11.6 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if !f.revoked || !strings.Contains(joined(k.calls), `-ctl-access@acceptance.invalid")]}{.metadata.name}`) {
		t.Fatalf("the check left its grant: API %v, kubectl %v", f.calls, k.calls)
	}
}

func TestAccessFromGitNeedsAConsoleSession(t *testing.T) {
	k := &accessKubectl{revoked: func() bool { return false }}
	c := accessFromGitCheck{kubectl: k.run}
	r := runCheck(t, "none", c, &CheckContext{Deploy: &DeploymentInfo{ID: "dep-1"}})
	if len(r.run.Steps) == 0 || len(k.calls) != 0 {
		t.Fatalf("steps %+v, kubectl calls %v; want the check refused before any call", r.run.Steps, k.calls)
	}
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "no console session") {
		t.Fatalf("failures %v; want the refusal for the missing session", failed)
	}
}
