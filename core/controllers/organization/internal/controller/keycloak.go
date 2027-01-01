// keycloak.go — minimal Keycloak Admin API client for the
// organization-controller. Mirrors the canonical seam in
// products/catalyst/bootstrap/api/internal/keycloak/{client,admin_groups}.go
// (slices D1a/D1c) with one operation: EnsureGroup.
//
// We do NOT take a Go-module dependency on the catalyst-api package
// because:
//
//   1. catalyst-api is on go 1.26 (toolchain auto-resolved); this binary
//      is on go 1.23 to align with the production controller-runtime
//      base toolchain.
//   2. Cross-module imports between products/ and core/ violate the
//      module-isolation pattern the rest of core/ follows.
//   3. The seam map (01-canonical-seams.md) lists the catalyst-api
//      keycloak package as an extension target — but only for callers
//      INSIDE catalyst-api. Out-of-process callers re-implement the
//      narrow surface they need, like organization-controller does
//      here. This is the same idiom used in core/cmd/cert-manager-
//      dynadot-webhook/ which doesn't import catalyst-api either.
//
// If a third controller needs the same surface, the C5 (useraccess)
// implementer can extract this file to core/pkg/keycloak-client/
// without changing the public API.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// KeycloakClient is the surface organization-controller depends on. The
// interface form keeps the reconciler unit-testable with a fake — see
// controller_test.go.
//
// Slice F2 (#1098) added the IdentityProvider methods so the reconciler
// can wire per-Org Azure-SSO / Okta / generic-OIDC federation into the
// per-Sovereign Keycloak realm. The IdP surface mirrors the F1
// admin_idp.go shape in catalyst-api but on a narrower types-only
// boundary so this controller does NOT take a Go-module dependency on
// catalyst-api (per the file-doc justification above + the Group C
// pattern).
type KeycloakClient interface {
	// EnsureGroup find-or-creates a group at /<slug> with the given
	// attributes. Returns (uuid, path, error).
	EnsureGroup(ctx context.Context, path string, attrs map[string][]string) (uuid string, kcPath string, realm string, err error)

	// EnsureGroupMembers makes the members of the group exactly the people
	// with these e-mail addresses, creating an account where there is none.
	// Every account is judged, also after one was refused: the refusals come
	// back joined, each an *accountError.
	EnsureGroupMembers(ctx context.Context, groupID string, emails []string) error

	// GroupMembers returns every member of the group with the subject of
	// the person's sign-in.
	GroupMembers(ctx context.Context, groupID string) ([]GroupMember, error)

	// EnsureIdentityProvider find-or-creates a realm IdP, replacing
	// the representation when drift is detected. Idempotent on
	// re-runs of equal desired state.
	EnsureIdentityProvider(ctx context.Context, idp KCIdentityProvider) error

	// EnsureIdentityProviderMapper find-or-creates a claim mapper on
	// the named IdP. Idempotent on re-runs of equal desired state.
	EnsureIdentityProviderMapper(ctx context.Context, alias string, mapper KCIdentityProviderMapper) error

	// DeleteIdentityProvider removes the realm IdP by alias. The
	// reconciler calls this best-effort when the Org drops its
	// federation config — absent-as-success is the contract.
	DeleteIdentityProvider(ctx context.Context, alias string) error

	// RegisterOrgConsoleRedirectURI appends the CONCRETE per-Org console
	// callback `https://console.<slug>.<poolTLD>/*` (+ the matching web
	// origin `https://console.<slug>.<poolTLD>`) to the sovereign realm's
	// `catalyst-ui` client. Idempotent + dedup: a callback already present
	// makes zero writes.
	//
	// #6509 — this REPLACES the inert mid-host wildcard #6504 emitted into
	// the static realm import (`https://console.*.<pool>/*`). Keycloak 26.3
	// only honors a TRAILING `*` — a `*` in the HOST segment is matched
	// literally, so the wildcard never matched a real per-Org subdomain and
	// every per-Org console login 400'd `invalid_redirect_uri`. Registering
	// each Org's concrete host on reconcile is the only mechanism Keycloak
	// actually honors.
	RegisterOrgConsoleRedirectURI(ctx context.Context, slug, poolTLD string) error

	// DeregisterOrgConsoleRedirectURI removes the concrete per-Org console
	// callback (+ web origin) from the `catalyst-ui` client. The reconciler
	// calls this from the tenant-networking teardown when the Organization
	// is deleted so dead callbacks do not accumulate on the shared client.
	// Absent-as-success (a missing callback / absent client returns nil).
	DeregisterOrgConsoleRedirectURI(ctx context.Context, slug, poolTLD string) error
}

// catalystUIClientID is the OIDC clientId of the public PKCE SPA client the
// per-Org operator console (console.<slug>.<poolTLD>) discovers + redirects
// against in the SOVEREIGN realm. Its redirectUris gate whether Keycloak
// accepts the per-Org console callback (#6509).
const catalystUIClientID = "catalyst-ui"

// orgConsoleRedirectURI builds the CONCRETE per-Org console callback + web
// origin for an Org's console host `console.<slug>.<poolTLD>`. The redirectUri
// carries a TRAILING `/*` (the ONLY wildcard position Keycloak 26.3 honors —
// #6509); the web origin is the bare scheme+host. Shared by the reconciler and
// the register/deregister methods so both sides compute the identical strings.
func orgConsoleRedirectURI(slug, poolTLD string) (redirect, origin string) {
	host := fmt.Sprintf("console.%s.%s", slug, poolTLD)
	return "https://" + host + "/*", "https://" + host
}

// KCIdentityProvider mirrors the F1 catalyst-api IdentityProvider type
// (products/catalyst/bootstrap/api/internal/keycloak/admin_idp.go).
// The duplication is intentional — see file-level doc above.
type KCIdentityProvider struct {
	Alias                     string            `json:"alias"`
	DisplayName               string            `json:"displayName,omitempty"`
	ProviderID                string            `json:"providerId"`
	Enabled                   bool              `json:"enabled"`
	StoreToken                bool              `json:"storeToken"`
	AddReadTokenRoleOnCreate  bool              `json:"addReadTokenRoleOnCreate"`
	LinkOnly                  bool              `json:"linkOnly"`
	FirstBrokerLoginFlowAlias string            `json:"firstBrokerLoginFlowAlias,omitempty"`
	Config                    map[string]string `json:"config,omitempty"`
}

