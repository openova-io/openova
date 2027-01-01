// Package productdoor lets the team of a product take part in a release. The
// door through which the products deliver has a workload identity of its own,
// the ServiceAccount Account, and for each product of the rights file exactly
// two rights, one route each:
//
//   - PUT  .../organizations/{org}/products/{product}/credentials/{name}
//     stores an outside key that the product names (HandleCredential);
//   - POST .../organizations/{org}/products/{product}/items
//     orders one item, a database of its own, for the product (HandleItem).
//
// Every other operation of the API refuses the account: no other route knows
// it, and it holds no right in the cluster.
//
// A token is good for ONE product. It is a short-lived token of Account whose
// audience is Audience(product), judged by a TokenReview that asks for that
// audience: a token made for one product is unauthenticated for another, and
// for the Kubernetes API and every other route of this API too. So a mistake
// in one product's delivery cannot reach another product.
//
// Each use is on record with the product and the time (AuditType). The record
// is written before the act and the act is not done without it.
package productdoor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/typedparams"
)

const (
	// Account is the TokenReview user name of the door
	// (templates/product-door-account.yaml of bp-catalyst-platform).
	Account = "system:serviceaccount:catalyst-system:catalyst-product-door"
	// RightsEnv holds the rights file (ParseRights).
	RightsEnv = "CATALYST_PRODUCT_RIGHTS"
	// AuditType is the type of the event of each use.
	AuditType = "product-door.use"
	// maxItemBody is the largest order read, in bytes.
	maxItemBody = 256 << 10

	opStoreKey = "store-credential"
	opItem     = "order-item"
)

// Audience is the audience of a token for product.
func Audience(product string) string { return "product-door:" + product }

// Door serves the two routes.
type Door struct {
	log       *slog.Logger
	clients   func() (kubernetes.Interface, error)
	rights    Rights
	rightsErr error
	audit     *audit.Bus
	// credential is the store route of a session (usercredential.Route.Put)
	// and item the create route of a session (HandleCreateInstance): the door
	// decides who may ask for what, and both acts stay the platform's one way.
	credential http.HandlerFunc
	item       http.HandlerFunc
}

// New reads the rights file from getenv. A file that does not parse closes the
// door for everybody (503 product-rights-misconfigured). Without a bus no use
// can be recorded, so none is done (503 audit-unavailable).
func New(log *slog.Logger, clients func() (kubernetes.Interface, error), getenv func(string) string, bus *audit.Bus, credential, item http.HandlerFunc) *Door {
	rights, err := ParseRights(getenv(RightsEnv))
	if err != nil {
		log.Error("product door: the rights file does not parse, the door is closed", "env", RightsEnv, "err", err)
	}
	if bus == nil {
		bus = audit.NewBus(audit.BusConfig{})
	}
	return &Door{log: log, clients: clients, rights: rights, rightsErr: err, audit: bus, credential: credential, item: item}
}

// HandleCredential serves
// PUT /api/v1/internal/organizations/{org}/products/{product}/credentials/{name}.
// The body and the answers after the door's own refusals are those of
// PUT /api/v1/organizations/{org}/applications/{app}/credentials/{name}.
func (d *Door) HandleCredential(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	p, ok := d.enter(w, r, opStoreKey, name)
	if !ok {
		return
	}
	if !p.owns(name) {
		d.refuse(w, r, p, opStoreKey, name, http.StatusForbidden, "not-this-products-key",
			"a key of "+p.Name+" is named "+p.Name+" or "+p.Name+"-<word>")
		return
	}
	d.act(w, p, opStoreKey, name, d.credential, confine(r, p, r.Body, map[string]string{
		"org": p.Organization, "app": p.Name, "name": name,
	}, auth.OrgScopedTier))
}

// HandleItem serves
// POST /api/v1/internal/organizations/{org}/products/{product}/items.
// The body is {"blueprint","name","values"}; the answers after the door's own
// refusals are those of POST /catalyst/v1/apps/instances.
func (d *Door) HandleItem(w http.ResponseWriter, r *http.Request) {
	p, ok := d.enter(w, r, opItem, "")
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxItemBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		d.refuse(w, r, p, opItem, "", http.StatusRequestEntityTooLarge, "body-too-large", "an order is at most 256 KiB")
		return
	}
	var it itemRequest
	if err == nil {
		it, err = parseItem(raw)
	}
	if err != nil {
		d.refuse(w, r, p, opItem, "", http.StatusBadRequest, "invalid-body", "the order cannot be read: "+err.Error())
		return
	}
	if err := it.check(p); err != nil {
		d.refuse(w, r, p, opItem, it.Name, http.StatusForbidden, "not-this-products-item", err.Error())
		return
	}
	order, err := it.order(p)
	if err != nil {
		d.refuse(w, r, p, opItem, it.Name, http.StatusBadRequest, "invalid-body", err.Error())
		return
	}
	// The create route asks for tier admin; the Organization of the claims
	// holds it to the product's own.
	next := confine(r, p, io.NopCloser(bytes.NewReader(order)), nil, "admin")
	d.act(w, p, opItem, it.Name, d.item, next.WithContext(typedparams.Judged(next.Context())))
}

