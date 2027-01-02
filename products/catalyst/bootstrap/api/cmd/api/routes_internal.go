package main

import (
	"context"
	"crypto/rsa"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sessionkey"
)

// newRecordsMove serves both ends of the move of the released children to a
// replacement parent (internal/lifecycle/records_move.go): the old parent
// signs with its hand-over signer; the replacement parent verifies with the
// public key it was born with, its parent's, read from the file the
// hand-over reads (handler/auth_handover.go), and knows its own FQDN as the
// record import does.
func newRecordsMove(log *slog.Logger, h *handler.Handler) *lifecycle.RecordsMove {
	return &lifecycle.RecordsMove{
		Store: handler.Custody(h),
		Log:   log,
		Sign: func(c jwt.Claims) (string, error) {
			s := h.GetHandoverSigner()
			if s == nil {
				return "", lifecycle.ErrNoSigner
			}
			return s.SignCustomClaims(c)
		},
		OwnFQDN:   ownFQDN,
		ParentKey: parentKey,
	}
}

// newParentCalls verifies the calls the parent makes at hand-over
// (internal/parentcall) with the same name and the same key, until the release.
func newParentCalls(d routeDeps) parentcall.Verifier {
	return parentcall.Verifier{OwnFQDN: ownFQDN, ParentKey: parentKey, Gate: d.parentGate, Log: d.log}
}

// onSovereign puts check in front of a route on a Sovereign only. On a parent,
// which has no SOVEREIGN_FQDN, the route's handler does its own check.
func onSovereign(check func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		checked := check(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) == "" {
				next.ServeHTTP(w, r)
				return
			}
			checked.ServeHTTP(w, r)
		})
	}
}

// childRegions lets a Sovereign that is itself a parent take the calls of its
// children's regions on a route its own parent calls too. In mode mothership a
// request whose bearer token is no JWT reaches the handler marked, and the
// handler compares the token with the one of the record the call names
// (internal/deploymentbearer: hexadecimal, never a dot). Every other request
// goes to parent.
func childRegions(isMothership func() bool, parent func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fromParent := parent(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := deploymentbearer.Token(r.Header.Get("Authorization"))
			if token != "" && !strings.Contains(token, ".") && isMothership() {
				next.ServeHTTP(w, kubeconfigroute.AsChildRegion(r))
				return
			}
			fromParent.ServeHTTP(w, r)
		})
	}
}

// ownFQDN is the name this Sovereign was born with.
func ownFQDN() string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_OTECH_FQDN")); v != "" {
		return v
	}
	return os.Getenv("SOVEREIGN_FQDN")
}

// parentKey reads the parent's public key from the file the sign-in hand-over
// reads (handler/auth_handover.go).
func parentKey() (*rsa.PublicKey, error) {
	path := os.Getenv("CATALYST_HANDOVER_JWT_PUBLIC_PATH")
	if path == "" {
		path = os.Getenv("CATALYST_HANDOVER_JWT_PUBLIC_KEY_PATH")
	}
	if path == "" {
		path = handler.DefaultHandoverJWTPublicKeyPath
	}
	return lifecycle.ParentKeyAt(path)
}

