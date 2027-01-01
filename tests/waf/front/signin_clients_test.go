package front

// The clients of the sign-in server, kept while its host blocks (ADR-0050,
// point 9). A sovereign-admin saves a client in the console of the sign-in
// server, and the controllers of the platform send the same requests: with all
// its addresses, a local one in both forms, and with the variables a built-in
// client holds. What these fields may hold is decided for the sign-in host
// alone.

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const (
	signIn = "auth." + fqdn
	// otherSignIn is a host of an Organization that blocks as well. An
	// application there may have the same paths and the same fields.
	otherSignIn = "auth." + poolOne
	clientsPath = "/admin/realms/one/clients"
	oidcPath    = "/realms/one/protocol/openid-connect/"
	script      = "<script>alert(1)</script>"
)

// ownMachine is the return address of a program on a person's own machine, in
// both forms: by name or IPv4, and IPv6.
var ownMachine = []string{"http://localhost:8000", "http://localhost:8250/oidc/callback", "http://127.0.0.1:53682/callback", "http://[::1]:8000", "http://[::1]:53682/callback"}

// signInFirewall is firewall with the sign-in host in mode block, as the kit's
// object has it, and one host of an Organization beside it.
func signInFirewall() object {
	waf := firewall()
	spec := waf["spec"].(object)
	spec["hostOverrides"] = append(spec["hostOverrides"].([]any), object{"host": signIn, "mode": "block"}, object{"host": otherSignIn, "mode": "block"})
	return waf
}

func saved(t *testing.T, client object) request {
	t.Helper()
	return request{method: "PUT", path: clientsPath + "/5a1f0a1b-0000-4000-8000-0a1b2c3d4e5f", header: map[string]string{"Content-Type": "application/json"}, body: jsonBody(t, client)}
}

// client is what the console of the sign-in server sends for one client: the
// whole object, with more in place of the fields of the same name.
func client(more object) object {
	c := object{
		"id": "5a1f0a1b-0000-4000-8000-0a1b2c3d4e5f", "clientId": "cli", "name": "A client", "description": "",
		"rootUrl": "", "adminUrl": "", "baseUrl": "", "surrogateAuthRequired": false, "enabled": true, "alwaysDisplayInConsole": false,
		"clientAuthenticatorType": "client-secret", "redirectUris": []any{"https://app." + fqdn + "/*"}, "webOrigins": []any{"+"},
		"notBefore": 0, "bearerOnly": false, "standardFlowEnabled": true, "publicClient": true, "frontchannelLogout": true, "protocol": "openid-connect",
		"attributes": object{"realm_client": "false", "pkce.code.challenge.method": "S256", "post.logout.redirect.uris": "+", "acr.loa.map": "{}",
			"backchannel.logout.session.required": "true", "oauth2.device.authorization.grant.enabled": "false", "access.token.lifespan": "900"},
		"authenticationFlowBindingOverrides": object{"browser": "5a1f"}, "fullScopeAllowed": false, "nodeReRegistrationTimeout": 0,
		"defaultClientScopes":  []any{"web-origins", "acr", "profile", "roles", "basic", "email"},
		"optionalClientScopes": []any{"address", "phone", "offline_access", "microprofile-jwt"},
		"access":               object{"view": true, "configure": true, "manage": true},
	}
	for k, v := range more {
		c[k] = v
	}
	return c
}

