package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
)

// TestMakeSessionValidator_RefusesAnEndedSession: the OpenID provider gives no
// sign-in to another application from a session that was ended.
func TestMakeSessionValidator_RefusesAnEndedSession(t *testing.T) {
	const issuer = "https://console.site.example"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := handoverjwt.New(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	store := endedsessionstest.NewMemory()
	record := endedsessions.New(store)
	standing := auth.NewStanding(func(_ context.Context, p auth.Person) (string, error) {
		if p.Email == "deleted@example.com" {
			return "the user was deleted", nil
		}
		return "", nil
	}, nil, nil, supportsessions.Directory(registerFolder(t)))
	validate := makeSessionValidator(signer, issuer, record, standing, slog.New(slog.NewTextHandler(io.Discard, nil)))
	signIn := func(email string) error {
		issued := time.Now().Add(-time.Minute)
		tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": issuer, "typ": "session", "email": email,
			"jti": "jti-" + email, "iat": issued.Unix(), "exp": issued.Add(endedsessions.Lifetime).Unix()}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/oidc/auth", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		_, _, err = validate(req)
		return err
	}
	if err := signIn("ada@example.com"); err != nil {
		t.Fatalf("a session that nobody ended: %v", err)
	}
	if err := record.EndPerson(context.Background(), "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := signIn("ada@example.com"); err == nil {
		t.Error("an ended session was accepted")
	}
	if err := signIn("bob@example.com"); err != nil {
		t.Errorf("the session of another person: %v", err)
	}
	if err := signIn("deleted@example.com"); !errors.Is(err, auth.ErrNoStanding) {
		t.Errorf("the session of a deleted user: %v; want ErrNoStanding", err)
	}
	store.SetDown(true)
	if err := signIn("bob@example.com"); err == nil {
		t.Error("a session was accepted that the record could not be asked about")
	}
}

// TestMain gives the whole program one folder for the client secret of the
// sign-in server. A Standing may still read it when its test ends, so no test
// sets secretfile.ServerDir.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "client-secret")
	if err != nil {
		panic(err)
	}
	secretfile.ServerDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// writeServerSecret lays the client secret down for the time of the test.
func writeServerSecret(t *testing.T, secret string) {
	t.Helper()
	file := filepath.Join(secretfile.ServerDir, secretfile.ClientSecretKey)
	if err := os.WriteFile(file, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(file) })
}

// registerFolder is a folder for the register of support sessions. A Standing
// may still write into it when the test ends, so removing it is tried until it
// is empty.
func registerFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		for os.RemoveAll(dir) != nil {
			time.Sleep(time.Millisecond)
		}
	})
	return dir
}

// revoking lays the grant of subject into Git, as applied, and returns its
// revoke with the dependencies of the access routes.
func revoking(t *testing.T, subject string, record *endedsessions.Record, standing *auth.Standing) (revoke func() error, commits func() int) {
	t.Helper()
	ctx := context.Background()
	w := fake.New()
	t.Cleanup(w.Close)
	grant := liveGrant("rbac-alice", false)
	if err := unstructured.SetNestedField(grant.Object, subject, "spec", "user", "keycloakSubject"); err != nil {
		t.Fatal(err)
	}
	c := &liveCache{objs: map[string]*unstructured.Unstructured{"rbac-alice": grant}}
	d := intent.Deps{Git: w, Cache: c, ClusterID: "c1", FQDN: "console.example", SyncWait: 50 * time.Millisecond}
	a := &accessIntent{deps: endingSessions(func() (intent.Deps, error) { return d, nil }, record, standing),
		list: func(string, string) ([]*unstructured.Unstructured, error) {
			return []*unstructured.Unstructured{grant}, nil
		},
		synced: func(string, string) bool { return true }, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.start(ctx)
	got, err := a.get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := w.Read(ctx, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, intent.AccessPath(d.FQDN, "rbac-alice"))
	file := &unstructured.Unstructured{}
	if err == nil {
		err = yaml.Unmarshal(b, &file.Object)
	}
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.objs["rbac-alice"] = file // Flux applies the adoption
	c.mu.Unlock()
	return func() error {
		_, err := intent.DeleteAccess(ctx, got, "rbac-alice", gitwrite.Identity{}, gitwrite.ViaAPI)
		return err
	}, func() int { return len(w.Commits()) }
}

// supportSession is a support session of the initiator, an hour old.
func supportSession(t *testing.T, initiator string) string {
	t.Helper()
	issued := time.Now().Add(-time.Hour)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"typ": "session", "jti": "s", "support_session": true, "email": "support+alice@org.example",
		"initiated_by": initiator, "iat": issued.Unix(), "exp": issued.Add(endedsessions.Lifetime).Unix()}).SignedString([]byte("of this test"))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// TestEndingSessionsEndsThemInTheRecord: a revoke made with the dependencies of
