// Package handler — org_users.go: Organization-tier user CRUD endpoints owned
// by the unified-rbac slice of catalyst-api (issue #802).
//
// These endpoints are the back end for the Organization-admin pages of the
// Sovereign Console SPA. Per [Q-mine-1] / [B] of #795 the unified-rbac
// service in the OTECH control plane is the only component that fires
// the ADR-0003 user-create hook. Until unified-rbac is split out as its
// own deployable unit, catalyst-api is its host process — same trust
// boundary, same Pod ServiceAccount, same RBAC.
//
// HTTP surface:
//
//	POST   /api/v1/org/users         — fire the ADR-0003 hook
//	GET    /api/v1/org/users         — list users in the calling tenant
//	DELETE /api/v1/org/users/{uuid}  — inverse rollback
//
// Tenant scoping: every request must carry a tenant context. In
// production the SPA sends `X-Tenant-Host: <window.location.host>`; the
// handler resolves that header against the same tenant registry the
// public /tenant/discover endpoint serves. The session middleware
// (auth.RequireSession) guarantees the caller is authenticated; a
// future enhancement will additionally verify the JWT realm claim
// matches the registry record (the OIDC token IS the Organization realm
// proof; until that wiring is plumbed end-to-end the host-header
// suffices and is preserved in the audit log).
//
// ADR-0003 contract:
//
//	step 1 — Keycloak admin API user create  (idempotent on 409)
//	then   — the org.user.events "created" event (ADR-0003 §3.6)
//
// The hook issues no per-user LLM gateway key and writes no per-user
// key Secret: the gateway user create and the key Secret apply that
// used to follow step 1 are removed. The state machine is persisted in
// store.UserProvisionStore; the synchronous handler returns 202
// Accepted with the resulting state.
//
// For tests (and for environments without Keycloak wired), the handler
// is fully exercisable in synchronous mode against fake clients — see
// org_users_test.go.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// OrgKeycloakClient is the contract org_users.go uses to fire ADR-0003
// step 1. The catalyst-api's existing internal/keycloak.Client
// implements a richer surface than this; the narrow interface here
// gives tests a simple stub seam.
type OrgKeycloakClient interface {
	// EnsureOrgUser creates (or finds) the user in the Organization vcluster
	// realm and returns the Keycloak user id; it never returns an empty
	// id without an error (the hook fails the record when it does). emailVerified=true is
	// implied for Organization-admin-created users — the password reset / first
	// login flow is owned by the welcome email subscriber on
	// org.user.events (ADR-0003 §3.6).
	EnsureOrgUser(ctx context.Context, realmAdminURL, realmName, email, orgUserUUID, orgTenantID string) (string, error)
}

// OrgEventEmitter publishes ADR-0003 §3.6 NATS events
// (`org.user.events`). Nil-tolerant — when nil the publish is a
// no-op. The catalyst-api wires a real producer in main.go when the
// NATS broker URL is configured.
type OrgEventEmitter interface {
	EmitOrgUserCreated(ctx context.Context, rec store.UserProvisionRecord) error
	EmitOrgUserDeleted(ctx context.Context, rec store.UserProvisionRecord) error
}

// OrgDeps bundles the dependencies the Organization user handlers need. Wired
// at startup; nil values turn the corresponding endpoint into a 503.
type OrgDeps struct {
	UserProvisionStore *store.UserProvisionStore
	KeycloakClient     OrgKeycloakClient
	Events             OrgEventEmitter
}

// SetOrgDeps wires the Organization-tier dependencies. Called by main.go at
// startup; tests pass a struct with stub clients.
func (h *Handler) SetOrgDeps(deps OrgDeps) { h.orgDeps = deps }

