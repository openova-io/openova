package main

import (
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
