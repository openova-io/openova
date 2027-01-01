package signinapp

import (
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
)

const page = "https://app.example.com/"

// wayBack is the answer for an application of the platform that names this public
// page, on a Sovereign with the domain example.com.
func wayBack(t *testing.T, named string, uris ...string) map[string]string {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	return answer(t, registered(keycloak.OIDCClient{
		Name: "App", Enabled: true, RedirectURIs: uris, Attributes: map[string]string{publicPage: named},
	}, nil), "random.tab."+part)
}

func TestTheWayBackIsTheNamedPublicPage(t *testing.T) {
	for reason, uris := range map[string][]string{
		"every path of the host":        {"https://app.example.com/*"},
		"one step of the sign-in":       {"https://app.example.com/login/callback"},
		"the host alone":                {"https://app.example.com"},
		"the usual port, written out":   {"https://app.example.com/*", "https://app.example.com:443/*"},
		"several steps on one host":     {"https://app.example.com/a/callback", "https://app.example.com/b/callback"},
		"a program on the own machine":  {"http://localhost:8250/oidc/callback", "https://app.example.com/a/callback"},
		"a foreign address in the path": {"https://app.example.com/go?to=https://foreign.example.net/"},
	} {
		if got := wayBack(t, page, uris...); got["address"] != page {
			t.Errorf("%s: address %q, want %s", reason, got["address"], page)
		}
	}
	for named, want := range map[string]string{
		"https://app.example.com/welcome":           "https://app.example.com/welcome",
		"https://app.example.com/about/the_app-1/":  "https://app.example.com/about/the_app-1/",
		"https://app.example.com:443/welcome":       "https://app.example.com/welcome",
		"https://app.example.com/devcenter-api-2.0": "https://app.example.com/devcenter-api-2.0",
		"https://app.example.com/v1.2.3/the-app":    "https://app.example.com/v1.2.3/the-app",
	} {
		if got := wayBack(t, named, "https://app.example.com/*"); got["address"] != want {
			t.Errorf("named %s: address %q, want %s", named, got["address"], want)
		}
	}
	if got := wayBack(t, "https://app.example.com:8443/", "https://app.example.com:8443/*"); got["address"] != "https://app.example.com:8443/" {
		t.Errorf("own port: address %q", got["address"])
	}
}

// The start page of most applications begins the sign-in again. Without a public
// page in the registration there is no link, however plain the addresses are.
func TestNoWayBackWithoutANamedPublicPage(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	for reason, attributes := range map[string]map[string]string{
		"no attributes":    nil,
		"other attributes": {"pkce.code.challenge.method": "S256"},
		"an empty page":    {publicPage: ""},
	} {
		got := answer(t, registered(keycloak.OIDCClient{
			Name: "Grafana", Enabled: true, RedirectURIs: []string{"https://grafana.example.com/login/generic_oauth"}, Attributes: attributes,
		}, nil), "random.tab."+part)
		if got["address"] != "" || got["name"] != "Grafana" {
			t.Errorf("%s: answer %q, want the name and no address", reason, got)
		}
	}
}

// Each row is one named page that must never become a link.
func TestNoWayBackToANamedPageThatIsNone(t *testing.T) {
	for reason, named := range map[string]string{
		"another host":                "https://other.example.com/",
		"another port":                "https://app.example.com:8443/",
		"no TLS":                      "http://app.example.com/",
		"no path":                     "https://app.example.com",
		"a path alone":                "/welcome",
		"javascript":                  "javascript:alert(1)//app.example.com/",
		"a user part":                 "https://app.example.com@foreign.example.net/",
		"a query":                     "https://app.example.com/?to=x",
		"a mark":                      "https://app.example.com/#x",
		"a step upwards":              "https://app.example.com/welcome/../login",
		"an encoded step upwards":     "https://app.example.com/%2e%2e/login",
		"a step upwards at the end":   "https://app.example.com/welcome/..",
		"a step on the spot":          "https://app.example.com/./login",
		"two dots in a word":          "https://app.example.com/a..b",
		"a hidden file":               "https://app.example.com/.well-known/x",
		"a dot at the end":            "https://app.example.com/welcome.",
		"a doubled slash":             "https://app.example.com//foreign.example.net/",
		"a backslash":                 `https://app.example.com/\foreign.example.net/`,
		"a wildcard":                  "https://app.example.com/*",
		"a line break at the end":     "https://app.example.com/\n",
		"a space in front":            " https://app.example.com/",
		"a page of a realm":           "https://app.example.com/realms/acme/account",
		"a page of a realm, capitals": "https://app.example.com/Realms/acme",
	} {
		if got := wayBack(t, named, "https://app.example.com/*"); got["address"] != "" || got["name"] != "App" {
			t.Errorf("%s: answer %q, want the name and no address", reason, got)
		}
	}
}