// KCIdentityProviderMapper mirrors the F1 catalyst-api
// IdentityProviderMapper type.
type KCIdentityProviderMapper struct {
	ID                     string            `json:"id,omitempty"`
	Name                   string            `json:"name"`
	IdentityProviderAlias  string            `json:"identityProviderAlias"`
	IdentityProviderMapper string            `json:"identityProviderMapper"`
	Config                 map[string]string `json:"config,omitempty"`
}

// LiveKeycloak is the production KeycloakClient — wraps the Keycloak
// Admin REST API.
type LiveKeycloak struct {
	addr  string
	realm string
	saID  string
	saSec string
	// secretFile, when set, holds the client secret instead of saSec. It is read
	// at each sign-in, so a rotated secret is taken up without a restart.
	secretFile string
	http       *http.Client
}

// NewLiveKeycloak constructs a LiveKeycloak.
func NewLiveKeycloak(addr, realm, saClientID, saClientSecret string) *LiveKeycloak {
	return &LiveKeycloak{
		addr:  strings.TrimRight(addr, "/"),
		realm: realm,
		saID:  saClientID,
		saSec: saClientSecret,
		http:  &http.Client{Timeout: 30 * time.Second},
	}
}

// errGroupAlreadyExists is the internal sentinel for the EnsureGroup
// 409 race path.
var errGroupAlreadyExists = errors.New("keycloak: group already exists")

// errClientNotFound marks a client the realm does not hold (yet): the identity
// step reports it as IdentityReady=False, reason ClientNotFound.
var errClientNotFound = errors.New("the realm holds no such client")

// tokenErrorCodes are the error codes a token endpoint answers with (RFC 6749
// section 5.2): the one part of a refused token request an error repeats.
var tokenErrorCodes = map[string]bool{"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true}

// kcGroup is the slice of GroupRepresentation fields we care about.
type kcGroup struct {
	ID         string              `json:"id,omitempty"`
	Name       string              `json:"name"`
	Path       string              `json:"path,omitempty"`
	Attributes map[string][]string `json:"attributes,omitempty"`
}

// serviceAccountToken issues a fresh client-credentials token. We do
// NOT cache here — the controller reconciler is low-frequency
// (per-Org events) and a fresh token per reconcile is well under
// Keycloak's rate-limit budget. Slice D1c's higher-volume callers in
// catalyst-api cache the token.
func (k *LiveKeycloak) serviceAccountToken(ctx context.Context) (string, error) {
	secret := k.saSec
	if k.secretFile != "" {
		raw, err := os.ReadFile(k.secretFile)
		if err != nil {
			return "", fmt.Errorf("keycloak: the client secret of %s: %w", k.saID, err)
		}
		if secret = strings.TrimSpace(string(raw)); secret == "" {
			return "", fmt.Errorf("keycloak: the client secret of %s: %s is empty", k.saID, k.secretFile)
		}
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", k.saID)
	form.Set("client_secret", secret)

	u := fmt.Sprintf("%s/realms/%s/protocol/openid-connect/token", k.addr, k.realm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := k.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: SA token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		// The answer is not copied into the error: it may repeat the request,
		// and with it the client secret, and the error reaches the log and the
		// Organization's status (CTL-203). Only an error code of RFC 6749
		// section 5.2 is named.
		var refusal struct {
			Code string `json:"error"`
		}
		_ = json.Unmarshal(body, &refusal)
		if !tokenErrorCodes[refusal.Code] {
			refusal.Code = "no error code of RFC 6749"
		}
		return "", fmt.Errorf("keycloak: SA token refused: HTTP %d, %s", resp.StatusCode, refusal.Code)
	}
	var t struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return "", fmt.Errorf("keycloak: decode SA token: %w", err)
	}
	if t.AccessToken == "" {
		return "", errors.New("keycloak: SA token response missing access_token")
	}
	return t.AccessToken, nil
}

// EnsureGroup find-or-creates a top-level group at the given path
// (e.g. "/acme") with the supplied attributes.
func (k *LiveKeycloak) EnsureGroup(ctx context.Context, path string, attrs map[string][]string) (string, string, string, error) {
	if path == "" {
		return "", "", "", errors.New("keycloak.EnsureGroup: empty path")
	}
	if path[0] != '/' {
		path = "/" + path
	}
	leaf := path
	if i := strings.LastIndex(path, "/"); i >= 0 && i < len(path)-1 {
		leaf = path[i+1:]
	}
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return "", "", "", fmt.Errorf("keycloak.EnsureGroup: %w", err)
	}

	existing, err := k.findGroupByPath(ctx, tok, path)
	if err != nil {
		return "", "", "", fmt.Errorf("keycloak.EnsureGroup: find: %w", err)
	}
	if existing.ID != "" {
		// Ensure attributes match; if not, PUT.
		if !attrsEqual(existing.Attributes, attrs) && attrs != nil {
			existing.Attributes = attrs
			if err := k.updateGroup(ctx, tok, existing); err != nil {
				return "", "", "", fmt.Errorf("keycloak.EnsureGroup: update: %w", err)
			}
		}
		return existing.ID, existing.Path, k.realm, nil
	}

	uuid, err := k.createGroup(ctx, tok, kcGroup{Name: leaf, Attributes: attrs})
	if errors.Is(err, errGroupAlreadyExists) {
		again, ferr := k.findGroupByPath(ctx, tok, path)
		if ferr != nil {
			return "", "", "", fmt.Errorf("keycloak.EnsureGroup: re-find after 409: %w", ferr)
		}
		if again.ID == "" {
			return "", "", "", errors.New("keycloak.EnsureGroup: 409 but path-resolve empty")
		}
		return again.ID, again.Path, k.realm, nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("keycloak.EnsureGroup: create: %w", err)
	}
	// Re-fetch to populate Path.
	created, ferr := k.findGroupByPath(ctx, tok, path)
	if ferr != nil || created.ID == "" {
		return uuid, path, k.realm, nil
	}
	return created.ID, created.Path, k.realm, nil
}

