package front

// The front of the console's own Gateway (ADR-0050, point 12): the console, its
// API, the storefront with the sign-up, and the hosts of the Organizations. The
// object is the kit's own (clusters/_template/sovereign-firewall/console), and
// the requests are the ones the three front ends send. A rule that refuses one
// of them locks a customer out, so each is sent with every host in mode block.

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	console     = "console." + fqdn
	api         = "api." + fqdn
	marketplace = "marketplace." + fqdn
	// organization is the zone of one Organization, its console a host of it.
	organization     = "acme." + poolOne
	organizationCert = "cilium-secrets/kube-system-org-wildcard-tls-acme-pool-one-test"
	// ownTLS is a host whose TLS ends at the Organization's own server.
	ownTLS = "vault." + organization
	// session has the shape of the session tokens the front ends send.
	session = "eyJhbGciOiJSUzI1NiIsImtpZCI6ImsxIiwidHlwIjoiSldUIn0.eyJzdWIiOiI1YTFmIiwiZW1haWwiOiJhZGFAZXhhbXBsZS50ZXN0In0.c2lnbmF0dXJl-_c2lnbmF0dXJl"
)

// consoleFirewall is the kit's object, with the hosts of one Organization as the
// organization controller writes them. mode "" leaves every mode as the kit has it.
func consoleFirewall(t *testing.T, mode string, passthrough ...any) object {
	t.Helper()
	waf := readJSON(t, input("console.json"))
	hosts := object{
		"serverNames":  []any{"*." + organization, organization},
		"certificates": []any{object{"name": organizationCert}},
	}
	if len(passthrough) > 0 {
		hosts["passthrough"], hosts["gatewayPort"] = passthrough, json.Number("8445")
	}
	set(t, waf, "spec.organizationHosts", hosts)
	if mode != "" {
		set(t, waf, "spec.mode", mode)
		overrides, _ := get(waf, "spec.hostOverrides")
		for _, o := range overrides.([]any) {
			o.(object)["mode"] = mode
		}
	}
	return waf
}

// longLived answers as the console's API does on the connections a page holds
// open: a server-sent event stream and a WebSocket. Each says something at once
// and something after a silence.
func longLived(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return true
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return true
			}
			_, _ = rw.WriteString("echo " + line)
			_ = rw.Flush()
		}
	case strings.HasPrefix(r.Header.Get("Accept"), "text/event-stream"):
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(silence)
		_, _ = io.WriteString(w, "data: later\n\n")
		return true
	}
	return false
}

const silence = 3 * time.Second

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// browser is what a browser adds to a request of a page of host.
func browser(host, body string, more map[string]string) map[string]string {
	h := map[string]string{
		"User-Agent":      "Mozilla/5.0 (iPhone; CPU iPhone OS 26_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.1 Mobile/15E148 Safari/604.1",
		"Accept":          "*/*",
		"Accept-Language": "ar-OM,ar;q=0.9,en;q=0.8",
		"Accept-Encoding": "gzip, deflate, br",
		"Referer":         "https://" + host + "/checkout?plan=m",
		"Sec-Fetch-Site":  "same-origin",
		"Sec-Fetch-Mode":  "cors",
		"Cookie":          "catalyst_session=" + session + "; theme=dark",
	}
	if body != "" {
		h["Content-Type"], h["Origin"] = "application/json", "https://"+host
	}
	for k, v := range more {
		h[k] = v
	}
	return h
}