// ResolveOrganization locates the TenantRegistration for the request. Order:
//
//  1. X-Tenant-Host header (sent by the SPA bootstrap)
//  2. tenant query param (escape hatch for curl/operator tooling)
//
// Returns 400 if no tenant context is supplied; 404 if the host is
// unknown; 422 if the resolved tenant is not Organization-tier (otech-tier
// admins use the existing UserAccess CRD surface).
func (h *Handler) ResolveOrganization(w http.ResponseWriter, r *http.Request) (store.TenantRegistration, bool) {
	// A session of no Organization names one here in a header. Only a
	// sovereign-admin may name any; on an Organization's host, where
	// OrgScopeGuard has checked the person, it may name that one (below).
	claims := auth.ClaimsFromContext(r.Context())
	hostScope, onOrgHost := h.resolveOrgScope(r)
	mustMatchHost := claims != nil && !claimsAreOrgScoped(claims) && !orgaccess.IsSovereignAdmin(claims)
	if mustMatchHost && !onOrgHost {
		writeSovereignAdminRequired(w)
		return store.TenantRegistration{}, false
	}
	if h.tenants == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "tenant-registry-unavailable",
		})
		return store.TenantRegistration{}, false
	}
	host := strings.TrimSpace(r.Header.Get("X-Tenant-Host"))
	if host == "" {
		host = strings.TrimSpace(r.URL.Query().Get("tenant"))
	}
	if host == "" {
		writeBadRequest(w, "tenant-required",
			"missing tenant context: set X-Tenant-Host header or ?tenant= query param")
		return store.TenantRegistration{}, false
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	t, ok := h.tenants.Get(host)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":  "tenant-not-registered",
			"detail": "no tenant registered for host " + host,
		})
		return store.TenantRegistration{}, false
	}
	if t.TenantKind != store.TenantKindOrg {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "tenant-not-org",
			"detail": "endpoint is restricted to tenant_kind=org; got " + string(t.TenantKind),
		})
		return store.TenantRegistration{}, false
	}
	// #4110 — cross-org binding. An Org-scoped customer session may only
	// resolve to its OWN Organization. X-Tenant-Host is a client-supplied
	// header; a malicious customer could forge a sibling org's host to read
	// another Organization's users/roles. Bind the resolved tenant to the
	// session's `org` claim (stamped from the request host at PIN-verify,
	// which the customer cannot forge). A sovereign-admin's session has no
	// org claim and may operate any Organization.
	//
	// FAIL CLOSED (#5516). This check used to read
	// `sessionOrg != "" && resolvedSlug != "" && sessionOrg != resolvedSlug`,
	// so BOTH empty cases fell through as "no mismatch" — an absent value
	// silently read as an absent constraint, which is the identical defect
	// class that cost this chain a week under a different name (a missing
	// `deployment_id` claim reading as "no deployment"). The two holes were
	// real, not theoretical: `orgSlugFromHost` returns "" for any registered
	// tenant host that is not `<service>.<slug>.<zone>`, and an Org-scoped
	// session (tier=org-admin) with an empty `org` claim skipped the binding
	// entirely. Either one let an Org session resolve — and, via
	// HandleOrgApplicationInstall, WRITE an Application CR into — a sibling
	// Organization's namespace.
	//
	// The bound identity is now computed EXACTLY as resolveOrgScope computes
	// the claim it is compared against (slug-from-host, falling back to the
	// tenant id), so the producer of the claim and this consumer of it can
	// never disagree about what the Org is called.
	if mustMatchHost && hostScope.TenantID != t.TenantID {
		writeSovereignAdminRequired(w)
		return store.TenantRegistration{}, false
	}
	if claimsAreOrgScoped(claims) {
		sessionOrg := strings.ToLower(strings.TrimSpace(claims.Org))
		boundOrg := strings.ToLower(strings.TrimSpace(orgSlugFromHost(host)))
		if boundOrg == "" {
			// Same fallback resolveOrgScope uses when the host shape carries
			// no slug — that IS the value stamped into the session's claim.
			boundOrg = strings.ToLower(strings.TrimSpace(t.TenantID))
		}
		if sessionOrg == "" || boundOrg == "" || sessionOrg != boundOrg {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error":  "org-scope-mismatch",
				"detail": "this Organization session may only access its own Organization",
			})
			return store.TenantRegistration{}, false
		}
	}
	return t, true
}

/* ── wire shapes ─────────────────────────────────────────────────── */

type orgUserCreateRequest struct {
	Email string `json:"email"`
	// Roles maps an app slug → role short-form. Application slugs are
	// "wordpress", "openclaw", "stalwart", "rbac" by default; the
	// canonical list is owned by the SPA's RolesPage. Per ADR-0003 the
	// hook persists role assignments as Keycloak group memberships;
	// the unified-rbac UI's RolesPage is the canonical mapping editor.
	Roles map[string]string `json:"roles,omitempty"`
}