func (k *LiveKeycloak) findGroupByPath(ctx context.Context, tok, path string) (kcGroup, error) {
	if path == "" {
		return kcGroup{}, errors.New("findGroupByPath: empty")
	}
	if path[0] != '/' {
		path = "/" + path
	}
	u := fmt.Sprintf("%s/admin/realms/%s/group-by-path/%s",
		k.addr, k.realm, url.PathEscape(path[1:]))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return kcGroup{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := k.http.Do(req)
	if err != nil {
		return kcGroup{}, fmt.Errorf("keycloak: GET group-by-path: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		var g kcGroup
		if err := json.Unmarshal(body, &g); err != nil {
			return kcGroup{}, fmt.Errorf("keycloak: decode group-by-path: %w", err)
		}
		return g, nil
	case http.StatusNotFound:
		return kcGroup{}, nil
	default:
		return kcGroup{}, fmt.Errorf("keycloak: GET group-by-path %d: %s", resp.StatusCode, body)
	}
}

func (k *LiveKeycloak) createGroup(ctx context.Context, tok string, g kcGroup) (string, error) {
	body, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/groups", k.addr, k.realm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")

	resp, err := k.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: POST group: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case http.StatusCreated:
		loc := resp.Header.Get("Location")
		if loc == "" {
			return "", errors.New("keycloak: POST group 201 without Location header")
		}
		// Extract last path segment as the Keycloak UUID.
		seg := loc
		if idx := strings.LastIndex(loc, "/"); idx >= 0 && idx < len(loc)-1 {
			seg = loc[idx+1:]
		}
		return seg, nil
	case http.StatusConflict:
		return "", errGroupAlreadyExists
	default:
		return "", fmt.Errorf("keycloak: POST group %d: %s", resp.StatusCode, respBody)
	}
}

func (k *LiveKeycloak) updateGroup(ctx context.Context, tok string, g kcGroup) error {
	if g.ID == "" {
		return errors.New("updateGroup: empty ID")
	}
	body, err := json.Marshal(g)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/groups/%s",
		k.addr, k.realm, url.PathEscape(g.ID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")

	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: PUT group: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return fmt.Errorf("keycloak: PUT group %d: %s", resp.StatusCode, respBody)
	}
}

func attrsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if va[i] != vb[i] {
				return false
			}
		}
	}
	return true
}

// ── Identity Provider CRUD (slice F2 wire-up) ────────────────────────
//
// The shape mirrors the F1 admin_idp.go pattern in catalyst-api: every
// Ensure does a GET-or-list pre-flight and short-circuits on byte-equal
// desired state, otherwise POST or PUT exactly once.

// errIdentityProviderAlreadyExists is the 409 sentinel for the
// EnsureIdentityProvider race path.
var errIdentityProviderAlreadyExists = errors.New("keycloak: identity provider already exists")

// errIdentityProviderNotFound is the 404 sentinel.
var errIdentityProviderNotFound = errors.New("keycloak: identity provider not found")

// EnsureIdentityProvider find-or-creates the realm IdP, PUT-replacing
// when drift is observed. Re-runs on steady state make 0 writes.
func (k *LiveKeycloak) EnsureIdentityProvider(ctx context.Context, idp KCIdentityProvider) error {
	if idp.Alias == "" {
		return errors.New("keycloak.EnsureIdentityProvider: idp.Alias is required")
	}
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.EnsureIdentityProvider: %w", err)
	}

	existing, err := k.getIdentityProvider(ctx, tok, idp.Alias)
	if err != nil && !errors.Is(err, errIdentityProviderNotFound) {
		return fmt.Errorf("keycloak.EnsureIdentityProvider: get: %w", err)
	}
	if err == nil {
		if !idpDrift(existing, idp) {
			return nil
		}
		if err := k.putIdentityProvider(ctx, tok, idp); err != nil {
			return fmt.Errorf("keycloak.EnsureIdentityProvider: update on drift: %w", err)
		}
		return nil
	}

	// 404 → create. 409 race → re-find and update if drift.
	if cerr := k.postIdentityProvider(ctx, tok, idp); cerr != nil {
		if errors.Is(cerr, errIdentityProviderAlreadyExists) {
			again, gerr := k.getIdentityProvider(ctx, tok, idp.Alias)
			if gerr != nil {
				return fmt.Errorf("keycloak.EnsureIdentityProvider: re-find after 409: %w", gerr)
			}
			if !idpDrift(again, idp) {
				return nil
			}
			if uerr := k.putIdentityProvider(ctx, tok, idp); uerr != nil {
				return fmt.Errorf("keycloak.EnsureIdentityProvider: update after 409: %w", uerr)
			}
			return nil
		}
		return fmt.Errorf("keycloak.EnsureIdentityProvider: create: %w", cerr)
	}
	return nil
}

// DeleteIdentityProvider removes the realm IdP by alias. Returns nil on
// 204, also nil on 404 (treat absent-as-success — F2 finalizer contract).
func (k *LiveKeycloak) DeleteIdentityProvider(ctx context.Context, alias string) error {
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.DeleteIdentityProvider: %w", err)
	}
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s",
		k.addr, k.realm, url.PathEscape(alias))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: DELETE identity-provider/instance: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("keycloak: DELETE identity-provider/instance %d: %s", resp.StatusCode, respBody)
	}
}

