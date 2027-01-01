package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// Only a Sovereign with a commit library writes its wiring to Git; every
// other case is a nil interface, so that the handler sees it as absent.
func TestNewWiringGit(t *testing.T) {
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test "}
	getenv := func(k string) string { return env[k] }
	f, ok := newWiringGit(slog.Default(), getenv).(*lifecycle.WiringFile)
	if !ok || f.Git == nil || f.FQDN != "sov.example.test" {
		t.Fatalf("configured: %+v", f)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if g := newWiringGit(slog.Default(), getenv); g != nil {
		t.Fatalf("without OpenBao: %v, want nil", g)
	}
	env["CATALYST_OPENBAO_ADDR"], env["SOVEREIGN_FQDN"] = "http://openbao.invalid:8200", ""
	if g := newWiringGit(slog.Default(), getenv); g != nil {
		t.Fatalf("on the parent: %v, want nil", g)
	}
}

// A Sovereign always has the step that lists an added parent domain: without a
// commit library it refuses the domain (Git nil, a real nil interface). Only an
// API without a Sovereign of its own has none.
func TestNewParentDomainList(t *testing.T) {
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test "}
	getenv := func(k string) string { return env[k] }
	l, ok := newParentDomainList(slog.Default(), getenv).(*lifecycle.ParentDomainList)
	if !ok || l.Git == nil || l.FQDN != "sov.example.test" {
		t.Fatalf("configured: %+v", l)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if l, ok = newParentDomainList(slog.Default(), getenv).(*lifecycle.ParentDomainList); !ok || l.Git != nil {
		t.Fatalf("without OpenBao: %+v, want the step without a writer", l)
	}
	env["SOVEREIGN_FQDN"] = ""
	if s := newParentDomainList(slog.Default(), getenv); s != nil {
		t.Fatalf("without a Sovereign: %v, want nil", s)
	}
}

// The handler receives the step before the server listens: without it a domain
// added in the console would be recorded and never listed.
func TestResumeAfterRestartSetsTheParentDomainList(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "resume.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range findFunc(file, "resumeAfterRestart").Body.List {
		if as, ok := stmt.(*ast.AssignStmt); ok && len(as.Lhs) == 1 {
			if sel, ok := as.Lhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "ParentDomainList" && stmtCalls(stmt, func(c *ast.CallExpr) bool { return isIdentCall(c, "newParentDomainList") }) {
				return
			}
		}
	}
	t.Fatal("resumeAfterRestart does not set ParentDomainList")
}