type orgUserResponse struct {
	UUID      string                   `json:"uuid"`
	Email     string                   `json:"email"`
	State     store.UserProvisionState `json:"state"`
	KCUserID  string                   `json:"kc_user_id,omitempty"`
	LastError string                   `json:"last_error,omitempty"`
	CreatedAt time.Time                `json:"created_at"`
	UpdatedAt time.Time                `json:"updated_at"`
	Steps     orgUserSteps             `json:"steps"`
}

// orgUserSteps surfaces the hook's state to the SPA so it can render a
// progress indicator. KC is "pending"|"done"|"failed".
type orgUserSteps struct {
	KC string `json:"kc"`
}

// recordToResponse maps a persisted record to the wire shape. The
// Keycloak step is read from the record's Keycloak user id, not from
// the state name, so a record persisted by an earlier build in one of
// the removed gateway-key states still reports its Keycloak user.
func recordToResponse(rec store.UserProvisionRecord) orgUserResponse {
	steps := orgUserSteps{KC: "pending"}
	switch {
	case rec.State == store.UPSDeleted:
		// A deleted user reports no completed step.
	case rec.KCUserID != "":
		steps.KC = "done"
	case rec.State == store.UPSFailed:
		steps.KC = "failed"
	}
	return orgUserResponse{
		UUID:      rec.OrgUserUUID,
		Email:     rec.Email,
		State:     rec.State,
		KCUserID:  rec.KCUserID,
		LastError: rec.LastError,
		CreatedAt: rec.CreatedAt,
		UpdatedAt: rec.UpdatedAt,
		Steps:     steps,
	}
}

/* ── HTTP handlers ───────────────────────────────────────────────── */

// HandleCreateOrgUser — POST /api/v1/org/users.
//
// Fires the ADR-0003 hook synchronously (the catalyst-api pod is
// already in the OTECH control plane and Keycloak is reachable
// in-cluster, so the typical happy-path latency is sub-second).
// Returns 202 with the current state — the response shape always
// includes the steps progress so the SPA can render it even if the
// step failed.
func (h *Handler) HandleCreateOrgUser(w http.ResponseWriter, r *http.Request) {
	tenant, ok := h.ResolveOrganization(w, r)
	if !ok {
		return
	}
	if h.orgDeps.UserProvisionStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "user-provision-store-unavailable",
		})
		return
	}

	var body orgUserCreateRequest
	if !decodeMutationBody(w, r, &body) {
		return
	}
	email := strings.TrimSpace(body.Email)
	if email == "" {
		writeBadRequest(w, "email-required", "email is required")
		return
	}
	if !strings.Contains(email, "@") {
		writeBadRequest(w, "email-invalid", "email must contain @")
		return
	}

	orgUserUUID := uuid.New().String()
	rec := store.UserProvisionRecord{
		OrgUserUUID:    orgUserUUID,
		OrganizationID: tenant.TenantID,
		Email:          email,
		State:          store.UPSPending,
	}
	if err := h.orgDeps.UserProvisionStore.Put(rec); err != nil {
		h.log.Error("org-users: persist pending failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "persist-failed",
			"detail": err.Error(),
		})
		return
	}

	final, err := h.runOrgUserHook(r.Context(), tenant, rec)
	if err != nil {
		h.log.Warn("org-users: hook failed (partial state persisted)",
			"uuid", orgUserUUID,
			"tenant", tenant.TenantID,
			"err", err,
		)
		// Hook errors are surfaced via the steps[] field in the response
		// body, NOT as a 5xx — the SPA wants to render the partial state.
	}
	writeJSON(w, http.StatusAccepted, recordToResponse(final))
}

