package api

// The five operations of the events document: the partner's event subscription (create, read,
// change, delete) and the poll of its events (POST /events). The relay of cmd/fingate-relay pushes
// the same events to the callback address of the subscription; the poll is the way of a partner
// without one, and the way to acknowledge an event the push did not deliver.
//
// A call is refused at the first of these steps that fails, in this order:
//
//  1. the bearer token does not verify (401, by ServeHTTP);
//  2. no route has the path (404) or the method (405);
//  3. the installation does not serve the events product (404 without a body);
//  4. the token rules T1 to T10 (401 or 403, by check);
//  5. the installation lacks the outbox, the partner key sets or its signing key (503);
//  6. a parameter does not bind, such as a missing x-jws-signature (400);
//  7. the partner's signature of the body (400; 500 when its key set cannot be read or parsed);
//  8. the body does not fit the document or names what this bank does not offer (400);
//  9. the store: the subscription is not the client's (404) or the client has one already (409).
//
// Every operation by identifier answers another partner's subscription exactly as an unknown
// one: 404 without a body, as the document declares it. A subscription answer is signed as the
// payment answers are; the poll answer and every error answer of these operations are not, as the
// document declares only x-fapi-interaction-id on them. None of the operations takes an
// x-idempotency-key: a repeated create answers 409, a repeated change or delete answers as the
// first, and a repeated poll returns the events not acknowledged yet.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/openova-io/openova/products/fingate/internal/gen/events"
	"github.com/openova-io/openova/products/fingate/internal/outbox"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// subscriptionPrefix starts the identifier of every event subscription.
const subscriptionPrefix = "sub-"

// eventsMedia is the media type of the JSON answers of the events operations. Their document
// declares it, with the character set named, and not "application/json", which the writers the
// families share set.
const eventsMedia = "application/json; charset=utf-8"

// charsetWriter names the character set on the JSON answers of the events operations, including
// those of the shared writers (the token rules, the parameter errors). Any other media type is
// left as it is.
type charsetWriter struct {
	http.ResponseWriter
	sent bool // the status line has been written
}

// WriteHeader names the character set and writes the status. The header map is not sent again on
// a second call, so a change made then cannot reach the partner.
func (c *charsetWriter) WriteHeader(status int) {
	if c.Header().Get("Content-Type") == "application/json" {
		c.Header().Set("Content-Type", eventsMedia)
	}
	c.sent = true
	c.ResponseWriter.WriteHeader(status)
}

// Write writes the status 200 first when no status has been written, as the writer it wraps would,
// so that the media type is named on that answer too.
func (c *charsetWriter) Write(b []byte) (int, error) {
	if !c.sent {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(b)
}

// subscriptionItem is the subscription as the documents' answers write it: the Data of
// OBEventSubscriptionResponse1 and an element of OBEventSubscriptionsResponse1.
type subscriptionItem = struct {
	CallbackUrl         *string        `json:"CallbackUrl,omitempty"`
	EventSubscriptionId string         `json:"EventSubscriptionId"`
	EventTypes          *[]string      `json:"EventTypes,omitempty"`
	Version             events.Version `json:"Version"`
}

// eventsAPI implements the operations of the events document.
type eventsAPI struct {
	s *Server
}

var _ events.ServerInterface = (*eventsAPI)(nil)

// signing returns the payment operations' writer, whose signing and verifying the subscription
// operations share.
func (e *eventsAPI) signing() *payments {
	return &payments{s: e.s}
}

// ready answers 503 and returns false when the installation lacks the outbox, the partner key
// sets or what it signs with.
func (e *eventsAPI) ready(w http.ResponseWriter) bool {
	c := e.s.cfg
	if c.Outbox != nil && c.PartnerKeys != nil && e.signing().canSign() {
		return true
	}
	e.s.writeError(w, http.StatusServiceUnavailable, "the event operations are not configured on this installation")
	return false
}

// badParam is the error handler of the document's routes: a parameter that does not bind.
func (e *eventsAPI) badParam(w http.ResponseWriter, r *http.Request, err error) {
	// The token rules of the route come first, as on every call that reaches an operation.
	e.s.check(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if e.ready(w) {
			e.s.writeError(w, http.StatusBadRequest, err.Error())
		}
	})).ServeHTTP(w, r)
}

// fail answers err: a subscription that is not the client's with 404 and a second subscription
// with 409, both without a body as the document declares them; an *answer with its status and
// anything else with 500.
func (e *eventsAPI) fail(w http.ResponseWriter, err error) {
	var a *answer
	switch {
	case errors.Is(err, store.ErrNoSubscription):
		w.WriteHeader(http.StatusNotFound)
	case errors.Is(err, store.ErrSubscribed):
		w.WriteHeader(http.StatusConflict)
	case errors.As(err, &a):
		e.s.writeError(w, a.status, a.message)
	default:
		e.s.writeError(w, http.StatusInternalServerError, "the event operation failed")
	}
}