// A registration left behind by an older bridge may lack the mark. Its host is
// then the last thing that tells: only a host below the Sovereign's own domain
// is the platform's.
func TestNoWayBackOutsideTheDomainOfTheSovereign(t *testing.T) {
	for reason, row := range map[string]struct{ domain, host, want string }{
		"below the domain":              {"sov.example.com", "app.sov.example.com", "https://app.sov.example.com/"},
		"the domain in capitals, a dot": {" Sov.Example.com. ", "app.sov.example.com", "https://app.sov.example.com/"},
		"a foreign host":                {"sov.example.com", "foreign.example.net", ""},
		"the domain itself":             {"sov.example.com", "sov.example.com", ""},
		"the domain as an ending alone": {"sov.example.com", "app.notsov.example.com", ""},
		"the domain in front":           {"sov.example.com", "app.sov.example.com.foreign.example.net", ""},
		"the domain above":              {"sov.example.com", "app.example.com", ""},
		"no domain":                     {"", "app.sov.example.com", ""},
		"a dot for a domain":            {".", "app.sov.example.com", ""},
	} {
		t.Setenv("SOVEREIGN_FQDN", row.domain)
		got := answer(t, registered(keycloak.OIDCClient{
			ClientID: "console.sov.example.com) (grafana", Name: "console.sov.example.com) (grafana", Enabled: true,
			RedirectURIs: []string{"https://" + row.host + "/*"},
			Attributes:   map[string]string{publicPage: "https://" + row.host + "/"},
		}, nil), "random.tab."+part)
		if got["address"] != row.want {
			t.Errorf("%s: address %q, want %q", reason, got["address"], row.want)
		}
	}
}

// Each row is one registered address that must never become a link, also when
// the registration names a public page.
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
		"two hosts, the named one last": {"https://other.example.com/*", "https://app.example.com/*"},
		"two ports, the named one last": {"https://app.example.com:8443/*", "https://app.example.com/*"},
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
		"the sign-in of another realm":  {"https://app.example.com/realms/acme/broker/sovereign-broker/endpoint"},
		"the same, below a path":        {"https://app.example.com/auth/realms/acme/broker/sovereign-broker/endpoint"},
		"every broker of a realm":       {"https://app.example.com/realms/acme/broker/*"},
		"one broker of a realm":         {"https://app.example.com/realms/acme/broker/sovereign-broker/*"},
		"every path of a realm":         {"https://app.example.com/realms/acme/*"},
		"every realm":                   {"https://app.example.com/realms/*"},
		"every realm, no slash":         {"https://app.example.com/realms*"},
		"a realm behind two slashes":    {"https://app.example.com//realms//acme/*"},
		"a realm in capitals":           {"https://app.example.com/Realms/acme/*"},
		"a realm beside a page":         {"https://app.example.com/*", "https://app.example.com/realms/acme/*"},
	} {
		got := wayBack(t, page, uris...)
		if got["address"] != "" || got["name"] != "App" {
			t.Errorf("%s: answer %q, want the name and no address", reason, got)
		}
	}
}

// An Organization chooses the name and the addresses of the clients it registers,
// so neither says who owns one. The mark of the sign-in bridge does.
func TestNoWayBackToAPageAnOrganizationRegistered(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	for reason, row := range map[string]struct {
		marks map[string]string
		want  string
	}{
		"registered by the platform": {map[string]string{publicPage: page}, page},
		"registered by a namespace":  {map[string]string{publicPage: page, "bp-sso-bridge.owner-namespace": "acme"}, ""},
		"an empty mark":              {map[string]string{publicPage: page, "bp-sso-bridge.owner-namespace": ""}, ""},
	} {
		got := answer(t, registered(keycloak.OIDCClient{
			ClientID: "agenity-acme", Name: "Sovereign console", Enabled: true,
			RedirectURIs: []string{page + "*"}, Attributes: row.marks,
		}, nil), "random.tab."+part)
		if got["address"] != row.want {
			t.Errorf("%s: address %q, want %q", reason, got["address"], row.want)
		}
	}
}

// The bridge writes the mark and this package reads it: one name. The bridge also
// removes what a namespace submits under its prefix, and the public page has it.
func TestTheBridgeOwnsTheMarkAndThePublicPage(t *testing.T) {
	chart, err := os.ReadFile("../../../../../../platform/sso-bridge/chart/templates/configmap-reconciler.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := `APP_REG_OWNER_ATTR="` + ownerMark + `"`; !strings.Contains(string(chart), want) {
		t.Errorf("the bridge does not set %s", want)
	}
	const prefix = "bp-sso-bridge."
	if want := `select(.key | startswith("` + prefix + `") | not)`; !strings.Contains(string(chart), want) || !strings.HasPrefix(publicPage, prefix) {
		t.Errorf("an Organization can name %s itself: the bridge does not remove it", publicPage)
	}
}

// The state comes from whoever wrote the link: what stands in it is no address.
func TestNoWayBackToAnAddressInTheState(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	h := registered(keycloak.OIDCClient{
		Name: "App", Enabled: true, RedirectURIs: []string{page + "*"}, Attributes: map[string]string{publicPage: page},
	}, nil)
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
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	uris, named := []string{page + "*"}, map[string]string{publicPage: page}
	if got := answer(t, registered(keycloak.OIDCClient{Name: "App", RedirectURIs: uris, Attributes: named}, nil), "random.tab."+part); got["address"] != "" {
		t.Errorf("disabled: address %q, want none", got["address"])
	}
	if got := answer(t, registered(keycloak.OIDCClient{Name: "${client_app}", Enabled: true, RedirectURIs: uris, Attributes: named}, nil), "random.tab."+part); got["name"] != "" || got["address"] != page {
		t.Errorf("without a plain name: answer %q, want the address alone", got)
	}
}