// HandleListOrgUsers — GET /api/v1/org/users.
//
// owners are the people the Organization's own record lists, with their role;
// items are the people added through the user routes.
func (h *Handler) HandleListOrgUsers(w http.ResponseWriter, r *http.Request) {
	tenant, ok := h.ResolveOrganization(w, r)
	if !ok {
		return
	}
	owners, err := orgAccess(h).OwnersOf(r.Context(), orgaccess.Scope{
		Org: orgSlugFromHost(tenant.Host), TenantID: tenant.TenantID, Namespace: tenant.OrganizationNamespace,
	})
	if err != nil {
		h.log.Error("org-users: the Organization's owners could not be read", "tenant", tenant.TenantID, "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "org-membership-unavailable",
			"detail": "the people of this Organization could not be read; try again",
		})
		return
	}
	if owners == nil {
		owners = []orgroster.Person{}
	}
	if h.orgDeps.UserProvisionStore == nil {
		writeJSON(w, http.StatusOK, map[string]any{"owners": owners, "items": []orgUserResponse{}})
		return
	}
	rows := h.orgDeps.UserProvisionStore.List(tenant.TenantID)
	out := make([]orgUserResponse, 0, len(rows))
	for _, rec := range rows {
		out = append(out, recordToResponse(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"owners": owners, "items": out})
}

// HandleDeleteOrgUser — DELETE /api/v1/org/users/{uuid}.
//
// Ends every session of the person (503 and nothing changed when it cannot),
// marks the record `state=deleted` (the row stays as an audit trail) and
// emits the "deleted" event when an emitter is wired. Nothing deletes or
// disables the Keycloak user, and no reconciler retries anything. Returns
// 204 on success, 404 if the uuid is unknown.
func (h *Handler) HandleDeleteOrgUser(w http.ResponseWriter, r *http.Request) {
	tenant, ok := h.ResolveOrganization(w, r)
	if !ok {
		return
	}
	if h.orgDeps.UserProvisionStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "user-provision-store-unavailable",
		})
		return
	}

	uuidStr := chi.URLParam(r, "uuid")
	rec, ok := h.orgDeps.UserProvisionStore.Get(tenant.TenantID, uuidStr)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "user-not-found",
		})
		return
	}

	// The Keycloak user delete is not done on the synchronous path: we
	// record the deletion intent and emit the event so subscribers
	// (billing, audit) can de-provision.
	if err := h.authConfig.EndPerson(r.Context(), rec.Email); err != nil {
		h.log.Error("org user delete: the person's sessions were not ended", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session-check-unavailable"})
		return
	}
	rec.State = store.UPSDeleted
	rec.UpdatedAt = time.Now().UTC()
	_ = h.orgDeps.UserProvisionStore.Put(rec)

	if h.orgDeps.Events != nil {
		_ = h.orgDeps.Events.EmitOrgUserDeleted(r.Context(), rec)
	}

	w.WriteHeader(http.StatusNoContent)
}

/* ── orchestration ──────────────────────────────────────────────── */

// runOrgUserHook fires the ADR-0003 hook against the supplied
// dependencies: the Keycloak user create, then the org.user.events
// "created" event. It acts only on a `pending` record, so a
// re-invocation on a record past that state does nothing. Returns the
// final persisted record + any terminal error.
func (h *Handler) runOrgUserHook(ctx context.Context, tenant store.TenantRegistration, rec store.UserProvisionRecord) (store.UserProvisionRecord, error) {
	deps := h.orgDeps
	st := deps.UserProvisionStore
	if st == nil {
		return rec, errors.New("user-provision store not wired")
	}

	persist := func(updated store.UserProvisionRecord) {
		if err := st.Put(updated); err != nil {
			h.log.Warn("org-users: persist failed during hook", "err", err)
		}
	}

	// Step 1 — Keycloak admin API user create.
	if rec.State == store.UPSPending {
		if deps.KeycloakClient == nil {
			rec.State = store.UPSFailed
			rec.LastError = "kc_create:terminal:keycloak client not wired"
			persist(rec)
			return rec, errors.New("keycloak client not wired")
		}
		kcID, err := deps.KeycloakClient.EnsureOrgUser(
			ctx, tenant.OrgKeycloakAdminURL, tenant.OrgKeycloakRealmName,
			rec.Email, rec.OrgUserUUID, tenant.TenantID,
		)
		if err == nil && strings.TrimSpace(kcID) == "" {
			err = errKeycloakNoUserID
		}
		// A record is done only with the Keycloak user it was made for:
		// an answer without the user's id fails the record.
		if errors.Is(err, errKeycloakNoUserID) {
			rec.State = store.UPSFailed
			rec.LastError = "kc_create:terminal:" + err.Error()
			persist(rec)
			return rec, fmt.Errorf("kc_create: %w", err)
		}
		if err != nil {
			rec.LastError = "kc_create:transient:" + truncate(err.Error(), 256)
			rec.RetryCount++
			persist(rec)
			return rec, fmt.Errorf("kc_create: %w", err)
		}
		rec.KCUserID = kcID
		rec.State = store.UPSDone
		rec.LastError = ""
		persist(rec)

		// ADR-0003 §3.6 NATS event emission.
		if deps.Events != nil {
			if err := deps.Events.EmitOrgUserCreated(ctx, rec); err != nil {
				h.log.Warn("org-users: nats emit failed", "err", err)
			}
		}
	}

	if rec.State == store.UPSFailed {
		return rec, errors.New(rec.LastError)
	}
	return rec, nil
}