// flows are the requests of the front ends, by flow. The names and codes in them
// are what customers type: quotes, an ampersand, another script.
func flows(t *testing.T) map[string][]request {
	t.Helper()
	bearer := map[string]string{"Authorization": "Bearer " + session}
	call := func(host, method, path string, body any, more map[string]string) request {
		r := request{method: method, host: host, path: path}
		if body != nil {
			r.body = jsonBody(t, body)
		}
		r.header = browser(host, r.body, more)
		return r
	}
	purchase := func(more object) object {
		o := object{"plan_id": "m", "package_sku": "plan.m", "apps": []any{"wordpress", "nextcloud"}, "addons": []any{"addon.backup"},
			"topology": "active-hot-standby", "overage_mode": "grow", "spend_limit_month": "25.500",
			"grow_ceiling": object{"vcpu": 8, "memory_gb": 16, "disk_gb": 200, "bandwidth_mbps": 100}}
		for k, v := range more {
			o[k] = v
		}
		return o
	}
	m := map[string][]request{
		// core/marketplace/src/pages, layouts/Layout.astro, components/BCPStep.svelte, lib/api.ts
		"storefront": {
			call(marketplace, "GET", "/", nil, map[string]string{"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"}),
			call(marketplace, "GET", "/apps?category=Business%20%26%20Finance&q=word%20press", nil, nil),
			call(marketplace, "GET", "/_astro/Layout.astro_astro_type_script_index_0_lang.BxY9_z-1.js", nil, nil),
			call(marketplace, "GET", "/order-domains.json", nil, nil),
			call(marketplace, "GET", "/api/catalog/apps?published=true", nil, nil),
			call(marketplace, "GET", "/api/catalog/industries", nil, nil),
			call(marketplace, "GET", "/api/catalog/regions", nil, map[string]string{"Accept": "application/json"}),
			call(marketplace, "GET", "/api/billing/offer", nil, nil),
			call(marketplace, "POST", "/api/billing/quote", purchase(nil), nil),
		},
		// core/marketplace/src/lib/api.ts, lib/signOut.ts
		"storefront sign-in by mail code": {
			call(marketplace, "POST", "/api/auth/magic-link", object{"email": "ada.o'neil+shop@example.test"}, nil),
			call(marketplace, "POST", "/api/auth/verify", object{"email": "ada.o'neil+shop@example.test", "code": "482913"}, nil),
			call(marketplace, "GET", "/api/auth/me", nil, bearer),
			call(marketplace, "POST", "/api/auth/refresh", object{"refresh_token": session}, nil),
			call(marketplace, "GET", "/api/auth/google?redirect_uri=https%3A%2F%2F"+marketplace+"%2Fauth%2Fcallback", nil, nil),
			call(marketplace, "POST", "/api/auth/google/callback", object{"code": "4/0AeaYSHB-x_y", "redirect_uri": "https://" + marketplace + "/auth/callback"}, nil),
			call(marketplace, "POST", "/api/auth/logout", object{"refresh_token": session}, bearer),
			call(console, "DELETE", "/api/v1/auth/session", nil, map[string]string{"Origin": "https://" + marketplace, "Sec-Fetch-Site": "same-site"}),
		},
		// core/marketplace/src/lib/api.ts, components/LaunchingStep.svelte, lib/orgStream.ts
		"sign-up": {
			call(marketplace, "GET", "/api/tenant/orgs", nil, bearer),
			call(marketplace, "GET", "/api/tenant/check-slug/al-noor-2", nil, nil),
			call(marketplace, "POST", "/api/billing/checkout", purchase(object{"asks_only": true}), bearer),
			call(marketplace, "POST", "/api/billing/checkout", purchase(object{"tenant_id": "0a1b2c3d-0000-4000-8000-0a1b2c3d4e5f", "promo_code": "WELCOME-2026"}),
				map[string]string{"Authorization": "Bearer " + session, "Idempotency-Key": "5a1f0a1b-0000-4000-8000-0a1b2c3d4e5f"}),
			call(marketplace, "GET", "/api/billing/balance", nil, bearer),
			call(marketplace, "POST", "/api/provisioning/start", object{"tenant_id": "0a1b", "order_id": "5a1f", "plan_id": "m", "apps": []any{"wordpress"}, "subdomain": "al-noor"}, bearer),
			call(marketplace, "GET", "/api/provisioning/tenant/0a1b2c3d", nil, bearer),
			call(marketplace, "GET", "/api/provisioning/console-ready?host=console.al-noor."+poolOne, nil, nil),
		},
		// core/marketplace/src/pages/redeem.astro
		"voucher redeem": {
			call(marketplace, "GET", "/redeem/?code=WELCOME-2026", nil, map[string]string{"Referer": "https://mail.example.test/", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}),
			call(marketplace, "POST", "/api/billing/vouchers/redeem-preview", object{"code": "WELCOME-2026"}, nil),
			call(marketplace, "POST", "/api/billing/vouchers/redeem-preview", object{"code": "10% OFF!"}, nil),
			call(marketplace, "GET", "/api/tenant/check-slug/al-noor-2", nil, nil),
		},
		// products/catalyst/bootstrap/ui/src: pages/auth, shared/lib, app/router.tsx
		"console sign-in by mail code": {
			call(console, "GET", "/login?next=%2Fdashboard%3Ftab%3Dapps", nil, nil),
			call(console, "POST", "/api/v1/auth/pin/issue", object{"email": "ada.o'neil@example.test"}, nil),
			call(console, "GET", "/api/v1/auth/pin/issue/5a1f0a1b-0000-4000-8000-0a1b2c3d4e5f", nil, nil),
			call(console, "GET", "/login/verify?email=ada.o%27neil%40example.test&requestId=5a1f0a1b", nil, nil),
			call(console, "POST", "/api/v1/auth/pin/verify", object{"email": "ada.o'neil@example.test", "pin": "482913", "requestId": "5a1f0a1b"}, nil),
			call(console, "GET", "/auth/callback?code=5a1f.0a1b&state=x_y-z&session_state=5a1f&iss=https%3A%2F%2Fauth."+fqdn+"%2Frealms%2Fsovereign", nil, nil),
			call(console, "GET", "/auth/handover?token="+session, nil, nil),
			call(console, "GET", "/api/v1/whoami", nil, nil),
			call(console, "DELETE", "/api/v1/auth/session", nil, nil),
		},
	}
	// The name an Organization gets at the sign-up, and its applications' settings.
	for _, name := range []string{"Al Noor Trading", "O'Reilly & Sons", "Ben & Jerry's Café", `Smith "The Baker" Ltd.`, "مخبز الوردة", "A; B (Holding) - #1", "Select & Union Trading", "R&D <Labs>"} {
		m["sign-up"] = append(m["sign-up"], call(marketplace, "POST", "/api/tenant/orgs", object{"slug": "al-noor-2", "name": name, "plan_id": "m", "package_sku": "plan.m",
			"apps": []any{"wordpress"}, "addons": []any{}, "parent_domain": poolOne, "app_configs": object{"wordpress": object{"replicas": 2, "title": name, "backup": true}}}, bearer))
	}
	// core/console/src/lib/api.ts, on the console of an Organization
	host := "console." + organization
	m["console of an Organization"] = []request{
		call(host, "GET", "/api/organizations", nil, bearer),
		call(host, "POST", "/api/auth/refresh", object{"refresh_token": session}, nil),
		call(host, "POST", "/api/organizations/0a1b/members", object{"email": "grace.o'hara@example.test", "role": "admin"}, bearer),
		call(host, "PUT", "/api/organizations/0a1b", object{"name": "O'Reilly & Sons"}, bearer),
		call(host, "POST", "/api/organizations/0a1b/apps", object{"slug": "wordpress", "dep_choices": object{"postgres": "dedicated"}}, bearer),
		call(host, "DELETE", "/api/organizations/0a1b/apps/wordpress", nil, bearer),
		call(host, "GET", "/api/provisioning/jobs?tenant_id=0a1b", nil, bearer),
		call(host, "POST", "/api/auth/logout-all", nil, bearer),
		call(host, "DELETE", "/api/organizations/0a1b", nil, bearer),
	}
	return m
}

