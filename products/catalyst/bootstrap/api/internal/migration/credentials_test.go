package migration

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

const (
	storeTarget = "/api/v1/migration/source-providers/dc1/credentials"
	phraseValue = "correct-horse-battery-staple"
	serviceUser = "svc-migrate@vsphere.local"
)

// storeBody is the JSON of the credential of epoch.
func storeBody(t *testing.T, epoch int64, user, phrase string) string {
	t.Helper()
	j, err := json.Marshal(credential{Epoch: epoch, Username: user, Phrase: phrase})
	if err != nil {
		t.Fatalf("marshal the credential: %v", err)
	}
	return string(j)
}

// noPhrase fails the test when the phrase reached Git, a log or an answer.
func (e *env) noPhrase(t *testing.T, answers ...answer) {
	t.Helper()
	if strings.Contains(e.logs.String(), phraseValue) {
		t.Fatalf("the log holds the source's password: %s", e.logs.String())
	}
	for _, a := range answers {
		if strings.Contains(a.raw, phraseValue) {
			t.Fatalf("an answer holds the source's password: %s", a.raw)
		}
	}
	if n := len(e.git.Commits()); n != 0 {
		t.Fatalf("the credential route made %d commits, want none", n)
	}
}

func TestCredentialsGoToOpenBaoOnce(t *testing.T) {
	e := newEnv(t)
	a := e.call(t, adminSession, http.MethodPut, storeTarget, storeBody(t, 1, serviceUser, phraseValue))
	want(t, a, http.StatusNoContent, "")
	if a.raw != "" {
		t.Fatalf("204 with a body: %s", a.raw)
	}
	const path = "vm-migration-system/sa/vm-migration-worker/source-dc1/e1"
	if CredentialPath("dc1", 1) != path {
		t.Fatalf("CredentialPath is %s, want %s", CredentialPath("dc1", 1), path)
	}
	got := e.vault.stored[path]
	if len(got) != 2 || got["username"] != serviceUser || got["password"] != phraseValue {
		t.Fatalf("OpenBao holds %d keys at %s, want the username and the password", len(got), path)
	}
	if !strings.Contains(e.logs.String(), "source credential stored") {
		t.Fatalf("the store is not logged: %s", e.logs.String())
	}

	again := e.call(t, ownerSession, http.MethodPut, storeTarget, storeBody(t, 1, serviceUser, "another-phrase"))
	want(t, again, http.StatusConflict, "epoch-exists")
	if e.vault.stored[path]["password"] != phraseValue {
		t.Fatal("a second store of epoch 1 replaced the first")
	}
	next := e.call(t, ownerSession, http.MethodPut, storeTarget, storeBody(t, 2, serviceUser, phraseValue))
	want(t, next, http.StatusNoContent, "")
	if _, ok := e.vault.stored["vm-migration-system/sa/vm-migration-worker/source-dc1/e2"]; !ok {
		t.Fatalf("epoch 2 is not stored: %v", keys(e.vault.stored))
	}
	e.noPhrase(t, a, again, next)
}

func TestCredentialsRefuseABadBody(t *testing.T) {
	e := newEnv(t)
	good := storeBody(t, 1, serviceUser, phraseValue)
	cases := []struct {
		name, target, body string
		code               int
		err                string
	}{
		{"unknown field", storeTarget, `{"epoch":1,"username":"u","password":"p","extra":1}`, http.StatusBadRequest, "invalid-body"},
		{"trailing data", storeTarget, good + ` {}`, http.StatusBadRequest, "invalid-body"},
		{"not JSON", storeTarget, `epoch=1`, http.StatusBadRequest, "invalid-body"},
		{"too large", storeTarget, storeBody(t, 1, strings.Repeat("u", maxBody), phraseValue), http.StatusRequestEntityTooLarge, "body-too-large"},
		{"no epoch", storeTarget, storeBody(t, 0, serviceUser, phraseValue), http.StatusUnprocessableEntity, "invalid-epoch"},
		{"no username", storeTarget, storeBody(t, 1, "", phraseValue), http.StatusUnprocessableEntity, "invalid-username"},
		{"long username", storeTarget, storeBody(t, 1, strings.Repeat("u", maxUsername+1), phraseValue), http.StatusUnprocessableEntity, "invalid-username"},
		{"no password", storeTarget, storeBody(t, 1, serviceUser, ""), http.StatusUnprocessableEntity, "invalid-password"},
		{"long password", storeTarget, storeBody(t, 1, serviceUser, strings.Repeat("p", maxPhrase+1)), http.StatusUnprocessableEntity, "invalid-password"},
		{"bad source name", "/api/v1/migration/source-providers/DC_1/credentials", good, http.StatusUnprocessableEntity, "invalid-name"},
	}
	var answers []answer
	for _, c := range cases {
		a := e.call(t, adminSession, http.MethodPut, c.target, c.body)
		if a.code != c.code || a.errCode() != c.err {
			t.Errorf("%s: answer %d %q, want %d %q: %s", c.name, a.code, a.errCode(), c.code, c.err, a.raw)
		}
		answers = append(answers, a)
	}
	if len(e.vault.stored) != 0 {
		t.Fatalf("a refused body was stored: %v", keys(e.vault.stored))
	}
	want(t, e.call(t, adminSession, http.MethodPut, storeTarget, storeBody(t, 1, strings.Repeat("u", maxUsername), strings.Repeat("p", maxPhrase))), http.StatusNoContent, "")
	e.noPhrase(t, answers...)
}

func TestCredentialsNeedOpenBao(t *testing.T) {
	e := newEnv(t)
	body := storeBody(t, 1, serviceUser, phraseValue)
	e.rt.Vault = nil
	none := e.call(t, adminSession, http.MethodPut, storeTarget, body)
	want(t, none, http.StatusServiceUnavailable, "secret-store-not-configured")

	e.rt.Vault = e.vault
	e.vault.err = modelkeys.ErrNotConfigured
	unset := e.call(t, adminSession, http.MethodPut, storeTarget, body)
	want(t, unset, http.StatusServiceUnavailable, "secret-store-not-configured")

	e.vault.err = errors.New("openbao answered 500")
	down := e.call(t, adminSession, http.MethodPut, storeTarget, body)
	want(t, down, http.StatusServiceUnavailable, "secret-store-unavailable")
	if !strings.Contains(e.logs.String(), "openbao answered 500") {
		t.Fatalf("the failure of OpenBao is not logged: %s", e.logs.String())
	}
	e.noPhrase(t, none, unset, down)
}

// keys returns the paths OpenBao holds.
func keys(m map[string]map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
