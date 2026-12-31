// Package identity resolves an MCP caller's identity from their bearer
// token into the SINGLE source-of-truth claim contract
// (core/services/shared/auth.Claims) and derives the (context, tier,
// scope) triple every RBAC decision in the MCP server consults.
//
// This is the "per-relevant-Keycloak identity resolution" of #3988 §4.2,
// reduced to the first-slice essentials:
//
//   - parse the compact JWT into auth.Claims (the SAME type the console
//   - catalyst-api parse — asserted by importing it, never redefining),
//   - choose the realm CONTEXT from the token issuer: an issuer ending in
//     `/realms/sovereign` (or carrying a sovereign-admin role) is the
//     Sovereign context; an issuer ending in `/realms/<org-slug>` (or any
//     token carrying an org_id) is that Organization's context,
//   - derive the TIER from the highest catalyst-<tier> realm role (or the
//     precomputed `tier`/legacy `role` claim),
//   - pin the SCOPE: Org context → the token's OrgID; Sovereign context →
//     the whole Sovereign.
//
// Signature verification (JWKS per realm) is deliberately OUT of this
// first slice — see VerifyMode. The slice's live-acceptance signs the
// test bearer with the Sovereign's own handover RS256 key and the caller
// supplies the matching public key, so the server verifies the signature
// it can verify and resolves identity from the verified claims. The full
// per-realm JWKS cache is a documented follow-up (#3988 §4.2).
package identity

import (
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	sharedauth "github.com/openova-io/openova/core/services/shared/auth"
)

// Context is the realm context an MCP connection runs in. It selects the
// trusted realm, the pinned scope, and the filtered tool set (#3988 §4.3
// topology table).
type Context string

const (
	// ContextOrganization — the caller authenticated against an
	// Organization's Keycloak realm. Their data scope is pinned to that
	// Org's vCluster; the tool surface is the Org subset.
	ContextOrganization Context = "organization"

	// ContextSovereign — the caller authenticated against the Sovereign
	// realm as a sovereign-admin. Full Sovereign scope; full tool surface.
	ContextSovereign Context = "sovereign"
)

// Tier is the catalog tier the caller holds, lowest→highest. Mirrors the
// 5-tier ladder the console + catalyst-api use
// (viewer < developer < operator < admin < owner) plus the distinguished
// sovereign-admin which sits above owner for cross-Org reach.
type Tier int

const (
	TierNone Tier = iota
	TierViewer
	TierDeveloper
	TierOperator
	TierAdmin
	TierOwner
	TierSovereignAdmin
)

// String renders the canonical tier label.
func (t Tier) String() string {
	switch t {
	case TierViewer:
		return "viewer"
	case TierDeveloper:
		return "developer"
	case TierOperator:
		return "operator"
	case TierAdmin:
		return "admin"
	case TierOwner:
		return "owner"
	case TierSovereignAdmin:
		return "sovereign-admin"
	default:
		return "none"
	}
}

// AtLeast reports whether t is at or above the floor tier.
func (t Tier) AtLeast(floor Tier) bool { return t >= floor }

// Identity is the resolved caller. Every RBAC decision (tools/list filter
// + tools/call re-auth) consults this — derived ONCE per call from the
// validated claims so handlers never re-derive "is this user allowed?".
type Identity struct {
	// Claims is the verified, shared-contract claim set. Carried so
	// handlers + the facade can forward the caller's identity downstream
	// and so whoami can echo exactly what the server saw.
	Claims *sharedauth.Claims

	// Context is the realm context (organization | sovereign).
	Context Context

	// Tier is the highest catalog tier the caller holds.
	Tier Tier

	// OrgID is the pinned Organization scope in Org context (the slug used
	// on the Organization CR + as the vCluster scope). Empty in Sovereign
	// context.
	OrgID string

	// DeploymentID is the Sovereign deployment the caller's session is
	// bound to (handover JWT `deployment_id`). Used to address the
	// catalyst-api `/api/v1/sovereigns/{id}/…` route table.
	DeploymentID string

	// SovereignFQDN is the Sovereign primary FQDN (handover JWT
	// `sovereign_fqdn`). Surfaced via whoami.
	SovereignFQDN string

	// Email is the caller's primary email (echoed by whoami).
	Email string

	// Agent is the claim `agent` of an agent token (typ agent): the name of
	// the agent acting in OrgID. Empty for every other token. Echoed by whoami.
	Agent string

	// ProjectLimited says that the agent token carries the claim `project`:
	// the agent may create and change only the Applications of one project.
	// Project is that project's name, or empty when the claim names none; the
	// agent then changes nothing. Both echoed by whoami.
	ProjectLimited bool
	Project        string

	// RawBearer is the compact JWT the caller presented, retained so the
	// thin-facade tool handlers can forward the caller's IDENTITY verbatim
	// to the real catalyst-api endpoint (the endpoint's own authz is the
	// final word). Set by Resolve; never logged.
	RawBearer string
}

