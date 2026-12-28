package main

// stream.go — GET /api/stream/organizations/{id}: the state stream of one
// Organization for the Organization console and the storefront (CTL-710).
// The User's token comes as `Authorization: Bearer` or as the query parameter
// access_token (an EventSource sends no header); nothing here logs it. The
// gateway checks it, asks the tenant service for the Organization with it
// (GET /tenant/orgs/{id}: the membership check, which gives the slug), and
// relays frame by frame catalyst-api's internal stream of that Organization
// with its projected ServiceAccount token. The relay ends when the client
// leaves, catalyst-api ends it, the User signs out, or the User's token
// expires (maxRelay at most); the client then reconnects with its current
// token.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

const (
	// streamPrefix is the route of the stream; the id of the Organization
	// follows it.
	streamPrefix = "/api/stream/organizations/"
	// catalystStreamPath is catalyst-api's internal stream of one
	// Organization, by its slug.
	catalystStreamPath = "/api/v1/internal/organizations/%s/stream"
	// lookupTimeout bounds the tenant service's answer.
	lookupTimeout = 10 * time.Second
	// maxLookupBody bounds the Organization record read.
	maxLookupBody = 1 << 20
	// relayHeaderTimeout bounds catalyst-api's answer before the first byte;
	// maxRelay bounds a relay, for a token without an expiry too.
	relayHeaderTimeout = 10 * time.Second
	maxRelay           = 15 * time.Minute
	// sessionCheckEvery is the age at which an open relay asks again whether
	// its session was ended, before it passes on the next bytes. It is below
	// the 15 seconds of catalyst-api's heartbeat, so a quiet stream asks with
	// every heartbeat.
	sessionCheckEvery = 10 * time.Second
)