// EnsureIdentityProviderMapper find-or-creates the claim mapper, PUT-
// replacing on drift. Idempotent.
func (k *LiveKeycloak) EnsureIdentityProviderMapper(ctx context.Context, alias string, mapper KCIdentityProviderMapper) error {
	if mapper.Name == "" {
		return errors.New("keycloak.EnsureIdentityProviderMapper: mapper.Name is required")
	}
	if mapper.IdentityProviderAlias == "" {
		mapper.IdentityProviderAlias = alias
	}
	if mapper.IdentityProviderAlias != alias {
		return fmt.Errorf("keycloak.EnsureIdentityProviderMapper: alias mismatch %q ≠ %q",
			mapper.IdentityProviderAlias, alias)
	}
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.EnsureIdentityProviderMapper: %w", err)
	}
	existing, err := k.listIdentityProviderMappers(ctx, tok, alias)
	if err != nil {
		return fmt.Errorf("keycloak.EnsureIdentityProviderMapper: list: %w", err)
	}
	for _, m := range existing {
		if m.Name == mapper.Name {
			if !mapperDrift(m, mapper) {
				return nil
			}
			mapper.ID = m.ID
			if err := k.putIdentityProviderMapper(ctx, tok, alias, mapper); err != nil {
				return fmt.Errorf("keycloak.EnsureIdentityProviderMapper: update on drift: %w", err)
			}
			return nil
		}
	}
	if err := k.postIdentityProviderMapper(ctx, tok, alias, mapper); err != nil {
		return fmt.Errorf("keycloak.EnsureIdentityProviderMapper: create: %w", err)
	}
	return nil
}

func (k *LiveKeycloak) getIdentityProvider(ctx context.Context, tok, alias string) (KCIdentityProvider, error) {
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s",
		k.addr, k.realm, url.PathEscape(alias))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return KCIdentityProvider{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.http.Do(req)
	if err != nil {
		return KCIdentityProvider{}, fmt.Errorf("keycloak: GET idp: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return KCIdentityProvider{}, errIdentityProviderNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return KCIdentityProvider{}, fmt.Errorf("keycloak: GET idp %d: %s", resp.StatusCode, body)
	}
	var idp KCIdentityProvider
	if err := json.Unmarshal(body, &idp); err != nil {
		return KCIdentityProvider{}, fmt.Errorf("keycloak: decode idp: %w", err)
	}
	return idp, nil
}

func (k *LiveKeycloak) postIdentityProvider(ctx context.Context, tok string, idp KCIdentityProvider) error {
	body, err := json.Marshal(idp)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances", k.addr, k.realm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: POST idp: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusNoContent:
		return nil
	case http.StatusConflict:
		return errIdentityProviderAlreadyExists
	default:
		return fmt.Errorf("keycloak: POST idp %d: %s", resp.StatusCode, respBody)
	}
}

func (k *LiveKeycloak) putIdentityProvider(ctx context.Context, tok string, idp KCIdentityProvider) error {
	body, err := json.Marshal(idp)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s",
		k.addr, k.realm, url.PathEscape(idp.Alias))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: PUT idp: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return fmt.Errorf("keycloak: PUT idp %d: %s", resp.StatusCode, respBody)
	}
}

func (k *LiveKeycloak) listIdentityProviderMappers(ctx context.Context, tok, alias string) ([]KCIdentityProviderMapper, error) {
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s/mappers",
		k.addr, k.realm, url.PathEscape(alias))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("keycloak: GET mappers: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, errIdentityProviderNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("keycloak: GET mappers %d: %s", resp.StatusCode, body)
	}
	var ms []KCIdentityProviderMapper
	if err := json.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("keycloak: decode mappers: %w", err)
	}
	return ms, nil
}

func (k *LiveKeycloak) postIdentityProviderMapper(ctx context.Context, tok, alias string, mapper KCIdentityProviderMapper) error {
	body, err := json.Marshal(mapper)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s/mappers",
		k.addr, k.realm, url.PathEscape(alias))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: POST mapper: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return fmt.Errorf("keycloak: POST mapper %d: %s", resp.StatusCode, respBody)
	}
}

func (k *LiveKeycloak) putIdentityProviderMapper(ctx context.Context, tok, alias string, mapper KCIdentityProviderMapper) error {
	if mapper.ID == "" {
		return errors.New("putIdentityProviderMapper: mapper.ID required for PUT")
	}
	body, err := json.Marshal(mapper)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/identity-provider/instances/%s/mappers/%s",
		k.addr, k.realm, url.PathEscape(alias), url.PathEscape(mapper.ID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: PUT mapper: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return fmt.Errorf("keycloak: PUT mapper %d: %s", resp.StatusCode, respBody)
	}
}

// ── catalyst-ui per-Org console redirectUri registration (#6509) ─────────
//
// The per-Org operator console (console.<slug>.<poolTLD>) discovers OIDC
// against the SOVEREIGN realm with client_id=catalyst-ui. Keycloak validates
// the browser redirect_uri against that client's redirectUris list, and 26.3
// only honors a TRAILING `*` — so the concrete per-Org host must be appended
// to the client at reconcile time. Register + deregister GET the client's FULL
// representation (as a raw-message map so every untouched attribute round-trips
// byte-for-byte), edit only redirectUris + webOrigins, and PUT it back. Both
// short-circuit write-free when the client is already in the desired state.

// RegisterOrgConsoleRedirectURI appends the concrete per-Org console callback.
func (k *LiveKeycloak) RegisterOrgConsoleRedirectURI(ctx context.Context, slug, poolTLD string) error {
	if slug == "" || poolTLD == "" {
		return errors.New("keycloak.RegisterOrgConsoleRedirectURI: empty slug or poolTLD")
	}
	redirect, origin := orgConsoleRedirectURI(slug, poolTLD)

	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: %w", err)
	}
	rep, id, err := k.getClientByClientID(ctx, tok, catalystUIClientID)
	if err != nil {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: get client: %w", err)
	}
	if rep == nil {
		// The catalyst-ui client is authored by the realm import; if it is
		// not present yet Keycloak is still importing. Surface as an error so
		// the reconcile requeues and retries once the import lands.
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: client %q in realm %q: %w", catalystUIClientID, k.realm, errClientNotFound)
	}

	redirects, err := rawStringSlice(rep["redirectUris"])
	if err != nil {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: decode redirectUris: %w", err)
	}
	origins, err := rawStringSlice(rep["webOrigins"])
	if err != nil {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: decode webOrigins: %w", err)
	}

	newRedirects, addedR := appendDedup(redirects, redirect)
	newOrigins, addedO := appendDedup(origins, origin)
	if !addedR && !addedO {
		// Already registered — steady state makes zero writes.
		return nil
	}
	if err := setRawStringSlice(rep, "redirectUris", newRedirects); err != nil {
		return err
	}
	if err := setRawStringSlice(rep, "webOrigins", newOrigins); err != nil {
		return err
	}
	if err := k.putClient(ctx, tok, id, rep); err != nil {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: put client: %w", err)
	}
	return nil
}

