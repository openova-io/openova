package oidcprovider

import (
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
)

const (
	testAPI     = "https://api.example.test"
	testConsole = "https://console.example.test"
	testBack    = "https://auth.example.test/realms/sovereign/broker/catalyst-pin/endpoint"
	testSubject = "person@example.test"
	testOrgHost = "console.acme.pool.test"
	testOrg     = "https://" + testOrgHost
)

// testProvider reads the session the way the API does: from the cookie that
// the request carries.
func testProvider(issuer string) *Provider {
	return &Provider{
		IssuerURL:        issuer,
		ExpectedClientID: "catalyst-pin",
		RedirectURI:      testBack,
		OrganizationConsole: func(host string) bool {
			return host == testOrgHost
		},
		SessionSubjectFromCookie: func(r *http.Request) (string, []string, error) {
			c, err := r.Cookie("catalyst_session")
			if err != nil {
				return "", nil, err
			}
			if c.Value != "valid" {
				return "", nil, errors.New("not a session")
			}
			return testSubject, []string{"sovereign-admins"}, nil
		},
	}
}

func authQuery() string {
	q := url.Values{}
	q.Set("client_id", "catalyst-pin")
	q.Set("response_type", "code")
	q.Set("redirect_uri", testBack)
	q.Set("scope", "openid email")
	q.Set("state", "st/a+te=1&x")
	q.Set("nonce", "n-1")
	return q.Encode()
}

// authAt answers one GET as the gateway would hand it to the API and returns
// the status and the Location header.
func authAt(t *testing.T, p *Provider, target string, cookies ...*http.Cookie) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	p.Auth(w, r)
	return w.Code, w.Header().Get("Location")
}

func validSession() *http.Cookie { return &http.Cookie{Name: "catalyst_session", Value: "valid"} }

