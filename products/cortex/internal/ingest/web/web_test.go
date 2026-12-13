package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
)

// site is a test web server on loopback that the fence reaches under the name example.com: the
// injected dialer of the connector's tests. conns counts the connections it accepted.
type site struct {
	base    string
	tlsConf *tls.Config
	fence   *connector.Fence
	port    int
	hits    atomic.Int64
	conns   atomic.Int64
}

func serve(t *testing.T, h http.HandlerFunc) *site {
	t.Helper()
	s := &site{}
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		h(w, r)
	}))
	hs.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			s.conns.Add(1)
		}
	}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	s.port = hs.Listener.Addr().(*net.TCPAddr).Port
	s.base = fmt.Sprintf("https://example.com:%d", s.port)
	s.tlsConf = hs.Client().Transport.(*http.Transport).TLSClientConfig
	s.fence = s.resolveTo(t, "127.0.0.1", func(a netip.Addr) bool { return a.IsLoopback() })
	return s
}

// resolveTo is a fence of the cluster's ranges that resolves every name to addr.
func (s *site) resolveTo(t *testing.T, addr string, admit func(netip.Addr) bool) *connector.Fence {
	t.Helper()
	f, err := connector.NewFence("10.42.0.0/16", "93.184.216.0/24")
	if err != nil {
		t.Fatal(err)
	}
	return f.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(addr)}, nil
	}, admit)
}

func limits() connector.Limits {
	return connector.Limits{MaxItems: 100, MaxItemBytes: 1 << 20, MaxBytes: 8 << 20}
}

func collect(items *[]connector.Item) func(connector.Item) error {
	return func(it connector.Item) error {
		*items = append(*items, it)
		return nil
	}
}

func rule(err error) string {
	if rf := (*connector.Refusal)(nil); errors.As(err, &rf) {
		return rf.Rule
	}
	return ""
}

const guide = `<!DOCTYPE html><html><head><title>The guide</title>
<style>body { color: red }</style><script>var secret = "not text";</script>
<body><h1>Install</h1><p>Run the  installer
 and <a href="/next">continue</a>.</p><noscript>enable scripts</noscript>
<ul><li>one</li><li>two &amp; three</li></ul><pre>  kept
    as is</pre></body></html>`

// element is the page of an HTML element: its text begins with "<div>", which sniffs as HTML.
const element = `<!DOCTYPE html><html><head><title>&lt;div&gt;: The Content Division element - HTML | MDN</title></head>
<body><p>The <code>&lt;div&gt;</code> element is the generic container.</p></body></html>`

func TestFetchReadsEveryPageAsText(t *testing.T) {
	var asked atomic.Int64 // the requests that named the types and the agent of the fetch
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/html, text/plain;q=0.9" && r.Header.Get("User-Agent") == "cortex-fetch" {
			asked.Add(1)
		}
		switch r.URL.Path {
		case "/guide/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(guide))
		case "/notes.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("plain notes\n"))
		case "/shown.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("<p>markup shown as it is</p>\n"))
		case "/div":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(element))
		case "/":
			w.Header()["Content-Type"] = nil // no type: the server sniffs none, the fetch sniffs HTML
			_, _ = w.Write([]byte("<p>home</p>"))
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00"))
		default:
			http.NotFound(w, r)
		}
	})
	var items []connector.Item
	urls := []string{s.base + "/guide/", s.base + "/notes.txt", s.base + "/shown.txt", s.base + "/div", s.base, s.base + "/logo.png"}
	n, err := Fetch(context.Background(), s.fence, s.tlsConf, Source{URLs: urls}, limits(), collect(&items))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if n != 5 || len(items) != 5 {
		t.Fatalf("Fetch returned %d and emitted %d items, want 5 (the image is not an item)", n, len(items))
	}
	if asked.Load() != int64(len(urls)) {
		t.Errorf("%d of %d requests named Accept: text/html, text/plain;q=0.9 and the agent cortex-fetch", asked.Load(), len(urls))
	}
	host := fmt.Sprintf("example.com:%d", s.port)
	want := map[string]string{
		host + "/guide":     "The guide\nInstall\nRun the installer and continue.\none\ntwo & three\n  kept\n    as is\n",
		host + "/notes.txt": "plain notes\n",
		host + "/shown.txt": "<p>markup shown as it is</p>\n",
		host + "/div":       "<div>: The Content Division element - HTML | MDN\nThe <div> element is the generic container.\n",
		host + "/index":     "home\n",
	}
	for _, it := range items {
		if got, ok := want[it.Path]; !ok || got != string(it.Content) {
			t.Errorf("item %s = %q, want %q", it.Path, it.Content, got)
		}
		if !IsText(it.Content) {
			t.Errorf("item %s is not text the index reads", it.Path)
		}
	}
}