// DeregisterOrgConsoleRedirectURI removes the concrete per-Org console callback.
func (k *LiveKeycloak) DeregisterOrgConsoleRedirectURI(ctx context.Context, slug, poolTLD string) error {
	if slug == "" || poolTLD == "" {
		// Nothing addressable to remove — treat as success (mirrors the
		// finalizer-teardown absent-as-success contract).
		return nil
	}
	redirect, origin := orgConsoleRedirectURI(slug, poolTLD)

	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.DeregisterOrgConsoleRedirectURI: %w", err)
	}
	rep, id, err := k.getClientByClientID(ctx, tok, catalystUIClientID)
	if err != nil {
		return fmt.Errorf("keycloak.DeregisterOrgConsoleRedirectURI: get client: %w", err)
	}
	if rep == nil {
		// Absent client → nothing to clean up (absent-as-success).
		return nil
	}

	redirects, err := rawStringSlice(rep["redirectUris"])
	if err != nil {
		return fmt.Errorf("keycloak.DeregisterOrgConsoleRedirectURI: decode redirectUris: %w", err)
	}
	origins, err := rawStringSlice(rep["webOrigins"])
	if err != nil {
		return fmt.Errorf("keycloak.DeregisterOrgConsoleRedirectURI: decode webOrigins: %w", err)
	}

	newRedirects, removedR := removeString(redirects, redirect)
	newOrigins, removedO := removeString(origins, origin)
	if !removedR && !removedO {
		return nil
	}
	if err := setRawStringSlice(rep, "redirectUris", newRedirects); err != nil {
		return err
	}
	if err := setRawStringSlice(rep, "webOrigins", newOrigins); err != nil {
		return err
	}
	if err := k.putClient(ctx, tok, id, rep); err != nil {
		return fmt.Errorf("keycloak.DeregisterOrgConsoleRedirectURI: put client: %w", err)
	}
	return nil
}

// getClientByClientID resolves a client by its OIDC clientId and returns its
// FULL representation as a raw-message map (so untouched fields round-trip
// verbatim on PUT) plus the internal Keycloak UUID needed for the PUT URL. A
// missing client returns (nil, "", nil) — absent, not an error.
func (k *LiveKeycloak) getClientByClientID(ctx context.Context, tok, clientID string) (map[string]json.RawMessage, string, error) {
	u := fmt.Sprintf("%s/admin/realms/%s/clients?clientId=%s",
		k.addr, url.PathEscape(k.realm), url.QueryEscape(clientID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("keycloak: GET clients: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("keycloak: GET clients %d: %s", resp.StatusCode, body)
	}
	var reps []map[string]json.RawMessage
	if err := json.Unmarshal(body, &reps); err != nil {
		return nil, "", fmt.Errorf("keycloak: decode clients: %w", err)
	}
	if len(reps) == 0 {
		return nil, "", nil
	}
	rep := reps[0]
	var id string
	if raw, ok := rep["id"]; ok {
		if err := json.Unmarshal(raw, &id); err != nil {
			return nil, "", fmt.Errorf("keycloak: decode client id: %w", err)
		}
	}
	if id == "" {
		return nil, "", errors.New("keycloak: client representation missing id")
	}
	return rep, id, nil
}

// putClient PUTs the (edited) full client representation back.
func (k *LiveKeycloak) putClient(ctx context.Context, tok, id string, rep map[string]json.RawMessage) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/admin/realms/%s/clients/%s",
		k.addr, url.PathEscape(k.realm), url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: PUT client: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return fmt.Errorf("keycloak: PUT client %d: %s", resp.StatusCode, respBody)
	}
}

// rawStringSlice decodes a raw JSON value into []string. A nil/absent key
// decodes to an empty slice (not an error) so a client with no redirectUris
// yet is handled cleanly.
func rawStringSlice(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// setRawStringSlice re-marshals a []string back onto the raw-message map.
func setRawStringSlice(rep map[string]json.RawMessage, key string, vals []string) error {
	b, err := json.Marshal(vals)
	if err != nil {
		return fmt.Errorf("keycloak: encode %s: %w", key, err)
	}
	rep[key] = b
	return nil
}

// appendDedup appends want to vals only if absent, returning (result, added).
func appendDedup(vals []string, want string) ([]string, bool) {
	for _, v := range vals {
		if v == want {
			return vals, false
		}
	}
	return append(vals, want), true
}

// removeString drops every occurrence of want from vals, returning (result,
// removed). The result is a fresh slice so the caller never aliases the input.
func removeString(vals []string, want string) ([]string, bool) {
	out := make([]string, 0, len(vals))
	removed := false
	for _, v := range vals {
		if v == want {
			removed = true
			continue
		}
		out = append(out, v)
	}
	return out, removed
}

// idpDrift compares the slice of IdP fields the controller writes.
// Mirrors the F1 admin_idp.go drift function — unknown server-side
// Config keys (Keycloak defaults like `pkceEnabled`) are NOT drift.
func idpDrift(existing, desired KCIdentityProvider) bool {
	if existing.DisplayName != desired.DisplayName ||
		existing.ProviderID != desired.ProviderID ||
		existing.Enabled != desired.Enabled ||
		existing.LinkOnly != desired.LinkOnly ||
		existing.StoreToken != desired.StoreToken ||
		existing.AddReadTokenRoleOnCreate != desired.AddReadTokenRoleOnCreate ||
		existing.FirstBrokerLoginFlowAlias != desired.FirstBrokerLoginFlowAlias {
		return true
	}
	for k, dv := range desired.Config {
		if ev, ok := existing.Config[k]; !ok || ev != dv {
			return true
		}
	}
	return false
}

// mapperDrift compares mapper fields the controller writes.
func mapperDrift(existing, desired KCIdentityProviderMapper) bool {
	if existing.IdentityProviderMapper != desired.IdentityProviderMapper {
		return true
	}
	if existing.IdentityProviderAlias != desired.IdentityProviderAlias {
		return true
	}
	if len(existing.Config) != len(desired.Config) {
		return true
	}
	for k, dv := range desired.Config {
		if ev, ok := existing.Config[k]; !ok || ev != dv {
			return true
		}
	}
	return false
}

// RealmProfile is a named set of realm-level settings: the client profiles,
// the client policies and the browser flow an Organization's realm is given
// when its registration asks for the profile (per_org_realm.go reads it from
// the ConfigMap realm-profile-<name> that the Keycloak chart renders).
type RealmProfile struct {
	Name           string
	ClientProfiles []KCClientProfile
	ClientPolicies []KCClientPolicy
	BrowserFlow    KCFlow
}

// KCClientProfile is one client profile of the realm: executors, each with
// its configuration.
type KCClientProfile struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Executors   []KCPolicyComponent `json:"executors"`
}