// VerifyMode selects how the bearer signature is verified for this slice.
type VerifyMode int

const (
	// VerifyRS256PublicKey verifies the bearer against a single RS256
	// public key (the Sovereign's handover-jwt public key). This is the
	// mode the first-slice live-acceptance uses.
	VerifyRS256PublicKey VerifyMode = iota

	// VerifyHS256Secret verifies the bearer against a single HS256 shared
	// secret (the catalyst-api service-token signing key). Mirrors the
	// sandbox MCP's call-gate so an in-cluster service token is accepted.
	VerifyHS256Secret

	// VerifyInsecureNoSignature SKIPS signature verification and resolves
	// identity from the unverified claims. ONLY for unit tests + a
	// trusted in-cluster transport that already terminated auth upstream.
	// Production binaries MUST NOT select this.
	VerifyInsecureNoSignature

	// VerifyDegradedNoKey is the fail-OPEN-for-liveness / fail-CLOSED-for-auth
	// posture the server falls into when its selected verify mode has NO
	// usable key (e.g. verify=rs256 but the OPTIONAL RS256 pubkey Secret is
	// absent — the #5114 sovereign-mode slot-13d case: the aspirational PEM
	// Secret `catalyst-handover-jwt` is not created on a Sovereign, only the
	// JWK mirror `catalyst-handover-jwt-public` is). A degraded resolver
	// REJECTS every bearer (so tools/list returns the empty unauthenticated
	// surface and tools/call is a clean 401) but the PROCESS STAYS UP — the
	// pod reaches Ready so the harbor-prewarm cutover settle-gate (#4982) can
	// pass instead of the pod CrashLooping the whole sovereignty cutover at
	// step-3. A missing OPTIONAL verify key must NEVER crash the pod.
	VerifyDegradedNoKey
)

// Resolver turns a raw bearer into a resolved Identity. Constructed once
// at server start with the trusted key/secret + verify mode.
type Resolver struct {
	mode VerifyMode

	// rsaPubs is the SET of RS256 public keys this instance trusts. A
	// Sovereign does not have one session signer, it has several, and pinning
	// exactly one refuses genuine bearers at authentication:
	//
	//   - the MOTHERSHIP-injected handover key lives in
	//     `catalyst-handover-jwt-public`, and #4450's decidePubkeyPublish
	//     deliberately PRESERVES it on a Sovereign — overwriting it 401s every
	//     inbound owner handover. That Secret is this chart's default verify
	//     source (#5167).
	//   - every session bearer a caller actually presents is signed by the
	//     Sovereign catalyst-api's OWN handoverjwt signer, self-generated by
	//     LoadOrGenerate (HandlePinVerify, org_handover, org_enter_org,
	//     seedMCPBearer all route through SignCustomClaims) — and its key file
	//     sits on a per-Pod RWO PVC, so a multi-region Sovereign has one such
	//     signer per catalyst-api.
	//
	// catalyst-api hit this first and fixed it the same way: auth_handover.go
	// builds a CANDIDATE list (#4101 — "the keyfunc tries the mounted key
	// first, then the local one") after a single pinned key rejected every
	// Enter-org token with `crypto/rsa: verification error`. #5175 filed the
	// same option for the MCP; UAT rows 212/213 are what it costs
	// unimplemented — an Org-scoped bearer the same catalyst-api accepts
	// (whoami 200, orgScoped:true) refused here 3/3.
	//
	// This is a set of REAL public keys, not a relaxation: a bearer must still
	// verify against one of them, and an empty set refuses everything.
	rsaPubs []*rsa.PublicKey

	hmacKey   []byte
	pinnedCtx Context // when non-empty, forces the connection context (per-Org-MCP vs Sovereign-MCP topology).

	// expectedIssuer — when non-empty, the bearer's `iss` claim MUST equal
	// it exactly or Resolve rejects. This is the instance-level realm pin
	// of #3988 §4.3 ("mode selects the TRUSTED realm"): a per-Org instance
	// pins its own realm issuer URL; the Sovereign instance pins the
	// Sovereign issuer. The full per-realm JWKS cache remains the §4.2
	// follow-up — this pin is the slice-level issuer trust boundary.
	expectedIssuer string

	// orgPin — when non-empty, the resolved OrgID MUST equal it or Resolve
	// rejects. A per-Org MCP instance sets this so a token minted for a
	// DIFFERENT Organization (same signer, same realm shape) cannot reach
	// this instance's surface at all (#3988 §4.3 "pinned scope").
	orgPin string

	// agentIssuer — when non-empty, the `iss` claim of an agent token MUST
	// equal it (OPENOVA_MCP_AGENT_ISSUER). It applies to agent tokens only.
	agentIssuer string

	// degradedReason — a human-readable explanation of WHY this resolver is
	// in VerifyDegradedNoKey mode (surfaced in the 401 detail + the startup
	// WARN). Set only by NewDegradedResolver.
	degradedReason string
}