// the access routes ends the person's session in the record.
func TestEndingSessionsEndsThemInTheRecord(t *testing.T) {
	ctx := context.Background()
	record := endedsessions.New(endedsessionstest.NewMemory())
	dir := registerFolder(t)
	start := func() *auth.Standing {
		return auth.NewStanding(func(context.Context, auth.Person) (string, error) { return "", nil }, nil, nil, supportsessions.Directory(dir))
	}
	standing := start()
	revoke, _ := revoking(t, "alice@site.example", record, standing)
	issued := time.Now().Add(-time.Hour)
	session := endedsessions.Session{ID: "jti:a", Persons: []string{"alice@site.example"}, IssuedAt: issued, Expires: issued.Add(endedsessions.Lifetime)}
	if err := record.Check(ctx, session); err != nil {
		t.Fatalf("before the revoke: %v", err)
	}
	support := supportSession(t, "alice@site.example")
	if err := auth.CheckStanding(ctx, standing, record, support); err != nil {
		t.Fatalf("the support session before the revoke: %v", err)
	}
	if err := revoke(); err != nil {
		t.Fatal(err)
	}
	if err := record.Check(ctx, session); !errors.Is(err, endedsessions.ErrEnded) {
		t.Errorf("after the revoke: %v; want %v", err, endedsessions.ErrEnded)
	}
	if err := auth.CheckStanding(ctx, start(), endedsessions.New(endedsessionstest.NewMemory()), support); !errors.Is(err, auth.ErrNoStanding) {
		t.Errorf("the support session after the revoke and a start: %v; want ErrNoStanding", err)
	}
}

// TestRevokingAGrantByTheUserIDEndsTheSupportSessions: the members list of the
// console names the person by the user id. The Standing is the one of main, and
// the sign-in server refuses nobody: the person is the owner of the
// installation.
func TestRevokingAGrantByTheUserIDEndsTheSupportSessions(t *testing.T) {
	const id, address = "9b2f0c1e-1111-4222-8333-444455556666", "alice@site.example"
	var away atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := "[]"
		switch path := r.URL.Path; {
		case away.Load():
			w.WriteHeader(http.StatusBadGateway)
			return
		case path == "/realms/site/protocol/openid-connect/token":
			answer = `{"access_token":"service"}`
		case path == "/admin/realms/site/users" && r.URL.Query().Get("email") == address:
			answer = `[{"id":"` + id + `"}]`
		case path == "/admin/realms/site/users/"+id:
			answer = `{"id":"` + id + `","enabled":true,"email":"` + address + `"}`
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	for name, value := range map[string]string{"CATALYST_KC_ADDR": server.URL, "CATALYST_KC_REALM": "site", "CATALYST_KC_SA_CLIENT_ID": "catalyst-api-server",
		"OPERATOR_EMAIL": address, "CATALYST_SUPPORT_SESSIONS_DIR": registerFolder(t)} {
		t.Setenv(name, value)
	}
	writeServerSecret(t, "test-only")

	record, standing := endedsessions.New(endedsessionstest.NewMemory()), newStanding()
	revoke, commits := revoking(t, id, record, standing)
	support := supportSession(t, address)
	check := func(standing *auth.Standing) error {
		return auth.CheckStanding(t.Context(), standing, endedsessions.New(endedsessionstest.NewMemory()), support)
	}
	if err := check(standing); err != nil {
		t.Fatalf("before the revoke: %v", err)
	}
	before := commits()
	away.Store(true)
	if err := revoke(); !errors.Is(err, intent.ErrNotReady) || commits() != before {
		t.Errorf("while the sign-in server cannot be asked: %v, %d new commits; want ErrNotReady and none", err, commits()-before)
	}
	away.Store(false)
	if err := check(newStanding()); err != nil {
		t.Errorf("after the revoke that was refused: %v", err)
	}
	if err := revoke(); err != nil {
		t.Fatal(err)
	}
	for name, st := range map[string]*auth.Standing{"the same program": standing, "after a start": newStanding()} {
		if err := check(st); !errors.Is(err, auth.ErrNoStanding) {
			t.Errorf("%s: %v; want ErrNoStanding", name, err)
		}
	}
}

// parsedFunc is the body of a function of this package, read from its file.
func parsedFunc(t *testing.T, file, name string) *ast.BlockStmt {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
			return fn.Body
		}
	}
	t.Fatalf("no func %s in %s", name, file)
	return nil
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

func isSelector(e ast.Expr, pkg, name string) bool {
	s, ok := e.(*ast.SelectorExpr)
	return ok && isIdent(s.X, pkg) && s.Sel.Name == name
}

