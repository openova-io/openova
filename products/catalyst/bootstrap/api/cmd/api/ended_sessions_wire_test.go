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
	})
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

// TestEndingSessionsEndsThemInTheRecord: a revoke made with the dependencies of
// the access routes ends the person's session in the record.
func TestEndingSessionsEndsThemInTheRecord(t *testing.T) {
	log, ctx := slog.New(slog.NewTextHandler(io.Discard, nil)), context.Background()
	w := fake.New()
	t.Cleanup(w.Close)
	c := &liveCache{objs: map[string]*unstructured.Unstructured{"rbac-alice": liveGrant("rbac-alice", false)}}
	d := intent.Deps{Git: w, Cache: c, ClusterID: "c1", FQDN: "console.example", SyncWait: 50 * time.Millisecond}
	record := endedsessions.New(endedsessionstest.NewMemory())
	a := &accessIntent{deps: endingSessions(log, func() (intent.Deps, error) { return d, nil }, record),
		list: func(string, string) ([]*unstructured.Unstructured, error) {
			return []*unstructured.Unstructured{liveGrant("rbac-alice", false)}, nil
		},
		synced: func(string, string) bool { return true }, log: log}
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

	issued := time.Now().Add(-time.Hour)
	session := endedsessions.Session{ID: "jti:a", Persons: []string{"rbac-alice"}, IssuedAt: issued, Expires: issued.Add(endedsessions.Lifetime)}
	if err := record.Check(ctx, session); err != nil {
		t.Fatalf("before the revoke: %v", err)
	}
	if _, err := intent.DeleteAccess(ctx, got, "rbac-alice", gitwrite.Identity{}, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if err := record.Check(ctx, session); !errors.Is(err, endedsessions.ErrEnded) {
		t.Errorf("after the revoke: %v; want %v", err, endedsessions.ErrEnded)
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
				if !isIdent(left, "ended") {
					continue
				}
				assigned++
				if len(n.Rhs) == len(n.Lhs) {
					call, ok := n.Rhs[i].(*ast.CallExpr)
					fromEnvironment = ok && isSelector(call.Fun, "endedsessions", "FromEnvironment")
				}
			}
		case *ast.CompositeLit:
			if !isSelector(n.Type, "auth", "Config") {
				return true
			}
			for _, elt := range n.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				inConfig = inConfig || (ok && isIdent(kv.Key, "Ended") && isIdent(kv.Value, "ended"))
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
				if isIdent(left, "standing") && len(n.Rhs) == len(n.Lhs) {
					made = types.ExprString(n.Rhs[i]) == "auth.NewStanding(userstanding.FromEnvironment().Refusal)"
				}
			}
		case *ast.CompositeLit:
			if !isSelector(n.Type, "auth", "Config") {
				return true
			}
			for _, elt := range n.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				inConfig = inConfig || (ok && isIdent(kv.Key, "Standing") && isIdent(kv.Value, "standing"))
			}
		}
		return true
	})
	toProvider := passes(body, "newOIDCProvider", "standing") &&
		passes(parsedFunc(t, "oidc_session_validator.go", "newOIDCProvider"), "makeSessionValidator", "standing")
	if !made || !inConfig || !toProvider {
		t.Errorf("made %v, in auth.Config %v, given to the OpenID provider %v; want all", made, inConfig, toProvider)
	}
}

// TestSetK8sCacheGivesTheAccessRoutesTheRecord: the access routes take their
// dependencies through endingSessions, with the record that main made.
func TestSetK8sCacheGivesTheAccessRoutesTheRecord(t *testing.T) {
	found := false
	ast.Inspect(parsedFunc(t, "network_registry_wire.go", "setK8sCache"), func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isIdent(call.Fun, "newAccessIntent") {
			for _, arg := range call.Args {
				found = found || passes(arg, "endingSessions", "ended")
			}
		}
		return true
	})
	if !found {
		t.Error("newAccessIntent does not get endingSessions(..., ended): a revoked grant ends no session")
	}
}