// TestTheCustomersRequestsPass: every flow in mode block for every host, and as
// the kit ships the object.
func TestTheCustomersRequestsPass(t *testing.T) {
	for _, mode := range []string{"block", ""} {
		f := start(t, consoleFirewall(t, mode), nil, nil)
		for flow, requests := range flows(t) {
			t.Run(flow+" mode="+mode, func(t *testing.T) {
				for _, r := range requests {
					for _, h2 := range []bool{false, true} {
						r.h2 = h2
						f.want(t, http.StatusOK, r)
					}
				}
			})
		}
		if mode == "block" && len(f.rules()) > 0 {
			t.Errorf("rules spoke on requests of customers: %v", f.rules())
		}
	}
}

// TestTheKitObjectOfTheConsole: as shipped, the storefront refuses an attack in
// an address and in a body, and a body over the limit; the console and its API
// log an attack and take a body of any size.
func TestTheKitObjectOfTheConsole(t *testing.T) {
	f := start(t, consoleFirewall(t, ""), nil, nil)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	big := strings.Repeat("a", 64*limitKb<<10)
	f.want(t, http.StatusForbidden, request{method: "GET", host: marketplace, path: attack})
	f.want(t, http.StatusForbidden, request{method: "POST", host: marketplace, path: "/f", body: attackBody, header: form})
	f.want(t, http.StatusRequestEntityTooLarge, request{method: "POST", host: marketplace, path: "/api/tenant/orgs", body: big, header: form})
	for _, host := range []string{console, api, "console." + organization, organization} {
		f.want(t, http.StatusOK, request{method: "GET", host: host, path: attack})
		everyWay(request{method: "PUT", host: host, path: "/upload", body: big, header: map[string]string{"Content-Type": "application/octet-stream"}},
			func(r request) { f.want(t, http.StatusOK, r) })
	}
	if !slices.Contains(f.rules(), "941100") {
		t.Errorf("mode detect left no line of rule 941100 in the log: %v", f.rules())
	}
	block := start(t, consoleFirewall(t, "block"), nil, nil)
	for _, host := range []string{console, api, marketplace, "console." + organization} {
		block.want(t, http.StatusForbidden, request{method: "GET", host: host, path: attack})
		block.want(t, http.StatusForbidden, request{method: "GET", scheme: "http", host: host, path: attack})
	}
}

