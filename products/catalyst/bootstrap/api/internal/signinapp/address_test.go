package signinapp

import (
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
)

const page = "https://app.example.com/"

func TestTheWayBackIsTheRegisteredPage(t *testing.T) {
	for reason, uris := range map[string][]string{
		"every path of the host":        {"https://app.example.com/*"},
		"one step of the sign-in":       {"https://app.example.com/login/callback"},
		"the host alone":                {"https://app.example.com"},
		"the usual port, written out":   {"https://app.example.com/*", "https://app.example.com:443/*"},
		"several steps on one host":     {"https://app.example.com/a/callback", "https://app.example.com/b/callback"},
		"a program on the own machine":  {"http://localhost:8250/oidc/callback", "https://app.example.com/a/callback"},
		"a foreign address in the path": {"https://app.example.com/go?to=https://foreign.example.net/"},
	} {
		got := answer(t, registered(keycloak.OIDCClient{Name: "App", Enabled: true, RedirectURIs: uris}, nil), "random.tab."+part)
		if got["address"] != page {
			t.Errorf("%s: address %q, want %s", reason, got["address"], page)
		}
	}
	if got := address([]string{"https://app.example.com:8443/*"}); got != "https://app.example.com:8443/" {
		t.Errorf("own port: address %q", got)
	}
}

// Each row is one registered address that must never become a link.
func TestNoWayBack(t *testing.T) {
	for reason, uris := range map[string][]string{
		"no address":                    nil,
		"an empty address":              {""},
		"any address":                   {"*"},
		"any https address":             {"https://*"},
		"any host of a domain":          {"https://*.example.com/*"},
		"any ending of the host":        {"https://app.example.com*"},
		"any port":                      {"https://app.example.com:*"},
		"one host and any other":        {"https://app.example.com/*", "https://*.example.com/*"},
		"two hosts":                     {"https://app.example.com/*", "https://other.example.com/*"},
		"two ports":                     {"https://app.example.com/*", "https://app.example.com:8443/*"},
		"a longer host, same beginning": {"https://app.example.com/*", "https://app.example.com.foreign.example.net/*"},
		"no TLS":                        {"http://app.example.com/*"},
		"a program on the own machine":  {"http://localhost:8000/*", "urn:ietf:wg:oauth:2.0:oob"},
		"a path without a host":         {"/realms/sovereign/account/*"},
		"a host without a scheme":       {"//app.example.com/*"},
		"javascript":                    {"javascript:alert(1)//app.example.com/"},
		"data":                          {"data:text/html,<p>https://app.example.com/"},
		"a user part":                   {"https://app.example.com@foreign.example.net/"},
		"a user part with a password":   {"https://app.example.com:443@foreign.example.net/"},
		"a backslash before the host":   {`https:\\app.example.com/`},
		"a backslash after the host":    {`https://app.example.com\@foreign.example.net/`},
		"an encoded slash":              {"https://foreign.example.net%2f.example.com/"},
		"an encoded letter":             {"https://%61pp.example.com/"},
		"three slashes":                 {"https:///app.example.com/"},
		"a query right after the host":  {"https://app.example.com?x=.example.net/"},
		"a mark right after the host":   {"https://app.example.com#.example.net/"},
		"a look-alike letter":           {"https://\u0430pp.example.com/"},
		"a space in front":              {" https://app.example.com/*"},
		"a space in the host":           {"https://app.example.com /"},
		"a line break in the host":      {"https://app.example.com\n.example.net/"},
		"a second line":                 {"https://app.example.com/\nhttps://foreign.example.net/"},
		"a number for a host":           {"https://2130706433/"},
		"an address of a machine":       {"https://192.0.2.7/*"},
		"a port that is none":           {"https://app.example.com:0/"},
		"one host and any address":      {"https://app.example.com/*", "*"},
		"one host and one without TLS":  {"https://app.example.com/*", "http://app.example.com/*"},
		"one host and no scheme":        {"https://app.example.com/*", "//other.example.com/*"},
		"one host and capital letters":  {"https://app.example.com/*", "HTTPS://other.example.com/*"},
		"like the own machine":          {"https://app.example.com/*", "http://localhost.example.net/"},
		"the own machine as a user":     {"https://app.example.com/*", "http://localhost:1@other.example.com/"},
		"the sign-in of another realm":  {"https://auth.example.com/realms/acme/broker/sovereign-broker/endpoint"},
		"the same, below a path":        {"https://auth.example.com/auth/realms/acme/broker/sovereign-broker/endpoint"},
	} {
		got := answer(t, registered(keycloak.OIDCClient{Name: "App", Enabled: true, RedirectURIs: uris}, nil), "random.tab."+part)
		if got["address"] != "" || got["name"] != "App" {
			t.Errorf("%s: answer %q, want the name and no address", reason, got)
		}
	}
}