// KCClientPolicy is one client policy of the realm: the clients its
// conditions select get the named client profiles (global or the realm's).
type KCClientPolicy struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Enabled     bool                `json:"enabled"`
	Conditions  []KCPolicyComponent `json:"conditions"`
	Profiles    []string            `json:"profiles"`
}

// KCPolicyComponent is an executor of a client profile or a condition of a
// client policy, with its configuration.
type KCPolicyComponent struct {
	Executor      string         `json:"executor,omitempty"`
	Condition     string         `json:"condition,omitempty"`
	Configuration map[string]any `json:"configuration,omitempty"`
}

// KCFlow is a top-level authentication flow of the realm.
type KCFlow struct {
	Alias       string       `json:"alias"`
	Description string       `json:"description,omitempty"`
	Steps       []KCFlowStep `json:"steps"`
}

// KCFlowStep is one step of a flow: an authenticator, or a sub-flow with
// steps of its own.
type KCFlowStep struct {
	Flow          string       `json:"flow,omitempty"`
	Authenticator string       `json:"authenticator,omitempty"`
	Requirement   string       `json:"requirement"`
	Steps         []KCFlowStep `json:"steps,omitempty"`
	// Config is the authenticator's configuration. A realm profile has none.
	Config map[string]string `json:"-"`
}

// ApplyRealmProfile gives the realm the profile's client profiles, then its
// client policies (which name those profiles), then its browser flow, bound
// as the realm's browser flow. Each part is read first and written only when
// it differs.
func (k *LiveKeycloak) ApplyRealmProfile(ctx context.Context, realm string, p RealmProfile) error {
	if realm == "" {
		return errors.New("keycloak.ApplyRealmProfile: empty realm")
	}
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.ApplyRealmProfile: %w", err)
	}
	base := url.PathEscape(realm)
	if err := k.syncPolicyList(ctx, tok, base+"/client-policies/profiles", "profiles", p.ClientProfiles); err != nil {
		return err
	}
	if err := k.syncPolicyList(ctx, tok, base+"/client-policies/policies", "policies", p.ClientPolicies); err != nil {
		return err
	}
	_, err = k.syncBrowserFlow(ctx, tok, base, p.BrowserFlow)
	return err
}