func registerPublicInternal(r chi.Router, d routeDeps) {
	h := d.h
	// /api/v1/internal/deployments/import — Sovereign-side receiver for
	// the full deployment record POSTed by the contabo mother at
	// handover time. Mother's fireHandover() ships the record here after
	// the JWT mint completes; child persists it locally so the child's
	// own /api/v1/deployments/{id}/* endpoints answer byte-byte-identical
	// to the mother's view. Closes the data half of the mother→child
	// contract (PR #976 closed the URL routing half).
	//
	// Outside RequireSession: cross-cluster ingress at handover happens
	// before any operator session exists on the child. The caller proves
	// itself with a token the parent signed for this Sovereign and this
	// route (internal/parentcall); the handler then rejects a record that
	// names another FQDN.
	r.Group(func(r chi.Router) {
		r.Use(newParentCalls(d).Only(parentcall.DeploymentsImport))
		r.Post("/api/v1/internal/deployments/import", h.HandleDeploymentImport)
	})

	// The replacement parent takes the tombstones of the old parent's
	// released children (internal/lifecycle/records_move.go): outside the
	// session, as the import above, and only in mothership mode. The bundle
	// must carry the signature of the key this Sovereign was born with, its
	// parent's; a record that is not a tombstone, or names this Sovereign,
	// refuses the whole bundle.
	r.With(d.self.MothershipOnly).Post(lifecycle.ImportReleasedPath, newRecordsMove(d.log, h).Import)

	// /api/v1/internal/jobs/import — Sovereign-side receiver for the
	// mother's handover jobs snapshot (Refs #3263 #3277). The chroot's
	// jobs store is seeded only by its own bootstrap watch (region-a);
	// the secondary regions' install rows live solely in the mothership
	// store, so the chroot /jobs page showed half the regions until the
	// mother started shipping its rows here at handover. Same auth model
	// as /api/v1/internal/deployments/import: a token the parent signed for
	// this Sovereign and this route, then the FQDN match and the safe-id
	// regex on deploymentId in the handler.
	// Idempotent: jobs.Store.ImportSnapshot never regresses a terminal
	// row and preserves the chroot's own region-a rows.
	r.Group(func(r chi.Router) {
		r.Use(newParentCalls(d).Only(parentcall.JobsImport))
		r.Post("/api/v1/internal/jobs/import", h.HandleJobsImport)
	})

	// In-cluster Self-Sovereignty Cutover trigger (issue #935 Bug 2).
	// The bp-self-sovereign-cutover chart's auto-trigger Helm
	// post-install Job (templates/10-auto-trigger-job.yaml, added in
	// chart 0.1.16 per issue #933) hits this endpoint to fire the
	// cutover automatically — there is no human session, no browser
	// cookie. The Job authenticates via its projected ServiceAccount
	// token (Authorization: Bearer <SA token bytes>) and the handler
	// validates the token via the apiserver's TokenReview API + checks
	// the resolved username matches the canonical
	// `bp-self-sovereign-cutover-runner` SA the chart authored for this
	// purpose. Same blast radius as the chart's RBAC, expressed at the
	// HTTP edge instead of only at the K8s API edge.
	//
	// MUST live outside RequireSession because the in-cluster Job has
	// no `catalyst_session` cookie. The session-cookie group below
	// rejects every Job request with 401 `unauthenticated`, which is
	// what was hanging cutover on otech113 2026-05-05 (issue #935).
	r.Post("/api/v1/internal/cutover/trigger", h.HandleCutoverInternalTrigger)
	// The storefront's order (CTL-205): the provisioning service creates the
	// Organization of an order here, authenticated like the cutover trigger
	// above (TokenReview + an allow-list naming its ServiceAccount). The route
	// commits the Organization's file with the order's commerce block, once
	// per order, and the files of the plan's initial Applications.
	r.Post("/api/v1/internal/organizations", d.orgIntake.HandleCreate)
	// CTL-207: the day-2 install and uninstall of one product of an Organization.
	r.Post("/api/v1/internal/organizations/{id}/applications", d.orgIntake.HandleApplications)
	r.Delete("/api/v1/internal/organizations/{id}/applications/{product}", d.orgIntake.HandleApplications)
	// ACC-630: a person of the Team page enters the Organization's record, or
	// leaves it; for the organizations service alone.
	r.Post("/api/v1/internal/organizations/{id}/members", d.orgIntake.HandleSetMember)
	r.Post("/api/v1/internal/organizations/{id}/members/remove", d.orgIntake.HandleRemoveMember)
	// ACC-666: an invitation has a last day. The record names it to the Team
	// page, and the first sign-in of the invited person accepts it.
	r.Get("/api/v1/internal/organizations/{id}/members", d.orgIntake.HandleListMembers)
	r.Get("/api/v1/internal/organizations/{id}/environments", d.orgIntake.HandleListEnvironments)
	r.Post("/api/v1/internal/organizations/{id}/members/accept", d.orgIntake.HandleAcceptMember)
	// CTL-207: the deletion of an Organization when its tenant is deleted.
	r.Delete("/api/v1/internal/organizations/{id}", d.orgIntake.HandleDelete)
	// ACC-650: whether an Organization already holds a name, asked before a
	// new order takes it. Answers yes or no, nothing about the record.
	r.Get("/api/v1/internal/organizations/{id}", d.orgIntake.HandleExists)
	// BSS-620: a settled order changed the purchase of an Organization that exists.
	r.Put("/api/v1/internal/organizations/{id}/order", d.orgIntake.HandleOrder)
	// Billing enforcement from the chargeback application (products/
	// chargeback DESIGN.md §9.6, EPIC #6867) arrives as events only
	// (CTL-195, BSS-112): suspend, resume, overage-stop and overage-resume
	// are entitlement.decision.v1 events on the bus, which this consumer
	// commits to the Organization's file (intent.ApplyEntitlementDecision)
	// with the trailer Decision-Id. No HTTP route of chargeback's remains.
	// Registering the internal routes starts the consumer for the life of
	// the process, as registerPublicCommerce starts the offer consumer:
	// main() may not grow.
	startEntitlementConsumer(context.Background(), d.log, os.Getenv, h.AuditBus())
	// The state stream of one Organization (CTL-710): the Organization
	// gateway, once it has checked that its User is a member, reads here the
	// changes of the Organization and of its namespace, authenticated like
	// the routes above (TokenReview + an allow-list naming its
	// ServiceAccount), and passes them to the console and the storefront.
	r.Get("/api/v1/internal/organizations/{id}/stream", d.orgStream.HandleStream)
	// The mail records of the Sovereign's own domain (SVC-623). The setup Job
	// of the mail server reads here whether SPF, DKIM and DMARC are published;
	// its ServiceAccount is the only caller.
	r.Get("/api/v1/internal/mail-domain/records-status", ownMailStatus.HandleStatus)
	// The storefront's sign-in codes (ADR-0056): its sign-in service hands a
	// code over here, authenticated like the routes above, and the
	// sender of the console's codes sends it.
	r.Post("/api/v1/internal/sign-in-codes", d.signInRelay.HandleCode)
	// Agent tokens (docs/contracts/model-contract.md section 2.2). A
	// workload named in CATALYST_AGENT_TOKEN_CALLERS presents its projected
	// ServiceAccount token, judged by a TokenReview like the routes above,
	// and gets a short-lived token for one agent of one Organization.
	r.Post("/api/v1/internal/agent-tokens", d.tokens.HandleIssue)
	// The products' door (internal/productdoor, SEC-635). Its own
	// ServiceAccount presents a token made for one product and does two
	// things for that product and no third: it stores a key the product
	// names, and it orders an item of the product. Under the
	// /api/v1/internal/organizations prefix, which the public gateway blocks.
	r.Put("/api/v1/internal/organizations/{org}/products/{product}/credentials/{name}", d.door.HandleCredential)
	r.Post("/api/v1/internal/organizations/{org}/products/{product}/items", d.door.HandleItem)
	// The cutover step parent-release renews the key that signs the sessions
	// of this Sovereign (internal/sessionkey), authenticated like the routes
	// above: a TokenReview of its ServiceAccount token.
	r.Post("/api/v1/internal/session-key/renew", sessionkey.New(h.GetHandoverSigner(), jobauth.InCluster, patchHandoverSecret, h.GetAuthConfig, d.log).HandleRenew)
	// The same step moves this Sovereign to its own login of each further
	// region (internal/crossregion/logins.go), with the same check.
	r.Post("/api/v1/internal/region-logins/renew", (&crossregion.LoginRoute{Kept: handler.RegionLogins(h), Clients: jobauth.InCluster, Log: d.log}).HandleRenew)
}