// passes says whether body holds a call of fun with the variable name as an
// argument.
func passes(body ast.Node, fun, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isIdent(call.Fun, fun) {
			for _, arg := range call.Args {
				found = found || isIdent(arg, name)
			}
		}
		return true
	})
	return found
}

// TestMainGivesOneRecordOfEndedSessionsToEveryReader: every behavioural test
// makes a record of its own, so they stay green when main makes none; and a nil
// record is valid (the parent), so nothing fails at start either. main makes
// the record from the environment, once, and gives it to the check of every
// request, the access routes and the OpenID provider.
func TestMainGivesOneRecordOfEndedSessionsToEveryReader(t *testing.T) {
	body := parsedFunc(t, "main.go", "main")
	assigned, fromEnvironment, inConfig := 0, false, false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				inConfig = inConfig || (isSelector(left, "authCfg", "Ended") && len(n.Rhs) == len(n.Lhs) && isIdent(n.Rhs[i], "ended"))
				if !isIdent(left, "ended") {
					continue
				}
				assigned++
				if len(n.Rhs) == len(n.Lhs) {
					call, ok := n.Rhs[i].(*ast.CallExpr)
					fromEnvironment = ok && isSelector(call.Fun, "endedsessions", "FromEnvironment")
				}
			}
		}
		return true
	})
	if assigned != 1 || !fromEnvironment {
		t.Errorf("ended is assigned %d times, from the environment: %v; want once, from endedsessions.FromEnvironment", assigned, fromEnvironment)
	}
	if !inConfig {
		t.Error("auth.Config does not get the record: a request with an ended session is accepted")
	}
	for _, fun := range []string{"setK8sCache", "newOIDCProvider"} {
		if !passes(body, fun, "ended") {
			t.Errorf("%s does not get the record", fun)
		}
	}
	if !passes(parsedFunc(t, "oidc_session_validator.go", "newOIDCProvider"), "makeSessionValidator", "ended") {
		t.Error("the session check of the OpenID provider does not get the record")
	}
}

// TestMainAsksForThePersonsStanding: a nil Standing is valid and refuses
// nothing, so only main's own text shows that the check is wired, to every
// request and to the OpenID provider.
func TestMainAsksForThePersonsStanding(t *testing.T) {
	body := parsedFunc(t, "main.go", "main")
	made, inConfig := false, false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				inConfig = inConfig || (isSelector(left, "authCfg", "Standing") && len(n.Rhs) == len(n.Lhs) && isIdent(n.Rhs[i], "standing"))
				if isIdent(left, "standing") && len(n.Rhs) == len(n.Lhs) {
					made = types.ExprString(n.Rhs[i]) == "newStanding()"
				}
			}
		}
		return true
	})
	toProvider := passes(body, "newOIDCProvider", "standing") && passes(body, "setK8sCache", "standing") &&
		passes(parsedFunc(t, "oidc_session_validator.go", "newOIDCProvider"), "makeSessionValidator", "standing")
	if !made || !inConfig || !toProvider {
		t.Errorf("made %v, in auth.Config %v, given to the OpenID provider %v; want all", made, inConfig, toProvider)
	}
}

// TestSetK8sCacheGivesTheAccessRoutesTheRecord: the access routes take their
// dependencies through endingSessions, with the record that main made, and what
// an earlier run left open is taken up. The Organization routes do not: a team
// change ends only what the person holds in that Organization, which is asked
// at every request, and the record of ended sessions is the whole Sovereign's.
func TestSetK8sCacheGivesTheAccessRoutesTheRecord(t *testing.T) {
	found, resumed, organizations, ending := false, false, false, false
	ast.Inspect(parsedFunc(t, "network_registry_wire.go", "setK8sCache"), func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && types.ExprString(call) == "standing.Resume(ended)" {
			resumed = true
		}
		if call, ok := n.(*ast.CallExpr); ok && isIdent(call.Fun, "newAccessIntent") {
			for _, arg := range call.Args {
				found = found || passes(arg, "endingSessions", "ended") && passes(arg, "endingSessions", "standing")
			}
		}
		if call, ok := n.(*ast.CallExpr); ok && isIdent(call.Fun, "newOrganizationIntent") {
			organizations = true
			for _, arg := range call.Args {
				ending = ending || types.ExprString(arg) != "log" && types.ExprString(arg) != "f" && types.ExprString(arg) != "apps.deps"
			}
		}
		return true
	})
	if !found {
		t.Error("newAccessIntent does not get endingSessions(..., ended, standing): a revoked grant ends no session")
	}
	if !organizations || ending {
		t.Errorf("newOrganizationIntent called: %v, with more than apps.deps: %v; a team change ends no session outside its Organization", organizations, ending)
	}
	if !resumed {
		t.Error("nothing resumes the endings that an earlier run left open")
	}
}