// TestAnOverrideOfAnOrganizationHostHolds: the bodies of the Organizations' hosts
// pass unless the object says otherwise for one of them.
func TestAnOverrideOfAnOrganizationHostHolds(t *testing.T) {
	waf := consoleFirewall(t, "block")
	overrides, _ := get(waf, "spec.hostOverrides")
	set(t, waf, "spec.hostOverrides", append(overrides.([]any), object{"host": "shop." + organization, "requestBody": "inspect"}))
	f := start(t, waf, nil, nil)
	r := request{method: "POST", path: "/f", body: attackBody, header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}}
	for host, code := range map[string]int{"shop.": http.StatusForbidden, "blog.": http.StatusOK} {
		r.host = host + organization
		f.want(t, code, r)
	}
}

// TestTheConsoleFrontServesEachHostWithItsCertificate: the console's hosts with
// the Sovereign's, an Organization's with its own, no host of another Gateway; a
// certificate that is not issued yet stops nobody else.
func TestTheConsoleFrontServesEachHostWithItsCertificate(t *testing.T) {
	for _, missing := range []map[string]bool{nil, {organization: true}} {
		f := start(t, consoleFirewall(t, ""), missing, nil)
		for host, zone := range map[string]string{console: fqdn, api: fqdn, marketplace: fqdn, "console." + organization: organization, organization: organization} {
			if missing[zone] {
				continue
			}
			for _, h2 := range []bool{false, true} {
				a, err := f.send(t, request{method: "GET", host: host, path: "/", h2: h2})
				if err != nil || a.code != http.StatusOK || !slices.Contains(a.names, zone) {
					t.Errorf("missing %v, %s h2=%v: %d certificate %v, %v", missing, host, h2, a.code, a.names, err)
				}
			}
		}
		for _, host := range []string{"grafana." + fqdn, "shop.other." + poolOne} {
			if a, err := f.send(t, request{method: "GET", host: host, path: "/"}); err == nil {
				t.Errorf("%s is not on this Gateway and got %d with certificate %v", host, a.code, a.names)
			}
		}
	}
}