// host is the host of the installation's definitions, or "".
func (e *eventsAPI) host() string {
	if d := e.s.cfg.Definitions.Current(); d != nil {
		return d.Host
	}
	return ""
}

// self is the address of a resource of the document, as Links.Self writes it.
func (e *eventsAPI) self(path string) string {
	return "https://" + e.host() + e.s.bases["events"] + path
}

// subscription returns the subscription the members of a request ask for, without its identifier
// and client, or why it is refused.
func subscription(callback *string, types *[]string, version string) (store.Subscription, error) {
	var s store.Subscription
	if !between(version, 1, 10) {
		return s, badRequest("Data.Version must have 1 to 10 characters")
	}
	s.Version = version
	if types != nil {
		if len(*types) == 0 {
			return s, badRequest("Data.EventTypes names no event type")
		}
		for _, t := range *types {
			if t != store.EventResourceUpdate {
				return s, badRequest("Data.EventTypes names %q; this bank sends only %s", t, store.EventResourceUpdate)
			}
		}
		s.EventTypes = slices.Clone(*types)
	}
	if callback != nil {
		if err := outbox.CheckCallback(*callback); err != nil {
			return s, badRequest("Data.CallbackUrl is refused: %v", err)
		}
		s.CallbackURL = *callback
	}
	return s, nil
}

// item writes a subscription as the answers do.
func item(s store.Subscription) subscriptionItem {
	it := subscriptionItem{EventSubscriptionId: s.ID, Version: s.Version}
	if s.CallbackURL != "" {
		cb := s.CallbackURL
		it.CallbackUrl = &cb
	}
	if s.EventTypes != nil {
		types := slices.Clone(s.EventTypes)
		it.EventTypes = &types
	}
	return it
}

// reply writes the subscription s with the status, signed.
func (e *eventsAPI) reply(w http.ResponseWriter, r *http.Request, status int, s store.Subscription) {
	var out events.OBEventSubscriptionResponse1
	out.Data = item(s)
	out.Links = &events.Links{Self: e.self("/event-subscriptions/" + s.ID)}
	out.Meta = &events.Meta{}
	e.signing().write(w, r, status, out)
}

// CreateEventSubscriptions stores the one event subscription of the client.
func (e *eventsAPI) CreateEventSubscriptions(w http.ResponseWriter, r *http.Request, params events.CreateEventSubscriptionsParams) {
	if !e.ready(w) {
		return
	}
	if err := e.create(w, r, params.XJwsSignature); err != nil {
		e.fail(w, err)
	}
}

func (e *eventsAPI) create(w http.ResponseWriter, r *http.Request, signature string) error {
	body, err := e.signing().signedBody(w, r, signature)
	if err != nil {
		return err
	}
	var req events.OBEventSubscription1
	if err := decode(body, &req); err != nil {
		return err
	}
	sub, err := subscription(req.Data.CallbackUrl, req.Data.EventTypes, req.Data.Version)
	if err != nil {
		return err
	}
	// The store stamps CreatedAt with its own clock, so it is not set here.
	sub.ID, sub.ClientID = subscriptionPrefix+e.s.cfg.NewID(), claimsOf(r.Context()).ClientID
	stored, err := e.s.cfg.Outbox.Subscribe(r.Context(), sub)
	if err != nil {
		return err
	}
	e.reply(w, r, http.StatusCreated, stored)
	return nil
}

// GetEventSubscriptions returns the client's event subscriptions: none or one.
func (e *eventsAPI) GetEventSubscriptions(w http.ResponseWriter, r *http.Request, _ events.GetEventSubscriptionsParams) {
	if !e.ready(w) {
		return
	}
	subs, err := e.s.cfg.Outbox.Subscriptions(r.Context(), claimsOf(r.Context()).ClientID)
	if err != nil {
		e.fail(w, err)
		return
	}
	list := make([]subscriptionItem, 0, len(subs))
	for _, s := range subs {
		list = append(list, item(s))
	}
	var out events.OBEventSubscriptionsResponse1
	out.Data.EventSubscription = &list
	out.Links = &events.Links{Self: e.self("/event-subscriptions")}
	out.Meta = &events.Meta{}
	e.signing().write(w, r, http.StatusOK, out)
}

// ChangeEventSubscriptionsEventSubscriptionId changes the callback address, the event types and
// the version of the client's subscription id.
func (e *eventsAPI) ChangeEventSubscriptionsEventSubscriptionId(w http.ResponseWriter, r *http.Request, id events.EventSubscriptionId, params events.ChangeEventSubscriptionsEventSubscriptionIdParams) {
	if !e.ready(w) {
		return
	}
	if err := e.change(w, r, id, params.XJwsSignature); err != nil {
		e.fail(w, err)
	}
}

