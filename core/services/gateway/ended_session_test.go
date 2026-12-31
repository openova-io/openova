package main

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

func signInToken(t *testing.T, sid string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-1", "email": "ada@example.com", "typ": "session", "sid": sid,
		"iat": time.Now().Unix(), "exp": time.Now().Add(15 * time.Minute).Unix(),
	}).SignedString(streamSecret)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func endSignIn(t *testing.T, memory *endedsessionstest.Memory, sid string) {
	t.Helper()
	s := endedsessions.Session{ID: endedsessions.SignIn(sid), Expires: time.Now().Add(time.Hour)}
	if err := endedsessions.New(memory).End(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, url, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func TestProxyRefusesAnEndedSession(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer upstream.Close()
	memory := endedsessionstest.NewMemory()
	routes := []Route{
		{PathPrefix: "/api/public/", Upstream: upstream.URL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/tenant/", Upstream: upstream.URL, StripPrefix: "/api"},
	}
	srv := httptest.NewServer(NewProxyHandler(routes, streamSecret, endedsessions.New(memory), nil))
	defer srv.Close()
	token := signInToken(t, "s-1")

	expect := func(when, path string, want int) {
		t.Helper()
		if got := get(t, srv.URL+path, token).StatusCode; got != want {
			t.Errorf("%s, %s: got %d, want %d", when, path, got, want)
		}
	}
	expect("signed in", "/api/tenant/orgs", http.StatusNoContent)
	memory.SetDown(true)
	expect("record unreachable", "/api/tenant/orgs", http.StatusServiceUnavailable)
	expect("record unreachable", "/api/public/x", http.StatusNoContent)
	memory.SetDown(false)
	endSignIn(t, memory, "s-1")
	expect("signed out", "/api/tenant/orgs", http.StatusUnauthorized)
}

func TestStreamRefusesAnEndedSession(t *testing.T) {
	rig := newStreamRig(t, "")
	endSignIn(t, rig.ended, "s-1")
	if got := get(t, rig.gateway.URL+"/api/stream/organizations/t-1", signInToken(t, "s-1")).StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("signed out: got %d, want 401", got)
	}
}

// A stream that is already open ends with the session, not with its token. A
// record that cannot be read for a while does not end it.
func TestOpenStreamEndsWithTheSession(t *testing.T) {
	rig := newStreamRig(t, "")
	rig.handler.checkEvery = 0
	res := get(t, rig.gateway.URL+"/api/stream/organizations/t-1", signInToken(t, "s-1"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("got %d, want 200", res.StatusCode)
	}
	r := bufio.NewReader(res.Body)
	readFrame(t, r)
	readFrame(t, r)
	rig.ended.SetDown(true)
	rig.catalyst.ping <- struct{}{}
	if got := readFrame(t, r); got != ": ping" {
		t.Fatalf("while the record cannot be read: got %q, want the heartbeat", got)
	}
	rig.ended.SetDown(false)
	endSignIn(t, rig.ended, "s-1")
	rig.catalyst.ping <- struct{}{}
	if got := readFrame(t, r); got != "EOF" {
		t.Fatalf("after the sign-out: got %q, want the end of the stream", got)
	}
	select {
	case <-rig.catalyst.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("catalyst-api's stream stayed open after the sign-out")
	}
}