// TestAPageKeepsItsConnection: a server-sent event stream and a WebSocket get
// their first word at once and one after a silence, in both modes, on the hosts
// that have them. The sovereign-admin's shell in a Pod names a command in its
// address, which two rules refuse by design. The kit's object lets the console's
// host pass with a line in the log; who sets that host to block adds the
// exclusion below (docs/RUNBOOKS.md, section 16).
func TestAPageKeepsItsConnection(t *testing.T) {
	shell := console + "/api/v1/sovereigns/5a1f/k8s/exec/acme/web-0/app?command=%2Fbin%2Fsh"
	bare := start(t, consoleFirewall(t, "block"), nil, nil)
	host, path, _ := strings.Cut(shell, "/")
	bare.want(t, http.StatusForbidden, request{method: "GET", host: host, path: "/" + path})
	for _, mode := range []string{"block", "detect"} {
		waf := consoleFirewall(t, mode)
		if mode == "block" {
			set(t, waf, "spec.exclusions", []any{object{
				"id": "pod-shell", "ruleIds": []any{json.Number("932160"), json.Number("932250")}, "host": console,
				"pathPrefix": "/api/v1/sovereigns/", "reason": "the shell in a Pod", "approvedBy": "sovereign-admin", "expires": "2027-06-01",
			}})
		}
		f := start(t, waf, nil, nil)
		for _, url := range []string{
			marketplace + "/api/stream/organizations/0a1b2c3d?kinds=organization%2Capplication&access_token=" + session,
			"console." + organization + "/api/stream/organizations/0a1b2c3d?kinds=application&access_token=" + session,
			console + "/api/v1/sovereigns/5a1f/k8s/stream?kinds=pod%2Cservice",
		} {
			t.Run(mode+" stream "+strings.SplitN(url, "/", 2)[0], func(t *testing.T) { t.Parallel(); f.eventStream(t, url) })
		}
		for _, url := range []string{
			shell,
			console + "/api/v1/sovereigns/5a1f/k8s/logs/acme/web-0/app?follow=true&tailLines=200&access_token=" + session,
			"console." + organization + "/api/ws",
		} {
			t.Run(mode+" WebSocket "+url[:strings.Index(url, "/")+1], func(t *testing.T) { t.Parallel(); f.webSocket(t, url) })
		}
	}
}

// dial opens a TLS connection to the front for the host of url and sends a GET.
func (f *front) dial(t *testing.T, url string, header string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	host, path, _ := strings.Cut(url, "/")
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", f.https),
		&tls.Config{ServerName: host, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}) //nolint:gosec // G402: the certificate is not what is tested
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(silence + 10*time.Second))
	if _, err := fmt.Fprintf(conn, "GET /%s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Mozilla/5.0 (X11; Linux x86_64)\r\nOrigin: https://%s\r\n%s\r\n", path, host, host, header); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatalf("%s: no answer: %v; the rules that spoke: %v", host, err, f.rules())
	}
	return conn, r, res
}

func (f *front) eventStream(t *testing.T, url string) {
	t.Helper()
	began := time.Now()
	_, _, res := f.dial(t, url, "Accept: text/event-stream\r\nCache-Control: no-cache\r\n")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%d, want 200; the rules that spoke: %v", res.StatusCode, f.rules())
	}
	defer func() { _ = res.Body.Close() }()
	body := bufio.NewReader(res.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("the first event: %q, %v", line, err)
	}
	if waited := time.Since(began); waited >= silence {
		t.Errorf("the first event came after %s: the front held the answer back", waited)
	}
	if rest, err := io.ReadAll(body); err != nil || !strings.Contains(string(rest), "data: later") {
		t.Errorf("after the silence: %q, %v", rest, err)
	}
}

