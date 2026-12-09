package handler

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
)

// withMailRelay makes relay the Sovereign's mail relay for the length of the
// test, read from a document when found; the zero Relay found is none.
func withMailRelay(t *testing.T, relay sovvars.Relay, found bool) {
	t.Helper()
	prev := orgMailRelay
	orgMailRelay = func() (sovvars.Relay, bool, error) { return relay, found, nil }
	t.Cleanup(func() { orgMailRelay = prev })
}

// realmSMTPOf renders the overlay of an Organization and returns the smtp
// block of its bp-keycloak HelmRelease.
func realmSMTPOf(t *testing.T) map[string]interface{} {
	t.Helper()
	files := mustRenderTenantOverlay(t)
	var hr struct {
		Spec struct {
			Values map[string]interface{} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(files["bp-keycloak.yaml"]), &hr); err != nil {
		t.Fatalf("parse bp-keycloak.yaml: %v", err)
	}
	smtp, ok := hr.Spec.Values["smtp"].(map[string]interface{})
	if !ok {
		t.Fatalf("spec.values.smtp missing: %#v", hr.Spec.Values["smtp"])
	}
	return smtp
}

// TestRenderOrganizationOverlay_RealmRelayFromVariables: on a Sovereign whose
// variables name a mail relay, the realm of every new Organization sends
// through it; the port stays a string and the sender stays the
// Organization's own.
func TestRenderOrganizationOverlay_RealmRelayFromVariables(t *testing.T) {
	withMailRelay(t, sovvars.Relay{Host: "smtp.relay.alpha.example.org", Port: "2525"}, true)
	smtp := realmSMTPOf(t)
	if got, _ := smtp["host"].(string); got != "smtp.relay.alpha.example.org" {
		t.Errorf("smtp.host = %#v, want smtp.relay.alpha.example.org", smtp["host"])
	}
	if got, _ := smtp["port"].(string); got != "2525" {
		t.Errorf("smtp.port = %#v, want the string 2525", smtp["port"])
	}
	if got, _ := smtp["from"].(string); got != "noreply@acme.otech.example" {
		t.Errorf("smtp.from = %#v, want noreply@acme.otech.example", smtp["from"])
	}
}

// TestRenderOrganizationOverlay_RealmRelayOff: a document whose mail mode is
// local or none names no relay, so the realm block carries the sender alone:
// no host and no port, and never the company's relay.
func TestRenderOrganizationOverlay_RealmRelayOff(t *testing.T) {
	withMailRelay(t, sovvars.Relay{}, true)
	const want = "    smtp:\n      from: noreply@acme.otech.example\n"
	if body := mustRenderTenantOverlay(t)["bp-keycloak.yaml"]; !strings.Contains(body, want) || strings.Contains(body, "mail.openova.io") {
		t.Errorf("bp-keycloak.yaml does not hold %q alone:\n%s", want, body)
	}
}

// TestRenderOrganizationOverlay_RealmRelayDefault: when no document is found
// the realm block is the one the API rendered before SOV-182, byte for byte.
func TestRenderOrganizationOverlay_RealmRelayDefault(t *testing.T) {
	withMailRelay(t, sovvars.Relay{}, false)
	const want = "    smtp:\n      host: mail.openova.io\n      port: \"587\"\n      from: noreply@acme.otech.example\n"
	if body := mustRenderTenantOverlay(t)["bp-keycloak.yaml"]; !strings.Contains(body, want) {
		t.Errorf("bp-keycloak.yaml does not hold %q:\n%s", want, body)
	}
}