func (e *eventsAPI) change(w http.ResponseWriter, r *http.Request, id, signature string) error {
	body, err := e.signing().signedBody(w, r, signature)
	if err != nil {
		return err
	}
	var req events.OBEventSubscriptionResponse1
	if err := decode(body, &req); err != nil {
		return err
	}
	if req.Data.EventSubscriptionId != id {
		return badRequest("Data.EventSubscriptionId %q is not the subscription of the path", cut(req.Data.EventSubscriptionId, 40))
	}
	sub, err := subscription(req.Data.CallbackUrl, req.Data.EventTypes, req.Data.Version)
	if err != nil {
		return err
	}
	sub.ID, sub.ClientID = id, claimsOf(r.Context()).ClientID
	stored, err := e.s.cfg.Outbox.ChangeSubscription(r.Context(), sub)
	if err != nil {
		return err
	}
	e.reply(w, r, http.StatusOK, stored)
	return nil
}

// DeleteEventSubscriptionsEventSubscriptionId deletes the client's subscription id.
func (e *eventsAPI) DeleteEventSubscriptionsEventSubscriptionId(w http.ResponseWriter, r *http.Request, id events.EventSubscriptionId, _ events.DeleteEventSubscriptionsEventSubscriptionIdParams) {
	if !e.ready(w) {
		return
	}
	if err := e.s.cfg.Outbox.Unsubscribe(r.Context(), claimsOf(r.Context()).ClientID, id); err != nil {
		e.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// poll returns what a poll asks for: the acknowledged identifiers, the reported errors as
// "err: description", and the number of events to return; or why it is refused. A request for
// more than PollLimit events gets PollLimit.
func poll(req events.OBEventPolling1) ([]string, map[string]string, int, error) {
	limit := store.PollLimit
	if req.MaxEvents != nil {
		switch n := *req.MaxEvents; {
		case n < 0:
			return nil, nil, 0, badRequest("maxEvents %d is negative", n)
		case n < store.PollLimit:
			limit = n
		}
	}
	var ack []string
	if req.Ack != nil {
		for _, j := range *req.Ack {
			if !between(j, 1, 128) {
				return nil, nil, 0, badRequest("an element of ack must have 1 to 128 characters")
			}
		}
		ack = slices.Clone(*req.Ack)
	}
	var setErrs map[string]string
	if req.SetErrs != nil {
		setErrs = make(map[string]string, len(*req.SetErrs))
		for j, se := range *req.SetErrs {
			switch {
			case !between(se.Err, 1, 40):
				return nil, nil, 0, badRequest("setErrs.%s.err must have 1 to 40 characters", cut(j, 128))
			case !between(se.Description, 1, 256):
				return nil, nil, 0, badRequest("setErrs.%s.description must have 1 to 256 characters", cut(j, 128))
			}
			setErrs[j] = se.Err + ": " + se.Description
		}
	}
	return ack, setErrs, limit, nil
}

// CreateEvents is the poll: it records the client's acknowledgements and reported errors and
// returns the client's events not acknowledged yet, each as its signed token.
func (e *eventsAPI) CreateEvents(w http.ResponseWriter, r *http.Request, _ events.CreateEventsParams) {
	if !e.ready(w) {
		return
	}
	out, err := e.pollAnswer(w, r)
	if err != nil {
		e.fail(w, err)
		return
	}
	// The answer is a flag and a map of strings to strings, which always encodes: there is no
	// error to answer.
	body, _ := json.Marshal(out)
	w.Header().Set("Content-Type", eventsMedia)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// pollAnswer runs the poll of the call and returns its answer.
func (e *eventsAPI) pollAnswer(w http.ResponseWriter, r *http.Request) (events.OBEventPollingResponse1, error) {
	out := events.OBEventPollingResponse1{Sets: map[string]string{}}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return out, badRequest("the body could not be read: %v", err)
	}
	var req events.OBEventPolling1
	if err := decode(body, &req); err != nil {
		return out, err
	}
	ack, setErrs, limit, err := poll(req)
	if err != nil {
		return out, err
	}
	c := e.s.cfg
	got, more, err := c.Outbox.Poll(r.Context(), claimsOf(r.Context()).ClientID, ack, setErrs, limit)
	if err != nil {
		return out, err
	}
	base := "https://" + e.host() + c.Profile.BasePath
	for _, ev := range got {
		set, err := outbox.SET(r.Context(), c.Signer, c.SigningIssuer, base, ev, c.Now())
		if err != nil {
			return out, err
		}
		out.Sets[ev.JTI] = set
	}
	out.MoreAvailable = more
	return out, nil
}