func (f *front) webSocket(t *testing.T, url string) {
	t.Helper()
	conn, r, res := f.dial(t, url, "Accept: */*\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%d, want 101; the rules that spoke: %v", res.StatusCode, f.rules())
	}
	for i, wait := range []time.Duration{0, silence} {
		time.Sleep(wait)
		said := "message " + strconv.Itoa(i)
		if _, err := io.WriteString(conn, said+"\n"); err != nil {
			t.Fatal(err)
		}
		if line, err := r.ReadString('\n'); err != nil || line != "echo "+said+"\n" {
			t.Fatalf("message %d: %q, %v", i, line, err)
		}
	}
}

// TestAHostWithItsOwnTLSIsHandedOn: the front gives the bytes of such a host to
// the Gateway's inner port as they are, and the client sees the certificate of
// the Organization's own server.
func TestAHostWithItsOwnTLSIsHandedOn(t *testing.T) {
	own := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "its own server") }))
	t.Cleanup(own.Close)
	waf := consoleFirewall(t, "block", ownTLS)
	set(t, waf, "spec.organizationHosts.gatewayPort", json.Number(strconv.Itoa(own.Listener.Addr().(*net.TCPAddr).Port)))
	f := start(t, waf, nil, nil)
	if a, err := f.send(t, request{method: "GET", host: ownTLS, path: attack}); err != nil || a.body != "its own server" || !slices.Contains(a.names, "example.com") {
		t.Errorf("%s: %d %q certificate %v, %v; want its own server and that server's certificate", ownTLS, a.code, a.body, a.names, err)
	}
	f.want(t, http.StatusOK, request{method: "GET", host: "console." + organization, path: "/"})
	f.want(t, http.StatusOK, request{method: "GET", host: console, path: "/"})
}

// TestTwoFirewallsTakeDifferentPorts: the front of the shared Gateway keeps 443
// and 80 and its names, whatever the console's has; the console's takes its
// Gateway's public ports and nothing else.
func TestTwoFirewallsTakeDifferentPorts(t *testing.T) {
	for name, c := range map[string]struct {
		waf    object
		ports  map[string]string
		chains int
		names  []any
	}{
		"shared":                {firewall(), map[string]string{"front-https": "443", "front-http": "80"}, 1, []any{"*." + fqdn, fqdn, "*." + poolOne, poolOne, "*." + poolTwo, poolTwo}},
		"console":               {readJSON(t, input("console.json")), map[string]string{"front-https": "8443", "front-http": "8080"}, 1, []any{console, api, marketplace}},
		"console, Organization": {consoleFirewall(t, ""), map[string]string{"front-https": "8443", "front-http": "8080"}, 2, []any{console, api, marketplace}},
		"console, own TLS":      {consoleFirewall(t, "", ownTLS), map[string]string{"front-https": "8443", "front-http": "8080"}, 3, []any{console, api, marketplace}},
	} {
		all := composeAll(t, c.waf)
		for front, port := range c.ports {
			if got, _ := get(all[front][0], "address.socketAddress.portValue"); text(got) != port {
				t.Errorf("%s %s listens on %v, want %s", name, front, got, port)
			}
		}
		https := all["front-https"][0].(object)
		if got := len(list(https, "filterChains")); got != c.chains {
			t.Errorf("%s: %d filter chains, want %d", name, got, c.chains)
		}
		if got, _ := get(https, "filterChains[0].filterChainMatch.serverNames"); !reflect.DeepEqual(got, c.names) {
			t.Errorf("%s answers for %v, want %v", name, got, c.names)
		}
		if got, want := len(all["front-https"])-1, c.chains/3; got != want {
			t.Errorf("%s composes %d clusters, want %d", name, got, want)
		}
	}
}