// order is the body of the create route for the checked item.
func (it itemRequest) order(p Product) ([]byte, error) {
	raw, err := json.Marshal(it.Values)
	if err != nil {
		return nil, err
	}
	req := instances.CreateInstanceRequest{Blueprint: it.Blueprint, Org: p.Organization, Environment: p.Environment, Name: it.Name}
	if err := json.Unmarshal(raw, &req.Values); err != nil {
		return nil, err
	}
	if it.Values.Backup != nil {
		req.Backing = []instances.BackingSelection{backupBucket}
	}
	return json.Marshal(req)
}

// enter finds the product of the path and checks the token for it. A product
// that is not in the rights file, or not of that Organization, is answered
// like a token that is not good: 401 says nothing of the file.
func (d *Door) enter(w http.ResponseWriter, r *http.Request, op, name string) (Product, bool) {
	if d.rightsErr != nil {
		write(w, http.StatusServiceUnavailable, "product-rights-misconfigured", "the rights of the products cannot be read, so the door serves nobody")
		return Product{}, false
	}
	p, listed := d.rights.product(chi.URLParam(r, "product"))
	token := bearer(r)
	if !listed || p.Organization != chi.URLParam(r, "org") || token == "" {
		d.unauthenticated(w, op)
		return Product{}, false
	}
	user, err := d.review(r.Context(), token, Audience(p.Name))
	if err != nil {
		d.log.Error("product door: the token review did not run", "product", p.Name, "operation", op, "err", err)
		write(w, http.StatusBadGateway, "token-review-failed", "the cluster did not judge the token; send the request again")
		return Product{}, false
	}
	if user != Account {
		d.unauthenticated(w, op)
		return Product{}, false
	}
	return p, true
}

func (d *Door) unauthenticated(w http.ResponseWriter, op string) {
	d.log.Warn("product door: refused a caller without a token for the product", "operation", op)
	write(w, http.StatusUnauthorized, "unauthenticated", "the door takes a token of its own account for the product of the path")
}

// review returns the user name of token when it was made for audience, and ""
// when the cluster does not accept it.
func (d *Door) review(ctx context.Context, token, audience string) (string, error) {
	core, err := d.clients()
	if err != nil {
		return "", err
	}
	user, err := sacaller.ValidateFor(ctx, core, token, audience)
	if errors.Is(err, sacaller.ErrNotReviewed) {
		return "", err
	}
	if err != nil {
		d.log.Warn("product door: the token was refused", "err", err)
		return "", nil
	}
	return user, nil
}

// act records the use, does it and records how it ended.
func (d *Door) act(w http.ResponseWriter, p Product, op, name string, next http.HandlerFunc, r *http.Request) {
	ev := event(p, op, name)
	ev.Phase, ev.Result = audit.PhaseIntent, "ok"
	if err := d.audit.PublishStrict(r.Context(), ev); err != nil {
		d.log.Error("product door: the use could not be recorded, so nothing was done", "product", p.Name, "operation", op, "name", name, "err", err)
		write(w, http.StatusServiceUnavailable, "audit-unavailable", "the use cannot be recorded, so nothing was done; send the request again")
		return
	}
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	next(sw, r)
	ev = event(p, op, name)
	ev.Phase, ev.Result = audit.PhaseResult, "ok"
	if sw.status >= 400 {
		ev.Result = "error"
		if sw.status < 500 {
			ev.Result = "denied"
		}
	}
	ev.Detail += fmt.Sprintf(", status %d", sw.status)
	// The act is done, also when the caller has gone.
	d.audit.Publish(context.WithoutCancel(r.Context()), ev)
}

// refuse answers a caller that is the door but asked for what is not the
// product's, and records it.
func (d *Door) refuse(w http.ResponseWriter, r *http.Request, p Product, op, name string, status int, code, detail string) {
	ev := event(p, op, name)
	ev.Phase, ev.Result = audit.PhaseResult, "denied"
	ev.Detail += ", refused: " + code
	d.audit.Publish(r.Context(), ev)
	d.log.Warn("product door: refused", "product", p.Name, "operation", op, "name", name, "code", code)
	write(w, status, code, detail)
}

// event is the record of one use; it holds no value of a key or an order.
func event(p Product, op, name string) audit.Event {
	return audit.Event{
		AuditType: AuditType, Actor: Account, TargetApplication: p.Name,
		Detail: fmt.Sprintf("product %s of Organization %s: %s %.80q", p.Name, p.Organization, op, name),
	}
}

// confine is the request as the platform's own handler gets it: claims of the
// door for the product's Organization and tier, the path parameters params, the
// body, and no credential or host of the caller, so that no handler takes the
// token or another Organization from it.
func confine(r *http.Request, p Product, body io.ReadCloser, params map[string]string, tier string) *http.Request {
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, auth.ClaimsKey, &auth.Claims{Sub: Account, Org: p.Organization, Tier: tier})
	out := r.WithContext(ctx)
	out.Header = r.Header.Clone()
	for _, name := range []string{"Authorization", "Cookie", "X-Forwarded-Host", "X-User-Email"} {
		out.Header.Del(name)
	}
	out.Header.Set("X-User-Sub", Account)
	out.Host, out.Body = "", body
	return out
}

func bearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

func write(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}
