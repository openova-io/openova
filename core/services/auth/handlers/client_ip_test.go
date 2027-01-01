package handlers

import (
	"net/http/httptest"
	"testing"
)

// The limit per address holds only if a caller cannot choose the address.
func TestTheLimitCountsByTheAddressTheGatewayVouchesFor(t *testing.T) {
	r := httptest.NewRequest("POST", "/auth/send-code", nil)
	r.RemoteAddr = "10.42.0.20:40000"
	r.Header.Set("X-Real-IP", "203.0.113.10")
	if got := clientIP(r); got != "10.42.0.20" {
		t.Errorf("X-Real-IP alone: %q, want the peer", got)
	}
	r.Header.Set("X-Forwarded-For", "192.0.2.1, 10.42.0.174")
	if got := clientIP(r); got != "192.0.2.1" {
		t.Errorf("through the gateway: %q, want the entry it wrote", got)
	}
}
