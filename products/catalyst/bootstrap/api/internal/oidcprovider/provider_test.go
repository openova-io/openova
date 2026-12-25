package oidcprovider

import (
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
)

const (
	testAPI     = "https://api.example.test"
	testConsole = "https://console.example.test"
	testBack    = "https://auth.example.test/realms/sovereign/broker/catalyst-pin/endpoint"
	testSubject = "person@example.test"
)

// testProvider reads the session the way the API does: from the cookie that
// the request carries.
func testProvider(issuer string) *Provider {
	return &Provider{
		IssuerURL:        issuer,
		ExpectedClientID: "catalyst-pin",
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