// An Organization chooses the name and the addresses of the clients it registers,
// so neither says who owns one. The mark of the sign-in bridge does.
func TestNoWayBackToAPageAnOrganizationRegistered(t *testing.T) {
	for reason, row := range map[string]struct {
		marks map[string]string
		want  string
	}{
		"registered by the platform": {map[string]string{"pkce.code.challenge.method": "S256"}, "https://foreign.example.net/"},
		"no attributes":              {nil, "https://foreign.example.net/"},
		"registered by a namespace":  {map[string]string{"bp-sso-bridge.owner-namespace": "acme"}, ""},
		"an empty mark":              {map[string]string{"bp-sso-bridge.owner-namespace": ""}, ""},
	} {
		got := answer(t, registered(keycloak.OIDCClient{
			ClientID: "agenity-acme", Name: "Sovereign console", Enabled: true,
			RedirectURIs: []string{"https://foreign.example.net/*"}, Attributes: row.marks,
		}, nil), "random.tab."+part)
		if got["address"] != row.want {
			t.Errorf("%s: address %q, want %q", reason, got["address"], row.want)
		}
	}
}

// The bridge writes the mark and this package reads it: one name.
func TestTheMarkIsTheOneTheBridgeSets(t *testing.T) {
	chart, err := os.ReadFile("../../../../../../platform/sso-bridge/chart/templates/configmap-reconciler.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := `APP_REG_OWNER_ATTR="` + ownerMark + `"`; !strings.Contains(string(chart), want) {
		t.Errorf("the bridge does not set %s", want)
	}
}

// The state comes from whoever wrote the link: what stands in it is no address.
func TestNoWayBackToAnAddressInTheState(t *testing.T) {
	h := registered(keycloak.OIDCClient{Name: "App", Enabled: true, RedirectURIs: []string{page + "*"}}, nil)
	for reason, row := range map[string][2]string{
		"registered, foreign address in the data": {"random.tab." + part + ".https://foreign.example.net/", page},
		"foreign address in place of the id":      {"random.tab.https://foreign.example.net/", ""},
		"unknown application":                     {"random.tab.AAAAAAAAAAAAAAAAAAAAAA", ""},
		"no state":                                {"", ""},
	} {
		if got := answer(t, h, row[0]); got["address"] != row[1] {
			t.Errorf("%s: address %q, want %q", reason, got["address"], row[1])
		}
	}
}

func TestTheAddressNeedsAnEnabledApplicationAndNoName(t *testing.T) {
	uris := []string{page + "*"}
	if got := answer(t, registered(keycloak.OIDCClient{Name: "App", RedirectURIs: uris}, nil), "random.tab."+part); got["address"] != "" {
		t.Errorf("disabled: address %q, want none", got["address"])
	}
	if got := answer(t, registered(keycloak.OIDCClient{Name: "${client_app}", Enabled: true, RedirectURIs: uris}, nil), "random.tab."+part); got["name"] != "" || got["address"] != page {
		t.Errorf("without a plain name: answer %q, want the address alone", got)
	}
}