// assertCode checks that location is the sign-in server's own address with the
// caller's state and a code that is held for the subject.
func assertCode(t *testing.T, p *Provider, location string) {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("Location %q: %v", location, err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != testBack {
		t.Fatalf("Location goes to %q, want %q", got, testBack)
	}
	if got := u.Query().Get("state"); got != "st/a+te=1&x" {
		t.Errorf("state = %q, want the caller's", got)
	}
	raw, ok := p.codes.Load(u.Query().Get("code"))
	if !ok {
		t.Fatal("the code of the Location is not held")
	}
	if e := raw.(codeEntry); e.subject != testSubject || e.nonce != "n-1" || e.redirectURI != testBack {
		t.Errorf("code entry = %+v", e)
	}
}

func TestAuth_APIHostWithoutSessionAsksTheConsoleHost(t *testing.T) {
	p := testProvider(testAPI)
	code, loc := authAt(t, p, testAPI+"/oidc/auth?"+authQuery())
	if want := testConsole + "/oidc/auth?" + authQuery(); code != http.StatusFound || loc != want {
		t.Fatalf("got %d %q, want 302 %q", code, loc, want)
	}
}

func TestAuth_APIHostIsTheForwardedHost(t *testing.T) {
	p := testProvider(testAPI)
	r := httptest.NewRequest(http.MethodGet, "http://catalyst-api:8080/oidc/auth?"+authQuery(), nil)
	r.Header.Set("X-Forwarded-Host", "API.example.test:443, inner")
	w := httptest.NewRecorder()
	p.Auth(w, r)
	if got, want := w.Header().Get("Location"), testConsole+"/oidc/auth?"+authQuery(); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestAuth_ConsoleHostReadsTheSession(t *testing.T) {
	p := testProvider(testAPI)
	code, loc := authAt(t, p, testConsole+"/oidc/auth?"+authQuery(), validSession())
	if code != http.StatusFound {
		t.Fatalf("status = %d, want 302", code)
	}
	assertCode(t, p, loc)
}

func TestAuth_APIHostStillReadsASessionItReceives(t *testing.T) {
	p := testProvider(testAPI)
	_, loc := authAt(t, p, testAPI+"/oidc/auth?"+authQuery(), validSession())
	assertCode(t, p, loc)
}

// Without a session the console host sends the person to the sign-in page and
// never to itself again; after the sign-in the page returns to the console
// host, where the new cookie is.
func TestAuth_ConsoleHostWithoutSessionGoesToSignIn(t *testing.T) {
	p := testProvider(testAPI)
	for name, cookies := range map[string][]*http.Cookie{
		"no cookie":       nil,
		"an unusable one": {{Name: "catalyst_session", Value: "expired"}},
	} {
		t.Run(name, func(t *testing.T) {
			code, loc := authAt(t, p, testConsole+"/oidc/auth?"+authQuery(), cookies...)
			u, err := url.Parse(loc)
			if err != nil || code != http.StatusFound {
				t.Fatalf("got %d %q (%v)", code, loc, err)
			}
			if got := u.Scheme + "://" + u.Host + u.Path; got != testConsole+"/login" {
				t.Fatalf("Location goes to %q, want the console's sign-in page", got)
			}
			if got, want := u.Query().Get("next"), testConsole+"/oidc/auth?"+authQuery(); got != want {
				t.Errorf("next = %q, want %q", got, want)
			}
		})
	}
}

// An issuer that shares its host with the console has no second host to ask.
func TestAuth_OneHostForBothGoesToSignInDirectly(t *testing.T) {
	p := testProvider("https://platform.example.test")
	_, loc := authAt(t, p, "https://platform.example.test/oidc/auth?"+authQuery())
	u, err := url.Parse(loc)
	if err != nil || u.Host != "platform.example.test" || u.Path != "/login" {
		t.Fatalf("Location = %q (%v), want the sign-in page of the same host", loc, err)
	}
}

func TestAuth_BadParametersAreRefusedOnEachHost(t *testing.T) {
	p := testProvider(testAPI)
	for _, origin := range []string{testAPI, testConsole} {
		for _, q := range []string{
			"client_id=other&response_type=code&redirect_uri=" + url.QueryEscape(testBack),
			"client_id=catalyst-pin&response_type=token&redirect_uri=" + url.QueryEscape(testBack),
			"client_id=catalyst-pin&response_type=code",
		} {
			if code, loc := authAt(t, p, origin+"/oidc/auth?"+q); code != http.StatusBadRequest || loc != "" {
				t.Errorf("%s ?%s: got %d %q, want 400 and no redirect", origin, q, code, loc)
			}
		}
	}
}

// A code and the caller's state go to the registered address of the sign-in
// server alone. Any other address is refused with no redirect on every host,
// with a session and without one.
func TestAuth_OnlyTheRegisteredRedirectURIIsAccepted(t *testing.T) {
	request := func(back string) string {
		q, _ := url.ParseQuery(authQuery())
		q.Set("redirect_uri", back)
		q.Set(ConsoleParam, testOrgHost)
		return "/oidc/auth?" + q.Encode()
	}
	for _, origin := range []string{testAPI, testConsole, testOrg} {
		p := testProvider(testAPI)
		for _, back := range []string{
			"https://evil.test/", "https://evil.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"https://auth.example.test.evil.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"https://auth.example.test@evil.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"//auth.example.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"http://auth.example.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"https://AUTH.example.test/realms/sovereign/broker/catalyst-pin/endpoint",
			"https://auth.example.test:443/realms/sovereign/broker/catalyst-pin/endpoint",
			"https://auth.example.test/realms/other/broker/catalyst-pin/endpoint",
			testBack + "/", testBack + "?next=1", testBack + "#x", testBack + "/../../x", " " + testBack,
			testConsole + "/auth/callback", "javascript:alert(1)", "%zz",
		} {
			for name, cookies := range map[string][]*http.Cookie{"with a session": {validSession()}, "without": nil} {
				if code, loc := authAt(t, p, origin+request(back), cookies...); code != http.StatusBadRequest || loc != "" {
					t.Errorf("%s, %s, redirect_uri %q: got %d %q, want 400 and no redirect", origin, name, back, code, loc)
				}
			}
		}
		held := 0
		p.codes.Range(func(any, any) bool { held++; return true })
		if held != 0 {
			t.Errorf("%s: %d codes are held for refused requests", origin, held)
		}
		if _, loc := authAt(t, p, origin+request(testBack), validSession()); loc != "" {
			assertCode(t, p, loc)
		} else {
			t.Errorf("%s: the registered address is refused", origin)
		}
	}
	unset := testProvider(testAPI)
	unset.RedirectURI = ""
	if code, loc := authAt(t, unset, testConsole+request(testBack), validSession()); code != http.StatusBadRequest || loc != "" {
		t.Errorf("no registered address: got %d %q, want 400", code, loc)
	}
}

// The whole browser step with a browser's own cookie rules: a session that
// belongs to the console host alone is not sent to the API host, and the
// sign-in through the bridge still ends with a code.
func TestAuth_BrowserWithAConsoleOnlySessionPasses(t *testing.T) {
	p := testProvider(testAPI)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	consoleURL, _ := url.Parse(testConsole + "/")
	jar.SetCookies(consoleURL, []*http.Cookie{{Name: "catalyst_session", Value: "valid", Path: "/", Secure: true, HttpOnly: true}})

	next, visited := testAPI+"/oidc/auth?"+authQuery(), []string{}
	for range 4 {
		u, err := url.Parse(next)
		if err != nil {
			t.Fatal(err)
		}
		if u.Host == "auth.example.test" {
			break
		}
		visited = append(visited, u.Host)
		_, next = authAt(t, p, next, jar.Cookies(u)...)
	}
	if len(visited) != 2 || visited[0] != "api.example.test" || visited[1] != "console.example.test" {
		t.Fatalf("hosts visited = %v, want the API host and then the console host", visited)
	}
	assertCode(t, p, next)
}

// walkAuth follows /oidc/auth from the API host with a browser's own cookie
// rules until an address is not /oidc/auth, and returns the hosts asked and
// that address. holders are the hosts the browser has a session on.
func walkAuth(t *testing.T, p *Provider, query string, holders ...string) (hosts []string, end *url.URL) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range holders {
		u, _ := url.Parse(origin + "/")
		jar.SetCookies(u, []*http.Cookie{{Name: "catalyst_session", Value: "valid", Path: "/", Secure: true, HttpOnly: true}})
	}
	next := testAPI + "/oidc/auth?" + query
	for range 6 {
		u, err := url.Parse(next)
		if err != nil {
			t.Fatal(err)
		}
		if u.Path != "/oidc/auth" {
			return hosts, u
		}
		hosts = append(hosts, u.Host)
		_, next = authAt(t, p, next, jar.Cookies(u)...)
	}
	t.Fatalf("the browser is still sent around after %v", hosts)
	return nil, nil
}

// A member of an Organization is signed in on the Organization's console host
// alone. Opening an application of the Organization passes the bridge with
// that session; the Sovereign's console is asked next, and only without a
// session on either comes a sign-in page: always the Sovereign's, never one on
// the Organization's host, where an application of the Organization may answer.
func TestAuth_TheOrganizationsConsoleIsAskedFirst(t *testing.T) {
	const api, org, console = "api.example.test", testOrgHost, "console.example.test"
	// The name the workspace's gate sends and the realm forwards.
	query := authQuery() + "&openova_console=" + testOrgHost
	for name, tc := range map[string]struct {
		holders []string
		hosts   []string
		signIn  bool
	}{
		"a member signed in to the Organization's console": {[]string{testOrg}, []string{api, org}, false},
		"a person signed in to the Sovereign's console":    {[]string{testConsole}, []string{api, org, console}, false},
		"signed in to both":    {[]string{testOrg, testConsole}, []string{api, org}, false},
		"signed in to neither": {nil, []string{api, org, console}, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := testProvider(testAPI)
			hosts, end := walkAuth(t, p, query, tc.holders...)
			if !slices.Equal(hosts, tc.hosts) {
				t.Fatalf("hosts asked = %v, want %v", hosts, tc.hosts)
			}
			if !tc.signIn {
				assertCode(t, p, end.String())
				return
			}
			if got := end.Scheme + "://" + end.Host + end.Path; got != testConsole+"/login" {
				t.Fatalf("ends at %q, want the sign-in page of the Sovereign's console", got)
			}
			if got, want := end.Query().Get("next"), testConsole+"/oidc/auth?"+query; got != want {
				t.Errorf("next = %q, want %q", got, want)
			}
		})
	}
}