// adminError is an Admin REST answer outside 2xx.
type adminError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *adminError) Error() string {
	return fmt.Sprintf("keycloak: %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// hasStatus reports whether err is an Admin REST answer with this status.
func hasStatus(err error, status int) bool {
	var answer *adminError
	return errors.As(err, &answer) && answer.Status == status
}

// adminDo sends one Admin REST request to /admin/realms/<path> with the JSON
// of in as its body (nil sends none; the empty path is the list of realms) and
// returns the answer's body. An answer
// outside 2xx is an error naming the method, the path and the status.
func (k *LiveKeycloak) adminDo(ctx context.Context, tok, method, path string, in any) ([]byte, error) {
	var payload io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("keycloak: encode %s %s: %w", method, path, err)
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(k.addr+"/admin/realms/"+path, "/"), payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("keycloak: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &adminError{Method: method, Path: path, Status: resp.StatusCode, Body: truncate(string(body), 256)}
	}
	return body, nil
}

// syncPolicyList reads the realm's list under key at path and, when it does
// not hold the desired list, replaces it with {key: desired}.
func (k *LiveKeycloak) syncPolicyList(ctx context.Context, tok, path, key string, desired any) error {
	body, err := k.adminDo(ctx, tok, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	var observed map[string]any
	if err := json.Unmarshal(body, &observed); err != nil {
		return fmt.Errorf("keycloak: decode %s: %w", path, err)
	}
	b, err := json.Marshal(desired)
	if err != nil {
		return fmt.Errorf("keycloak: encode %s: %w", key, err)
	}
	var want any
	if err := json.Unmarshal(b, &want); err != nil {
		return fmt.Errorf("keycloak: encode %s: %w", key, err)
	}
	if covers(want, observed[key]) {
		return nil
	}
	_, err = k.adminDo(ctx, tok, http.MethodPut, path, map[string]any{key: desired})
	return err
}

// covers reports whether observed holds every value desired declares: an
// object key by key (a key the desired value does not name, which Keycloak
// may add, is not compared), a list item by item and of the same length, a
// scalar by its text (a configuration true that Keycloak keeps as "true" is
// the same value), a null only by a null.
func covers(desired, observed any) bool {
	switch d := desired.(type) {
	case map[string]any:
		o, ok := observed.(map[string]any)
		if !ok {
			return false
		}
		for key, v := range d {
			ov, present := o[key]
			if !present || !covers(v, ov) {
				return false
			}
		}
		return true
	case []any:
		o, ok := observed.([]any)
		if !ok || len(o) != len(d) {
			return false
		}
		for i := range d {
			if !covers(d[i], o[i]) {
				return false
			}
		}
		return true
	default:
		switch observed.(type) {
		case map[string]any, []any:
			return false
		case nil:
			// A null Keycloak answers covers no declared value, even one
			// whose text is "<nil>".
			return desired == nil
		}
		return desired != nil && fmt.Sprint(desired) == fmt.Sprint(observed)
	}
}

// flowEntry is one step of a flow in depth-first order: the form both the
// desired flow and Keycloak's list of a flow's executions flatten to.
type flowEntry struct {
	level       int
	name        string
	flow        bool
	requirement string
	config      map[string]string
}

// flattenFlow lists the steps depth first, a sub-flow before its own steps.
func flattenFlow(steps []KCFlowStep, level int, out []flowEntry) []flowEntry {
	for _, s := range steps {
		if s.Flow != "" {
			out = append(out, flowEntry{level: level, name: s.Flow, flow: true, requirement: s.Requirement})
			out = flattenFlow(s.Steps, level+1, out)
			continue
		}
		out = append(out, flowEntry{level: level, name: s.Authenticator, requirement: s.Requirement, config: s.Config})
	}
	return out
}

// observedFlow flattens Keycloak's list of a flow's executions (already depth
// first): a sub-flow by its alias (displayName), an authenticator by its
// provider id.
func observedFlow(execs []map[string]any) []flowEntry {
	out := make([]flowEntry, 0, len(execs))
	for _, e := range execs {
		isFlow, _ := e["authenticationFlow"].(bool)
		level, _ := e["level"].(float64)
		name, _ := e["providerId"].(string)
		if isFlow {
			name, _ = e["displayName"].(string)
		}
		requirement, _ := e["requirement"].(string)
		out = append(out, flowEntry{level: int(level), name: name, flow: isFlow, requirement: requirement})
	}
	return out
}

// flowSlots are the two names a flow can stand under: as it is declared, and with every flow alias followed by " 2" (the
// top-level flow's and each sub-flow's, since Keycloak keeps a flow alias
// unique in the realm). A flow is replaced by building its successor in the
// other slot, so the flow in force stays whole until the switch.
func flowSlots(f KCFlow) [2]KCFlow {
	return [2]KCFlow{f, {Alias: f.Alias + " 2", Description: f.Description, Steps: renameSubFlows(f.Steps, " 2")}}
}

// renameSubFlows returns the steps with the alias of each sub-flow, at every
// depth, followed by suffix.
func renameSubFlows(steps []KCFlowStep, suffix string) []KCFlowStep {
	out := make([]KCFlowStep, len(steps))
	for i, s := range steps {
		if s.Flow != "" {
			s.Flow += suffix
			s.Steps = renameSubFlows(s.Steps, suffix)
		}
		out[i] = s
	}
	return out
}

// syncBrowserFlow binds f as the realm's browser flow and reports whether it
// wrote anything.
func (k *LiveKeycloak) syncBrowserFlow(ctx context.Context, tok, base string, f KCFlow) (bool, error) {
	var realm struct {
		BrowserFlow string `json:"browserFlow"`
	}
	if err := k.adminGet(ctx, tok, base, &realm); err != nil {
		return false, err
	}
	_, changed, err := k.syncBoundFlow(ctx, tok, base, f, realm.BrowserFlow, func(alias string) error {
		_, err := k.adminDo(ctx, tok, http.MethodPut, base, map[string]string{"browserFlow": alias})
		return err
	})
	return changed, err
}

// syncBoundFlow binds, with bind, a flow that holds exactly the desired steps
// and returns its alias and whether anything was written. boundTo is the alias
// in force now. It never leaves the realm bound to a flow that lacks
// them while one that holds them exists. The flow in force is not changed in
// place: its replacement is built complete in the other slot and read back,
// the realm is switched to it in one call, and only then is the old flow
// deleted (Keycloak refuses to delete the flow a realm is bound to). A
// failure before the switch leaves the flow in force bound, the built-in
// flow on a realm that never held the profile; a failure after it leaves the
// replacement bound and the old flow to the next reconcile.
func (k *LiveKeycloak) syncBoundFlow(ctx context.Context, tok, base string, f KCFlow, boundTo string, bind func(alias string) error) (string, bool, error) {
	flows := base + "/authentication/flows"
	slots := flowSlots(f)
	ids, err := k.topLevelFlowIDs(ctx, tok, flows)
	if err != nil {
		return "", false, err
	}
	bound := slices.IndexFunc(slots[:], func(s KCFlow) bool { return s.Alias == boundTo })
	if bound >= 0 && ids[slots[bound].Alias] != "" {
		whole, err := k.flowHolds(ctx, tok, flows, slots[bound])
		if err != nil {
			return "", false, err
		}
		if whole {
			// The other slot is left from a switch whose delete failed.
			left := ids[slots[1-bound].Alias]
			return boundTo, left != "", k.deleteFlowID(ctx, tok, flows, left)
		}
	}
	// The slot not bound is rebuilt unless one already holds the flow whole.
	target := 0
	if bound == 0 {
		target = 1
	}
	reuse := false
	for i, s := range slots {
		if i == bound || ids[s.Alias] == "" {
			continue
		}
		whole, err := k.flowHolds(ctx, tok, flows, s)
		if err != nil {
			return "", false, err
		}
		if whole {
			target, reuse = i, true
			break
		}
	}
	if !reuse {
		// Not bound: a flow left half built, or an older profile's.
		if err := k.deleteFlowID(ctx, tok, flows, ids[slots[target].Alias]); err != nil {
			return "", true, err
		}
		if err := k.createFlow(ctx, tok, flows, slots[target]); err != nil {
			return "", true, err
		}
	}
	if err := bind(slots[target].Alias); err != nil {
		return "", true, err
	}
	return slots[target].Alias, true, k.deleteFlowID(ctx, tok, flows, ids[slots[1-target].Alias])
}

// topLevelFlowIDs returns the ids of the realm's top-level flows by alias.
// Keycloak lists only top-level flows here.
func (k *LiveKeycloak) topLevelFlowIDs(ctx context.Context, tok, flows string) (map[string]string, error) {
	body, err := k.adminDo(ctx, tok, http.MethodGet, flows, nil)
	if err != nil {
		return nil, err
	}
	var list []struct {
		ID    string `json:"id"`
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("keycloak: decode %s: %w", flows, err)
	}
	ids := make(map[string]string, len(list))
	for _, fl := range list {
		ids[fl.Alias] = fl.ID
	}
	return ids, nil
}

// deleteFlowID deletes the top-level flow id with its sub-flows; "" names no
// flow and sends nothing.
func (k *LiveKeycloak) deleteFlowID(ctx context.Context, tok, flows, id string) error {
	if id == "" {
		return nil
	}
	_, err := k.adminDo(ctx, tok, http.MethodDelete, flows+"/"+url.PathEscape(id), nil)
	return err
}

// flowHolds reports whether the top-level flow f.Alias holds exactly f's
// steps: each at its level, a sub-flow as a sub-flow, with its requirement and
// the configuration the step names.
func (k *LiveKeycloak) flowHolds(ctx context.Context, tok, flows string, f KCFlow) (bool, error) {
	execs, err := k.flowExecutions(ctx, tok, flows+"/"+url.PathEscape(f.Alias)+"/executions")
	if err != nil {
		return false, err
	}
	want := flattenFlow(f.Steps, 0, nil)
	if !slices.EqualFunc(observedFlow(execs), want, sameStep) {
		return false, nil
	}
	for i, w := range want {
		if len(w.config) == 0 {
			continue
		}
		id := text(execs[i]["authenticationConfig"])
		if id == "" {
			return false, nil
		}
		var observed struct {
			Config map[string]string `json:"config"`
		}
		if err := k.adminGet(ctx, tok, path.Dir(flows)+"/config/"+url.PathEscape(id), &observed); err != nil {
			return false, err
		}
		if !maps.Equal(observed.Config, w.config) {
			return false, nil
		}
	}
	return true, nil
}

// sameStep compares two steps without their configuration, which Keycloak
// answers apart from the step.
func sameStep(a, b flowEntry) bool {
	return a.level == b.level && a.name == b.name && a.flow == b.flow && a.requirement == b.requirement
}

// flowExecutions returns a flow's executions as Keycloak answers them, each
// kept whole so it can be sent back with only its requirement changed.
func (k *LiveKeycloak) flowExecutions(ctx context.Context, tok, execPath string) ([]map[string]any, error) {
	body, err := k.adminDo(ctx, tok, http.MethodGet, execPath, nil)
	if err != nil {
		return nil, err
	}
	var execs []map[string]any
	if err := json.Unmarshal(body, &execs); err != nil {
		return nil, fmt.Errorf("keycloak: decode %s: %w", execPath, err)
	}
	return execs, nil
}

// createFlow creates the top-level flow, adds its steps depth first, sets
// each step's requirement, then reads the flow back: it returns nil only
// when the flow holds exactly the desired steps. Keycloak adds every step
// DISABLED, and each is updated by sending back the execution it answers
// with, so the position Keycloak gave the step is kept.
func (k *LiveKeycloak) createFlow(ctx context.Context, tok, flows string, f KCFlow) error {
	execPath := flows + "/" + url.PathEscape(f.Alias) + "/executions"
	want := flattenFlow(f.Steps, 0, nil)
	top := map[string]any{"alias": f.Alias, "description": f.Description, "providerId": "basic-flow", "topLevel": true, "builtIn": false}
	if _, err := k.adminDo(ctx, tok, http.MethodPost, flows, top); err != nil {
		return err
	}
	if err := k.addFlowSteps(ctx, tok, flows, f.Alias, f.Steps); err != nil {
		return err
	}
	execs, err := k.flowExecutions(ctx, tok, execPath)
	if err != nil {
		return err
	}
	if len(execs) != len(want) {
		return fmt.Errorf("keycloak: flow %q holds %d steps after it was built, the profile has %d", f.Alias, len(execs), len(want))
	}
	for i, e := range execs {
		if len(want[i].config) > 0 {
			// The name is the realm's to keep unique, so it carries the flow's.
			config := map[string]any{"alias": f.Alias + " " + want[i].name, "config": want[i].config}
			target := path.Dir(flows) + "/executions/" + url.PathEscape(text(e["id"])) + "/config"
			if _, err := k.adminDo(ctx, tok, http.MethodPost, target, config); err != nil {
				return err
			}
		}
		if e["requirement"] == want[i].requirement {
			continue
		}
		e["requirement"] = want[i].requirement
		if _, err := k.adminDo(ctx, tok, http.MethodPut, execPath, e); err != nil {
			return err
		}
	}
	whole, err := k.flowHolds(ctx, tok, flows, f)
	if err != nil {
		return err
	}
	if !whole {
		return fmt.Errorf("keycloak: flow %q does not hold the profile's steps after it was built", f.Alias)
	}
	return nil
}

// addFlowSteps adds the steps to the flow parent in order, each sub-flow
// followed by its own steps.
func (k *LiveKeycloak) addFlowSteps(ctx context.Context, tok, flows, parent string, steps []KCFlowStep) error {
	for _, s := range steps {
		path := flows + "/" + url.PathEscape(parent) + "/executions/execution"
		var body any = map[string]string{"provider": s.Authenticator}
		if s.Flow != "" {
			path = flows + "/" + url.PathEscape(parent) + "/executions/flow"
			body = map[string]string{"alias": s.Flow, "type": "basic-flow", "provider": "registration-page-form", "description": ""}
		}
		if _, err := k.adminDo(ctx, tok, http.MethodPost, path, body); err != nil {
			return err
		}
		if s.Flow != "" {
			if err := k.addFlowSteps(ctx, tok, flows, s.Flow, s.Steps); err != nil {
				return err
			}
		}
	}
	return nil
}