// WithExpectedIssuer pins the exact `iss` claim value this resolver trusts.
// Empty = no issuer pin (any issuer the signature verifies for).
func (r *Resolver) WithExpectedIssuer(iss string) *Resolver {
	r.expectedIssuer = strings.TrimSpace(iss)
	return r
}

// WithAgentIssuer pins the exact `iss` claim an agent token must carry.
// Empty = no agent issuer pin. Session tokens are not affected.
func (r *Resolver) WithAgentIssuer(iss string) *Resolver {
	r.agentIssuer = strings.TrimSpace(iss)
	return r
}

// WithOrgPin pins the exact Organization scope this resolver serves.
// Empty = no org pin (the token's own org_id is the scope).
func (r *Resolver) WithOrgPin(org string) *Resolver {
	r.orgPin = strings.TrimSpace(org)
	return r
}

// NewRS256Resolver builds a resolver that verifies bearers against the
// supplied RS256 public key. pinnedCtx (optional) forces the connection
// context per the #3988 §4.3 topology table — a per-Org MCP instance pins
// ContextOrganization so even a Sovereign token cannot widen the surface.
func NewRS256Resolver(pub *rsa.PublicKey, pinnedCtx Context) *Resolver {
	return NewRS256SetResolver([]*rsa.PublicKey{pub}, pinnedCtx)
}

// NewRS256SetResolver builds a resolver that accepts a bearer verifying against
// ANY key in pubs — the Sovereign's full signer set (see Resolver.rsaPubs for
// why one key is never enough). Keys are tried in order; the first that
// validates wins. A nil/empty set REFUSES every bearer: an unwired key source
// must never degrade into "skip verification".
func NewRS256SetResolver(pubs []*rsa.PublicKey, pinnedCtx Context) *Resolver {
	trimmed := make([]*rsa.PublicKey, 0, len(pubs))
	for _, p := range pubs {
		if p != nil {
			trimmed = append(trimmed, p)
		}
	}
	return &Resolver{mode: VerifyRS256PublicKey, rsaPubs: trimmed, pinnedCtx: pinnedCtx}
}

// RS256KeyCount reports how many verify keys this resolver holds. Used for the
// startup log line so an operator can see the set is non-trivial without any
// key material being printed.
func (r *Resolver) RS256KeyCount() int { return len(r.rsaPubs) }

// NewHS256Resolver builds a resolver that verifies bearers against the
// supplied HS256 secret.
func NewHS256Resolver(secret []byte, pinnedCtx Context) *Resolver {
	return &Resolver{mode: VerifyHS256Secret, hmacKey: secret, pinnedCtx: pinnedCtx}
}

// NewInsecureResolver builds a resolver that does NOT verify signatures.
// Tests + trusted-transport only.
func NewInsecureResolver(pinnedCtx Context) *Resolver {
	return &Resolver{mode: VerifyInsecureNoSignature, pinnedCtx: pinnedCtx}
}

// NewDegradedResolver builds a resolver that REJECTS every bearer with the
// supplied reason — the fail-closed-for-auth half of the #5114 degrade
// posture. The process stays up (the pod reaches Ready) while authenticated
// tools are unavailable until the verify key is configured. reason is echoed
// in the rejection so an operator sees exactly why the surface is empty.
func NewDegradedResolver(reason string, pinnedCtx Context) *Resolver {
	return &Resolver{mode: VerifyDegradedNoKey, degradedReason: reason, pinnedCtx: pinnedCtx}
}