// The parameter comes from the browser: a host that is not the console of an
// Organization of this installation is never asked and never redirected to.
func TestAuth_AForeignConsoleHostIsNotFollowed(t *testing.T) {
	for _, foreign := range []string{
		"evil.test", "console.other.test", testOrgHost + ".evil.test", testOrgHost + "@evil.test",
		testOrgHost + "/x", testOrgHost + ":8443", "https://" + testOrgHost, "",
	} {
		p := testProvider(testAPI)
		hosts, end := walkAuth(t, p, authQuery()+"&"+ConsoleParam+"="+url.QueryEscape(foreign), testOrg)
		if !slices.Equal(hosts, []string{"api.example.test", "console.example.test"}) || end.Host != "console.example.test" {
			t.Errorf("%q: hosts asked = %v, end %q; want the Sovereign's console alone", foreign, hosts, end)
		}
	}
}

// While an Organization's console is not known to answer the step (a console on
// the Organization's own domain, or a part of the installation of an earlier
// release), a person who gets in with a session on the Sovereign's console
// still gets in, and nobody is sent to the Organization's host.
func TestAuth_AConsoleThatDoesNotServeTheStepLocksNobodyOut(t *testing.T) {
	p := testProvider(testAPI)
	p.OrganizationConsole = func(string) bool { return false }
	hosts, end := walkAuth(t, p, authQuery()+"&"+ConsoleParam+"="+testOrgHost, testConsole)
	if !slices.Equal(hosts, []string{"api.example.test", "console.example.test"}) {
		t.Fatalf("hosts asked = %v, want the Sovereign's console alone", hosts)
	}
	assertCode(t, p, end.String())
}

// An installation without the index of its Organizations, or with one host for
// the API and the console, answers as it does without the parameter.
func TestAuth_TheParameterNeedsAnIndexAndTwoHosts(t *testing.T) {
	query := authQuery() + "&" + ConsoleParam + "=" + testOrgHost
	p := testProvider(testAPI)
	p.OrganizationConsole = nil
	if hosts, _ := walkAuth(t, p, query); !slices.Equal(hosts, []string{"api.example.test", "console.example.test"}) {
		t.Errorf("without an index: hosts asked = %v", hosts)
	}
	one := testProvider("https://platform.example.test")
	_, loc := authAt(t, one, "https://platform.example.test/oidc/auth?"+query)
	if u, err := url.Parse(loc); err != nil || u.Host != "platform.example.test" || u.Path != "/login" {
		t.Errorf("one host: Location = %q (%v), want its own sign-in page", loc, err)
	}
}