var (
	// orgIDRE is the id of an Organization in the tenant service.
	orgIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	// slugRE is the slug of an Organization: a DNS label.
	slugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// StreamHandler serves the stream.
type StreamHandler struct {
	secret      []byte
	ended       *endedsessions.Record
	tenantURL   string
	catalystURL string
	tokenFile   string
	lookup      *http.Client
	relay       *http.Client
	maxRelay    time.Duration
	checkEvery  time.Duration
}

// NewStreamHandler returns the handler. secret checks the User's token, ended
// says whether its session was ended;
// tenantURL is the tenant service, catalystURL catalyst-api; tokenFile is
// the gateway's projected ServiceAccount token, read at every connection
// because the kubelet rotates it.
func NewStreamHandler(secret []byte, ended *endedsessions.Record, tenantURL, catalystURL, tokenFile string) *StreamHandler {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = relayHeaderTimeout
	return &StreamHandler{
		secret:      secret,
		ended:       ended,
		tenantURL:   strings.TrimRight(tenantURL, "/"),
		catalystURL: strings.TrimRight(catalystURL, "/"),
		tokenFile:   tokenFile,
		lookup:      &http.Client{Timeout: lookupTimeout, CheckRedirect: noRedirect},
		relay:       &http.Client{CheckRedirect: noRedirect, Transport: transport},
		maxRelay:    maxRelay,
		checkEvery:  sessionCheckEvery,
	}
}

// ServeHTTP serves GET /api/stream/organizations/{id}?kinds=.
func (s *StreamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		respond.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, streamPrefix)
	if id == r.URL.Path || !orgIDRE.MatchString(id) {
		respond.Error(w, http.StatusNotFound, "no route matched")
		return
	}
	token := userToken(r)
	if token == "" {
		respond.Error(w, http.StatusUnauthorized, "invalid or missing token")
		return
	}
	claims, err := verifyJWT(s.secret, token)
	if err != nil {
		respond.Error(w, http.StatusUnauthorized, "invalid or missing token")
		return
	}
	if middleware.RefuseEnded(w, r, s.ended, token, claims) {
		return
	}
	slug, status, msg := s.organization(r.Context(), id, token)
	if status != http.StatusOK {
		respond.Error(w, status, msg)
		return
	}
	raw, err := os.ReadFile(s.tokenFile)
	sa := strings.TrimSpace(string(raw))
	if err != nil || sa == "" {
		slog.Error("organization stream: no ServiceAccount token", "file", s.tokenFile, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "the state stream is not available")
		return
	}

	deadline := time.Now().Add(s.maxRelay)
	if exp, err := claims.GetExpirationTime(); err == nil && exp != nil && exp.Before(deadline) {
		deadline = exp.Time
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	session, checked := endedsessions.OfToken(token, claims), time.Now()
	q := url.Values{"organization": {id}}
	if kinds := r.URL.Query().Get("kinds"); kinds != "" {
		q.Set("kinds", kinds)
	}
	upstream := s.catalystURL + fmt.Sprintf(catalystStreamPath, url.PathEscape(slug)) + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream, nil)
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "the state stream is not available")
		return
	}
	req.Header.Set("Authorization", "Bearer "+sa)
	req.Header.Set("Accept", "text/event-stream")
	if rid := r.Header.Get("X-Request-ID"); rid != "" {
		req.Header.Set("X-Request-ID", rid)
	}
	res, err := s.relay.Do(req)
	if err != nil {
		slog.Error("organization stream: catalyst-api unreachable", "organization", slug, "error", err)
		respond.Error(w, http.StatusBadGateway, "the state stream is not available")
		return
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		status, msg := refusal(res)
		slog.Warn("organization stream: catalyst-api refused", "organization", slug, "status", res.StatusCode, "answer", status)
		respond.Error(w, status, msg)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if rc.Flush() != nil {
		return
	}
	slog.Info("organization stream relayed", "organization", slug, "request_id", r.Header.Get("X-Request-ID"))
	buf := make([]byte, 4096)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if time.Since(checked) >= s.checkEvery {
				if s.sessionEnded(ctx, session) {
					return
				}
				checked = time.Now()
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// sessionEnded says whether the session of an open relay was ended. A record
// that cannot be read leaves the relay open: it is asked again, the relay has
// its own end, and a new one is refused.
func (s *StreamHandler) sessionEnded(ctx context.Context, session endedsessions.Session) bool {
	return errors.Is(s.ended.Check(ctx, session), endedsessions.ErrEnded)
}

// userToken is the User's token: the bearer of the request, or its
// access_token parameter, which is all an EventSource can send.
func userToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return strings.TrimSpace(r.URL.Query().Get("access_token"))
}

// organization asks the tenant service for the Organization id with the
// User's token (GET /tenant/orgs/{id}: its top-level mux serves only /tenant/),
// and returns its slug; a User who is not a member gets its 403 passed on.
func (s *StreamHandler) organization(ctx context.Context, id, token string) (string, int, string) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.tenantURL+"/tenant/orgs/"+url.PathEscape(id), nil)
	if err != nil {
		return "", http.StatusBadGateway, "the organization service is not available"
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := s.lookup.Do(req)
	if err != nil {
		slog.Error("organization stream: tenant service unreachable", "organization_id", id, "error", err)
		return "", http.StatusBadGateway, "the organization service is not available"
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return "", http.StatusUnauthorized, "invalid or missing token"
	case http.StatusForbidden:
		return "", http.StatusForbidden, "not a member of this organization"
	case http.StatusNotFound:
		return "", http.StatusNotFound, "organization not found"
	default:
		slog.Error("organization stream: tenant service answered", "organization_id", id, "status", res.StatusCode)
		return "", http.StatusBadGateway, "the organization service is not available"
	}
	var org struct {
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxLookupBody)).Decode(&org); err != nil || !slugRE.MatchString(org.Slug) {
		slog.Error("organization stream: no slug in the Organization record", "organization_id", id, "error", err)
		return "", http.StatusBadGateway, "the organization service is not available"
	}
	return org.Slug, http.StatusOK, ""
}

// refusal maps catalyst-api's refusal to the answer of the User: 400 (a kind
// not streamed) and 503 (not ready, or no live bus) pass on with catalyst-api's
// sentence; any other refusal is about the gateway, not the User (502).
func refusal(res *http.Response) (int, string) {
	var body struct {
		Detail string `json:"detail"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, maxLookupBody)).Decode(&body)
	switch res.StatusCode {
	case http.StatusBadRequest:
		if body.Detail == "" {
			body.Detail = "the request names a kind that is not streamed"
		}
		return http.StatusBadRequest, body.Detail
	case http.StatusServiceUnavailable:
		if body.Detail == "" {
			body.Detail = "the state stream is not ready"
		}
		return http.StatusServiceUnavailable, body.Detail
	default:
		return http.StatusBadGateway, "the state stream is not available"
	}
}
