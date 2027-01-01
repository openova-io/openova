// Package intake is the HTTP side of the notices, and of what a product
// registers about its own (ADR-0044 N4, N5 and the HTTP contract).
package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// MaxWait is the longest Prefer: wait the service honours.
const MaxWait = 10 * time.Second

const (
	maxBody             = 64 << 10
	maxCredentialExpiry = 15 * time.Minute
	defaultExpiry       = 24 * time.Hour
	maxExpiry           = 7 * 24 * time.Hour
	defaultLanguage     = "en"
	unavailableAfter    = 5 * time.Second
	readAgain           = time.Second // while waiting, in case a signal was lost
)

var (
	languageForm = regexp.MustCompile(`^[A-Za-z0-9-]{1,35}$`)
	phoneForm    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

// Problem is the body of every error answer. It never repeats a value or a
// recipient.
type Problem struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Deps are the ports intake needs.
type Deps struct {
	Callers       caller.Authenticator
	Quota         quota.Limiter
	Catalogue     catalogue.Catalogue
	Products      Products
	SenderDomains SenderDomains
	Channels      []channel.Channel
	Vault         credential.Vault
	Store         store.Store
	Signals       store.Signals
	Clock         clock.Clock
	Follow        Follower // nil: the reports come to this service itself
}

// Follower stores the newer state of a notice that another service sends.
type Follower interface {
	Follow(ctx context.Context, noticeID string)
}

// failure is an answer that is not 2xx.
type failure struct {
	status int
	after  time.Duration // Retry-After, when it is not zero
	code   string
	text   string
}

func (f *failure) Error() string { return f.code }

func invalid(code, text string) *failure {
	return &failure{status: http.StatusUnprocessableEntity, code: code, text: text}
}

var errNotFound = &failure{status: http.StatusNotFound, code: "not-found", text: "There is no such notice."}

// Routes registers the routes on mux.
func Routes(mux *http.ServeMux, d Deps) {
	h := handler{d}
	mux.HandleFunc("POST /v1/notices", serve(h, http.StatusAccepted, h.post))
	mux.HandleFunc("GET /v1/notices/{id}", serve(h, http.StatusOK, h.get))
	mux.HandleFunc("GET /v1/notice-types", serve(h, http.StatusOK, h.types))
	mux.HandleFunc("PUT /v1/notice-types/{name}", serve(h, http.StatusNoContent, h.putType))
	mux.HandleFunc("DELETE /v1/notice-types/{name}", serve(h, http.StatusNoContent, h.removeType))
	mux.HandleFunc("PUT /v1/caller", serve(h, http.StatusNoContent, h.rename))
	mux.HandleFunc("GET /v1/sender-domain", serve(h, http.StatusOK, h.domain))
	mux.HandleFunc("PUT /v1/sender-domain", serve(h, http.StatusOK, h.putDomain))
	mux.HandleFunc("DELETE /v1/sender-domain", serve(h, http.StatusNoContent, h.removeDomain))
	mux.HandleFunc("PUT /v1/sender-domain/next-key", serve(h, http.StatusOK, h.nextKey))
	mux.HandleFunc("GET /v1/quota", serve(h, http.StatusOK, h.quota))
}

type handler struct{ Deps }

// serve authenticates, runs one route and writes its answer.
func serve[T any](h handler, ok int, route func(http.ResponseWriter, *http.Request, caller.Caller) (T, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, err := h.authenticate(r)
		var body T
		if err == nil {
			body, err = route(w, r, who)
		}
		if err == nil && ok == http.StatusNoContent {
			w.WriteHeader(ok)
			return
		}
		if err == nil {
			answer(w, ok, body)
			return
		}
		var f *failure
		if !errors.As(err, &f) {
			// The type only: the text may come from a library that quotes its input.
			slog.Error("a request could not be served", "method", r.Method, "caller", who.ID, "class", fmt.Sprintf("%T", err))
			f = &failure{status: http.StatusServiceUnavailable, after: unavailableAfter, code: "unavailable",
				text: "The service cannot take the request now. Repeat a notice with the same Idempotency-Key."}
		}
		if f.after > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(f.after.Seconds()))))
		}
		answer(w, f.status, Problem{Error: f.code, Message: f.text})
	}
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // the caller is gone when this fails
}

func (h handler) authenticate(r *http.Request) (caller.Caller, error) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	err := caller.ErrUnauthenticated
	var who caller.Caller
	if strings.EqualFold(scheme, "Bearer") && token != "" {
		who, err = h.Callers.Authenticate(r.Context(), token)
	}
	switch {
	case errors.Is(err, caller.ErrUnauthenticated):
		return who, &failure{status: http.StatusUnauthorized, code: "unauthenticated", text: "The bearer token is missing or not accepted."}
	case errors.Is(err, caller.ErrSuspended):
		return who, &failure{status: http.StatusForbidden, code: "caller-suspended", text: "This caller is suspended."}
	case errors.Is(err, caller.ErrForbidden):
		return who, &failure{status: http.StatusForbidden, code: "forbidden", text: "This caller may not use the route."}
	}
	return who, err
}