func TestAPrivateAddressIsNotPublicAndNoConnectionOpens(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("never")) })
	for _, tc := range []struct {
		name  string
		fence *connector.Fence
	}{
		{"private range", s.resolveTo(t, "10.0.0.7", nil)},
		{"cluster range", s.resolveTo(t, "93.184.216.34", nil)},
		{"metadata address", s.resolveTo(t, "169.254.169.254", nil)},
		{"loopback", s.resolveTo(t, "127.0.0.1", nil)},
	} {
		_, err := Fetch(context.Background(), tc.fence, s.tlsConf, Source{URLs: []string{s.base + "/page"}}, limits(), collect(new([]connector.Item)))
		if rule(err) != "3" || !strings.Contains(connector.Reason(err), "refused by rule 3: "+NotPublic+": ") {
			t.Errorf("%s: Fetch gave %v, want a refusal by rule 3 naming %s", tc.name, err, NotPublic)
		}
	}
	if s.conns.Load() != 0 || s.hits.Load() != 0 {
		t.Errorf("the refused fetches opened %d connections and made %d requests, want none", s.conns.Load(), s.hits.Load())
	}
}

func TestRedirects(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/moved":
			http.Redirect(w, r, "/here", http.StatusFound)
		case r.URL.Path == "/away":
			http.Redirect(w, r, "https://other.example.org/x", http.StatusFound)
		case r.URL.Path == "/plain":
			http.Redirect(w, r, "http://example.com/here", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/loop"):
			http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
		default:
			_, _ = w.Write([]byte("here"))
		}
	})
	var items []connector.Item
	if _, err := Fetch(context.Background(), s.fence, s.tlsConf, Source{URLs: []string{s.base + "/moved"}}, limits(), collect(&items)); err != nil || len(items) != 1 {
		t.Fatalf("a redirect to the same host gave %v and %d items, want it followed", err, len(items))
	}
	for path, want := range map[string]string{"/away": "4", "/plain": "1", "/loop": "4"} {
		_, err := Fetch(context.Background(), s.fence, s.tlsConf, Source{URLs: []string{s.base + path}}, limits(), collect(new([]connector.Item)))
		if rule(err) != want {
			t.Errorf("%s gave %v, want a refusal by rule %s", path, err, want)
		}
	}
}

func TestCheckRefusesWhatTheRulesRefuse(t *testing.T) {
	many := make([]string, MaxURLs+1)
	for i := range many {
		many[i] = fmt.Sprintf("https://example.com/p%d", i)
	}
	for _, tc := range []struct {
		urls []string
		rule string
	}{
		{nil, "8"},
		{many, "8"},
		{[]string{"https://example.com/a?page=2"}, "6"},
		{[]string{"https://example.com/a#top"}, "6"},
		{[]string{"https://10.0.0.1/a"}, "2"},
		{[]string{"https://[::1]/a"}, "2"},
		{[]string{"http://example.com/a"}, "1"},
		{[]string{"https://user:hunter2@example.com/a"}, "1"},
		{[]string{"https://example.com/a/../b"}, "7"},
		{[]string{"https://example.com/a//b"}, "7"},
		{[]string{"https://example.com/a", "https://EXAMPLE.com/a/"}, "7"},
		{[]string{"https://example.com", "https://example.com/index"}, "7"},
	} {
		err := Check(tc.urls)
		if rule(err) != tc.rule {
			t.Errorf("Check(%.60q) = %v, want a refusal by rule %s", tc.urls, err, tc.rule)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Check echoed the password: %v", err)
		}
	}
	if err := Check(many[:MaxURLs]); err != nil {
		t.Errorf("Check of %d addresses = %v, want none refused", MaxURLs, err)
	}
}

func TestFetchIsBounded(t *testing.T) {
	big := strings.Repeat("word ", 400)
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(big))
	})
	urls := []string{s.base + "/a", s.base + "/b", s.base + "/c"}
	for name, lim := range map[string]connector.Limits{
		"item bytes": {MaxItems: 10, MaxItemBytes: 1000, MaxBytes: 1 << 20},
		"bytes":      {MaxItems: 10, MaxItemBytes: 1 << 20, MaxBytes: 3000},
		"items":      {MaxItems: 2, MaxItemBytes: 1 << 20, MaxBytes: 1 << 20},
	} {
		var items []connector.Item
		_, err := Fetch(context.Background(), s.fence, s.tlsConf, Source{URLs: urls}, lim, collect(&items))
		if rule(err) != "8" {
			t.Errorf("%s: Fetch gave %v, want a refusal by rule 8", name, err)
		}
	}
}

