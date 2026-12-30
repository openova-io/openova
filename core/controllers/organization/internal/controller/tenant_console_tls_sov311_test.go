// tenant_console_tls_sov311_test.go — SOV-311. The per-pool console
// wildcard Certificate the controller writes names, by default, the
// own-zone DNS-01 ClusterIssuer.
//
// The parent's issuer pair (letsencrypt-dns01-{prod,staging}-powerdns) is
// rendered by bp-cert-manager-powerdns-webhook only when the chart is given
// the parent's PowerDNS endpoint, and the kit no longer gives it one: a
// default that still named that pair would leave every per-pool
// Certificate waiting on an issuer no Sovereign has. The own-zone pair
// answers DNS-01 in the Sovereign's own PowerDNS for the Sovereign's zone
// and every Organization pool domain (SOV-330), so it is the default.
//
// What this test cannot see: the default in cmd/main.go is a second
// literal (the env fallback), passed in as ConsoleTLSClusterIssuer; it is
// asserted by the acceptance grep of the ticket, not here.
package controller

import "testing"

func TestConsoleTLSDefaultIssuerIsTheOwnZonePair(t *testing.T) {
	r := &Reconciler{}
	if got := r.consoleTLSClusterIssuer(); got != "letsencrypt-dns01-prod-own-zone" {
		t.Fatalf("default console TLS ClusterIssuer: got %q, want letsencrypt-dns01-prod-own-zone (the parent's -powerdns pair is not rendered on a Sovereign)", got)
	}
	r.ConsoleTLSClusterIssuer = "  "
	if got := r.consoleTLSClusterIssuer(); got != "letsencrypt-dns01-prod-own-zone" {
		t.Fatalf("blank ConsoleTLSClusterIssuer: got %q, want the own-zone default", got)
	}
	r.ConsoleTLSClusterIssuer = "per-cluster-issuer"
	if got := r.consoleTLSClusterIssuer(); got != "per-cluster-issuer" {
		t.Fatalf("configured ConsoleTLSClusterIssuer: got %q, want per-cluster-issuer", got)
	}
}