// keptClients are the requests that keep the clients, by who sends them.
func keptClients(t *testing.T) map[string]request {
	t.Helper()
	m := map[string]request{}
	json := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + session}
	for _, a := range ownMachine {
		c := client(object{"rootUrl": a, "baseUrl": a, "redirectUris": []any{a, a + "/*", "urn:ietf:wg:oauth:2.0:oob"}, "webOrigins": []any{"+", a},
			"attributes": object{"post.logout.redirect.uris": a + "##" + a + "/*##https://app." + fqdn + "/*", "frontchannel.logout.url": a}})
		m["every address of a program "+a] = saved(t, c)
		m["a new client "+a] = request{method: "POST", path: clientsPath, header: json, body: jsonBody(t, c)}
	}
	m["an application at an address of digits"] = saved(t, client(object{"rootUrl": "https://10.20.0.5", "baseUrl": "/", "adminUrl": "https://10.20.0.5/admin",
		"redirectUris": []any{"https://10.20.0.5/*"}, "attributes": object{"post.logout.redirect.uris": "https://10.20.0.5/*",
			"backchannel.logout.url": "https://10.20.0.5/logout", "jwks.url": "https://10.20.0.5/jwks"}}))
	m["an application by its name, relative addresses"] = saved(t, client(object{"rootUrl": "https://app." + fqdn, "baseUrl": "/home", "adminUrl": "/admin",
		"attributes": object{"post.logout.redirect.uris": "+", "backchannel.logout.url": "/logout", "jwks.url": "/jwks"}}))

	// The clients each realm has from its first day hold a variable in the
	// name, three of them in the address as well.
	for id, root := range map[string]string{"account": "${authBaseUrl}", "account-console": "${authBaseUrl}", "security-admin-console": "${authAdminUrl}",
		"admin-cli": "", "broker": "", "realm-management": ""} {
		c := object{"clientId": id, "name": "${client_" + id + "}"}
		if root != "" {
			path := map[string]string{"${authBaseUrl}": "/realms/one/account/", "${authAdminUrl}": "/admin/one/console/"}[root]
			c["rootUrl"], c["baseUrl"], c["redirectUris"] = root, path, []any{path + "*"}
		}
		m["the built-in client "+id] = saved(t, client(c))
	}

	// core/controllers/organization/internal/controller/keycloak.go: the whole
	// client goes back, with the console of one Organization more.
	var consoles, origins []any
	for i := range 40 {
		origin := fmt.Sprintf("https://console.org-%d.%s", i, poolOne)
		consoles, origins = append(consoles, origin+"/*"), append(origins, origin)
	}
	m["the console's client with the hosts of 40 Organizations"] = saved(t, client(object{"clientId": "catalyst-ui", "name": "Sovereign console",
		"description":  "Public PKCE client for the catalyst-ui SPA at console.<sovereignFQDN>. ID token includes groups + requiredActions claims for first-login UX (issue #604).",
		"redirectUris": consoles, "webOrigins": origins}))
	// platform/sso-bridge/chart/templates/configmap-reconciler.yaml
	app := "https://grafana." + fqdn
	bridge := object{"clientId": "grafana", "name": "grafana (auto by bp-sso-bridge)", "description": "OIDC client for grafana, auto-provisioned per SECURITY.md §6.3.",
		"publicClient": false, "secret": strings.Repeat("0a", 32),
		"redirectUris": []any{app + "/oauth2/callback", app + "/oauth/redirect", app + "/login/oauth/callback", app + "/c/oidc/login_oidc", app + "/auth/realms/one/broker/grafana/endpoint", app + "/*"},
		"webOrigins":   []any{app},
		"attributes": object{"pkce.code.challenge.method": "", "access.token.lifespan": "900", "post.logout.redirect.uris": app + "/*", "backchannel.logout.url": app + "/oauth2/logout",
			"bp-sso-bridge.session-secret": strings.Repeat("0a", 32), "bp-sso-bridge.owner": "acme"}}
	m["a client of the bridge, new"] = request{method: "POST", path: clientsPath, header: json, body: jsonBody(t, bridge)}
	m["a client of the bridge, again"] = saved(t, client(bridge))
	m["the look-up of a client"] = request{method: "GET", path: clientsPath + "?clientId=catalyst-ui", header: json}
	m["a client removed"] = request{method: "DELETE", path: clientsPath + "/5a1f", header: json}
	return m
}

// returns are the requests of a sign-in and a sign-out that name address.
func returns(address string) map[string]request {
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	out := url.Values{"client_id": {"cli"}, "post_logout_redirect_uri": {address}, "id_token_hint": {session}, "state": {"5a1f"}}.Encode()
	in := url.Values{"client_id": {"cli"}, "response_type": {"code"}, "scope": {"openid"}, "code_challenge": {"abc"}, "redirect_uri": {address}}.Encode()
	return map[string]request{
		"sign-in":  {path: oidcPath + "auth?" + in},
		"sign-out": {path: oidcPath + "logout?" + out},
		"the login form after it": {method: "POST", path: "/realms/one/login-actions/authenticate?session_code=abc&client_id=cli", body: "username=ada&password=a",
			header: map[string]string{"Content-Type": form["Content-Type"], "Referer": "https://" + signIn + oidcPath + "auth?" + in}},
		"code to token":        {method: "POST", path: oidcPath + "token", header: form, body: "grant_type=authorization_code&code=5a1f&" + in},
		"sign-out with a form": {method: "POST", path: oidcPath + "logout", header: form, body: out},
	}
}