// Degraded reports whether this resolver is running key-less (verify mode
// selected but no usable key) and, if so, why. Callers use it for a loud
// startup log; Resolve enforces the rejection.
func (r *Resolver) Degraded() (bool, string) {
	return r.mode == VerifyDegradedNoKey, r.degradedReason
}

// Resolve parses + verifies the bearer and derives the Identity. Returns
// an error (→ MCP 401) when the bearer is missing, malformed, or its
// signature/expiry fails.
func (r *Resolver) Resolve(rawBearer string) (*Identity, error) {
	// Degraded posture (#5114): no usable verify key was configured, so the
	// server cannot trust ANY bearer. Reject every call (→ empty tools/list,
	// 401 tools/call) WITHOUT ever crashing — the pod stays Ready so the
	// cutover settle-gate passes. The reason is surfaced so the emptiness is
	// self-explanatory in the logs / MCP error detail.
	if r.mode == VerifyDegradedNoKey {
		return nil, fmt.Errorf("identity: MCP server is in DEGRADED mode (%s) — authenticated tools are unavailable until the verify key is configured", r.degradedReason)
	}

	raw := strings.TrimSpace(strings.TrimPrefix(rawBearer, "Bearer "))
	if raw == "" {
		return nil, errors.New("identity: empty bearer")
	}

	claims := &tokenClaims{}
	parser := jwt.NewParser()

	// verifiedBy and kid record which trusted key verified the bearer and
	// which key the bearer's header names; an agent token must name the key
	// that verified it.
	var verifiedBy *rsa.PublicKey
	var kid string
	var err error
	switch r.mode {
	case VerifyRS256PublicKey:
		// Try each trusted key in turn. jwt.ParseWithClaims short-circuits on
		// whatever single key the keyfunc returns, so — exactly as
		// catalyst-api's auth_handover.go does for the same reason (#4101) —
		// the parse is attempted once per candidate and the first that
		// validates wins. The claims struct is reset between attempts so a
		// partially-populated failure cannot leak into the accepted identity.
		//
		// An empty set falls straight through to the error below: no key, no
		// acceptance. Never a skipped verification.
		if len(r.rsaPubs) == 0 {
			err = errors.New("no RS256 verify key is configured")
		}
		for i, pub := range r.rsaPubs {
			attempt := &tokenClaims{}
			tok, perr := parser.ParseWithClaims(raw, attempt, func(t *jwt.Token) (any, error) {
				if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
					return nil, fmt.Errorf("identity: unexpected signing method %v (want RS256)", t.Header["alg"])
				}
				return pub, nil
			})
			if perr == nil {
				*claims = *attempt
				verifiedBy = pub
				kid, _ = tok.Header["kid"].(string)
				err = nil
				break
			}
			// Keep the LAST failure as the reported reason. An expired or
			// malformed token fails identically against every key, so the
			// message an operator sees is unchanged in that (common) case.
			err = perr
			if i == len(r.rsaPubs)-1 && len(r.rsaPubs) > 1 {
				err = fmt.Errorf("%w (tried %d trusted RS256 keys)", perr, len(r.rsaPubs))
			}
		}
	case VerifyHS256Secret:
		_, err = parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("identity: unexpected signing method %v (want HS256)", t.Header["alg"])
			}
			return r.hmacKey, nil
		})
	case VerifyInsecureNoSignature:
		_, _, err = parser.ParseUnverified(raw, claims)
	default:
		return nil, errors.New("identity: unknown verify mode")
	}
	if err != nil {
		return nil, fmt.Errorf("identity: bearer rejected: %w", err)
	}

	if r.expectedIssuer != "" {
		iss, _ := claims.GetIssuer()
		if strings.TrimSpace(iss) != r.expectedIssuer {
			return nil, fmt.Errorf("identity: issuer %q not trusted by this instance (want %q)", iss, r.expectedIssuer)
		}
	}

	var id *Identity
	if isAgentTyp(claims.Typ) {
		id, err = r.fromAgentClaims(claims, verifiedBy, kid)
	} else {
		id, err = r.fromClaims(&claims.Claims)
	}
	if err != nil {
		return nil, err
	}
	id.RawBearer = raw
	return id, nil
}