func (h handler) get(_ http.ResponseWriter, r *http.Request, who caller.Caller) (notice.Status, error) {
	id, ok := ulid(r.PathValue("id"))
	if !ok {
		return notice.Status{}, errNotFound
	}
	s, err := h.Store.Get(r.Context(), who.ID, id)
	if err == nil && h.Follow != nil && (s.State == notice.Sent || s.State == notice.Delivered) {
		h.Follow.Follow(r.Context(), id)
		s, err = h.Store.Get(r.Context(), who.ID, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		return s, errNotFound
	}
	return s, err
}

func (h handler) post(w http.ResponseWriter, r *http.Request, who caller.Caller) (notice.Status, error) {
	key, ok := ulid(r.Header.Get("Idempotency-Key"))
	if !ok {
		return notice.Status{}, invalid("invalid-values", "The header Idempotency-Key must be a ULID.")
	}
	req, err := read(w, r)
	if err != nil {
		return notice.Status{}, err
	}
	// The request as it came, in one spelling: map keys sorted, time in UTC.
	canonical, err := json.Marshal(req)
	if err != nil {
		return notice.Status{}, invalid("invalid-values", "The body is not a notice.")
	}

	status, err := h.take(r.Context(), who, key, allowance(r.Header.Get("Notice-Allowance")), req, canonical)
	if err != nil {
		return status, err
	}
	if wait := preferredWait(r.Header.Values("Prefer")); wait > 0 {
		w.Header().Set("Preference-Applied", "wait="+strconv.Itoa(int(wait.Seconds())))
		status = h.wait(r.Context(), who.ID, status, wait)
	}
	return status, nil
}

func read(w http.ResponseWriter, r *http.Request) (notice.Request, error) {
	var req notice.Request
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil {
		return req, invalid("invalid-values", "The body is not a notice.")
	}
	if _, err := body.Token(); !errors.Is(err, io.EOF) {
		return req, invalid("invalid-values", "The body holds more than one notice.")
	}
	if req.ExpiresAt != nil {
		at := req.ExpiresAt.UTC()
		req.ExpiresAt = &at
	}
	return req, nil
}

// allowance is the share of the caller's limit that a request counts against. The
// set is closed: each name is one more bucket, so a caller that could make names
// up would have no limit. Any other value counts against the common share.
func allowance(header string) string {
	if header == "storefront" {
		return header
	}
	return ""
}

// take answers with the notice of the key: the first one when the key was used,
// else a new one. The repeat comes first: a child Sovereign repeats its request
// until the expiry, which must neither cost quota nor fail on the clock.
func (h handler) take(ctx context.Context, who caller.Caller, key, share string, req notice.Request, canonical []byte) (notice.Status, error) {
	first, err := h.Store.Find(ctx, who.ID, key)
	if err == nil {
		return h.repeat(who, first, canonical)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return notice.Status{}, err
	}

	now := h.Clock.Now()
	typ, channels, err := h.check(ctx, who, &req, now)
	if err != nil {
		return notice.Status{}, err
	}
	hash, err := h.Vault.RecipientHash(req.To)
	if err != nil {
		return notice.Status{}, err
	}
	allowed, err := h.Quota.Take(ctx, quota.Ask{
		CallerID: who.ID, Channel: channels[0].Name(), Credential: typ.Credential, Allowance: share, RecipientHash: hash,
	})
	if err != nil {
		return notice.Status{}, err
	}
	if !allowed.Allowed {
		return notice.Status{}, &failure{status: http.StatusTooManyRequests, after: max(allowed.RetryAfter, time.Second),
			code: "quota-exceeded", text: "Too many notices. Repeat the request after the time in Retry-After."}
	}

	if typ.id != "" {
		who.DisplayName = typ.callerName
	}
	n := store.New{Caller: who, TypeID: typ.id, Request: req, Credential: typ.Credential, RecipientHash: hash, IdempotencyKey: key}
	if n.ID, err = store.NewID(now); err != nil {
		return notice.Status{}, err
	}
	if typ.Credential {
		plain, err := json.Marshal(req.Values)
		if err != nil {
			return notice.Status{}, err
		}
		sealed, err := h.Vault.Seal(n.ID, plain)
		if err != nil {
			return notice.Status{}, err
		}
		n.Sealed, n.Request.Values = &sealed, nil
	}
	if n.RequestMAC, err = h.Vault.RequestMAC(who.ID, canonical); err != nil {
		return notice.Status{}, err
	}
	accepted, err := h.Store.Accept(ctx, n)
	if errors.Is(err, store.ErrKeyInUse) {
		return h.repeat(who, accepted, canonical)
	}
	if err != nil {
		return notice.Status{}, err
	}
	slog.Info("notice accepted", "notice", n.ID, "type", req.Notice, "caller", who.ID)
	return accepted.Status, nil
}

func (h handler) repeat(who caller.Caller, first store.Accepted, canonical []byte) (notice.Status, error) {
	same, err := h.Vault.SameRequest(who.ID, canonical, first.RequestMAC)
	if err != nil {
		return notice.Status{}, err
	}
	if !same {
		return notice.Status{}, &failure{status: http.StatusConflict, code: "idempotency-conflict",
			text: "The Idempotency-Key was used for another request."}
	}
	return first.Status, nil
}

// wanted is the type a request names, with the rules that come with it.
type wanted struct {
	catalogue.Type
	id         string // of a product's type
	callerName string // of a product
	check      func(map[string]json.RawMessage) error
	offers     func([]channel.Channel, notice.Recipient) []channel.Channel
}

// find looks for the type where this caller has its types. A product has only
// the ones it registered: neither the image's nor another product's.
func (h handler) find(ctx context.Context, who caller.Caller, name string) (wanted, error) {
	unknown := invalid("unknown-notice", "The catalogue does not hold this notice.")
	if who.Kind == caller.Organization {
		own, err := h.Products.Get(ctx, who, name)
		if errors.Is(err, product.ErrNotFound) {
			return wanted{}, unknown
		}
		if err != nil {
			return wanted{}, err
		}
		return wanted{Type: own.Type, id: own.ID, callerName: own.CallerName, check: own.Check, offers: own.Offers}, nil
	}
	typ, err := h.Catalogue.Lookup(name)
	if err != nil {
		return wanted{}, unknown
	}
	check := func(values map[string]json.RawMessage) error { return h.Catalogue.Check(name, values) }
	return wanted{Type: typ, check: check, offers: typ.Offers}, nil
}

// check validates the request, completes its language and expiry, and returns
// the channels that can carry it.
func (h handler) check(ctx context.Context, who caller.Caller, req *notice.Request, now time.Time) (wanted, []channel.Channel, error) {
	typ, err := h.find(ctx, who, req.Notice)
	if err != nil {
		return typ, nil, err
	}
	if err := typ.check(req.Values); err != nil {
		return typ, nil, invalid("invalid-values", "The values do not match what the notice asks for.")
	}
	if req.Language == "" {
		req.Language = defaultLanguage
	}
	if !languageForm.MatchString(req.Language) {
		return typ, nil, invalid("invalid-values", "The language is not a language tag.")
	}
	if !validRecipient(req.To) {
		return typ, nil, invalid("invalid-recipient", "The recipient needs a mail address or a phone number in its plain form.")
	}
	limit := maxExpiry
	switch {
	case typ.Credential:
		limit = maxCredentialExpiry
	case req.ExpiresAt == nil:
		at := now.Add(defaultExpiry)
		req.ExpiresAt = &at
	}
	if req.ExpiresAt == nil || !req.ExpiresAt.After(now) || req.ExpiresAt.After(now.Add(limit)) {
		return typ, nil, invalid("invalid-values", fmt.Sprintf("expiresAt must be in the future and at most %d minutes away.", int(limit.Minutes())))
	}
	channels := typ.offers(h.Channels, req.To)
	if len(channels) == 0 {
		return typ, nil, invalid("no-channel", "No channel of this service carries the notice to this recipient.")
	}
	return typ, channels, nil
}

// validRecipient takes the plain forms only: a display name or a line break in
// an address would reach a mail header.
func validRecipient(to notice.Recipient) bool {
	if to.Mail == "" && to.Phone == "" {
		return false
	}
	if to.Phone != "" && !phoneForm.MatchString(to.Phone) {
		return false
	}
	if to.Mail == "" {
		return true
	}
	for _, c := range []byte(to.Mail) {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	parsed, err := mail.ParseAddress(to.Mail)
	return err == nil && len(to.Mail) <= 254 && parsed.Name == "" && parsed.Address == to.Mail
}

// preferredWait reads "wait=<seconds>" of the header Prefer (RFC 7240). What it
// cannot read is no preference.
func preferredWait(headers []string) time.Duration {
	for _, p := range strings.Split(strings.Join(headers, ","), ",") {
		p, _, _ = strings.Cut(p, ";")
		name, value, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "wait") {
			continue
		}
		seconds, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(value), `"`), 10, 31)
		if err != nil {
			return 0
		}
		return min(time.Duration(seconds)*time.Second, MaxWait)
	}
	return 0
}

// wait returns the notice as soon as its state is final, or as it is when the
// time is over. The notice is accepted, so a read that fails is no error here.
func (h handler) wait(ctx context.Context, callerID string, last notice.Status, wait time.Duration) notice.Status {
	if last.State.Final() {
		return last
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		// Listen first, then read: a change in between is not missed.
		changed, stop := h.Signals.Changed(last.ID)
		if s, err := h.Store.Get(ctx, callerID, last.ID); err == nil {
			last = s
		}
		if last.State.Final() {
			stop()
			return last
		}
		select {
		case <-changed:
		case <-time.After(readAgain):
		case <-ctx.Done():
			stop()
			return last
		}
		stop()
	}
}