func (f *front) both(t *testing.T, host string, code int, r request) {
	t.Helper()
	r.host = host
	for _, h2 := range []bool{false, true} {
		r.h2 = h2
		f.want(t, code, r)
	}
}

// TestTheSignInHostKeepsEveryClient: each request passes in mode block and
// leaves no line in the log.
func TestTheSignInHostKeepsEveryClient(t *testing.T) {
	f := start(t, signInFirewall(), nil, nil)
	for name, r := range keptClients(t) {
		t.Run(name, func(t *testing.T) { f.both(t, signIn, http.StatusOK, r) })
	}
	for _, address := range ownMachine {
		for name, r := range returns(address) {
			t.Run(name+" "+address, func(t *testing.T) { f.both(t, signIn, http.StatusOK, r) })
		}
	}
	f.want(t, http.StatusOK, request{method: "GET", host: strings.ToUpper(signIn), path: oidcPath + "logout?post_logout_redirect_uri=" + url.QueryEscape(ownMachine[0])})
	if len(f.rules()) > 0 {
		t.Errorf("rules spoke on requests that keep a client: %v", f.rules())
	}
}

// TestTheAddressRulesHoldForTheSignInHostAlone: the same requests to another
// host in mode block are refused.
func TestTheAddressRulesHoldForTheSignInHostAlone(t *testing.T) {
	f := start(t, signInFirewall(), nil, nil)
	local := keptClients(t)
	for _, host := range []string{"block." + fqdn, otherSignIn} {
		for _, address := range ownMachine {
			for _, name := range []string{"every address of a program ", "a new client "} {
				t.Run(host+" "+name+address, func(t *testing.T) { f.both(t, host, http.StatusForbidden, local[name+address]) })
			}
			for name, r := range returns(address) {
				if name != "the login form after it" { // holds the address in no field
					t.Run(host+" "+name+" "+address, func(t *testing.T) { f.both(t, host, http.StatusForbidden, r) })
				}
			}
		}
		for _, name := range []string{"an application at an address of digits", "the built-in client account", "the built-in client broker"} {
			t.Run(host+" "+name, func(t *testing.T) { f.both(t, host, http.StatusForbidden, local[name]) })
		}
	}
}