// tokenClaims is the claim set Resolve parses: the shared contract plus the
// claims `agent`, `acting_person` and `project`, which only an agent token
// carries.
type tokenClaims struct {
	sharedauth.Claims
	Agent        string        `json:"agent,omitempty"`
	ActingPerson *actingPerson `json:"acting_person,omitempty"`
	Project      projectClaim  `json:"project"`
}

// actingPerson is the claim `acting_person` of an agent token: the person of
// tier admin in the token's Organization for whom the agent acts. catalyst-api
// writes it only after it read that tier itself
// (docs/contracts/model-contract.md section 2.1).
type actingPerson struct {
	Email string `json:"email"`
	Tier  string `json:"tier"`
}

// AudienceTools is the audience every platform tool server requires of an
// agent token.
const AudienceTools = "platform-tools"

// agentNamePattern is the pattern of the claim `agent`.
var agentNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)

// isAgentTyp reports whether a `typ` claim names an agent token, in any
// letter case.
func isAgentTyp(typ string) bool {
	return strings.EqualFold(strings.TrimSpace(typ), "agent")
}

// IsAgentToken reports whether the bearer's unverified claims name an agent
// token; the server keeps such a token off the /whoami fallback.
func IsAgentToken(rawBearer string) bool {
	raw := strings.TrimSpace(strings.TrimPrefix(rawBearer, "Bearer "))
	if raw == "" {
		return false
	}
	claims := &tokenClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return false
	}
	return isAgentTyp(claims.Typ)
}

