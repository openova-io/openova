package main

import (
	"net/http"
	"testing"
	"time"
)

// TestSignOutFromTheStorefront: a page of this installation may end the
// console's session of its browser and read the answer; it gets no other route,
// and a page elsewhere gets nothing.
func TestSignOutFromTheStorefront(t *testing.T) {
	s := newSignOutTest(t)
	const storefront = "https://marketplace.sovereign.example"
	admitted := func(origin, method, path, asked string) bool {
		rec := s.call(0, method, path, nil, "Origin", origin, "Access-Control-Request-Method", asked)
		return rec.Header().Get("Access-Control-Allow-Origin") == origin
	}
	if !admitted(storefront, http.MethodOptions, signOutPath, http.MethodDelete) {
		t.Error("the browser's question before the storefront's sign-out was refused")
	}
	for what, got := range map[string]bool{
		"another method":    admitted(storefront, http.MethodOptions, signOutPath, http.MethodGet),
		"reading":           admitted(storefront, http.MethodGet, signOutPath, ""),
		"another route":     admitted(storefront, http.MethodOptions, "/api/v1/whoami", http.MethodDelete),
		"a foreign page":    admitted("https://marketplace.elsewhere.example", http.MethodOptions, signOutPath, http.MethodDelete),
		"a longer name":     admitted("https://sovereign.example.elsewhere.example", http.MethodOptions, signOutPath, http.MethodDelete),
		"a name two deep":   admitted("https://a.b.sovereign.example", http.MethodOptions, signOutPath, http.MethodDelete),
		"no encryption":     admitted("http://marketplace.sovereign.example", http.MethodOptions, signOutPath, http.MethodDelete),
		"another port":      admitted(storefront+":8443", http.MethodOptions, signOutPath, http.MethodDelete),
		"a path behind it":  admitted(storefront+"/x", http.MethodOptions, signOutPath, http.MethodDelete),
		"the bare domain":   admitted("https://sovereign.example", http.MethodOptions, signOutPath, http.MethodDelete),
		"no page at all":    admitted("null", http.MethodOptions, signOutPath, http.MethodDelete),
		"a user in the way": admitted("https://x@marketplace.sovereign.example", http.MethodOptions, signOutPath, http.MethodDelete),
	} {
		if got {
			t.Errorf("%s was admitted", what)
		}
	}

	cookie := s.signIn("t1", time.Now())
	s.expect("before", cookie, 0)
	rec := s.call(0, http.MethodDelete, signOutPath, cookie, "Origin", storefront)
	if got := rec.Header().Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != storefront ||
		rec.Header().Get("Access-Control-Allow-Credentials") != "true" || !signOutAnswer(t, rec).OK {
		t.Errorf("sign-out: %d, headers %v; want an answer the storefront can read", rec.Code, rec.Header())
	}
	s.expect("after the storefront's sign-out", cookie, http.StatusUnauthorized)
}