// TestTheSignInHostStillRefuses: an address the sign-in server would call on
// its own machine, an attack in each field an address rule leaves alone, and
// the same fields on any other path.
func TestTheSignInHostStillRefuses(t *testing.T) {
	f := start(t, signInFirewall(), nil, nil)
	const (
		local    = "http://localhost:8000"
		metadata = "http://169.254.169.254"
	)
	attributes := func(k, v string) object { return object{"attributes": object{k: v}} }
	refused := map[string]request{}
	for name, c := range map[string]object{
		"adminUrl on the server's own machine":            {"adminUrl": local},
		"adminUrl at a cloud's metadata":                  {"adminUrl": metadata + "/latest"},
		"the logout address on the server's machine":      attributes("backchannel.logout.url", local),
		"the keys' address at a cloud's metadata":         attributes("jwks.url", metadata),
		"adminUrl on the server's machine, IPv6":          {"adminUrl": ownMachine[3]},
		"adminUrl on another local address":               {"adminUrl": "http://127.8.9.1:9000/"},
		"adminUrl by one number":                          {"adminUrl": "http://2130706433:80/"},
		"a relative adminUrl behind such a root":          {"rootUrl": metadata, "adminUrl": "/latest"},
		"a relative logout address behind it":             {"rootUrl": local, "attributes": object{"backchannel.logout.url": "/x"}},
		"relative keys behind it":                         {"rootUrl": metadata, "attributes": object{"jwks.url": "/x"}},
		"another variable as the root":                    {"rootUrl": "${jndi:ldap://x.example.test/a}"},
		"a variable and more as the root":                 {"rootUrl": "${authBaseUrl}$(id)"},
		"a command on the line after the root's variable": {"rootUrl": "${authBaseUrl}\n$(id)"},
		"another variable on the line after the name's":   {"name": "${client_a}\n${env.HOME}"},
		"another variable as the name":                    {"name": "${env.HOME}"},
		"a command in the name":                           {"name": "$(cat /etc/passwd)"},
		"a variable in the description":                   {"description": "${authBaseUrl}"},
		"a variable in adminUrl":                          {"adminUrl": "${authBaseUrl}"},
		"a local address in the name":                     {"name": local},
		"a variable with a space as the root":             {"rootUrl": "$ {authBaseUrl}"},
	} {
		refused[name] = saved(t, client(c))
	}
	for _, evil := range []string{local + "/" + script, local + "/$(cat /etc/passwd)", "http://[::1]/$(id)", "http://[::1]/a[!b]", "http://[::1]:8000/<(id)", "${authBaseUrl}/${x}"} {
		for name, c := range map[string]object{
			"rootUrl": {"rootUrl": evil}, "baseUrl": {"baseUrl": evil}, "redirectUris": {"redirectUris": []any{local, evil}}, "webOrigins": {"webOrigins": []any{evil}},
			"sign-out list": attributes("post.logout.redirect.uris", local+"##"+evil), "front logout": attributes("frontchannel.logout.url", evil),
		} {
			refused[name+" "+evil] = saved(t, client(c))
		}
		for name, r := range returns(evil) {
			if name != "the login form after it" {
				refused[name+" "+evil] = r
			}
		}
	}
	// A second value of a field does not hide behind a harmless first one.
	v6 := url.QueryEscape(ownMachine[3])
	refused["a second return address"] = request{path: oidcPath + "auth?redirect_uri=" + v6 + "&redirect_uri=" + url.QueryEscape("http://[::1]/$(id)")}
	hidden := saved(t, client(object{"rootUrl": "$(id)", "name": "$(id)"}))
	hidden.path += "?json.rootUrl=" + url.QueryEscape("${authBaseUrl}") + "&json.name=" + url.QueryEscape("${client_broker}")
	refused["a variable in the query before a command in the body"] = hidden

	whole := client(object{"redirectUris": []any{local}})
	for name, r := range map[string]request{
		"a user":                {method: "PUT", path: "/admin/realms/one/users/5a1f"},
		"a part of a client":    {method: "PUT", path: clientsPath + "/5a1f/more"},
		"another method":        {method: "PATCH", path: clientsPath + "/5a1f"},
		"a client by itself":    {method: "POST", path: "/realms/one/clients-registrations/default"},
		"an identity provider":  {method: "POST", path: "/admin/realms/one/identity-provider/instances"},
		"the path in upper":     {method: "PUT", path: "/Admin/realms/one/clients/5a1f"},
		"the path behind other": {method: "PUT", path: "/x/admin/realms/one/clients/5a1f"},
	} {
		r.header, r.body = map[string]string{"Content-Type": "application/json"}, jsonBody(t, whole)
		refused[name] = r
	}
	for _, field := range []string{"redirect_uri", "post_logout_redirect_uri"} {
		for _, path := range []string{"//realms/", "/Realms/", "/realmsx/", "/auth/realms/", "/other/../realms/"} {
			refused[field+" under "+path] = request{path: path + "one/x?" + field + "=" + v6}
		}
		for _, other := range []string{field + "[]", field + ".x", field + "s", "x_" + field} {
			refused["the field "+other] = request{path: oidcPath + "logout?" + url.QueryEscape(other) + "=" + url.QueryEscape(local)}
		}
	}
	for name, r := range refused {
		t.Run(name, func(t *testing.T) { f.both(t, signIn, http.StatusForbidden, r) })
	}
}

// TestTheAddressRulesObeyDetect: the rules made for these fields follow the
// mode of the host. While the sign-in host is only watched they refuse nothing
// and leave their line.
func TestTheAddressRulesObeyDetect(t *testing.T) {
	waf := firewall()
	spec := waf["spec"].(object)
	spec["hostOverrides"] = append(spec["hostOverrides"].([]any), object{"host": signIn, "mode": "detect"})
	f := start(t, waf, nil, nil)
	for _, r := range []request{
		{path: oidcPath + "auth?redirect_uri=" + url.QueryEscape("http://[::1]/$(id)")},
		saved(t, client(object{"baseUrl": "http://[::1]/$(id)"})),
		saved(t, client(object{"rootUrl": "${authBaseUrl}$(id)"})),
		saved(t, client(object{"name": "${env.HOME}"})),
		saved(t, client(object{"adminUrl": "http://169.254.169.254/latest"})),
		saved(t, client(object{"rootUrl": "http://169.254.169.254", "adminUrl": "/latest"})),
	} {
		f.both(t, signIn, http.StatusOK, r)
	}
	for _, id := range []string{"10060", "10061", "10062", "10063", "10064", "10065"} {
		if !slices.Contains(f.rules(), id) {
			t.Errorf("rule %s left no line; the log has %v", id, f.rules())
		}
	}
}