func TestAFailedPageNamesItsClassNeverTheRemotesText(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gone":
			http.Error(w, "ECHO of your request", http.StatusNotFound)
		case "/removed":
			http.Error(w, "ECHO of your request", http.StatusGone)
		case "/locked":
			http.Error(w, "ECHO of your request", http.StatusForbidden)
		case "/signin":
			http.Error(w, "ECHO of your request", http.StatusUnauthorized)
		case "/slow":
			select { // answers after the fetch's time ran out
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		case "/cut":
			w.Header().Set("Content-Length", "1000") // the body ends before its length
			_, _ = w.Write([]byte("ECHO of your request"))
		default:
			http.Error(w, "ECHO of your request", http.StatusBadGateway)
		}
	})
	for path, want := range map[string]string{
		"/gone":    "the remote has no page <item>",
		"/removed": "the remote has no page <item>",
		"/locked":  "the remote refused access to the page <item>",
		"/signin":  "the remote refused access to the page <item>",
		"/broken":  "the remote answered HTTP 502 for the page <item>",
		"/slow":    "the fetch ran out of time",
		"/cut":     "the page <item> could not be read",
	} {
		want = strings.ReplaceAll(want, "<item>", fmt.Sprintf("example.com:%d%s", s.port, path))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := Fetch(ctx, s.fence, s.tlsConf, Source{URLs: []string{s.base + path}}, limits(), collect(new([]connector.Item)))
		cancel()
		if err == nil || connector.Reason(err) != want || strings.Contains(err.Error(), "ECHO") {
			t.Errorf("%s gave %v, want %q", path, err, want)
		}
	}
}

func TestAnItemTheHubRefusesFailsTheFetch(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("text")) })
	_, err := Fetch(context.Background(), s.fence, s.tlsConf, Source{URLs: []string{s.base + "/a"}}, limits(), func(connector.Item) error {
		return errors.New("full")
	})
	if err == nil || !strings.Contains(err.Error(), "the hub did not take an item") {
		t.Errorf("Fetch gave %v, want the hub's refusal", err)
	}
}

func TestIsText(t *testing.T) {
	for content, want := range map[string]bool{
		"<div>: The Content Division element - HTML | MDN\n": true, // a page's text that begins like markup
		"<?xml version=\"1.0\"?> shown as text\n":            true,
		"café\n":    true,
		"a\x00b\n":  false, // a NUL byte
		"caf\xe9\n": false, // not UTF-8
	} {
		if got := IsText([]byte(content)); got != want {
			t.Errorf("IsText(%q) = %v, want %v", content, got, want)
		}
	}
}

func TestText(t *testing.T) {
	for page, want := range map[string]string{
		"":                                     "",
		"<html><body>  </body></html>":         "",
		"<p>a<b>b</b> c</p><p>d</p>":           "ab c\nd\n",
		"<head><title>T</title><p>no head end": "T\nno head end\n",
		"x<br>y<br/>z":                         "x\ny\nz\n",
		"<template><p>hidden</p></template>ok": "ok\n",
		"<svg><text>drawn</text></svg>ok":      "ok\n",
		"caf&eacute;&nbsp;&lt;tag&gt;":         "café <tag>\n",
		"<pre>a\n\n  \nb</pre><p>c</p>":        "a\n\n\nb\nc\n",
		"<pre>\n\n</pre>ok<pre>\n\n</pre>":     "ok\n",
		element:                                "<div>: The Content Division element - HTML | MDN\nThe <div> element is the generic container.\n",
		// The cells of a row are words apart, also minified.
		"<table><tr><th>flag</th><th>meaning</th></tr><tr><td>--url</td><td>the address</td></tr></table>": "flag meaning\n--url the address\n",
		// A raw-text element written self-closing still hides what the tokenizer reads as its text.
		// The value is quoted: in <script src=a.js/> the slash ends the value, not the tag.
		`<script src="a.js"/>run('<p>code</p>')</script><style/>p{x}</style><iframe/><b>f</b></iframe><noscript/>ns</noscript>ok`: "ok\n",
	} {
		if got := string(Text([]byte(page))); got != want {
			t.Errorf("Text(%q) = %q, want %q", page, got, want)
		}
		if want != "" && !IsText([]byte(want)) {
			t.Errorf("the text of %q is not text the index reads", page)
		}
	}
}