// KeyID returns the RFC 7638 thumbprint of an RSA public key (SHA-256 of
// {"e":<e>,"kty":"RSA","n":<n>}, base64url without padding): the kid that
// catalyst-api writes into the header of an agent token.
func KeyID(pub *rsa.PublicKey) string {
	n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
	sum := sha256.Sum256([]byte(`{"e":"` + e + `","kty":"RSA","n":"` + n + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// fromAgentClaims accepts an agent token only when every rule below holds.
// The tier is the claim `tier` alone, capped at developer: role, groups and
// capabilities are not read. A token with the claim `acting_person` takes its
// tier from that claim, which must name an email and the tier admin, so only
// an agent acting for a person of tier admin sees create_application. The
// claim `project` is carried onto the Identity; the tools read it there.
func (r *Resolver) fromAgentClaims(claims *tokenClaims, verifiedBy *rsa.PublicKey, kid string) (*Identity, error) {
	if r.mode != VerifyRS256PublicKey || verifiedBy == nil {
		return nil, errors.New("identity: agent token refused: only an RS256 resolver with a key set accepts agent tokens")
	}
	if kid == "" || kid != KeyID(verifiedBy) {
		return nil, errors.New("identity: agent token refused: its header kid does not name the key that verified it")
	}
	if !slices.Contains(claims.Audience, AudienceTools) {
		return nil, fmt.Errorf("identity: agent token refused: aud does not contain %q", AudienceTools)
	}
	if r.agentIssuer != "" {
		iss, _ := claims.GetIssuer()
		if strings.TrimSpace(iss) != r.agentIssuer {
			return nil, fmt.Errorf("identity: agent token refused: issuer %q is not %q", iss, r.agentIssuer)
		}
	}
	if claims.ExpiresAt == nil {
		return nil, errors.New("identity: agent token refused: no exp claim")
	}
	if strings.TrimSpace(claims.OrgID) == "" {
		return nil, errors.New("identity: agent token refused: no org_id claim")
	}
	if !agentNamePattern.MatchString(claims.Agent) {
		return nil, fmt.Errorf("identity: agent token refused: agent name %q does not match %s", claims.Agent, agentNamePattern)
	}
	tier := tierFromLabel(claims.Tier)
	if tier == TierNone {
		return nil, fmt.Errorf("identity: agent token refused: tier %q is not on the ladder", claims.Tier)
	}
	if tier > TierDeveloper {
		tier = TierDeveloper
	}
	if p := claims.ActingPerson; p != nil {
		if p.Tier != TierAdmin.String() || strings.TrimSpace(p.Email) == "" {
			return nil, fmt.Errorf("identity: agent token refused: acting_person must name an email and the tier %s", TierAdmin)
		}
		tier = TierAdmin
	}
	id, err := r.scope(&claims.Claims, tier)
	if err != nil {
		return nil, err
	}
	id.Agent = claims.Agent
	id.ProjectLimited, id.Project = claims.Project.set, claims.Project.name
	return id, nil
}

// fromClaims derives the (context, tier, scope) triple from already-parsed
// claims. Exported-via-Resolve only; split out so unit tests can exercise
// the derivation without minting a signed token.
func (r *Resolver) fromClaims(claims *sharedauth.Claims) (*Identity, error) {
	return r.scope(claims, deriveTier(claims))
}

// scope builds the Identity from claims and an already-derived tier, then
// applies the instance pins (context pin, Sovereign-mode guards, org pin).
func (r *Resolver) scope(claims *sharedauth.Claims, tier Tier) (*Identity, error) {
	id := &Identity{
		Claims:        claims,
		OrgID:         claims.OrgID,
		DeploymentID:  claims.DeploymentID,
		SovereignFQDN: claims.SovereignFQDN,
		Email:         claims.Email,
		Tier:          tier,
	}

	// Realm context: an explicit sovereign-admin role / tier wins; else a
	// token carrying an org_id is an Org context; else (issuer ends
	// /realms/sovereign) Sovereign.
	id.Context = deriveContext(claims, id.Tier)

	// A per-instance pin (per-Org MCP vs Sovereign MCP) is the final word
	// on context so a Sovereign token presented to a per-Org instance
	// cannot widen the surface beyond that Org. When the pin forces Org
	// context the token MUST carry the matching org_id.
	if r.pinnedCtx != "" {
		if r.pinnedCtx == ContextOrganization && id.OrgID == "" {
			return nil, errors.New("identity: per-Org MCP requires an org-scoped token (no org_id claim)")
		}
		// #5206: the symmetric guard. A Sovereign-mode instance must NEVER
		// silently relabel an Org-scoped token (derived ContextOrganization —
		// i.e. NOT a sovereign-admin) as Sovereign. Doing so used to route
		// every downstream tool call at the Sovereign-wide catalyst-api seam
		// (requireDeployment + the deployment-addressed route table), which
		// the endpoint's OWN OrgScopeGuard then 403s — an opaque
		// "org-scoped-forbidden" surfacing far from its actual cause (the
		// live symptom: an Org-admin token hit the only deployed
		// instance, mode=sovereign, and list_applications 403'd). Reject up
		// front with a clear, actionable identity error instead.
		if r.pinnedCtx == ContextSovereign && id.Context == ContextOrganization {
			return nil, fmt.Errorf("identity: this Sovereign-mode MCP instance requires a sovereign-admin session; the caller's token is scoped to organization %q — use that Organization's own MCP instance instead", id.OrgID)
		}
		// #6369 — the guard ABOVE asserts "requires a sovereign-admin
		// session" but only ever tested CONTEXT, never admin-ness, and
		// context is not a proxy for it. deriveContext returns
		// ContextSovereign for ANY token whose issuer ends /realms/sovereign
		// once org_id is absent — tier is never consulted on that branch. So
		// an ordinary signed-in console session (tier=owner,
		// sovereign_admin=false, org_id="") derived ContextSovereign, passed
		// the check whose message promised admin-only, and reached the
		// Sovereign-wide tool surface.
		//
		// MEASURED live with exactly such a session: list_applications
		// returned 11 applications across 6 namespaces including another
		// Organization's; get_application read that Org's app in full; and
		// create_application CREATED an Application inside it (HTTP 201).
		// Nothing downstream denied, because with org_id empty every
		// org-scoping comparison has no left-hand side and cannot fail.
		//
		// Assert the property the message already claims. A Sovereign-mode
		// instance serves sovereign-admins only; everything else is refused
		// here rather than being handed a fleet-wide surface it can never be
		// scoped out of.
		if r.pinnedCtx == ContextSovereign && id.Tier != TierSovereignAdmin {
			return nil, fmt.Errorf("identity: this Sovereign-mode MCP instance requires a sovereign-admin session; the caller's tier is %q and carries no sovereign-admin signal (org_id=%q)", id.Tier, id.OrgID)
		}
		id.Context = r.pinnedCtx
	}

	if id.Context == ContextOrganization && id.OrgID == "" {
		return nil, errors.New("identity: organization context requires an org_id claim")
	}

	// A per-Org instance's org pin is the final scope word: a token minted
	// for a DIFFERENT Org (even by the same trusted signer) is rejected
	// outright — it never sees this instance's tool surface (#3988 §4.3).
	if r.orgPin != "" && id.OrgID != r.orgPin {
		return nil, fmt.Errorf("identity: token org scope %q does not match this instance's pinned org %q", id.OrgID, r.orgPin)
	}
	return id, nil
}

// deriveTier picks the highest catalog tier the claims express. Order of
// precedence: an explicit sovereign-admin signal (role/realm-role) →
// TierSovereignAdmin; else the highest catalyst-<tier> realm role; else
// the precomputed `tier`/legacy `role` string.
func deriveTier(claims *sharedauth.Claims) Tier {
	if isSovereignAdmin(claims) {
		return TierSovereignAdmin
	}
	best := TierNone
	for _, role := range claims.Groups { // groups can also carry tier hints; harmless if absent
		if t := tierFromLabel(role); t > best {
			best = t
		}
	}
	// The shared Claims type does not carry realm_access directly; the
	// Keycloak realm roles are projected into Capabilities + the `role`
	// claim by the mint path. We accept both the catalyst-<tier> role
	// strings (when present in Capabilities) and the flattened `role`.
	for _, cap := range claims.Capabilities {
		if t := tierFromLabel(cap); t > best {
			best = t
		}
	}
	if t := tierFromLabel(claims.Role); t > best {
		best = t
	}
	// The precomputed `tier` claim is the authoritative tier signal on a
	// catalyst-api-minted session (HandlePinVerify stamps it). It carries
	// the standard ladder (viewer…owner) AND the distinguished Org-scoped
	// marker `org-admin` — the tier a customer session minted on an Org
	// console holds. tierFromLabel maps `org-admin` → TierAdmin so an
	// Org-scoped customer is the admin of THEIR OWN Org (satisfying the
	// create_application MinTier=Admin gate) while carrying NO Sovereign
	// signal — deriveContext keeps them in ContextOrganization, so the
	// #4110 own-org confinement holds end-to-end.
	if t := tierFromLabel(claims.Tier); t > best {
		best = t
	}
	return best
}

// tierFromLabel maps a single role/label string to a Tier. Accepts both
// the bare tier name (`owner`) and the catalyst-prefixed realm role
// (`catalyst-owner`).
func tierFromLabel(s string) Tier {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "catalyst-")
	switch s {
	case "owner":
		return TierOwner
	case "org-admin":
		// The Org-scoped customer-session marker (auth.OrgScopedTier). An
		// Org-scoped session is the admin of its OWN Organization — the top
		// of that Org's authority (it can install/manage Applications in its
		// own Org) while holding ZERO Sovereign authority. Map it to
		// TierAdmin so it satisfies the Org-own write gates (create_application
		// MinTier=Admin); it never widens past the Org because deriveContext
		// keeps an org_id-bearing token in ContextOrganization.
		return TierAdmin
	case "admin":
		return TierAdmin
	case "operator":
		return TierOperator
	case "developer":
		return TierDeveloper
	case "viewer":
		return TierViewer
	default:
		return TierNone
	}
}

// isSovereignAdmin reports whether the claims express the distinguished
// sovereign-admin authority (the handover JWT `role: sovereign-admin`, the
// `sovereign-admins` realm role/group, or the legacy `superadmin`).
func isSovereignAdmin(claims *sharedauth.Claims) bool {
	role := strings.ToLower(strings.TrimSpace(claims.Role))
	if role == "sovereign-admin" || role == "superadmin" {
		return true
	}
	for _, g := range claims.Groups {
		gg := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(g), "/"))
		if gg == "sovereign-admins" || gg == "sovereign-admin" {
			return true
		}
	}
	for _, c := range claims.Capabilities {
		if strings.EqualFold(strings.TrimSpace(c), "sovereign-admins") {
			return true
		}
	}
	return false
}

// deriveContext picks the realm context. A sovereign-admin tier always
// resolves Sovereign; a token carrying an org_id resolves that Org;
// otherwise an issuer ending in /realms/sovereign resolves Sovereign.
func deriveContext(claims *sharedauth.Claims, tier Tier) Context {
	if tier == TierSovereignAdmin {
		return ContextSovereign
	}
	if claims.OrgID != "" {
		return ContextOrganization
	}
	iss, _ := claims.GetIssuer()
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(iss)), "/realms/sovereign") {
		return ContextSovereign
	}
	// Default: organization context (a non-admin token without an org_id
	// is under-scoped — fromClaims rejects it with a clear error).
	return ContextOrganization
}
