package main

import (
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// notCanonical stands in for the path of a request that has no canonical path.
// No route begins with it, so the request passes the same middleware as any
// other and gets the unknown path's answer.
const notCanonical = "/not-canonical"

// escapeRE is a percent escape. In a path that was decoded once it means the
// path was encoded twice, which no client of ours does.
var escapeRE = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// withCanonicalPath stands in front of everything that reads a request's path.
// It puts the one canonical path on the request, and every later reader (the
// mux, the rate limiter, the stream, the route table with its token check, the
// log) reads that string. The service behind the gateway gets the same string.
func withCanonicalPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := canonicalPath(r.URL)
		if !ok {
			p = notCanonical
		}
		next.ServeHTTP(w, requestAt(r, p))
	})
}

// requestAt is r at the decoded path p. The request it was made from keeps its
// own. RawPath stays empty: it is only needed for a path with an encoded slash,
// which is never canonical, and without it the path is written out from p alone.
func requestAt(r *http.Request, p string) *http.Request {
	at, u := *r, *r.URL
	u.Path, u.RawPath = p, ""
	at.URL = &u
	return &at
}

// canonicalPath is the path of u, decoded once, without empty and dot segments.
// A slash at its end stays. It is false for a path that two servers could read
// differently: one with an encoded slash, a backslash, a control character,
// bytes that are no UTF-8, a dot segment that is not written plainly, or an
// escape left after decoding.
func canonicalPath(u *url.URL) (string, bool) {
	if u.Opaque != "" {
		return "", false
	}
	// RawPath is the path as it came, set when it is not the usual encoding of
	// Path.
	raw := u.RawPath
	if raw == "" {
		raw = u.EscapedPath()
	}
	for _, written := range strings.Split(raw, "/") {
		segment, err := url.PathUnescape(written)
		if err != nil || strings.ContainsAny(segment, `/\`) || strings.ContainsFunc(segment, unicode.IsControl) || !utf8.ValidString(segment) || escapeRE.MatchString(segment) {
			return "", false
		}
		if written != "" && written != "." && written != ".." && segmentName(segment) == "" {
			return "", false
		}
	}
	cleaned := path.Clean("/" + u.Path)
	if strings.HasSuffix(u.Path, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned, true
}

// segmentName is a path segment without a parameter and without the dots and
// spaces at its end, which some servers do not count as part of a name.
func segmentName(segment string) string {
	segment, _, _ = strings.Cut(segment, ";")
	return strings.TrimRight(segment, ". ")
}

// notServed: p, a canonical path, is for another service and not for a caller
// from outside: /api/<service>/internal of any service,
// /api/provisioning/backing-services, or a path below one of them. The service
// that needs such a path calls its owner by the Service name; the gateway
// carries only callers from outside, so it serves none of them. A name counts in
// any letter case and with anything a server might not count as part of it.
func notServed(p string) bool {
	segments := strings.SplitN(strings.ToLower(p), "/", 5)
	if len(segments) < 4 {
		return false
	}
	name := func(i int) string {
		segment := segments[i]
		if cut := strings.IndexAny(segment, "?#"); cut >= 0 {
			segment = segment[:cut]
		}
		return segmentName(segment)
	}
	return name(1) == "api" &&
		(name(3) == "internal" || name(2) == "provisioning" && name(3) == "backing-services")
}
