package front

// The hosts and the requests of ADR-0050, points 3, 4 and 9: a host that is no
// well-formed name gets as far as no rule, and the sign-in host, which blocks
// from the first day, neither refuses nor logs what its users type.

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// raw sends one request with this Host header, as no HTTP library would write
// it, and returns the code.
func (f *front) raw(t *testing.T, scheme, server, host, path string) int {
	t.Helper()
	port := map[string]int{"http": f.http, "https": f.https}[scheme]
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if scheme == "https" {
		conn = tls.Client(conn, &tls.Config{ServerName: server, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}) //nolint:gosec // G402: the certificate is not what is tested
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: front-test/1.0\r\nAccept: */*\r\nConnection: close\r\n\r\n", path, host); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Errorf("%s Host %q: %v", scheme, host, err)
		return 0
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

// TestAHostThatIsNoNameIsRefused: a route takes a host with anything behind the
// colon, a rule for one host asks for its exact name. A host only the route
// understands would get the mode of the object instead of its own. An empty port
// is well-formed (RFC 3986, 3.2.3) and must leave the host its own mode.
func TestAHostThatIsNoNameIsRefused(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	block := "block." + fqdn
	for _, scheme := range []string{"https", "http"} {
		for _, host := range []string{block, block + ":443", block + ":", strings.ToUpper(block)} {
			if code := f.raw(t, scheme, block, host, "/"); code != http.StatusOK {
				t.Errorf("%s Host %q: %d, want 200", scheme, host, code)
			}
			if code := f.raw(t, scheme, block, host, attack); code != http.StatusForbidden {
				t.Errorf("%s Host %q, an attack: %d, want 403", scheme, host, code)
			}
		}
		for _, host := range []string{block + ":x", block + ":443x", block + ":4 43", "[::1]", "[::1]:443", "a@" + block, block + "/"} {
			for _, path := range []string{"/", attack} {
				if code := f.raw(t, scheme, block, host, path); code != http.StatusForbidden && code != http.StatusBadRequest {
					t.Errorf("%s Host %q %s: %d, want a refusal", scheme, host, path, code)
				}
			}
		}
	}
}

// TestTheSignInHostTakesWhatItsUsersSend: secrets that look like an attack
// pass, whole and unlogged, and a save and a delete are ordinary requests.
func TestTheSignInHostTakesWhatItsUsersSend(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	const mark = "s3cretmark"
	secret := mark + `'"><script>alert(1)</script>; cat /etc/passwd || 1=1 -- $(id)`
	quoted := strings.NewReplacer(`"`, `\"`).Replace(secret)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	json := map[string]string{"Content-Type": "application/json"}
	grant := "/realms/one/protocol/openid-connect/token"
	login := "/realms/one/login-actions/authenticate?session_code=abc&execution=5a1f&client_id=console&tab_id=xyz"
	everyWayOn := func(code int, r request) {
		r.host = "block." + fqdn
		for _, h2 := range []bool{false, true} {
			r.h2 = h2
			f.want(t, code, r)
		}
	}
	for _, field := range []string{"password", "password-new", "password-confirm", "otp", "totp", "client_secret", "refresh_token", "token"} {
		everyWayOn(http.StatusOK, request{method: "POST", path: login, header: form, body: url.Values{"username": {"ada"}, field: {secret}}.Encode()})
	}
	everyWayOn(http.StatusOK, request{method: "POST", path: grant, header: form,
		body: url.Values{"grant_type": {"password"}, "client_id": {"cli"}, "client_secret": {secret}, "username": {"ada"}, "password": {secret}}.Encode()})
	admin := "/admin/realms/one"
	for _, r := range []request{
		{method: "PUT", path: admin + "/users/5a1f/reset-password", body: `{"type":"password","value":"` + quoted + `","temporary":false}`},
		{method: "POST", path: admin + "/users", body: `{"username":"ada","credentials":[{"type":"password","value":"` + quoted + `"}]}`},
		{method: "PUT", path: admin + "/clients/5a1f", body: `{"clientId":"cli","secret":"` + quoted + `"}`},
		{method: "PUT", path: admin, body: `{"smtpServer":{"host":"mail","password":"` + quoted + `"}}`},
		{method: "POST", path: "/admin/realms", body: `{"realm":"two","users":[{"username":"ada","credentials":[{"value":"` + quoted + `"}]}]}`},
		{method: "PATCH", path: admin + "/x", body: `{"enabled":true}`},
	} {
		r.header = json
		everyWayOn(http.StatusOK, r)
	}
	everyWayOn(http.StatusOK, request{method: "DELETE", path: admin + "/users/5a1f"})
	if strings.Contains(f.log.String(), mark) {
		t.Errorf("a secret stands in the log: %s", tail(f.log.String()))
	}

	// What is no secret of the list stays judged.
	evil := "<script>alert(1)</script>"
	for name, r := range map[string]request{
		"an attack in the query":       {method: "POST", path: grant + "?x=" + url.QueryEscape(evil), header: form, body: "password=a"},
		"an attack in the user's name": {method: "POST", path: grant, header: form, body: url.Values{"username": {evil}, "password": {"a"}}.Encode()},
		"a password in the query":      {method: "POST", path: grant + "?password=a", header: form, body: url.Values{"password": {evil}}.Encode()},
		"a password on another path":   {method: "POST", path: "/other", header: form, body: url.Values{"password": {evil}}.Encode()},
		"a user's field":               {method: "PUT", path: admin + "/users/5a1f", header: json, body: `{"firstName":"` + evil + `"}`},
	} {
		t.Log(name)
		everyWayOn(http.StatusForbidden, r)
	}
}

// TestTheSignInHostTakesTheAddressesOfItsClients: a program on a person's own
// machine is given its answer at a loopback address. kubectl and bao, two
// clients of the kit's realm, sign in that way, and an administrator saves such
// a client. Rules 931100 and 934110 refuse these addresses anywhere else.
func TestTheSignInHostTakesTheAddressesOfItsClients(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	json := map[string]string{"Content-Type": "application/json"}
	const (
		kubectl  = "http://localhost:8000"
		bao      = "http://localhost:8250/oidc/callback"
		loopback = "http://127.0.0.1:53682/callback"
		evil     = "<script>alert(1)</script>"
		clients  = "/admin/realms/one/clients"
	)
	oidc := "/realms/one/protocol/openid-connect/"
	query := func(field, value string) string {
		return url.Values{"client_id": {"cli"}, "response_type": {"code"}, "scope": {"openid"}, "state": {"5a1f"}, field: {value}}.Encode()
	}
	client := func(name, root, redirect string) string {
		return fmt.Sprintf(`{"clientId":"cli","name":%q,"rootUrl":%q,"baseUrl":%q,"redirectUris":["https://app.%s/*","urn:ietf:wg:oauth:2.0:oob",%q,%q],"webOrigins":["+",%q]}`,
			name, root, root, fqdn, redirect, redirect+"/*", root)
	}
	everyWayOn := func(name string, code int, r request) {
		r.host = "block." + fqdn
		for _, h2 := range []bool{false, true} {
			r.h2 = h2
			t.Run(name, func(t *testing.T) { f.want(t, code, r) })
		}
	}

	for _, address := range []string{kubectl, bao, loopback} {
		everyWayOn("sign-in "+address, http.StatusOK, request{path: oidc + "auth?" + query("redirect_uri", address)})
		everyWayOn("the login form after it "+address, http.StatusOK, request{method: "POST", path: "/realms/one/login-actions/authenticate?session_code=abc&client_id=cli",
			header: map[string]string{"Content-Type": form["Content-Type"], "Referer": "https://block." + fqdn + oidc + "auth?" + query("redirect_uri", address)}, body: "username=ada&password=a"})
		everyWayOn("code to token "+address, http.StatusOK, request{method: "POST", path: oidc + "token", header: form,
			body: url.Values{"grant_type": {"authorization_code"}, "client_id": {"cli"}, "code": {"5a1f"}, "code_verifier": {"abc"}, "redirect_uri": {address}}.Encode()})
		everyWayOn("a new client "+address, http.StatusOK, request{method: "POST", path: clients, header: json, body: client("cli", address, address)})
		everyWayOn("a client saved "+address, http.StatusOK, request{method: "PUT", path: clients + "/5a1f", header: json, body: client("cli", address, address)})
	}

	app := "https://app." + fqdn
	entry := func(n int) string {
		return `{"clientId":"cli","redirectUris":[` + strings.Repeat(`"`+app+`/*",`, n-1) + `"` + bao + `"]}`
	}
	everyWayOn("the last entry of the list", http.StatusOK, request{method: "PUT", path: clients + "/5a1f", header: json, body: entry(20)})

	// Every other rule still judges these fields, and these two every other field.
	for name, r := range map[string]request{
		"an attack in the return address":           {path: oidc + "auth?" + query("redirect_uri", kubectl+"/"+evil)},
		"an attack in the return address of a form": {method: "POST", path: oidc + "token", header: form, body: query("redirect_uri", kubectl+"/"+evil)},
		"the address in another field":              {path: oidc + "auth?" + query("next", kubectl)},
		"the address in another field of a form":    {method: "POST", path: oidc + "token", header: form, body: query("next", loopback)},
		"the return address on another path":        {path: "/other?" + query("redirect_uri", kubectl)},
		"an attack in a client's address":           {method: "PUT", path: clients + "/5a1f", header: json, body: client("cli", app, kubectl+"/"+evil)},
		"the address in a client's name":            {method: "PUT", path: clients + "/5a1f", header: json, body: client(kubectl, app, app)},
		"the address the server itself calls":       {method: "PUT", path: clients + "/5a1f", header: json, body: `{"clientId":"cli","adminUrl":"` + kubectl + `"}`},
		"a client's field of another object":        {method: "PUT", path: "/admin/realms/one/users/5a1f", header: json, body: client("cli", app, kubectl)},
		"an entry behind the list":                  {method: "PUT", path: clients + "/5a1f", header: json, body: entry(21)},
		"a built-in client's variable":              {method: "PUT", path: clients + "/5a1f", header: json, body: client("cli", "${authBaseUrl}", "/realms/one/account")},
	} {
		everyWayOn(name, http.StatusForbidden, r)
	}
}
