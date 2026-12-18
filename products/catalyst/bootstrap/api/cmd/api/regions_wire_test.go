package main

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

func TestNewRegionsRoute(t *testing.T) {
	want := &cloudprofile.Profile{Metadata: cloudprofile.Metadata{Name: "sovereign"}}
	reader := func(context.Context) (*cloudprofile.Profile, error) { return want, nil }
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test "}
	route := newRegionsRoute(slog.Default(), func(k string) string { return env[k] }, reader)
	if route.Git == nil || route.FQDN != "sov.example.test" || route.Log == nil {
		t.Fatalf("configured: Git %v, FQDN %q, Log %v", route.Git, route.FQDN, route.Log)
	}
	if route.Now == nil || route.Now().Location() != time.Local || time.Since(route.Now()) > time.Minute {
		t.Fatal("Now is not the clock")
	}
	if route.Profile == nil {
		t.Fatal("no profile reader")
	}
	if got, err := route.Profile(context.Background()); got != want || err != nil {
		t.Fatalf("Profile is not the reader given: %v %v", got, err)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if route := newRegionsRoute(slog.Default(), func(k string) string { return env[k] }, reader); route.Git != nil {
		t.Fatalf("without the OpenBao address the route has Git %v, want none", route.Git)
	}
}