func boolPtr(b bool) *bool { return &b }

// truncate caps a string at n bytes — used to keep the persisted
// last_error column bounded.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// OrgKeycloakDirectClient is the production OrgKeycloakClient
// implementation. It hits the Organization vcluster Keycloak admin API
// directly. To keep the surface in this file small (and avoid
// duplicating internal/keycloak), we shell out to a per-call HTTP
// flow that mirrors ADR-0003 §3.1 verbatim. SA token retrieval reuses
// the existing internal/keycloak.Client when available; otherwise the
// client expects a bearer token to be supplied per-call.
//
// The default implementation here is intentionally minimal — the
// catalyst-api's main.go can replace it with a fuller client when
// wiring the Organization realm SA credentials.
type OrgKeycloakDirectClient struct {
	// SAToken is the long-lived service-account token. In production
	// this comes from the bp-keycloak ExternalSecret pipeline; in
	// tests, supply an empty string and the client is unusable (and
	// the handler 503s gracefully).
	SAToken    string
	HTTPClient *http.Client
}

// errKeycloakNoUserID is the error when the identity service answers a
// user create (201) or its 409 lookup without the user's id: EnsureOrgUser
// never returns an empty id without an error.
var errKeycloakNoUserID = errors.New("the identity service answered without the user's id")

// EnsureOrgUser implements OrgKeycloakClient. POST
// {realmAdminURL}/admin/realms/{realmName}/users with the body shape
// ADR-0003 §3.1 specifies. On 409 falls back to the documented GET +
// id capture.
func (c OrgKeycloakDirectClient) EnsureOrgUser(ctx context.Context, realmAdminURL, realmName, email, orgUserUUID, orgTenantID string) (string, error) {
	if strings.TrimSpace(realmAdminURL) == "" || strings.TrimSpace(realmName) == "" {
		return "", errors.New("keycloak: realm config missing")
	}
	if strings.TrimSpace(c.SAToken) == "" {
		return "", errors.New("keycloak: SA token not wired")
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	body := map[string]any{
		"username":      email,
		"email":         email,
		"emailVerified": true,
		"enabled":       true,
		"attributes": map[string]any{
			"org_tenant_id": []string{orgTenantID},
			"org_user_uuid": []string{orgUserUUID},
		},
		"groups": []string{"org-users"},
	}
	bs, _ := json.Marshal(body)
	url := strings.TrimRight(realmAdminURL, "/") + "/admin/realms/" + realmName + "/users"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(bs)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.SAToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Idempotency-Key", orgUserUUID)
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak POST users: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		// Capture user id from Location header.
		loc := resp.Header.Get("Location")
		id := strings.TrimSpace(loc[strings.LastIndex(loc, "/")+1:])
		if id == "" {
			return "", errKeycloakNoUserID
		}
		return id, nil
	case http.StatusConflict:
		// Idempotent recovery: GET ?username=email&exact=true.
		q := url + "?username=" + email + "&exact=true"
		greq, _ := http.NewRequestWithContext(ctx, http.MethodGet, q, nil)
		greq.Header.Set("Authorization", "Bearer "+c.SAToken)
		gresp, err := hc.Do(greq)
		if err != nil {
			return "", err
		}
		defer gresp.Body.Close()
		var users []struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(gresp.Body).Decode(&users)
		if len(users) == 0 {
			return "", errors.New("keycloak: 409 but lookup empty")
		}
		if strings.TrimSpace(users[0].ID) == "" {
			return "", errKeycloakNoUserID
		}
		return users[0].ID, nil
	default:
		return "", fmt.Errorf("keycloak: POST users HTTP %d", resp.StatusCode)
	}
}
